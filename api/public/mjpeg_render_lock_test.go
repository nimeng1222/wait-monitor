package public

import (
	"context"
	"net/http"
	"testing"
	"time"

	"github.com/wait/wait/database/dbcore"
)

// blockingWriter 是一个 http.ResponseWriter：第一次 Write 时通知 started，
// 然后一直阻塞到 release 被关闭。用来模拟"客户端不读 socket"。
type blockingWriter struct {
	header  http.Header
	started chan struct{}
	release chan struct{}
	fired   bool
}

func (b *blockingWriter) Header() http.Header {
	if b.header == nil {
		b.header = http.Header{}
	}
	return b.header
}
func (b *blockingWriter) WriteHeader(int) {}
func (b *blockingWriter) Write(p []byte) (int, error) {
	if !b.fired {
		b.fired = true
		close(b.started)
	}
	<-b.release
	return len(p), nil
}
func (b *blockingWriter) Flush()                            {}
func (b *blockingWriter) FlushError() error                 { return nil }
func (b *blockingWriter) SetWriteDeadline(time.Time) error  { return nil }
func (b *blockingWriter) SetReadDeadline(t time.Time) error { return nil }

// countingWriter 只记录写了多少字节，不阻塞。
type countingWriter struct {
	header http.Header
	n      int
}

func (c *countingWriter) Header() http.Header {
	if c.header == nil {
		c.header = http.Header{}
	}
	return c.header
}
func (c *countingWriter) WriteHeader(int)                  {}
func (c *countingWriter) Write(p []byte) (int, error)      { c.n += len(p); return len(p), nil }
func (c *countingWriter) Flush()                           {}
func (c *countingWriter) FlushError() error                { return nil }
func (c *countingWriter) SetWriteDeadline(time.Time) error { return nil }
func (c *countingWriter) SetReadDeadline(time.Time) error  { return nil }

// review-2026-07-27 low
//
// 一个不读 socket 的客户端**不能**连带卡住同一 cacheKey 上的其他观看者。
//
// 原实现里 renderMu 的 defer Unlock 一直持有到 writeMJPEGFrame 结束，于是 A 在自己
// 那 10 秒写超时里一直占着共享渲染锁，B 只能干等 —— 而 B 的写超时早就开始计时了。
// 把渲染与写分开之后，锁在任何客户端 I/O 之前就已释放。
//
// 变异验证：把 renderFrameBytes 的 writeMJPEGFrame 挪回渲染锁内部，这条测试会超时失败。
func TestSlowClientDoesNotBlockOtherViewersOfTheSameFrame(t *testing.T) {
	_ = dbcore.GetDBInstance()
	initFont()

	// 清空缓存，强制两边都走渲染路径（同一 cacheKey → 同一把 renderMu）。
	frameCacheMu.Lock()
	clearFrameCacheLocked()
	frameCacheMu.Unlock()

	slow := &blockingWriter{started: make(chan struct{}), release: make(chan struct{})}
	defer close(slow.release)

	go func() {
		rc := http.NewResponseController(slow)
		writeFrameWithDeadline(rc, slow, context.Background(), "en", nil)
	}()

	// 等 A 真的开始写（此时它必须已经不持有渲染锁了）。
	select {
	case <-slow.started:
	case <-time.After(15 * time.Second):
		t.Fatal("the slow viewer never reached its first write")
	}

	// 关键：把 A 刚写进去的缓存清掉。
	//
	// review-2026-07-27 复审：没有这一步，这条测试**根本不会失败** —— A 在阻塞写之前就
	// 已经把帧写进了 frameCache，于是 B 走缓存快路径（在取锁之前就返回了），压根碰不到
	// 渲染锁，无论锁有没有被 A 占着都一样通过。清掉缓存才能逼 B 真的去取那把锁。
	// 这也正是真实场景：缓存有 TTL，帧过期后下一个观看者必须重新渲染。
	frameCacheMu.Lock()
	clearFrameCacheLocked()
	frameCacheMu.Unlock()

	done := make(chan struct{})
	fast := &countingWriter{}
	go func() {
		rc := http.NewResponseController(fast)
		writeFrameWithDeadline(rc, fast, context.Background(), "en", nil)
		close(done)
	}()

	select {
	case <-done:
		if fast.n == 0 {
			t.Error("the second viewer completed without writing a frame")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("a viewer that is not reading its socket blocked another viewer of the same frame: " +
			"the shared render lock is still held across client I/O")
	}
}
