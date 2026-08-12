package client

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"sync"
	"time"

	"net/http"

	"github.com/gin-gonic/gin"
	"github.com/gorilla/websocket"
	"github.com/patrickmn/go-cache"
	"github.com/wait/wait/api"
	"github.com/wait/wait/common"
	"github.com/wait/wait/database/models"
	dmonitoring "github.com/wait/wait/database/monitoring"
	"github.com/wait/wait/database/tasks"
	"github.com/wait/wait/utils/connectionregistry"
	logutil "github.com/wait/wait/utils/log"
	"github.com/wait/wait/utils/notifier"
	"github.com/wait/wait/ws"
)

// clientReportReadLimit 是 agent 上报连接的单帧读取上限。
// 与 /api/rpc2 和 agent 侧保持一致（1MiB）。review-2026-07-26 复审
const clientReportReadLimit int64 = 1 << 20

const (
	defaultReadWait    = 11 * time.Second
	minReadWait        = 11 * time.Second
	maxReadWait        = 5 * time.Minute
	readWaitMultiplier = 3.0
)

func heartbeatIntervalToReadWait(intervalSeconds float64) time.Duration {
	if intervalSeconds <= 0 {
		return defaultReadWait
	}
	interval := time.Duration(intervalSeconds * float64(time.Second))
	if interval <= 0 {
		return defaultReadWait
	}
	readWait := time.Duration(float64(interval) * readWaitMultiplier)
	if readWait < minReadWait {
		return minReadWait
	}
	if readWait > maxReadWait {
		return maxReadWait
	}
	return readWait
}

// postPresenceEntry 保存单个客户端的 POST 上报会话状态
type postPresenceEntry struct {
	connID     int64
	timer      *time.Timer
	generation uint64 // 每次 Reset 递增，用于回调中判断是否为过期的旧回调
	readWait   time.Duration
}

var (
	postPresenceMu     sync.Mutex
	postPresenceStates = make(map[string]*postPresenceEntry)
)

// refreshPostPresence 管理 HTTP POST 上报者的在线/离线状态。
// 每次 POST 刷新 TTL 定时器；定时器到期后触发离线通知。
func refreshPostPresence(uuid string, readWait time.Duration) {
	postPresenceMu.Lock()
	defer postPresenceMu.Unlock()

	if entry, exists := postPresenceStates[uuid]; exists {
		entry.generation++
		entry.timer.Stop()
		entry.readWait = readWait
		gen := entry.generation
		entry.timer = time.AfterFunc(readWait, func() {
			postPresenceExpired(uuid, entry.connID, gen)
		})
		ws.KeepAlivePresence(uuid, entry.connID, readWait)
		return
	}

	connID := time.Now().UnixNano()
	ws.KeepAlivePresence(uuid, connID, readWait)
	go notifier.OnlineNotification(uuid, connID)

	defaultGeneration := uint64(0)

	entry := &postPresenceEntry{
		connID:     connID,
		generation: defaultGeneration,
		readWait:   readWait,
	}

	entry.timer = time.AfterFunc(readWait, func() {
		postPresenceExpired(uuid, connID, defaultGeneration)
	})

	postPresenceStates[uuid] = entry
}

// postPresenceExpired 是定时器到期的回调。
// 只有当 connID 和 generation 都与当前 entry 匹配时才执行离线清理，
// 避免 timer.Reset 竞态导致过期回调错误地清除仍活跃的会话。
func postPresenceExpired(uuid string, connID int64, gen uint64) {
	postPresenceMu.Lock()
	e, ok := postPresenceStates[uuid]
	if !ok || e.connID != connID || e.generation != gen {
		postPresenceMu.Unlock()
		return
	}
	delete(postPresenceStates, uuid)
	postPresenceMu.Unlock()

	ws.SetPresence(uuid, connID, false)
	notifier.OfflineNotification(uuid, connID)
}

