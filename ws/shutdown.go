package ws

import (
	"sync"
	"time"

	"github.com/gorilla/websocket"
)

const shutdownCloseFrameTimeout = time.Second

var (
	activeWSMu     sync.Mutex
	activeWSNextID uint64
	activeWSClosers = make(map[uint64]func())
)

// RegisterActiveWS registers a non-agent WebSocket connection (e.g., viewer or
// JSON-RPC client) so graceful shutdown can broadcast websocket.CloseGoingAway.
// Returns an idempotent unregister callback. review-2026-12-10
func RegisterActiveWS(closeFn func()) func() {
	if closeFn == nil {
		return func() {}
	}
	activeWSMu.Lock()
	activeWSNextID++
	id := activeWSNextID
	activeWSClosers[id] = closeFn
	activeWSMu.Unlock()

	var once sync.Once
	return func() {
		once.Do(func() {
			activeWSMu.Lock()
			delete(activeWSClosers, id)
			activeWSMu.Unlock()
		})
	}
}

// SendGoingAway sends a clean 1001 Going Away close frame on sc and closes it.
// review-2026-12-10
func SendGoingAway(sc *SafeConn) {
	if sc == nil {
		return
	}
	_ = sc.WriteClose(websocket.CloseGoingAway, "server shutting down", shutdownCloseFrameTimeout)
}

// CloseAllGoingAway broadcasts websocket.CloseGoingAway to all currently active
// agent, viewer, and JSON-RPC WebSocket connections concurrently. review-2026-12-10
func CloseAllGoingAway() {
	agents := GetConnectedClients()

	activeWSMu.Lock()
	closers := make([]func(), 0, len(activeWSClosers))
	for _, fn := range activeWSClosers {
		closers = append(closers, fn)
	}
	activeWSClosers = make(map[uint64]func())
	activeWSMu.Unlock()

	var wg sync.WaitGroup
	for _, conn := range agents {
		if conn == nil {
			continue
		}
		wg.Add(1)
		go func(sc *SafeConn) {
			defer wg.Done()
			SendGoingAway(sc)
		}(conn)
	}
	for _, fn := range closers {
		wg.Add(1)
		go func(closeFn func()) {
			defer wg.Done()
			closeFn()
		}(fn)
	}
	wg.Wait()
}
