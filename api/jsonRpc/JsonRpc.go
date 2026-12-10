package jsonRpc

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log"
	"net/http"
	"os"
	"reflect"
	"strings"
	"sync"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/gorilla/websocket"
	"github.com/wait/wait/api"
	"github.com/wait/wait/config"
	"github.com/wait/wait/database/accounts"
	dmonitoring "github.com/wait/wait/database/monitoring"
	"github.com/wait/wait/utils/rpc"
	"github.com/wait/wait/utils/streamlimit"
	"github.com/wait/wait/ws"
)

const (
	rpcResponseQueueSize             = 128
	rpcMaxInFlightCalls              = 64
	maxRPCBatchSize                  = 20 // review-2026-12-10 M-M8: cap HTTP JSON-RPC batch size
	legacyJSONRPCQueryTokenTransport = "WAIT_ALLOW_LEGACY_JSONRPC_QUERY_TOKEN"
)

var (
	rpcWebSocketQuota = streamlimit.New(streamlimit.Limits{
		Window:                        time.Minute,
		MaxConnectionsGlobal:          256,
		MaxConnectionsPerKey:          16,
		MaxMessagesPerConnection:      180,
		MaxMessagesPerKey:             720,
		MaxMessagesGlobal:             20_000,
		MaxResponseBytesPerConnection: 32 << 20,
		MaxResponseBytesPerKey:        128 << 20,
		MaxResponseBytesGlobal:        1 << 30,
		MaxCostPerConnection:          600,
		MaxCostPerKey:                 2400,
		MaxCostGlobal:                 50_000,
	})

	// review-2026-12-10 M-M8: dedicated admin RPC WebSocket quota prevents anonymous
	// guests from starving admin console connections.
	adminRPCWebSocketQuota = streamlimit.New(streamlimit.Limits{
		Window:                        time.Minute,
		MaxConnectionsGlobal:          64,
		MaxConnectionsPerKey:          32,
		MaxMessagesPerConnection:      600,
		MaxMessagesPerKey:             2400,
		MaxMessagesGlobal:             40_000,
		MaxResponseBytesPerConnection: 64 << 20,
		MaxResponseBytesPerKey:        256 << 20,
		MaxResponseBytesGlobal:        1 << 30,
		MaxCostPerConnection:          3000,
		MaxCostPerKey:                 12_000,
		MaxCostGlobal:                 100_000,
	})

	// review-2026-12-10 M-M8: per-IP HTTP JSON-RPC cost quota charged per item in
	// single and batch POST requests, with a dedicated admin pool.
	rpcHTTPQuota = streamlimit.New(streamlimit.Limits{
		Window:               time.Minute,
		MaxConnectionsGlobal: 512,
		MaxConnectionsPerKey: 32,
		MaxCostPerConnection: 600,
		MaxCostPerKey:        2400,
		MaxCostGlobal:        50_000,
	})
	adminRPCHTTPQuota = streamlimit.New(streamlimit.Limits{
		Window:               time.Minute,
		MaxConnectionsGlobal: 128,
		MaxConnectionsPerKey: 64,
		MaxCostPerConnection: 3000,
		MaxCostPerKey:        12_000,
		MaxCostGlobal:        100_000,
	})
)

func isJSONContentTypeHeader(ct string) bool {
	ct = strings.TrimSpace(ct)
	if ct == "" {
		return false
	}
	mediaType, _, _ := strings.Cut(ct, ";")
	return strings.EqualFold(strings.TrimSpace(mediaType), "application/json")
}

var allowLegacyJSONRPCQueryToken = func() bool {
	return strings.EqualFold(os.Getenv(legacyJSONRPCQueryTokenTransport), "true")
}

func LegacyQueryTokenTransportEnabled() bool {
	return allowLegacyJSONRPCQueryToken()
}

func init() {
	// 启动仪表盘推送的合并节流 goroutine（幂等）。
	startBroadcaster()
	// 注入钩子：ws 包在 agent 上报 / 上下线变化时回调 NotifyDashboardUpdate。
	// 反向依赖（ws ← jsonRpc）通过钩子注入实现，避免 ws 直接 import jsonRpc 造成循环导入。
	ws.SetDashboardUpdateHook(NotifyDashboardUpdate)
	dmonitoring.SetIncidentChangedHook(NotifyIncidentChanged)
}

