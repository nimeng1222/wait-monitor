package auditlog

import (
	"fmt"
	"testing"

	"github.com/google/uuid"
	"github.com/wait/wait/database/dbcore"
	"github.com/wait/wait/database/models"
)

// TestCloseDrainsQueuedEntriesToDB 验证 shutdown 路径的核心语义（review 返工 #1）：
// Close 停止接收后，队列里尚未 flush 的条目必须全部落盘，且 Close 幂等、
// Close 之后的 Log 为 no-op。
func TestCloseDrainsQueuedEntriesToDB(t *testing.T) {
	resetForTest()
	t.Cleanup(resetForTest)

	db := dbcore.GetDBInstance()
	if db == nil {
		t.Fatal("database not initialized")
	}

	marker := "audit-close-test-" + uuid.NewString()
	const n = 10
	for i := 0; i < n; i++ {
		Log("127.0.0.1", "test-client", fmt.Sprintf("%s-%d", marker, i), "test")
	}

	// 入队后立即 Close：条目还在队列里（未到 2s ticker），Close 必须 drain 落盘。
	Close()

	var count int64
	if err := db.Model(&models.Log{}).Where("message LIKE ?", marker+"%").Count(&count).Error; err != nil {
		t.Fatalf("failed to count persisted audit logs: %v", err)
	}
	t.Cleanup(func() {
		_ = db.Where("message LIKE ?", marker+"%").Delete(&models.Log{}).Error
	})
	if count != n {
		t.Fatalf("expected %d queued audit logs to be persisted after Close, got %d", n, count)
	}

	// Close 幂等：重复调用不应 panic 或死锁。
	Close()

	// Close 之后 Log 是 no-op：不应 panic，也不应再有条目写入。
	Log("127.0.0.1", "test-client", marker+"-after-close", "test")
	Close()
	if err := db.Model(&models.Log{}).Where("message LIKE ?", marker+"%").Count(&count).Error; err != nil {
		t.Fatalf("failed to re-count persisted audit logs: %v", err)
	}
	if count != n {
		t.Fatalf("expected no audit logs written after Close, got %d (want %d)", count, n)
	}
}
