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
	conn      *websocket.Conn
	writeMu   sync.Mutex
	readMu    sync.Mutex
	closeOnce sync.Once
	ID        int64
}

func NewSafeConn(conn *websocket.Conn) *SafeConn {
	return &SafeConn{
		conn:    conn,
		writeMu: sync.Mutex{},
		readMu:  sync.Mutex{},
		ID:      connIDCounter.Add(1),
	}
}

// WriteDeadline 是每次写操作允许阻塞的最长时间。
//
// 没有它的话：任一被监控主机 wedge（VM 挂起、网络黑洞，或持有合法 token 的对端
// 故意不读并缩小 TCP 接收窗口）后，服务端对该连接的写会永久阻塞在 net.Conn.Write，
// 而 writeMu 一直被持有 —— ping 调度等所有下发全部串在同一把锁上，
// goroutine 永久泄漏且连接无法回收。review-2026-07-26 P0-4
const WriteDeadline = 10 * time.Second

func (sc *SafeConn) WriteMessage(messageType int, data []byte) error {
	sc.writeMu.Lock()
	defer sc.writeMu.Unlock()
	if err := sc.conn.SetWriteDeadline(time.Now().Add(WriteDeadline)); err != nil {
		return sc.failWrite(err)
	}
	return sc.failWrite(sc.conn.WriteMessage(messageType, data))
}

func (sc *SafeConn) WriteJSON(v interface{}) error {
	sc.writeMu.Lock()
	defer sc.writeMu.Unlock()
	if err := sc.conn.SetWriteDeadline(time.Now().Add(WriteDeadline)); err != nil {
		return sc.failWrite(err)
	}
	return sc.failWrite(sc.conn.WriteJSON(v))
}

// WriteClose sends a WebSocket close control frame with a bounded deadline and
// closes the underlying connection. Safe for graceful shutdown. review-2026-12-10
func (sc *SafeConn) WriteClose(code int, reason string, timeout time.Duration) error {
	if sc == nil || sc.conn == nil {
		return nil
	}
	if timeout <= 0 {
		timeout = time.Second
	}
	sc.writeMu.Lock()
	_ = sc.conn.SetWriteDeadline(time.Now().Add(timeout))
	err := sc.conn.WriteMessage(websocket.CloseMessage, websocket.FormatCloseMessage(code, reason))
	sc.writeMu.Unlock()
	closeErr := sc.Close()
	if err != nil {
		return err
	}
	return closeErr
}

// failWrite 在写失败（包括写超时）时关闭连接，然后把错误原样返回。
//
// 只加超时是不够的：gorilla 在一次写错误之后连接就处于未定义状态，不能再复用；
// 而调用方（如 jsonRpc 的 queuedRPCWriter）在写失败时只记日志，指望"读循环随后
// 也会失败"来退出 —— 可是对端只是不读、连接并没断，读循环要等满 10 分钟的读超时。
// 那段时间里这条连接既不能写、也不会被回收，推送全部静默丢弃。
// 主动关闭把"静默卡死"变成"立刻断开并重连"，这才是写超时想要的效果。
// review-2026-07-26 复审
func (sc *SafeConn) failWrite(err error) error {
	if err != nil {
		_ = sc.Close()
	}
	return err
}

// Close 不与写操作共用 writeMu。
//
// 原实现里 Close() 抢的是同一把 writeMu，于是"写卡死"会连带"关不掉"：
// 想靠关闭连接来解开阻塞的写，反而被那个写自己挡在锁外。改用独立的 closeOnce +
// 直接关闭底层连接——gorilla 的 Close 本身对并发是安全的，且关闭会让阻塞中的
// 写立即返回错误，正是我们要的解除手段。review-2026-07-26 P0-4
func (sc *SafeConn) Close() error {
	var err error
	sc.closeOnce.Do(func() {
		err = sc.conn.Close()
	})
	return err
}

// SetReadLimit 设置单帧读取上限（0 表示不限制，即 gorilla 的默认值）。
func (sc *SafeConn) SetReadLimit(limit int64) {
	sc.conn.SetReadLimit(limit)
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
