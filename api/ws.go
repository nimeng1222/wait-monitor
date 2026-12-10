package api

import (
	"encoding/json"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/gorilla/websocket"
	"github.com/wait/wait/common"
	"github.com/wait/wait/config"
	dbclients "github.com/wait/wait/database/clients"
	logutil "github.com/wait/wait/utils/log"
	"github.com/wait/wait/utils/streamlimit"
	"github.com/wait/wait/ws"
)

var (
	// review-2026-12-10: delegate directly to dbclients.GetHiddenClientUUIDMapCached
	// (eliminating the duplicate 30s local cache in api/ws.go so hide/unhide mutations
	// take effect immediately via clients.InvalidateClientCache).
	hiddenClientMapLoader = func() (map[string]bool, error) {
		cached, err := dbclients.GetHiddenClientUUIDMapCached()
		if err != nil {
			return nil, err
		}
		out := make(map[string]bool, len(cached))
		for uuid := range cached {
			out[uuid] = true
		}
		return out, nil
	}

	// wsReadDeadline 是客户端 WebSocket 读超时：超过该时长未收到消息则视为连接死亡（audit-L5）。
	wsReadDeadline = 60 * time.Second

	// wsWriteDeadline 限制单次 WriteJSON 的最长阻塞时间（review-fix S-H1）：/api/clients 是
	// 公开端点，慢/卡读的客户端会让 WriteJSON 永久阻塞、泄漏 goroutine 与连接。
	wsWriteDeadline = 10 * time.Second

	// wsReadLimit 是 /api/clients 单帧读取上限。该端点未认证即可连接，协议只接受
	// "get" / "get <uuid>"，64KB 已远超实际需要。review-2026-07-26 P1-5
	wsReadLimit int64 = 64 << 10

	publicClientsWSQuota = streamlimit.New(streamlimit.Limits{
		Window:                        time.Minute,
		MaxConnectionsGlobal:          128,
		MaxConnectionsPerKey:          8,
		MaxMessagesPerConnection:      120,
		MaxMessagesPerKey:             480,
		MaxMessagesGlobal:             8192,
		MaxResponseBytesPerConnection: 32 << 20,
		MaxResponseBytesPerKey:        128 << 20,
		MaxResponseBytesGlobal:        1 << 30,
		MaxCostPerConnection:          600,
		MaxCostPerKey:                 2400,
		MaxCostGlobal:                 40_000,
	})

	// review-2026-12-10 M-M8: dedicated admin WebSocket quota so anonymous guests
	// saturating publicClientsWSQuota can never starve administrators.
	adminClientsWSQuota = streamlimit.New(streamlimit.Limits{
		Window:                        time.Minute,
		MaxConnectionsGlobal:          64,
		MaxConnectionsPerKey:          32,
		MaxMessagesPerConnection:      600,
		MaxMessagesPerKey:             2400,
		MaxMessagesGlobal:             32_000,
		MaxResponseBytesPerConnection: 64 << 20,
		MaxResponseBytesPerKey:        256 << 20,
		MaxResponseBytesGlobal:        1 << 30,
		MaxCostPerConnection:          3000,
		MaxCostPerKey:                 12_000,
		MaxCostGlobal:                 100_000,
	})
)

func cloneHiddenClientMap(input map[string]bool) map[string]bool {
	if len(input) == 0 {
		return map[string]bool{}
	}
	cloned := make(map[string]bool, len(input))
	for key, value := range input {
		cloned[key] = value
	}
	return cloned
}

func getHiddenClientUUIDMapCached() (map[string]bool, error) {
	loaded, err := hiddenClientMapLoader()
	if err != nil {
		return nil, err
	}
	return cloneHiddenClientMap(loaded), nil
}

func sanitizeClientReport(report *common.Report) common.Report {
	if report == nil {
		return common.Report{}
	}

	sanitized := *report
	if report.GPU != nil {
		gpuCopy := *report.GPU
		if report.GPU.DetailedInfo != nil {
			gpuCopy.DetailedInfo = append([]common.GPUDeviceInfo(nil), report.GPU.DetailedInfo...)
		}
		if report.GPU.Models != nil {
			gpuCopy.Models = append([]string(nil), report.GPU.Models...)
		}
		sanitized.GPU = &gpuCopy
	}

	sanitized.UUID = ""

	return sanitized
}

