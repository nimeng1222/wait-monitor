package ws

import (
	"sync"
	"time"

	"github.com/gorilla/websocket"
	"github.com/wait/wait/common"
)

var (
	connectedClients = make(map[string]*SafeConn)
	ConnectedUsers   = []*websocket.Conn{}
	latestReport     = make(map[string]*common.Report)
)

// onDashboardUpdate 是“仪表盘需要刷新”的钩子，由 jsonRpc 包通过
// SetDashboardUpdateHook 注入（避免 ws → jsonRpc 的循环导入）。
// 调用方必须保证 hook 非阻塞（jsonRpc.NotifyDashboardUpdate 用 select-default 丢弃）。
// nil 表示尚未注入，直接跳过。
var onDashboardUpdate func()

// SetDashboardUpdateHook 注入仪表盘刷新回调。由 jsonRpc 包在启动时调用一次。
// 传 nil 可清除钩子（测试隔离用）。
func SetDashboardUpdateHook(fn func()) {
	mu.Lock()
	defer mu.Unlock()
	onDashboardUpdate = fn
}

// notifyDashboardLocked 在已持有 mu 的情况下安全触发钩子。
func notifyDashboardLocked() {
	if onDashboardUpdate != nil {
		onDashboardUpdate()
	}
}

type presenceState struct {
	id     int64
	seenAt time.Time
	ttl    time.Duration
}

var (
	// presenceOnly stores online state for non-WebSocket agents (e.g., Nezha gRPC)
	// value keeps connectionID and an elapsed-time TTL to avoid wall-clock skew.
	presenceOnly = make(map[string]presenceState)
	mu           = sync.RWMutex{}
)

func GetConnectedClients() map[string]*SafeConn {
	mu.RLock()
	defer mu.RUnlock()
	clientsCopy := make(map[string]*SafeConn)
	for k, v := range connectedClients {
		clientsCopy[k] = v
	}
	return clientsCopy
}

// GetConnectedClient returns a single client's connection by UUID, or false if not found.
// Avoids copying the entire map when only one key is needed.
func GetConnectedClient(uuid string) (*SafeConn, bool) {
	mu.RLock()
	defer mu.RUnlock()
	conn, ok := connectedClients[uuid]
	return conn, ok
}

func SetConnectedClients(uuid string, conn *SafeConn) {
	mu.Lock()
	defer mu.Unlock()
	connectedClients[uuid] = conn
	// WS agent 上线：仪表盘需要把它显示为在线
	notifyDashboardLocked()
}
func DeleteClientConditionally(uuid string, connToRemove *SafeConn) {
	mu.Lock()
	defer mu.Unlock()

	// 检查当前 map 里的 conn 是否就是要删除的这一个
	if currentConn, exists := connectedClients[uuid]; exists && currentConn == connToRemove {
		delete(connectedClients, uuid)
		// WS agent 下线：仪表盘需要把它显示为离线
		notifyDashboardLocked()
	}
}
func DeleteConnectedClients(uuid string) {
	mu.Lock()
	defer mu.Unlock()
	// 只从 map 中删除，不再负责关闭连接
	if _, exists := connectedClients[uuid]; exists {
		delete(connectedClients, uuid)
		// WS agent 下线：仪表盘需要把它显示为离线
		notifyDashboardLocked()
	}
}

// SetPresence sets or clears presence for non-WebSocket agents.
// When present=false, it only clears if the connectionID matches current one.
// KeepAlivePresence sets presence with TTL for non-WebSocket agents.
func KeepAlivePresence(uuid string, connectionID int64, ttl time.Duration) {
	mu.Lock()
	defer mu.Unlock()
	presenceOnly[uuid] = presenceState{id: connectionID, seenAt: time.Now(), ttl: ttl}
}

var defaultPresenceTTL = 20 * time.Second

// SetPresence keeps compatibility with existing callers.
func SetPresence(uuid string, connectionID int64, present bool) {
	mu.Lock()
	defer mu.Unlock()
	if present {
		presenceOnly[uuid] = presenceState{id: connectionID, seenAt: time.Now(), ttl: defaultPresenceTTL}
		// 上线：仪表盘需要反映新节点为在线
		notifyDashboardLocked()
		return
	}
	if cur, ok := presenceOnly[uuid]; ok && cur.id == connectionID {
		delete(presenceOnly, uuid)
		// 下线：仪表盘需要把该节点置为离线
		notifyDashboardLocked()
	}
}

