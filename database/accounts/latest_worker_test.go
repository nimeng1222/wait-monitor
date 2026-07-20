package accounts

import (
	"fmt"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/wait/wait/database/dbcore"
	"github.com/wait/wait/database/models"
)

// TestEnqueueUpdateLatestPersistsViaWorker 验证 review B2：EnqueueUpdateLatest 入队后，
// worker 在 2s ticker 或 Close drain 时会把 latest_online/ua/ip 写入 sessions 表。
func TestEnqueueUpdateLatestPersistsViaWorker(t *testing.T) {
	resetLatestForTest()
	t.Cleanup(func() {
		CloseLatestWorker()
		resetLatestForTest()
	})

	db := dbcore.GetDBInstance()
	if db == nil {
		t.Fatal("database not initialized")
	}

	// 准备一个真实 session 记录
	session, err := CreateSession(uuid.NewString(), 3600, "ua-initial", "10.0.0.1", "test")
	if err != nil {
		t.Fatalf("CreateSession failed: %v", err)
	}
	t.Cleanup(func() { _ = DeleteSession(session) })

	publicID := SessionPublicID(session)

	// 入队一次更新（UA / IP 与初始值不同）
	EnqueueUpdateLatest(session, "ua-worker-test", "192.0.2.99")

	// Close 触发 drain + 最后一次 flush，保证落库
	CloseLatestWorker()

	var record models.Session
	if err := db.Where("session = ?", publicID).First(&record).Error; err != nil {
		t.Fatalf("failed to load session after worker flush: %v", err)
	}
	if record.LatestUserAgent != "ua-worker-test" {
		t.Fatalf("expected latest_user_agent='ua-worker-test', got %q", record.LatestUserAgent)
	}
	if record.LatestIp != "192.0.2.99" {
		t.Fatalf("expected latest_ip='192.0.2.99', got %q", record.LatestIp)
	}
}

// TestEnqueueUpdateLatestDeduplicatesSameSession 验证 sync.Map 去重：同一 session
// 高频入队多次（模拟 Dashboard 每秒轮询），worker flush 时只保留最新值，
// 最终 DB 里只反映最后一次 ua/ip。
func TestEnqueueUpdateLatestDeduplicatesSameSession(t *testing.T) {
	resetLatestForTest()
	t.Cleanup(func() {
		CloseLatestWorker()
		resetLatestForTest()
	})

	db := dbcore.GetDBInstance()
	session, err := CreateSession(uuid.NewString(), 3600, "ua-initial", "10.0.0.1", "test")
	if err != nil {
		t.Fatalf("CreateSession failed: %v", err)
	}
	t.Cleanup(func() { _ = DeleteSession(session) })

	publicID := SessionPublicID(session)

	// 连续入队 50 次，每次 ua 不同
	for i := 0; i < 50; i++ {
		EnqueueUpdateLatest(session, fmt.Sprintf("ua-%d", i), fmt.Sprintf("10.0.0.%d", i))
	}
	CloseLatestWorker()

	var record models.Session
	if err := db.Where("session = ?", publicID).First(&record).Error; err != nil {
		t.Fatalf("failed to load session: %v", err)
	}
	// 最新值应反映最后一次入队
	if record.LatestUserAgent != "ua-49" {
		t.Fatalf("expected dedup to keep latest ua='ua-49', got %q", record.LatestUserAgent)
	}
}

// TestEnqueueUpdateLatestDoesNotBlockWhenQueueFull 验证队列满时不阻塞业务路径
// （review B2 的非阻塞契约：满则丢弃，绝不反压）。
func TestEnqueueUpdateLatestDoesNotBlockWhenQueueFull(t *testing.T) {
	resetLatestForTest()
	// 把队列容量改小（通过不断塞但不 Close，让 worker 来不及消费）
	t.Cleanup(func() {
		CloseLatestWorker()
		resetLatestForTest()
	})

	// 不启动 worker drain（resetLatestForTest 后未触发任何 Enqueue，worker 没启动）
	// 直接灌满容量 + 远超容量
	done := make(chan struct{})
	go func() {
		for i := 0; i < latestQueueCapacity*4; i++ {
			// 用唯一 session id 避免去重，确保真的灌满队列
			EnqueueUpdateLatest(fmt.Sprintf("filler-session-%d", i), "ua", "1.2.3.4")
		}
		close(done)
	}()
	select {
	case <-done:
		// OK：没阻塞
	case <-time.After(5 * time.Second):
		t.Fatal("EnqueueUpdateLatest blocked when queue full (regression of B2 non-blocking contract)")
	}
}

// TestCloseLatestWorkerIsIdempotent 验证 Close 幂等（shutdown 路径可能被多次调用）。
func TestCloseLatestWorkerIsIdempotent(t *testing.T) {
	resetLatestForTest()
	t.Cleanup(resetLatestForTest)

	CloseLatestWorker()
	CloseLatestWorker() // 不应 panic 或死锁
	CloseLatestWorker()
}