func parsePublicClientsWSRequest(message string) (uuid string, cost int64, ok bool) {
	if message == "get" {
		return "", 10, true
	}
	if !strings.HasPrefix(message, "get ") {
		return "", 0, false
	}
	uuid = strings.TrimSpace(strings.TrimPrefix(message, "get "))
	if uuid == "" {
		return "", 0, false
	}
	return uuid, 1, true
}

func writePublicClientsWSJSON(conn *websocket.Conn, quotaLease *streamlimit.Lease, remoteIP string, payload any) bool {
	raw, err := json.Marshal(payload)
	if err != nil {
		logutil.Error("WS", "failed to encode client snapshot", slog.String("error", err.Error()))
		return false
	}
	if !quotaLease.AllowResponseBytes(int64(len(raw))) {
		closePublicClientsWSForQuota(conn, remoteIP, "response-bytes")
		return false
	}
	return conn.WriteMessage(websocket.TextMessage, raw) == nil
}

func GetClients(c *gin.Context) {
	// 升级到ws
	if !websocket.IsWebSocketUpgrade(c.Request) {
		RespondError(c, http.StatusBadRequest, "Require WebSocket upgrade")
		return
	}
	isAdmin := GetRole(c) == RoleAdmin
	quotaPool := publicClientsWSQuota
	if isAdmin {
		quotaPool = adminClientsWSQuota
	}
	quotaLease, admitted := quotaPool.Acquire(c.ClientIP())
	if !admitted {
		RespondError(c, http.StatusTooManyRequests, "Too many WebSocket connections")
		return
	}
	defer quotaLease.Release()

	hiddenMap := map[string]bool{}
	if !isAdmin {
		var err error
		hiddenMap, err = getHiddenClientUUIDMapCached()
		if err != nil {
			RespondErrorInternal(c, http.StatusInternalServerError, "Failed to retrieve hidden client information", err)
			return
		}
	}

	AllowCors, _ := config.GetAs[bool](config.AllowCorsKey, false)
	upgrader := websocket.Upgrader{
		CheckOrigin: func(r *http.Request) bool {
			return ws.CheckOriginWithCORS(r, AllowCors)
		},
	}
	// Upgrade the HTTP connection to a WebSocket connection
	conn, err := upgrader.Upgrade(c.Writer, c.Request, nil)
	if err != nil {
		RespondErrorInternal(c, http.StatusBadRequest, "Failed to upgrade to WebSocket.", err)
		return
	}
	defer conn.Close()
	unregisterActiveWS := ws.RegisterActiveWS(func() {
		_ = conn.WriteControl(websocket.CloseMessage, websocket.FormatCloseMessage(websocket.CloseGoingAway, "server shutting down"), time.Now().Add(time.Second))
		_ = conn.Close()
	})
	defer unregisterActiveWS()
	authorized, releaseAuthorization := NewStreamAuthorization(c, func() { _ = conn.Close() })
	defer releaseAuthorization()
	if !authorized() { // review-2026-10-24 S02
		return
	}

	// 单帧读上限：gorilla 的 readLimit 默认是 0（不限），而这是一个未认证即可
	// 建立的连接——不设上限时，攻击者持续推送一个巨型帧就能让 ReadMessage 在
	// 内存里无界累积。协议本身只接受 "get" 或 "get <uuid>"，64KB 绰绰有余。
	// review-2026-07-26 P1-5
	conn.SetReadLimit(wsReadLimit)

	// 请求
	for {
		var resp struct {
			Online []string                 `json:"online"` // 已建立连接的客户端uuid列表
			Data   map[string]common.Report `json:"data"`   // 最后上报的数据
		}

		resp.Online = []string{}
		resp.Data = map[string]common.Report{}

		// Set a read deadline to detect stale connections. The client is expected
		// to send requests periodically; if nothing arrives within the timeout,
		// the connection is considered dead and we exit.
		conn.SetReadDeadline(time.Now().Add(wsReadDeadline))
		_, data, err := conn.ReadMessage()
		if err != nil {
			//log.Println("Error reading message:", err)
			return
		}
		if !quotaLease.AllowMessage() {
			closePublicClientsWSForQuota(conn, c.ClientIP(), "message-rate")
			return
		}
		// Extend the read deadline after a successful read, giving the client
		// time to process the response and send the next request.
		conn.SetReadDeadline(time.Now().Add(wsReadDeadline))
		// 写超时（review-fix S-H1）：每轮写前设绝对写截止时间；慢/卡读的客户端会让
		// 下方任一 WriteJSON 超时返回错误，从而 return 关闭连接、回收 goroutine。
		conn.SetWriteDeadline(time.Now().Add(wsWriteDeadline))
		if !authorized() {
			return
		}
		message := string(data)
		uuID, cost, valid := parsePublicClientsWSRequest(message)
		if !valid {
			if !writePublicClientsWSJSON(conn, quotaLease, c.ClientIP(), gin.H{"status": "error", "message": "Invalid message"}) {
				return
			}
			continue
		}
		if !quotaLease.AllowCost(cost) {
			closePublicClientsWSForQuota(conn, c.ClientIP(), "snapshot-cost")
			return
		}

		currentHiddenMap := hiddenMap
		if !isAdmin {
			currentHiddenMap, err = getHiddenClientUUIDMapCached()
			if err != nil {
				// review Low：err 详情落日志，WS 帧只返通用 message 避免泄露内部细节。
				logutil.Error("WS", "failed to retrieve hidden client information",
					slog.String("error", err.Error()),
				)
				_ = writePublicClientsWSJSON(conn, quotaLease, c.ClientIP(), gin.H{"status": "error", "message": "Failed to retrieve hidden client information"})
				return
			}
			hiddenMap = currentHiddenMap
		}

		// 在线客户端uuid列表（WebSocket 与非 WebSocket）
		// Use optimized single-key lookup for uuID != ""; use read-only snapshot otherwise.
		if uuID != "" {
			// Single UUID path: no map copy, no purge
			if !currentHiddenMap[uuID] && ws.IsOnline(uuID) {
				resp.Online = append(resp.Online, uuID)
			}
		} else {
			// All nodes path: read-only snapshot (avoids purge overhead on every poll)
			for _, key := range ws.GetOnlineUUIDsReadOnly() {
				if currentHiddenMap[key] {
					continue
				}
				resp.Online = append(resp.Online, key)
			}
		}

		// 过往节点数据信息
		if uuID != "" {
			// Single UUID path: single key lookup, no map copy
			if !currentHiddenMap[uuID] {
				if rep, ok := ws.GetLatestReportByUUID(uuID); ok {
					resp.Data[uuID] = sanitizeClientReport(rep)
				}
			}
		} else {
			// All nodes path: full snapshot (reuses existing map copy)
			for key, report := range ws.GetLatestReport() {
				if currentHiddenMap[key] {
					continue
				}
				resp.Data[key] = sanitizeClientReport(report)
			}
		}

		if !authorized() {
			return
		}
		if !writePublicClientsWSJSON(conn, quotaLease, c.ClientIP(), gin.H{"status": "success", "data": resp}) {
			return
		}
	}
}

func closePublicClientsWSForQuota(conn *websocket.Conn, remoteIP, dimension string) {
	logutil.Warn("WS", "public clients websocket quota exceeded",
		slog.String("remote_ip", remoteIP),
		slog.String("dimension", dimension),
	)
	_ = conn.SetWriteDeadline(time.Now().Add(time.Second))
	_ = conn.WriteJSON(gin.H{"status": "error", "message": "WebSocket quota exceeded"})
	_ = conn.WriteControl(websocket.CloseMessage, websocket.FormatCloseMessage(websocket.CloseTryAgainLater, "websocket quota exceeded"), time.Now().Add(time.Second))
}
