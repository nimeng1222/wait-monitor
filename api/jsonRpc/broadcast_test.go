package jsonRpc

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	"github.com/wait/wait/database/dbcore"
	"github.com/wait/wait/utils/streamlimit"
	"github.com/wait/wait/ws"
)

// TestMain 在所有测试前同步初始化 DB（触发 models.GetAppLocation 的 sync.Once，
// 它会写全局 time.Local）。广播测试会起后台 goroutine 调 GetAllClientBasicInfo，
// 若不在测试开始前完成这一次性初始化，后台 goroutine 的 DB init 会与测试主
// goroutine 的 time.Now() 产生 data race（存量 time.Local 写入问题）。
func TestMain(m *testing.M) {
	_ = dbcore.GetDBInstance()
	os.Exit(m.Run())
}

// startWSPair 建立一对互联的 WebSocket 连接：返回 server 端的 *websocket.Conn
// （可包装成 SafeConn + queuedRPCWriter 模拟订阅者）和 client 端的 *websocket.Conn
// （用于读取被推送的帧）。serverConn 通过 per-test 的 channel 传递，避免包级串扰。
func startWSPair(t *testing.T) (serverConn, clientConn *websocket.Conn) {
	t.Helper()
	serverCh := make(chan *websocket.Conn, 1)
	upgrader := websocket.Upgrader{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		c, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			t.Errorf("upgrade failed: %v", err)
			return
		}
		serverCh <- c
		// 阻塞直到连接关闭，保持 handler 存活。
		for {
			if _, _, err := c.NextReader(); err != nil {
				return
			}
		}
	}))
	t.Cleanup(srv.Close)

	url := "ws" + strings.TrimPrefix(srv.URL, "http")
	cc, _, err := websocket.DefaultDialer.Dial(url, nil)
	if err != nil {
		t.Fatalf("dial failed: %v", err)
	}
	t.Cleanup(func() { _ = cc.Close() })

	select {
	case serverConn = <-serverCh:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for server-side connection")
	}
	t.Cleanup(func() { _ = serverConn.Close() })
	return serverConn, cc
}

// readNotification 从 client 端读一帧并解析；返回 method 和 params。
// 若 2s 内无帧，返回 ok=false（不 fail，让调用方断言）。
func readNotification(t *testing.T, clientConn *websocket.Conn) (method string, ok bool) {
	t.Helper()
	_ = clientConn.SetReadDeadline(time.Now().Add(3 * time.Second))
	_, data, err := clientConn.ReadMessage()
	if err != nil {
		return "", false
	}
	var frame map[string]json.RawMessage
	if err := json.Unmarshal(data, &frame); err != nil {
		t.Fatalf("failed to unmarshal notification: %v (raw=%s)", err, string(data))
	}
	if m, exists := frame["method"]; exists {
		var ms string
		_ = json.Unmarshal(m, &ms)
		return ms, true
	}
	return "", true
}

// TestNotifyDashboardUpdatePushesToSubscriber 验证：
// 注册一个订阅者后，触发 NotifyDashboardUpdate，订阅者应收到 dashboard:update 帧。
func TestNotifyDashboardUpdatePushesToSubscriber(t *testing.T) {
	serverConn, clientConn := startWSPair(t)

	writer := newQueuedRPCWriter(ws.NewSafeConn(serverConn), rpcResponseQueueSize)
	defer writer.close()
	RegisterSubscriber(writer, "admin")
	defer UnregisterSubscriber(writer)

	startBroadcaster()
	NotifyDashboardUpdate()

	method, ok := readNotification(t, clientConn)
	if !ok {
		t.Fatal("expected to receive a notification, got read error/timeout")
	}
	if method != dashboardMethodName {
		t.Fatalf("expected method %q, got %q", dashboardMethodName, method)
	}
}

// TestUnregisterStopsDelivery 验证：注销订阅者后再触发推送，该连接不再收到 dashboard:update。
func TestUnregisterStopsDelivery(t *testing.T) {
	serverConn, clientConn := startWSPair(t)

	writer := newQueuedRPCWriter(ws.NewSafeConn(serverConn), rpcResponseQueueSize)
	RegisterSubscriber(writer, "admin")
	UnregisterSubscriber(writer) // 立即注销
	defer writer.close()

	startBroadcaster()
	NotifyDashboardUpdate()

	// 等待一个合并窗口 + 余量，确认收不到 dashboard:update。
	time.Sleep(dashboardCoalesceWindow + 300*time.Millisecond)
	_ = clientConn.SetReadDeadline(time.Now().Add(300 * time.Millisecond))
	if _, _, err := clientConn.ReadMessage(); err == nil {
		t.Fatal("expected no frames after unregister, but received one")
	}
}

// TestSlowSubscriberDoesNotBlockBroadcast 验证：一个不消费的慢订阅者
// 不会阻断向其它订阅者的推送（enqueue 走 select-default drop-on-full）。
//
// 注意：慢订阅者的 queuedRPCWriter 内部 goroutine 仍会尝试把积压帧写到底层 conn，
// 但它的 client 端我们不读——这模拟慢消费者。关键断言是 fast 订阅者仍能收到。
func TestSlowSubscriberDoesNotBlockBroadcast(t *testing.T) {
	slowServerConn, _ := startWSPair(t)
	slowWriter := newQueuedRPCWriter(ws.NewSafeConn(slowServerConn), rpcResponseQueueSize)
	RegisterSubscriber(slowWriter, "admin")
	defer func() {
		UnregisterSubscriber(slowWriter)
		slowWriter.close()
	}()

	fastServerConn, fastClientConn := startWSPair(t)
	fastWriter := newQueuedRPCWriter(ws.NewSafeConn(fastServerConn), rpcResponseQueueSize)
	defer fastWriter.close()
	RegisterSubscriber(fastWriter, "admin")
	defer UnregisterSubscriber(fastWriter)

	startBroadcaster()
	// 连续触发多次，制造积压压力。
	for i := 0; i < 10; i++ {
		NotifyDashboardUpdate()
	}

	method, ok := readNotification(t, fastClientConn)
	if !ok {
		t.Fatal("expected fast subscriber to receive despite slow peer")
	}
	if method != dashboardMethodName {
		t.Fatalf("expected method %q, got %q", dashboardMethodName, method)
	}
}