type queuedRPCWriter struct {
	conn  *ws.SafeConn
	ch    chan []byte
	quota *streamlimit.Lease
	// mu serializes response-queue capacity check + quota debit + send, and
	// coordinates with close() so full-queue rejects never deduct quota and
	// post-close writes do not emit false quota-exceeded logs. review-2026-11-30 P2-7
	mu        sync.Mutex
	closed    bool
	closeOnce sync.Once

	// Latest-wins push slots kept strictly separate from w.ch so slow tabs
	// never accumulate 128 stale snapshots or starve/kill RPC responses.
	// Dashboard updates and incident notifications use independent 1-slot
	// buffers so neither overwrites the other. review-2026-11-30 P2-7
	pushMu       sync.Mutex
	pushLatest   []byte
	incidentPush []byte
	pushNotify   chan struct{}

	// stop 由 close() 关闭，通知写 goroutine 退出。ch 永不关闭：
	// 广播 goroutine 先快照订阅者、锁外 enqueue，若连接在快照后断开，
	// close(ch) 会让 enqueue 的 ch<-payload 触发 send-on-closed panic（S-1）。
	// 改为 stop 信号后，enqueue 对已停止 writer 只会直接返回 false。
	stop chan struct{}
	done chan struct{}
}

var (
	loadUserBySession   = accounts.GetUserBySession
	loadUserByUUID      = accounts.GetUserByUUID
	logRPCQuotaExceeded = func(dimension string) {
		log.Printf("[jsonrpc] websocket quota exceeded: %s", dimension)
	}
)

func newQueuedRPCWriter(conn *ws.SafeConn, queueSize int) *queuedRPCWriter {
	return newQueuedRPCWriterWithQuota(conn, queueSize, nil)
}

func newQueuedRPCWriterWithQuota(conn *ws.SafeConn, queueSize int, quota *streamlimit.Lease) *queuedRPCWriter {
	if queueSize <= 0 {
		queueSize = 1
	}
	writer := &queuedRPCWriter{
		conn:       conn,
		ch:         make(chan []byte, queueSize),
		quota:      quota,
		pushNotify: make(chan struct{}, 1),
		stop:       make(chan struct{}),
		done:       make(chan struct{}),
	}
	go func() {
		defer close(writer.done)
		for {
			// Prioritize stop and RPC responses before draining server pushes.
			// review-2026-11-30 P2-7
			select {
			case <-writer.stop:
				return
			case payload := <-writer.ch:
				if !writer.writeTextFrame(payload) {
					return
				}
				continue
			default:
			}

			select {
			case <-writer.stop:
				return
			case payload := <-writer.ch:
				if !writer.writeTextFrame(payload) {
					return
				}
			case <-writer.pushNotify:
				if !writer.drainPushes() {
					return
				}
			}
		}
	}()
	return writer
}

func (w *queuedRPCWriter) isStopped() bool {
	select {
	case <-w.stop:
		return true
	default:
		return false
	}
}

func (w *queuedRPCWriter) writeTextFrame(payload []byte) bool {
	if len(payload) == 0 {
		return true
	}
	if w.conn == nil {
		return false
	}
	return w.conn.WriteMessage(websocket.TextMessage, payload) == nil
}

func (w *queuedRPCWriter) drainPushes() bool {
	for {
		// Re-check stop and RPC responses between push slots so server pushes
		// can never starve RPC request/response traffic. review-2026-11-30 P2-7
		select {
		case <-w.stop:
			return false
		case payload := <-w.ch:
			if !w.writeTextFrame(payload) {
				return false
			}
			continue
		default:
		}

		w.pushMu.Lock()
		var payload []byte
		if len(w.incidentPush) > 0 {
			payload = w.incidentPush
			w.incidentPush = nil
		} else if len(w.pushLatest) > 0 {
			payload = w.pushLatest
			w.pushLatest = nil
		}
		w.pushMu.Unlock()

		if len(payload) == 0 {
			return true
		}
		if !w.writeTextFrame(payload) {
			return false
		}
	}
}

