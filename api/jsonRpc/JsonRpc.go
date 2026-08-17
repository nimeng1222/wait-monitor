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
	"github.com/wait/wait/utils/connectionregistry"
	"github.com/wait/wait/utils/rpc"
	"github.com/wait/wait/utils/streamlimit"
	"github.com/wait/wait/ws"
)

const (
	rpcResponseQueueSize             = 128
	rpcMaxInFlightCalls              = 64
	legacyJSONRPCQueryTokenTransport = "WAIT_ALLOW_LEGACY_JSONRPC_QUERY_TOKEN"
)

var rpcWebSocketQuota = streamlimit.New(streamlimit.Limits{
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
	// stop 由 close() 关闭，通知写 goroutine 退出。ch 永不关闭：
	// 广播 goroutine 先快照订阅者、锁外 enqueue，若连接在快照后断开，
	// close(ch) 会让 enqueue 的 ch<-payload 触发 send-on-closed panic（S-1）。
	// 改为 stop 信号后，enqueue 对已停止 writer 只会写进无人读的缓冲或走 default 丢弃。
	stop chan struct{}
	done chan struct{}
}

func newQueuedRPCWriter(conn *ws.SafeConn, queueSize int) *queuedRPCWriter {
	return newQueuedRPCWriterWithQuota(conn, queueSize, nil)
}

func newQueuedRPCWriterWithQuota(conn *ws.SafeConn, queueSize int, quota *streamlimit.Lease) *queuedRPCWriter {
	writer := &queuedRPCWriter{
		conn:  conn,
		ch:    make(chan []byte, queueSize),
		quota: quota,
		stop:  make(chan struct{}),
		done:  make(chan struct{}),
	}
	go func() {
		defer close(writer.done)
		for {
			select {
			case <-writer.stop:
				return
			case payload := <-writer.ch:
				if len(payload) == 0 {
					continue
				}
				if err := writer.conn.WriteMessage(websocket.TextMessage, payload); err != nil {
					return
				}
			}
		}
	}()
	return writer
}

func (w *queuedRPCWriter) enqueue(payload interface{}) bool {
	select {
	case <-w.stop:
		return false
	default:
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
	if w.quota != nil && !w.quota.AllowResponseBytes(int64(len(raw))) {
		w.closeForQuota("response-bytes")
		return false
	}
	select {
	case w.ch <- raw:
		return true
	case <-w.stop:
		return false
	default:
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
	_ = w.conn.Close()
}

func (w *queuedRPCWriter) closeForQuota(dimension string) {
	log.Printf("[jsonrpc] websocket quota exceeded: %s", dimension)
	_ = w.conn.WriteMessage(websocket.CloseMessage, websocket.FormatCloseMessage(websocket.CloseTryAgainLater, "rpc websocket quota exceeded"))
	_ = w.conn.Close()
}

func (w *queuedRPCWriter) rejectForQuota(id any, message, dimension string) {
	payload, err := json.Marshal(rpc.ErrorResponse(id, http.StatusTooManyRequests, message, nil))
	if err == nil {
		_ = w.conn.WriteMessage(websocket.TextMessage, payload)
	}
	w.closeForQuota(dimension)
}

// close 停止写 goroutine 并等它退出。语义：发停止信号 + 等待退出，
// 不关闭 ch，因此与并发 enqueue 完全安全（enqueue 永不会打在已关闭 channel 上）。
// 最多调用一次；退出后 ch 中残留的帧被丢弃。
func (w *queuedRPCWriter) close() {
	close(w.stop)
	<-w.done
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
		if group == "guest" {
			return rpc.ErrorResponse(nil, rpc.PermissionDenied, "Private-site configuration unavailable", nil)
		}
		return rpc.ErrorResponse(nil, rpc.InternalError, "Failed to read private-site configuration", nil)
	}

	if privateSite && group == "guest" {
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
		quotaLease, admitted := rpcWebSocketQuota.Acquire(c.ClientIP())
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
		permissionGroup := detectPermissionGroup(c)
		meta := buildContextMeta(c, permissionGroup)
		releaseRevocation := func() {}
		switch permissionGroup {
		case "admin":
			if api.IsAPIKeyRequest(c) {
				releaseRevocation = connectionregistry.RegisterAPIKeyAdmin(func() { _ = conn.Close() })
			} else {
				sessionID := accounts.SessionPublicID(api.ContextString(c, "session"))
				releaseRevocation = connectionregistry.RegisterAdmin(sessionID, meta.UserUUID, func() { _ = conn.Close() })
			}
		case "client":
			releaseRevocation = connectionregistry.RegisterAgent(meta.ClientUUID, func() { _ = conn.Close() })
		}
		writer := newQueuedRPCWriterWithQuota(conn, rpcResponseQueueSize, quotaLease)
		// 订阅仪表盘推送：连接存活期间，agent 上报/上下线变化会经此 writer 推送。
		RegisterSubscriber(writer, permissionGroup)
		inFlight := make(chan struct{}, rpcMaxInFlightCalls)
		// defer LIFO：连接退出时先 UnregisterSubscriber 摘掉推送订阅，
		// 再 close writer 停止写 goroutine，最后关闭底层连接。
		defer conn.Close()
		defer releaseRevocation()
		defer writer.close()
		defer UnregisterSubscriber(writer)
		for {
			_, frame, err := conn.ReadMessage()
			if err != nil {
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
	permissionGroup := detectPermissionGroup(c)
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
	// 提取用户 (session cookie)
	if session_token, _ := c.Cookie("session_token"); session_token != "" {
		if user, err := accounts.GetUserBySession(session_token); err == nil {
			meta.User = &user
			meta.UserUUID = user.UUID
		}
	} else if permissionGroup == "admin" {
		if apiKeyValue, ok := c.Get("api_key"); ok {
			// 优先用 IdentityMiddleware 派生的稳定审计 UUID（review-2026-07-21 N4）；
			// 中间件未设置 uuid 的边缘场景直接从 ctx 中的 key 重新派生，不再用共享零 UUID。
			if uuidFromCtx, exists := c.Get("uuid"); exists {
				if uuidStr, ok := uuidFromCtx.(string); ok && uuidStr != "" {
					meta.UserUUID = uuidStr
				}
			}
			if meta.UserUUID == "" {
				if keyStr, ok := apiKeyValue.(string); ok && keyStr != "" {
					meta.UserUUID = api.DeriveAPIKeyAuditUUID(keyStr)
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