// TestBroadcastConcurrentCloseDoesNotPanic 回归测试（S-1）：
// 广播 goroutine 先快照订阅者、锁外 enqueue；若连接在快照后断开并 close，
// 旧实现 close(w.ch) 会让 enqueue 的 ch<-payload 触发 send-on-closed panic，
// 且 panic 发生在无 recover 的广播 goroutine，整个进程崩溃。
// 修复后 writer 不再 close(ch)，enqueue 对已停止 writer 只会写进无人读的缓冲
// 或走 default 丢弃，永不 panic。
//
// 复现手法：每轮注册订阅者 → 触发广播 → 立即断开连接并 close writer（但先不注销），
// 使 writer 处于"已关闭但仍在订阅表"的状态；随后的合并窗口结束时广播快照必然包含
// 已关闭的 writer——旧实现此时必 panic（测试进程随之崩溃），新实现安静丢帧。
func TestBroadcastConcurrentCloseDoesNotPanic(t *testing.T) {
	startBroadcaster()

	var writers []*queuedRPCWriter
	for i := 0; i < 50; i++ {
		serverConn, _ := startWSPair(t)
		writer := newQueuedRPCWriter(ws.NewSafeConn(serverConn), rpcResponseQueueSize)
		RegisterSubscriber(writer, "admin")
		writers = append(writers, writer)

		NotifyDashboardUpdate()
		// 模拟"广播快照后连接断开"：先断底层连接（写 goroutine 写失败退出），
		// 再 close writer；此时不注销，让下一次广播快照仍看到它。
		_ = serverConn.Close()
		writer.close()
	}

	// 等合并窗口结束 + 余量，让在途广播对快照里已关闭的 writer 执行 enqueue。
	// 若 enqueue 打到已关闭 channel，广播 goroutine 已 panic、测试进程崩溃，
	// 无需更多断言；能走到这里即说明修复生效。
	time.Sleep(dashboardCoalesceWindow + 500*time.Millisecond)

	for _, w := range writers {
		UnregisterSubscriber(w)
	}
}

func TestQueuedRPCWriterClosesWhenResponseByteQuotaIsExceeded(t *testing.T) {
	serverConn, clientConn := startWSPair(t)
	limiter := streamlimit.New(streamlimit.Limits{
		MaxConnectionsGlobal:          1,
		MaxConnectionsPerKey:          1,
		MaxResponseBytesPerConnection: 1,
	})
	lease, ok := limiter.Acquire("192.0.2.1")
	if !ok {
		t.Fatal("expected quota lease")
	}
	defer lease.Release()

	writer := newQueuedRPCWriterWithQuota(ws.NewSafeConn(serverConn), 1, lease)
	defer writer.close()
	writer.write(map[string]string{"message": "larger than one byte"})

	_ = clientConn.SetReadDeadline(time.Now().Add(2 * time.Second))
	if _, _, err := clientConn.ReadMessage(); err == nil {
		t.Fatal("expected response-byte quota to close the WebSocket")
	} else if closeErr, ok := err.(*websocket.CloseError); !ok || closeErr.Code != websocket.CloseTryAgainLater {
		t.Fatalf("expected close code %d, got %v", websocket.CloseTryAgainLater, err)
	}
}

// 推送帧（enqueuePush）不得消耗应答字节配额（review-2026-10-25 N03）：
// 在配额只剩 1 字节的极端设置下，连续推送仍应全部送达，不触发配额关闭；
// 而同一 writer 上的请求应答仍受配额约束（见上一个用例）。
func TestEnqueuePushDoesNotConsumeResponseByteQuota(t *testing.T) {
	serverConn, clientConn := startWSPair(t)
	limiter := streamlimit.New(streamlimit.Limits{
		MaxConnectionsGlobal:          1,
		MaxConnectionsPerKey:          1,
		MaxResponseBytesPerConnection: 1,
	})
	lease, ok := limiter.Acquire("192.0.2.2")
	if !ok {
		t.Fatal("expected quota lease")
	}
	defer lease.Release()

	writer := newQueuedRPCWriterWithQuota(ws.NewSafeConn(serverConn), 8, lease)
	defer writer.close()

	payload := []byte(`{"jsonrpc":"2.0","method":"dashboard:update","params":{"changed":true}}`)
	const frames = 5
	_ = clientConn.SetReadDeadline(time.Now().Add(2 * time.Second))
	for i := 0; i < frames; i++ {
		if !writer.enqueuePush(payload) {
			t.Fatalf("push frame %d rejected", i)
		}
		_, data, err := clientConn.ReadMessage()
		if err != nil {
			t.Fatalf("push frame %d not delivered (quota leak?): %v", i, err)
		}
		if string(data) != string(payload) {
			t.Fatalf("push frame %d = %q", i, string(data))
		}
	}
}