func (w *queuedRPCWriter) enqueue(payload interface{}) bool {
	if w.isStopped() {
		return false
	}

	var raw []byte
	switch value := payload.(type) {
	case json.RawMessage:
		raw = value
	case []byte:
		raw = value
	default:
		encoded, err := json.Marshal(payload)
		if err != nil {
			log.Printf("[jsonrpc] encode response failed: %v", err)
			return false
		}
		raw = encoded
	}
	if len(raw) == 0 {
		return false
	}

	// review-2026-11-30 P2-7: check closed and queue capacity BEFORE charging
	// AllowResponseBytes so a full queue never deducts response-byte quota and
	// late in-flight writes after normal disconnect don't emit false quota logs.
	w.mu.Lock()
	if w.closed || w.isStopped() {
		w.mu.Unlock()
		return false
	}
	if len(w.ch) >= cap(w.ch) {
		w.mu.Unlock()
		return false
	}
	if w.quota != nil && !w.quota.AllowResponseBytes(int64(len(raw))) {
		// AllowResponseBytes(0) returns false iff the lease was already released.
		released := !w.quota.AllowResponseBytes(0)
		w.mu.Unlock()
		if !released && !w.isStopped() {
			w.closeForQuota("response-bytes")
		}
		return false
	}
	select {
	case w.ch <- raw:
		w.mu.Unlock()
		return true
	case <-w.stop:
		w.mu.Unlock()
		return false
	default:
		w.mu.Unlock()
		return false
	}
}

func (w *queuedRPCWriter) write(payload interface{}) {
	if w.enqueue(payload) {
		return
	}
	// A full response queue means this connection cannot consume work at the
	// rate it creates it. Closing bounds queued response memory and preserves
	// response ordering. review-2026-08-16 P1-10
	if w.conn != nil {
		_ = w.conn.Close()
	}
}

// enqueuePush 用于服务端主动推送（dashboard 全量快照）。
//
// 推送是持续单向流（4 帧/s），与"一问一答"的响应字节配额量纲不同：把它计入
// 32MB/min 的应答预算会让仪表盘在节点数增长后周期性自我断连（约 200–300
// 节点即触发）。这里跳过 AllowResponseBytes 记账，并使用独立 1-slot
// latest-wins 槽位：慢标签页永远只保留最新一帧快照，不会在 w.ch 积压 128 帧
// 过期快照或挤占/杀死正常 RPC 应答。review-2026-10-25 N03 / review-2026-11-30 P2-7
func (w *queuedRPCWriter) enqueuePush(raw []byte) bool {
	if w.isStopped() || len(raw) == 0 {
		return false
	}
	w.pushMu.Lock()
	if w.isStopped() {
		w.pushMu.Unlock()
		return false
	}
	w.pushLatest = raw
	w.pushMu.Unlock()
	select {
	case w.pushNotify <- struct{}{}:
	default:
	}
	return true
}

// enqueueIncidentPush 推送 incident:changed 信号，使用独立 1-slot latest-wins
// 缓冲，既不与 dashboard:update 互相覆盖，也不挤占 RPC 应答队列。review-2026-11-30 P2-7
func (w *queuedRPCWriter) enqueueIncidentPush(raw []byte) bool {
	if w.isStopped() || len(raw) == 0 {
		return false
	}
	w.pushMu.Lock()
	if w.isStopped() {
		w.pushMu.Unlock()
		return false
	}
	w.incidentPush = raw
	w.pushMu.Unlock()
	select {
	case w.pushNotify <- struct{}{}:
	default:
	}
	return true
}

func (w *queuedRPCWriter) closeForQuota(dimension string) {
	logRPCQuotaExceeded(dimension)
	// 注意：广播 goroutine 不再经过这里 —— 推送帧走 enqueuePush、不记账配额
	// （review-2026-10-25 N03）。本函数只在请求/应答路径触发，同步写关闭帧
	// 至多阻塞当次请求的 goroutine，不会停住全体订阅者的推送。
	if w.conn != nil {
		_ = w.conn.WriteMessage(websocket.CloseMessage, websocket.FormatCloseMessage(websocket.CloseTryAgainLater, "rpc websocket quota exceeded"))
		_ = w.conn.Close()
	}
}

func (w *queuedRPCWriter) rejectForQuota(id any, message, dimension string) {
	payload, err := json.Marshal(rpc.ErrorResponse(id, http.StatusTooManyRequests, message, nil))
	if err == nil && w.conn != nil {
		_ = w.conn.WriteMessage(websocket.TextMessage, payload)
	}
	w.closeForQuota(dimension)
}

