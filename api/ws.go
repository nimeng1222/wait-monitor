package api

import (
	"log/slog"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/gorilla/websocket"
	"github.com/wait/wait/common"
	"github.com/wait/wait/config"
	"github.com/wait/wait/database/accounts"
	dbclients "github.com/wait/wait/database/clients"
	"github.com/wait/wait/utils/connectionregistry"
	logutil "github.com/wait/wait/utils/log"
	"github.com/wait/wait/ws"
)

var (
	hiddenClientMapLoader = dbclients.GetHiddenClientUUIDMap
	hiddenClientMapNow    = time.Now
	hiddenClientMapTTL    = 30 * time.Second

	// wsReadDeadline 是客户端 WebSocket 读超时：超过该时长未收到消息则视为连接死亡（audit-L5）。
	wsReadDeadline = 60 * time.Second

	// wsWriteDeadline 限制单次 WriteJSON 的最长阻塞时间（review-fix S-H1）：/api/clients 是
	// 公开端点，慢/卡读的客户端会让 WriteJSON 永久阻塞、泄漏 goroutine 与连接。
	wsWriteDeadline = 10 * time.Second

	// wsReadLimit 是 /api/clients 单帧读取上限。该端点未认证即可连接，协议只接受
	// "get" / "get <uuid>"，64KB 已远超实际需要。review-2026-07-26 P1-5
	wsReadLimit int64 = 64 << 10

	hiddenClientMapCacheMu        sync.RWMutex
	hiddenClientMapCache          map[string]bool
	hiddenClientMapCacheExpiresAt time.Time

	publicClientsWSQuota = newWSAdmissionQuota(128, 8)
)

type wsAdmissionQuota struct {
	mu       sync.Mutex
	global   int
	perIP    map[string]int
	maxTotal int
	maxPerIP int
}

func newWSAdmissionQuota(maxTotal, maxPerIP int) *wsAdmissionQuota {
	return &wsAdmissionQuota{
		perIP:    make(map[string]int),
		maxTotal: maxTotal,
		maxPerIP: maxPerIP,
	}
}

func (q *wsAdmissionQuota) acquire(ip string) (func(), bool) {
	q.mu.Lock()
	if q.global >= q.maxTotal || q.perIP[ip] >= q.maxPerIP {
		q.mu.Unlock()
		return func() {}, false
	}
	q.global++
	q.perIP[ip]++
	q.mu.Unlock()

	var once sync.Once
	return func() {
		once.Do(func() {
			q.mu.Lock()
			q.global--
			q.perIP[ip]--
			if q.perIP[ip] == 0 {
				delete(q.perIP, ip)
			}
			q.mu.Unlock()
		})
	}, true
}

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
	now := hiddenClientMapNow()

	hiddenClientMapCacheMu.RLock()
	if hiddenClientMapCache != nil && now.Before(hiddenClientMapCacheExpiresAt) {
		cached := cloneHiddenClientMap(hiddenClientMapCache)
		hiddenClientMapCacheMu.RUnlock()
		return cached, nil
	}
	hiddenClientMapCacheMu.RUnlock()

	loaded, err := hiddenClientMapLoader()
	if err != nil {
		return nil, err
	}
	cloned := cloneHiddenClientMap(loaded)

	hiddenClientMapCacheMu.Lock()
	hiddenClientMapCache = cloneHiddenClientMap(cloned)
	hiddenClientMapCacheExpiresAt = now.Add(hiddenClientMapTTL)
	hiddenClientMapCacheMu.Unlock()

	return cloned, nil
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
		sanitized.GPU = &gpuCopy
	}

	sanitized.UUID = ""

	return sanitized
}

func GetClients(c *gin.Context) {
	// 升级到ws
	if !websocket.IsWebSocketUpgrade(c.Request) {
		RespondError(c, http.StatusBadRequest, "Require WebSocket upgrade")
		return
	}
	releaseQuota, admitted := publicClientsWSQuota.acquire(c.ClientIP())
	if !admitted {
		RespondError(c, http.StatusTooManyRequests, "Too many WebSocket connections")
		return
	}
	defer releaseQuota()

	hiddenMap := map[string]bool{}
	isAdmin := GetRole(c) == RoleAdmin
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
	if isAdmin {
		releaseRevocation := func() {}
		if IsAPIKeyRequest(c) {
			releaseRevocation = connectionregistry.RegisterAPIKeyAdmin(func() { _ = conn.Close() })
		} else {
			sessionID := accounts.SessionPublicID(ContextString(c, "session"))
			releaseRevocation = connectionregistry.RegisterAdmin(sessionID, RequesterUUIDFromContext(c), func() { _ = conn.Close() })
		}
		defer releaseRevocation()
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
		// Extend the read deadline after a successful read, giving the client
		// time to process the response and send the next request.
		conn.SetReadDeadline(time.Now().Add(wsReadDeadline))
		// 写超时（review-fix S-H1）：每轮写前设绝对写截止时间；慢/卡读的客户端会让
		// 下方任一 WriteJSON 超时返回错误，从而 return 关闭连接、回收 goroutine。
		conn.SetWriteDeadline(time.Now().Add(wsWriteDeadline))
		message := string(data)
		currentHiddenMap := hiddenMap
		if !isAdmin {
			currentHiddenMap, err = getHiddenClientUUIDMapCached()
			if err != nil {
				// review Low：err 详情落日志，WS 帧只返通用 message 避免泄露内部细节。
				logutil.Error("WS", "failed to retrieve hidden client information",
					slog.String("error", err.Error()),
				)
				conn.WriteJSON(gin.H{"status": "error", "message": "Failed to retrieve hidden client information"})
				return
			}
			hiddenMap = currentHiddenMap
		}

		uuID := ""
		if message != "get" { // 非请求全部内容
			if strings.HasPrefix(message, "get ") {
				uuID = strings.TrimSpace(strings.TrimPrefix(message, "get "))
			} else {
				conn.WriteJSON(gin.H{"status": "error", "message": "Invalid message"})
				continue
			}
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

		err = conn.WriteJSON(gin.H{"status": "success", "data": resp})
		if err != nil {
			return
		}
	}
}
