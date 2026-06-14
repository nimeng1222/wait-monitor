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
}
func DeleteClientConditionally(uuid string, connToRemove *SafeConn) {
	mu.Lock()
	defer mu.Unlock()

	// 检查当前 map 里的 conn 是否就是要删除的这一个
	if currentConn, exists := connectedClients[uuid]; exists && currentConn == connToRemove {
		delete(connectedClients, uuid)
	}
}
func DeleteConnectedClients(uuid string) {
	mu.Lock()
	defer mu.Unlock()
	// 只从 map 中删除，不再负责关闭连接
	delete(connectedClients, uuid)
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
		return
	}
	if cur, ok := presenceOnly[uuid]; ok && cur.id == connectionID {
		delete(presenceOnly, uuid)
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
}
func DeleteLatestReport(uuid string) {
	mu.Lock()
	defer mu.Unlock()
	delete(latestReport, uuid)
}