// close 停止写 goroutine 并等它退出。语义：标记 closed + 关闭 stop + 先关闭
// 底层连接（解除可能阻塞在 WriteMessage 的写协程，review-2026-11-30 P2-7）再等待
// <-w.done。不关闭 ch，因此与并发 enqueue 完全安全；sync.Once 保证幂等。
func (w *queuedRPCWriter) close() {
	w.closeOnce.Do(func() {
		w.mu.Lock()
		w.closed = true
		close(w.stop)
		w.mu.Unlock()
		if w.conn != nil {
			_ = w.conn.Close()
		}
		<-w.done
	})
}

func dispatchRPCCallAsync(writer *queuedRPCWriter, inFlight chan struct{}, ctx context.Context, req *rpc.JsonRpcRequest) {
	select {
	case inFlight <- struct{}{}:
		go func() {
			defer func() { <-inFlight }()
			writer.write(rpc.CallWithContext(ctx, req.ID, req.Method, req.Params))
		}()
	default:
		writer.write(rpc.ErrorResponse(req.ID, http.StatusTooManyRequests, "RPC request queue full", nil))
	}
}

func dispatchRPCNotificationAsync(inFlight chan struct{}, ctx context.Context, req *rpc.JsonRpcRequest) {
	select {
	case inFlight <- struct{}{}:
		go func() {
			defer func() { <-inFlight }()
			_ = rpc.CallWithContext(ctx, req.ID, req.Method, req.Params)
		}()
	default:
		// Notifications have no response channel. Dropping one under saturation is
		// preferable to violating JSON-RPC by emitting an id-less error response.
	}
}

// OnInternalRequest 内部调用 RPC 方法，支持权限控制
// group: 调用者的权限分组 (guest/client/admin)
// method: RPC 方法名 (如 "common:getNodes")
// params: 方法参数
func OnInternalRequest(ctx context.Context, group string, method string, params interface{}) *rpc.JsonRpcResponse {
	// 检查私有站点
	privateSite, err := config.GetAs[bool](config.PrivateSiteKey, false)
	if err != nil {
		// review-2026-08-07 P1-config：缺失行由 GetAs 初始化；其他读取错误必须
		// fail-closed，避免损坏配置意外暴露 guest-only 数据。
		if group != "admin" {
			return rpc.ErrorResponse(nil, rpc.PermissionDenied, "Private-site configuration unavailable", nil)
		}
		return rpc.ErrorResponse(nil, rpc.InternalError, "Failed to read private-site configuration", nil)
	}

	if privateSite && group != "admin" {
		return rpc.ErrorResponse(nil, rpc.PermissionDenied, "Private site enabled, please login first", nil)
	}

	// 解析方法命名空间
	fc := strings.Split(method, ":")
	namespace := "common"
	if len(fc) >= 2 {
		namespace = fc[0]
	}

	// 权限检查
	allowed := false
	switch namespace {
	case "guest", "", "rpc", "common":
		allowed = true
	case "client":
		if group == "client" || group == "admin" {
			allowed = true
		}
	case "admin":
		if group == "admin" {
			allowed = true
		}
	}

	if !allowed {
		return rpc.ErrorResponse(nil, rpc.PermissionDenied, "Permission denied", nil)
	}

	// 构建 context meta
	meta := &rpc.ContextMeta{Permission: group}
	return rpc.CallWithContext(rpc.NewContextWithMeta(ctx, meta), nil, method, params)
}

