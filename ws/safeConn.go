package ws

import (
	"sync"
	"sync/atomic"
	"time"

	"github.com/gorilla/websocket"
)

// connIDCounter 是 SafeConn.ID 的进程内唯一递增源。
// 原实现用 time.Now().UnixNano()，高并发或同纳秒内 NewSafeConn 两次会产生相同 ID，
// 导致 notifier 的"新旧连接区分"（offline.go 里 state.connectionID 比对）误判。
// 改为 atomic 全局递增计数器：单调、唯一、零新依赖；进程重启从 0 重新计数无影响
// （ID 仅用于进程内区分新旧连接，不跨进程持久化）。
var connIDCounter atomic.Int64

type SafeConn struct {
	conn    *websocket.Conn
	writeMu sync.Mutex
	readMu  sync.Mutex
	ID      int64
}

func NewSafeConn(conn *websocket.Conn) *SafeConn {
	return &SafeConn{
		conn:    conn,
		writeMu: sync.Mutex{},
		readMu:  sync.Mutex{},
		ID:      connIDCounter.Add(1),
	}
}

func (sc *SafeConn) WriteMessage(messageType int, data []byte) error {
	sc.writeMu.Lock()
	defer sc.writeMu.Unlock()
	return sc.conn.WriteMessage(messageType, data)
}

func (sc *SafeConn) WriteJSON(v interface{}) error {
	sc.writeMu.Lock()
	defer sc.writeMu.Unlock()
	return sc.conn.WriteJSON(v)
}

func (sc *SafeConn) Close() error {
	sc.writeMu.Lock()
	defer sc.writeMu.Unlock()
	return sc.conn.Close()
}
func (sc *SafeConn) ReadMessage() (int, []byte, error) {
	sc.readMu.Lock()
	defer sc.readMu.Unlock()
	return sc.conn.ReadMessage()
}
func (sc *SafeConn) ReadJSON(v interface{}) error {
	sc.readMu.Lock()
	defer sc.readMu.Unlock()
	return sc.conn.ReadJSON(v)
}
func (sc *SafeConn) SetReadDeadline(t time.Time) error {
	sc.readMu.Lock()
	defer sc.readMu.Unlock()
	return sc.conn.SetReadDeadline(t)
}
func (sc *SafeConn) GetConn() *websocket.Conn {
	return sc.conn
}
