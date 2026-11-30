package client

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"sync"
	"sync/atomic"
	"time"

	"net/http"

	"github.com/gin-gonic/gin"
	"github.com/gorilla/websocket"
	"github.com/wait/wait/api"
	"github.com/wait/wait/common"
	"github.com/wait/wait/database/models"
	dmonitoring "github.com/wait/wait/database/monitoring"
	"github.com/wait/wait/database/tasks"
	"github.com/wait/wait/utils/connectionregistry"
	logutil "github.com/wait/wait/utils/log"
	"github.com/wait/wait/utils/notifier"
	"github.com/wait/wait/utils/streamlimit"
	"github.com/wait/wait/ws"
)

// clientReportReadLimit 是 agent 上报连接的单帧读取上限。
// 与 /api/rpc2 和 agent 侧保持一致（1MiB）。review-2026-07-26 复审
const clientReportReadLimit int64 = 1 << 20

var reportHandshakeDeadline = 10 * time.Second

const (
	defaultReadWait    = 11 * time.Second
	minReadWait        = 11 * time.Second
	maxReadWait        = 5 * time.Minute
	readWaitMultiplier = 3.0
)

type reportPendingAdmission struct {
	byToken *streamlimit.Limiter
	byIP    *streamlimit.Limiter
}

func newReportPendingAdmission(maxGlobal, maxPerToken, maxPerIP int) *reportPendingAdmission {
	return &reportPendingAdmission{
		byToken: streamlimit.New(streamlimit.Limits{MaxConnectionsPerKey: maxPerToken}),
		byIP: streamlimit.New(streamlimit.Limits{
			MaxConnectionsGlobal: maxGlobal,
			MaxConnectionsPerKey: maxPerIP,
		}),
	}
}

func (admission *reportPendingAdmission) acquire(token, remoteIP string) (func(), bool) {
	if admission == nil {
		return func() {}, true
	}
	tokenLease, ok := admission.byToken.Acquire(token)
	if !ok {
		return func() {}, false
	}
	ipLease, ok := admission.byIP.Acquire(remoteIP)
	if !ok {
		tokenLease.Release()
		return func() {}, false
	}
	var once sync.Once
	return func() {
		once.Do(func() {
			tokenLease.Release()
			ipLease.Release()
		})
	}, true
}

var reportPending = newReportPendingAdmission(128, 2, 8)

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
	postConnIDSeq      atomic.Int64 // review-2026-11-30 P2-8: monotonic unique connID for POST presence
)