// Json Rpc2 over websocket, /api/rpc2
func OnRpcRequest(c *gin.Context) {
	AllowCors, _ := config.GetAs[bool](config.AllowCorsKey)

	// GET -> WebSocket
	if c.Request.Method == http.MethodGet {
		wsQuotaPool := rpcWebSocketQuota
		if api.GetRole(c) == api.RoleAdmin {
			wsQuotaPool = adminRPCWebSocketQuota
		}
		quotaLease, admitted := wsQuotaPool.Acquire(c.ClientIP())
		if !admitted {
			api.RespondError(c, http.StatusTooManyRequests, "Too many RPC WebSocket connections")
			return
		}
		defer quotaLease.Release()
		_conn, err := ws.UpgradeRequest(c, func(r *http.Request) bool {
			return ws.CheckOriginWithCORS(r, AllowCors)
		})
		if err != nil {
			api.RespondErrorInternal(c, http.StatusBadRequest, "Failed to upgrade to WebSocket.", err)
			return
		}
		// 读上限 + 读超时（review-P1 #14）：
		// 原实现无 SetReadLimit / SetReadDeadline，超大帧可任意大、半死连接的 ReadJSON
		// 永久阻塞，goroutine 和订阅条目永久占用内存。
		// - SetReadLimit：单帧上限 1MB（与 adminJSON 的 body 限制一致），防止超大帧放大。
		// - SetReadDeadline：设一个宽松的 10 分钟上限。正常活跃的 rpc2 连接每秒都有
		//   请求/推送，会在 ReadJSON 返回后由下一轮重新设置；只有完全静默的假死连接
		//   才会触发超时 → ReadJSON 报错 → 连接退出，goroutine 和订阅被回收。
		//   （不加 Ping/Pong 调度是为了最小化改动；未来要更早发现假死可再加 ping ticker。）
		_conn.SetReadLimit(1024 * 1024)
		_ = _conn.SetReadDeadline(time.Now().Add(10 * time.Minute))
		conn := ws.NewSafeConn(_conn)
		// review-2026-11-30 P2-7: register defer conn.Close() immediately after
		// wrapping _conn so an early return on !authorized() cannot leak the WS FD.
		// writer.close() also closes conn before waiting on <-w.done so a stalled
		// WriteMessage cannot deadlock shutdown.
		defer conn.Close()
		unregisterActiveWS := ws.RegisterActiveWS(func() {
			ws.SendGoingAway(conn)
		})
		defer unregisterActiveWS()
		authorized, releaseAuthorization := api.NewStreamAuthorization(c, func() { _ = conn.Close() })
		defer releaseAuthorization()
		// 不让已撤销的身份登记为推送订阅者。review-2026-10-24 S02
		if !authorized() {
			return
		}
		permissionGroup := detectPermissionGroup(c)
		meta := buildContextMeta(c, permissionGroup)

		writer := newQueuedRPCWriterWithQuota(conn, rpcResponseQueueSize, quotaLease)
		// 订阅仪表盘推送：连接存活期间，agent 上报/上下线变化会经此 writer 推送。
		RegisterSubscriber(writer, permissionGroup)
		inFlight := make(chan struct{}, rpcMaxInFlightCalls)
		// defer LIFO：连接退出时先 UnregisterSubscriber 摘掉推送订阅，
		// 再 close writer（其内部先关闭 conn 解除阻塞写再等写协程退出），
		// 最外层 defer conn.Close() 幂等兜底。
		defer writer.close()
		defer UnregisterSubscriber(writer)
		for {
			_, frame, err := conn.ReadMessage()
			if err != nil {
				break
			}
			if !authorized() {
				break
			}
			if !quotaLease.AllowMessage() {
				writer.rejectForQuota(nil, "RPC message quota exceeded", "message-rate")
				break
			}
			// 成功读取一帧，续期读超时：活跃连接不应被 10 分钟 deadline 误杀。
			_ = _conn.SetReadDeadline(time.Now().Add(10 * time.Minute))
			var req rpc.JsonRpcRequest
			if err := json.Unmarshal(frame, &req); err != nil {
				writer.write(rpc.ErrorResponse(nil, rpc.InvalidRequest, "bad request: "+err.Error(), nil))
				continue
			}
			if jerr := req.Validate(); jerr != nil {
				writer.write(jerr.ResponseWithID(req.ID))
				continue
			}
			if !quotaLease.AllowCost(rpcRequestCost(&req)) {
				writer.rejectForQuota(req.ID, "RPC cost quota exceeded", "request-cost")
				break
			}
			dispatchByPermissionWithMeta(c.Request.Context(), writer, inFlight, permissionGroup, meta, &req)
		}
		return
	}

	// 否则按 HTTP POST JSON-RPC 处理 (支持单个或批量)
	if c.Request.Method != http.MethodPost {
		api.RespondError(c, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	// review-2026-12-10 M-M8: require application/json Content-Type on POST /api/rpc2
	// to block simple cross-site form/text CSRF submissions.
	if !isJSONContentTypeHeader(c.GetHeader("Content-Type")) {
		api.RespondError(c, http.StatusUnsupportedMediaType, "Content-Type must be application/json")
		return
	}
	c.Request.Body = http.MaxBytesReader(c.Writer, c.Request.Body, 1<<20) // 1MB
	body, err := io.ReadAll(c.Request.Body)
	if err != nil {
		log.Printf("[jsonRpc] read rpc2 body failed: %v", err)
		c.JSON(http.StatusBadRequest, rpc.ErrorResponse(nil, rpc.ParseError, "read body error", nil))
		return
	}
	requests, jerr := rpc.ParseRequests(body)
	if jerr != nil {
		c.JSON(http.StatusBadRequest, jerr.Response())
		return
	}
	// review-2026-12-10 M-M8: cap batch length and charge rpcRequestCost per item.
	if len(requests) > maxRPCBatchSize {
		c.JSON(http.StatusBadRequest, rpc.ErrorResponse(nil, rpc.InvalidRequest, "JSON-RPC batch size exceeds maximum limit", nil))
		return
	}
	permissionGroup := detectPermissionGroup(c)
	httpQuotaPool := rpcHTTPQuota
	if permissionGroup == "admin" {
		httpQuotaPool = adminRPCHTTPQuota
	}
	httpLease, admitted := httpQuotaPool.Acquire(c.ClientIP())
	if !admitted {
		api.RespondError(c, http.StatusTooManyRequests, "Too many RPC requests")
		return
	}
	defer httpLease.Release()
	var totalCost int64
	for _, rreq := range requests {
		totalCost += rpcRequestCost(rreq)
	}
	if !httpLease.AllowCost(totalCost) {
		api.RespondError(c, http.StatusTooManyRequests, "RPC cost quota exceeded")
		return
	}

	meta := buildContextMeta(c, permissionGroup)
	trimmedBody := bytes.TrimSpace(body)
	isBatch := len(trimmedBody) > 0 && trimmedBody[0] == '['
	// 批量
	responses := make([]*rpc.JsonRpcResponse, 0, len(requests))
	for _, rreq := range requests {
		hasID := rreq.HasID()
		if !rpcMethodAllowed(permissionGroup, rreq.Method) {
			if hasID {
				responses = append(responses, rpc.ErrorResponse(rreq.ID, 401, "Unauthorized", nil))
			}
			continue
		}
		response := rpc.CallWithContext(rpc.NewContextWithMeta(c.Request.Context(), meta), rreq.ID, rreq.Method, rreq.Params)
		if hasID {
			responses = append(responses, response)
		}
	}
	// review-2026-08-08: Notifications never produce response objects. Batch
	// shape follows the request envelope even when only one call has an id.
	if len(responses) == 0 {
		c.Status(http.StatusNoContent)
	} else if !isBatch {
		c.JSON(http.StatusOK, responses[0])
	} else {
		c.JSON(http.StatusOK, responses)
	}
}

// detectPermissionGroup 提取权限分组，与原逻辑保持一致
func detectPermissionGroup(c *gin.Context) string {
	switch api.GetRole(c) {
	case api.RoleAdmin:
		return "admin"
	case api.RoleClient:
		return "client"
	default:
		return "guest"
	}
}

// buildContextMeta 从 gin.Context 构建 *rpc.ContextMeta
func buildContextMeta(c *gin.Context, permissionGroup string) *rpc.ContextMeta {
	meta := &rpc.ContextMeta{Permission: permissionGroup}
	// 提取客户端 token，优先使用 Authorization 头；URL query 仅在显式兼容开关下保留。
	hAuth := strings.TrimSpace(c.GetHeader("Authorization"))
	token := ""
	if strings.HasPrefix(hAuth, "Token ") {
		token = strings.TrimSpace(strings.TrimPrefix(hAuth, "Token "))
	} else if strings.HasPrefix(hAuth, "Bearer ") {
		token = strings.TrimSpace(strings.TrimPrefix(hAuth, "Bearer "))
	}
	if token == "" && allowLegacyJSONRPCQueryToken() {
		token = strings.TrimSpace(c.Query("Authorization"))
	}
	if token != "" {
		if uuid, err := resolveClientUUIDByToken(token); err == nil {
			meta.ClientToken = token
			meta.ClientUUID = uuid
		}
	}
	// review-2026-11-30 N24: IdentityMiddleware already validated session_token
	// and stored the authenticated user UUID in c.Get("uuid"). Reuse it here
	// instead of re-querying the sessions table on every cookie request;
	// common:getMe lazily resolves the User profile by UUID when needed.
	if permissionGroup == "admin" {
		if uuidFromCtx := api.RequesterUUIDFromContext(c); uuidFromCtx != "" {
			meta.UserUUID = uuidFromCtx
		}
		if api.IsAPIKeyRequest(c) {
			if meta.UserUUID == "" {
				if apiKeyValue, ok := c.Get("api_key"); ok {
					if keyStr, ok := apiKeyValue.(string); ok && keyStr != "" {
						meta.UserUUID = api.DeriveAPIKeyAuditUUID(keyStr)
					}
				}
			}
		} else if meta.UserUUID == "" {
			// Fallback when buildContextMeta is called without IdentityMiddleware.
			if sessionToken, _ := c.Cookie("session_token"); sessionToken != "" {
				if user, err := loadUserBySession(sessionToken); err == nil {
					meta.User = &user
					meta.UserUUID = user.UUID
				}
			}
		}
	}
	meta.RemoteIP = c.ClientIP()
	meta.UserAgent = c.GetHeader("User-Agent")
	return meta
}

// dispatchByPermissionWithMeta 与原函数类似，但会携带 meta 上下文给 handler
func dispatchByPermissionWithMeta(baseCtx context.Context, writer *queuedRPCWriter, inFlight chan struct{}, permissionGroup string, meta *rpc.ContextMeta, req *rpc.JsonRpcRequest) {
	if baseCtx == nil {
		baseCtx = context.Background()
	}
	ctx := rpc.NewContextWithMeta(baseCtx, meta)
	if !rpcMethodAllowed(permissionGroup, req.Method) {
		if req.HasID() {
			writer.write(rpc.ErrorResponse(req.ID, 401, "Unauthorized", nil))
		}
		return
	}
	if !req.HasID() {
		// JSON-RPC notifications are executed but must never receive a response.
		// review-2026-08-08: the old id-less response caused recurring frontend
		// "Invalid RPC2 response envelope" errors for every heartbeat.
		dispatchRPCNotificationAsync(inFlight, ctx, req)
		return
	}
	dispatchRPCCallAsync(writer, inFlight, ctx, req)
}

var guestRPCMethods = map[string]struct{}{
	"rpc.ping":                    {},
	"rpc.version":                 {},
	"common:getMe":                {},
	"common:getPublicInfo":        {},
	"common:getVersion":           {},
	"common:getNodes":             {},
	"common:getNodesLatestStatus": {},
	"common:getNodeRecentStatus":  {},
	"common:getRecords":           {},
}

func rpcMethodAllowed(permission, method string) bool {
	if permission == "guest" {
		_, allowed := guestRPCMethods[method]
		return allowed
	}
	namespace := "common"
	if before, _, found := strings.Cut(method, ":"); found {
		namespace = before
	} else if strings.HasPrefix(method, "rpc.") {
		namespace = "rpc"
	}
	switch namespace {
	case "guest", "", "rpc", "common":
		return true
	case "client":
		return permission == "client" || permission == "admin"
	case "admin":
		return permission == "admin"
	default:
		return false
	}
}

func rpcRequestCost(req *rpc.JsonRpcRequest) int64 {
	if req == nil {
		return 1
	}
	switch req.Method {
	case "common:getRecords":
		return 20
	case "common:getNodes", "common:getNodesLatestStatus":
		if params, ok := req.Params.(map[string]interface{}); ok {
			if uuid, ok := params["uuid"].(string); ok && strings.TrimSpace(uuid) != "" {
				return 2
			}
			if uuids, ok := params["uuids"].([]interface{}); ok && len(uuids) > 0 {
				return 3
			}
		}
		return 10
	case "common:getNodeRecentStatus":
		return 3
	case "rpc.methods", "rpc.help":
		return 5
	default:
		return 1
	}
}

// registry holds method handlers keyed by "namespace:MethodName"
var (
	registryMu sync.RWMutex
	registry   = make(map[string]reflect.Value)
)

// Register 将以分组common注册
func Register(name string, cb rpc.Handler) error {
	return RegisterWithGroupAndMeta(name, "common", cb, &rpc.MethodMeta{
		Name:        name,
		Summary:     "This method does not provide a summary",
		Description: "This method does not provide a description",
	})
}

// RegisterWithGroup 将回调按分组注册。
// 传入函数:       Register("ns", someFunc) -> 注册 ns:SomeFunc
// group 为空时使用默认分组 "common"。
func RegisterWithGroupAndMeta(name, group string, cb rpc.Handler, meta *rpc.MethodMeta) error {
	return rpc.RegisterWithMeta(group+":"+name, cb, meta)
}

// GetRegisteredKeys 返回已注册的方法 key 列表 (调试用)。
func GetRegisteredKeys() []string {
	registryMu.RLock()
	defer registryMu.RUnlock()
	keys := make([]string, 0, len(registry))
	for k := range registry {
		keys = append(keys, k)
	}
	return keys
}