func UploadReport(c *gin.Context) {
	c.Request.Body = http.MaxBytesReader(c.Writer, c.Request.Body, 1<<20) // 1MB
	bodyBytes, err := io.ReadAll(c.Request.Body)
	if err != nil {
		logutil.Warn("REPORT", "failed to read report request body",
			slog.String("error", err.Error()),
			slog.String("remote_ip", c.ClientIP()),
		)
		api.RespondError(c, http.StatusBadRequest, "Invalid request body")
		return
	}

	var report common.Report
	err = json.Unmarshal(bodyBytes, &report)
	if err != nil {
		api.RespondError(c, http.StatusBadRequest, "Invalid request body")
		return
	}
	report.UpdatedAt = time.Now()

	uuid := api.ClientUUIDFromContext(c)
	if uuid == "" {
		api.RespondError(c, http.StatusUnauthorized, "Unauthorized")
		return
	}
	report.UUID = uuid

	err = SaveClientReport(uuid, report)
	if err != nil {
		api.RespondError(c, http.StatusInternalServerError, fmt.Sprintf("%v", err))
		return
	}
	ws.SetLatestReport(uuid, &report)
	refreshPostPresence(uuid, heartbeatIntervalToReadWait(report.HeartbeatInterval))

	c.Request.Body = io.NopCloser(bytes.NewBuffer(bodyBytes))
	c.JSON(http.StatusOK, gin.H{"status": "success"})
}

func WebSocketReport(c *gin.Context) {
	// 升级ws
	if !websocket.IsWebSocketUpgrade(c.Request) {
		api.RespondError(c, http.StatusBadRequest, "Require WebSocket upgrade")
		return
	}
	upgrader := websocket.Upgrader{
		CheckOrigin: func(r *http.Request) bool {
			return ws.CheckAgentOrigin(r)
		},
	}
	// Upgrade the HTTP connection to a WebSocket connection
	unsafeConn, err := upgrader.Upgrade(c.Writer, c.Request, nil)
	if err != nil {
		api.RespondErrorInternal(c, http.StatusBadRequest, "Failed to upgrade to WebSocket.", err)
		return
	}
	conn := ws.NewSafeConn(unsafeConn)
	// 单帧读上限：agent 上报的是小 JSON，1MiB 与 /api/rpc2、agent 侧保持一致。
	// 没有它 gorilla 的 readLimit 是 0（不限），一个持有合法 token 的 agent
	// 可以用一个超大帧把服务端撑爆。review-2026-07-26 复审
	conn.SetReadLimit(clientReportReadLimit)
	defer conn.Close()

	// 从中间件上下文获取已认证的 client UUID（IdentityMiddleware 已验证 token）
	uuid := api.ClientUUIDFromContext(c)
	if uuid == "" {
		conn.WriteJSON(gin.H{"status": "error", "message": "Unauthorized"})
		return
	}
	releaseRevocation := connectionregistry.RegisterAgent(uuid, func() { _ = conn.Close() })
	defer releaseRevocation()

	_, message, err := conn.ReadMessage()
	if err != nil {
		logutil.Warn("REPORT", "failed to read initial websocket message",
			slog.String("client_uuid", uuid),
			slog.String("error", err.Error()),
		)
		return
	}

	// 接受新连接，并处理旧连接
	if oldConn, exists := ws.GetConnectedClient(uuid); exists {
		logutil.Info("REPORT", "client reconnect detected; closing old connection",
			slog.String("client_uuid", uuid),
		)

		// 强制关闭旧连接。这将导致旧连接的 ReadMessage() 循环出错退出。
		go oldConn.Close()
	}
	ws.SetConnectedClients(uuid, conn)
	logutil.Info("REPORT", "client websocket connected",
		slog.String("client_uuid", uuid),
		slog.Int64("conn_id", conn.ID),
	)
	go notifier.OnlineNotification(uuid, conn.ID)
	defer func() {
		ws.DeleteClientConditionally(uuid, conn)
		notifier.OfflineNotification(uuid, conn.ID)
	}()

	// 首先处理第一次ws conn收到的消息
	processMessage(conn, message, uuid)
	readWait := heartbeatIntervalToReadWait(extractHeartbeatInterval(message))
	for {
		conn.SetReadDeadline(time.Now().Add(readWait))

		_, message, err := conn.ReadMessage()
		if err != nil {
			if websocket.IsUnexpectedCloseError(err, websocket.CloseGoingAway, websocket.CloseAbnormalClosure) {
				logutil.Warn("REPORT", "client websocket closed unexpectedly",
					slog.String("client_uuid", uuid),
					slog.String("error", err.Error()),
				)
			}
			break
		}
		readWait = heartbeatIntervalToReadWait(extractHeartbeatInterval(message))
		processMessage(conn, message, uuid)
	}
}