// ClearPresence 无条件移除一个 uuid 的非 WS 在线状态（presenceOnly）。
// 用于 admin 删除 agent 时清理残留 —— 否则 gRPC/HTTP POST 类 agent 删除后
// 其 presence 条目会残留到 TTL 过期（默认 20s），期间仪表盘仍把它显示为在线。
// 与 SetPresence(uuid, id, false) 的区别：后者需匹配 connectionID，删除场景下
// 调用方并不知道该 agent 当前的 connectionID，需要无条件清除。
func ClearPresence(uuid string) {
	mu.Lock()
	defer mu.Unlock()
	if _, ok := presenceOnly[uuid]; ok {
		delete(presenceOnly, uuid)
		notifyDashboardLocked()
	}
}

func purgeExpiredPresenceLocked(now time.Time) {
	for uuid, state := range presenceOnly {
		if now.Sub(state.seenAt) >= state.ttl {
			delete(presenceOnly, uuid)
		}
	}
}

// GetAllOnlineUUIDs returns a de-duplicated list of online UUIDs from both WebSocket and non-WebSocket agents.
// It also purges expired presence entries under write lock.
func GetAllOnlineUUIDs() []string {
	mu.Lock()
	defer mu.Unlock()
	purgeExpiredPresenceLockedLocked(time.Now())
	set := make(map[string]struct{})
	for k := range connectedClients {
		set[k] = struct{}{}
	}
	for k := range presenceOnly {
		set[k] = struct{}{}
	}
	res := make([]string, 0, len(set))
	for k := range set {
		res = append(res, k)
	}
	return res
}

// GetOnlineUUIDsReadOnly returns online UUIDs without purging expired entries.
// Uses only RLock — safe for read-only paths where stale entries are acceptable.
func GetOnlineUUIDsReadOnly() []string {
	mu.RLock()
	defer mu.RUnlock()
	set := make(map[string]struct{})
	for k := range connectedClients {
		set[k] = struct{}{}
	}
	for k := range presenceOnly {
		set[k] = struct{}{}
	}
	res := make([]string, 0, len(set))
	for k := range set {
		res = append(res, k)
	}
	return res
}

// IsOnline checks if a UUID is currently online (WS or non-WS).
// Uses only RLock — no map copy.
func IsOnline(uuid string) bool {
	mu.RLock()
	defer mu.RUnlock()
	if _, ok := connectedClients[uuid]; ok {
		return true
	}
	if state, ok := presenceOnly[uuid]; ok {
		return time.Since(state.seenAt) < state.ttl
	}
	return false
}

// purgeExpiredPresenceLockedLocked is the same as purgeExpiredPresenceLocked but
// assumes the caller already holds mu.Lock().
func purgeExpiredPresenceLockedLocked(now time.Time) {
	for uuid, state := range presenceOnly {
		if now.Sub(state.seenAt) >= state.ttl {
			delete(presenceOnly, uuid)
		}
	}
}
func GetLatestReport() map[string]*common.Report {
	mu.RLock()
	defer mu.RUnlock()
	reportCopy := make(map[string]*common.Report)
	for k, v := range latestReport {
		reportCopy[k] = v
	}
	return reportCopy
}

// GetLatestReportByUUID returns a single client's latest report, or false if not found.
// Avoids copying the entire map when only one key is needed.
func GetLatestReportByUUID(uuid string) (*common.Report, bool) {
	mu.RLock()
	defer mu.RUnlock()
	rep, ok := latestReport[uuid]
	return rep, ok
}
func SetLatestReport(uuid string, report *common.Report) {
	mu.Lock()
	defer mu.Unlock()
	latestReport[uuid] = report
	// 仪表盘推送：agent 上报新数据，触发一次合并刷新
	notifyDashboardLocked()
}
func DeleteLatestReport(uuid string) {
	mu.Lock()
	defer mu.Unlock()
	delete(latestReport, uuid)
	// 仪表盘推送：节点被删除，需要让卡片消失
	notifyDashboardLocked()
}