// ClearPostPresence stops and removes any pending HTTP POST presence timer for
// a deleted client so an expired timer cannot fire OfflineNotification later.
// review-2026-11-30 P2-6
func ClearPostPresence(uuid string) {
	if uuid == "" {
		return
	}
	postPresenceMu.Lock()
	if entry, exists := postPresenceStates[uuid]; exists {
		entry.generation++
		if entry.timer != nil {
			entry.timer.Stop()
		}
		delete(postPresenceStates, uuid)
	}
	postPresenceMu.Unlock()
}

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
	if seq := postConnIDSeq.Add(1); connID <= seq {
		connID = seq
	} else {
		postConnIDSeq.Store(connID)
	}
	ws.KeepAlivePresence(uuid, connID, readWait)
	// review-2026-11-30 P2-8: record connectionID synchronously before spawning
	// OnlineNotification or arming the offline timer.
	notifier.RegisterConnection(uuid, connID)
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

	uuid := api.ClientUUIDFromContext(c)
	if uuid == "" {
		api.RespondError(c, http.StatusUnauthorized, "Unauthorized")
		return
	}
	report, err := IngestClientReportJSON(uuid, bodyBytes)
	if err != nil {
		logReportRejection("rest", uuid, c.ClientIP(), len(bodyBytes), err)
		respondReportError(c, err)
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
	// 从中间件上下文获取已认证的 client UUID（IdentityMiddleware 已验证 token）。
	uuid := api.ClientUUIDFromContext(c)
	if uuid == "" {
		api.RespondError(c, http.StatusUnauthorized, "Unauthorized")
		return
	}
	// 首帧前的连接只占用有限 pending 配额；首帧读到后释放，active 生命周期由
	// connectionregistry + connectedClients 管理。review-2026-08-16 P2-22
	releasePending, admitted := reportPending.acquire(uuid, c.ClientIP())
	if !admitted {
		c.Header("Retry-After", "1")
		api.RespondError(c, http.StatusTooManyRequests, "Too many pending report connections")
		return
	}

	// Upgrade the HTTP connection to a WebSocket connection
	unsafeConn, err := upgrader.Upgrade(c.Writer, c.Request, nil)
	if err != nil {
		releasePending()
		api.RespondErrorInternal(c, http.StatusBadRequest, "Failed to upgrade to WebSocket.", err)
		return
	}
	conn := ws.NewSafeConn(unsafeConn)
	// 单帧读上限：agent 上报的是小 JSON，1MiB 与 /api/rpc2、agent 侧保持一致。
	// 没有它 gorilla 的 readLimit 是 0（不限），一个持有合法 token 的 agent
	// 可以用一个超大帧把服务端撑爆。review-2026-07-26 复审
	conn.SetReadLimit(clientReportReadLimit)
	defer conn.Close()
	// Pending sockets are already authenticated streams and must be revoked too.
	// Register before revalidating against storage: rotation before registration
	// fails the fresh check; rotation afterwards closes this socket, including
	// while it waits for its first frame. review-2026-10-23 R02
	var revoked atomic.Bool
	releaseRevocation := connectionregistry.RegisterAgent(uuid, func() {
		revoked.Store(true)
		_ = conn.Close()
	})
	defer releaseRevocation()
	if !api.RevalidateClientIdentity(c) {
		releasePending()
		return
	}

	// 首帧必须在短 deadline 内到达，避免 token 持有者占满 pending 连接。
	_ = conn.SetReadDeadline(time.Now().Add(reportHandshakeDeadline))
	_, message, err := conn.ReadMessage()
	if err != nil {
		releasePending()
		logutil.Warn("REPORT", "failed to read initial websocket message",
			slog.String("client_uuid", uuid),
			slog.String("error", err.Error()),
		)
		return
	}
	releasePending()
	if revoked.Load() {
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
	// review-2026-11-30 P2-8: record connectionID synchronously BEFORE spawning
	// async OnlineNotification and BEFORE registering defer OfflineNotification,
	// so a fast disconnect still matches conn.ID and cancels any pending grace period.
	notifier.RegisterConnection(uuid, conn.ID)
	go notifier.OnlineNotification(uuid, conn.ID)
	defer func() {
		ws.DeleteClientConditionally(uuid, conn)
		notifier.OfflineNotification(uuid, conn.ID)
	}()

	// 首先处理第一次ws conn收到的消息
	if !processMessage(conn, message, uuid, c.ClientIP()) {
		return
	}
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
		if !processMessage(conn, message, uuid, c.ClientIP()) {
			return
		}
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

func processMessage(conn *ws.SafeConn, message []byte, uuid, remoteIP string) bool {
	type MessageType struct {
		Type string `json:"type"`
	}
	var msgType MessageType
	err := json.Unmarshal(message, &msgType)
	if err != nil {
		conn.WriteJSON(gin.H{"status": "error", "message": "Invalid JSON"})
		return true
	}

	switch msgType.Type {
	case "", "report":
		report, reportErr := IngestClientReportJSON(uuid, message)
		err = reportErr
		if err != nil {
			logReportRejection("websocket", uuid, remoteIP, len(message), err)
			message, closeCode, closeConnection := websocketReportRejection(err)
			_ = conn.WriteJSON(gin.H{"status": "error", "message": message})
			if closeConnection {
				_ = conn.WriteMessage(websocket.CloseMessage, websocket.FormatCloseMessage(closeCode, "report quota exceeded"))
				return false
			}
			return true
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
			return true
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
			return true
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
	return true
}

func websocketReportRejection(err error) (message string, closeCode int, closeConnection bool) {
	if errors.Is(err, ErrReportQuotaExceeded) {
		return "Report quota exceeded", websocket.CloseTryAgainLater, true
	}
	return "Invalid report", 0, false
}

func logReportRejection(transport, uuid, remoteIP string, payloadBytes int, err error) {
	logutil.Warn("REPORT", "client report rejected",
		slog.String("transport", transport),
		slog.String("client_uuid", uuid),
		slog.String("remote_ip", remoteIP),
		slog.Int("payload_bytes", payloadBytes),
		slog.String("error", err.Error()),
	)
}

func respondReportError(c *gin.Context, err error) {
	switch {
	case errors.Is(err, ErrReportQuotaExceeded):
		c.Header("Retry-After", "60")
		api.RespondError(c, http.StatusTooManyRequests, "Report quota exceeded")
	case errors.Is(err, common.ErrInvalidReport):
		api.RespondError(c, http.StatusBadRequest, "Invalid report")
	default:
		api.RespondError(c, http.StatusInternalServerError, "Failed to store report")
	}
}