// 将消息处理逻辑提取到一个函数中，方便复用
func extractHeartbeatInterval(message []byte) float64 {
	var payload struct {
		HeartbeatInterval float64 `json:"heartbeat_interval"`
	}
	if err := json.Unmarshal(message, &payload); err != nil {
		return 0
	}
	return payload.HeartbeatInterval
}

func processMessage(conn *ws.SafeConn, message []byte, uuid string) {
	type MessageType struct {
		Type string `json:"type"`
	}
	var msgType MessageType
	err := json.Unmarshal(message, &msgType)
	if err != nil {
		conn.WriteJSON(gin.H{"status": "error", "message": "Invalid JSON"})
		return
	}

	switch msgType.Type {
	case "", "report":
		report := common.Report{}
		err = json.Unmarshal(message, &report)
		if err != nil {
			conn.WriteJSON(gin.H{"status": "error", "message": "Invalid report format"})
			return
		}
		report.UpdatedAt = time.Now()
		err = SaveClientReport(uuid, report)
		if err != nil {
			conn.WriteJSON(gin.H{"status": "error", "message": fmt.Sprintf("%v", err)})
			return
		}
		ws.SetLatestReport(uuid, &report)
	case "ping_result":
		var reqBody struct {
			PingTaskID uint      `json:"task_id"`
			PingResult int       `json:"value"`
			PingType   string    `json:"ping_type"`
			FinishedAt time.Time `json:"finished_at"`
		}
		err = json.Unmarshal(message, &reqBody)
		if err != nil {
			conn.WriteJSON(gin.H{"status": "error", "message": "Invalid ping result format"})
			return
		}
		// FinishedAt 的「未来时间戳 clamp」已下沉到 tasks.SavePingRecord（review-P2 #41），
		// HTTP/WS 两条路径共用一份逻辑，此处不再重复 clamp。
		pingResult := models.PingRecord{
			Client: uuid,
			TaskId: reqBody.PingTaskID,
			Value:  reqBody.PingResult,
			Time:   models.FromTime(reqBody.FinishedAt),
		}
		if err := tasks.SavePingRecord(pingResult); err != nil {
			logutil.Warn("REPORT", "failed to save ping result", slog.String("client_uuid", uuid), slog.String("error", err.Error()))
		}
		if err := dmonitoring.RecordPingResult(reqBody.PingTaskID, uuid, reqBody.PingResult, time.Now()); err != nil {
			logutil.Warn("REPORT", "failed to record ping incident", slog.String("client_uuid", uuid), slog.String("error", err.Error()))
		}
	default:
		logutil.Warn("REPORT", "received unknown report message type",
			slog.String("client_uuid", uuid),
			slog.String("message_type", msgType.Type),
		)
		conn.WriteJSON(gin.H{"status": "error", "message": "Unknown message type"})
	}
}

func trimRecentReports(reports []common.Report, now time.Time) []common.Report {
	if len(reports) == 0 {
		return nil
	}
	cutoff := now.Add(-time.Minute).Unix()
	// 必须分配新切片（reports[:0] 会改写缓存里共享的底层数组，
	// 导致 getNodeRecentStatus / SaveClientReportToDB 等读取侧并发 range 时读到被改写的元素，
	// 触发 data race。review-P0 #3。
	trimmed := make([]common.Report, 0, len(reports))
	for _, report := range reports {
		if report.UpdatedAt.Unix() >= cutoff {
			trimmed = append(trimmed, report)
		}
	}
	return trimmed
}

// SaveClientReport 对 api.Records 做「读出切片→trim→append→写回」的 RMW，
// 必须持有 api.RecordsRMWMu（锁定义与约定见 api/Common.go），与
// SaveClientReportToDB 的 drain 互斥，否则并发下会互相覆盖丢数据。
func SaveClientReport(uuid string, report common.Report) error {
	api.RecordsRMWMu.Lock()
	defer api.RecordsRMWMu.Unlock()

	existing, _ := api.Records.Get(uuid)
	reports, _ := existing.([]common.Report)
	if reports == nil {
		reports = []common.Report{}
	}
	reports = trimRecentReports(reports, report.UpdatedAt)
	if report.CPU.Usage < 0.01 {
		report.CPU.Usage = 0.01
	}
	// 这里赋值的是 trimRecentReports 新分配的切片，不再是缓存里的旧底层数组。
	reports = append(reports, report)
	api.Records.Set(uuid, reports, cache.DefaultExpiration)

	return nil
}
