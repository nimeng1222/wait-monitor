package tasks

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/wait/wait/database/dbcore"
	"github.com/wait/wait/database/models"
	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
)

func setupIsolatedPingDB(t *testing.T) *gorm.DB {
	t.Helper()
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{})
	if err != nil {
		t.Fatalf("open memory db: %v", err)
	}
	if err := db.AutoMigrate(&models.PingTask{}, &models.PingRecord{}); err != nil {
		t.Fatalf("automigrate: %v", err)
	}
	restore := dbcore.OverrideDBForTest(db)
	InvalidatePingTaskMembershipCache()
	t.Cleanup(func() {
		_ = StopPingRecordWriter(context.Background())
		InvalidatePingTaskMembershipCache()
		restore()
	})
	return db
}

// review-2026-12-10: verify cached PingTask membership eliminates per-sample
// db.First(&task) queries and invalidates on Add/Edit/Delete.
func TestPingTaskMembershipCacheAndInvalidation(t *testing.T) {
	db := setupIsolatedPingDB(t)
	clientA := uuid.NewString()
	clientB := uuid.NewString()
	t.Cleanup(func() {
		pingNodeLimiter.Reset(clientA)
		pingNodeLimiter.Reset(clientB)
	})

	taskID, err := AddPingTask([]string{clientA}, "cached-ping", "1.1.1.1", "icmp", 60)
	if err != nil {
		t.Fatalf("AddPingTask: %v", err)
	}

	var taskSelects atomic.Int64
	cbName := "count_ping_task_selects_" + uuid.NewString()
	if err := db.Callback().Query().Before("gorm:query").Register(cbName, func(tx *gorm.DB) {
		if tx.Statement != nil && tx.Statement.Table == "ping_tasks" {
			taskSelects.Add(1)
		}
	}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Callback().Query().Remove(cbName) })

	now := time.Now()
	for i := 0; i < 10; i++ {
		if err := SavePingRecord(models.PingRecord{
			Client: clientA,
			TaskId: taskID,
			Value:  10 + i,
			Time:   models.FromTime(now.Add(-time.Duration(i) * time.Second)),
		}); err != nil {
			t.Fatalf("SavePingRecord %d: %v", i, err)
		}
	}
	if got := taskSelects.Load(); got != 1 {
		t.Fatalf("expected exactly 1 ping_tasks query to populate cache for 10 saves, got %d", got)
	}

	// Unassigned clientB rejected from cache without additional DB query.
	if err := SavePingRecord(models.PingRecord{
		Client: clientB,
		TaskId: taskID,
		Value:  15,
		Time:   models.FromTime(now),
	}); !errors.Is(err, ErrInvalidPingResult) {
		t.Fatalf("expected ErrInvalidPingResult for unassigned clientB, got %v", err)
	}
	if got := taskSelects.Load(); got != 1 {
		t.Fatalf("expected zero extra ping_tasks queries for unassigned client rejection, got %d", got)
	}

	// EditPingTask adds clientB -> invalidates cache immediately.
	if err := EditPingTask([]*models.PingTask{{Id: taskID, Clients: models.StringArray{clientA, clientB}}}); err != nil {
		t.Fatalf("EditPingTask: %v", err)
	}
	if err := SavePingRecord(models.PingRecord{
		Client: clientB,
		TaskId: taskID,
		Value:  20,
		Time:   models.FromTime(now),
	}); err != nil {
		t.Fatalf("expected clientB to be accepted after EditPingTask invalidation, got %v", err)
	}

	// DeletePingTask invalidates cache immediately.
	if err := DeletePingTask([]uint{taskID}); err != nil {
		t.Fatalf("DeletePingTask: %v", err)
	}
	if err := SavePingRecord(models.PingRecord{
		Client: clientA,
		TaskId: taskID,
		Value:  25,
		Time:   models.FromTime(now),
	}); !errors.Is(err, ErrInvalidPingResult) {
		t.Fatalf("expected deleted task to be rejected after DeletePingTask invalidation, got %v", err)
	}
}

// review-2026-12-10: verify async batched ping writer validates on enqueue,
// flushes on FlushPingRecordWriter and batch threshold (256 rows), and clamps future times.
func TestPingRecordAsyncBatchWriter(t *testing.T) {
	db := setupIsolatedPingDB(t)
	clientA := uuid.NewString()
	clientUnassigned := uuid.NewString()
	t.Cleanup(func() {
		pingNodeLimiter.Reset(clientA)
		pingNodeLimiter.Reset(clientUnassigned)
	})

	taskID, err := AddPingTask([]string{clientA}, "async-ping", "1.1.1.1", "icmp", 60)
	if err != nil {
		t.Fatalf("AddPingTask: %v", err)
	}

	StartPingRecordWriter()

	// Unassigned client must fail immediately on EnqueuePingRecord.
	if err := EnqueuePingRecord(models.PingRecord{
		Client: clientUnassigned,
		TaskId: taskID,
		Value:  12,
		Time:   models.FromTime(time.Now()),
	}); !errors.Is(err, ErrInvalidPingResult) {
		t.Fatalf("expected ErrInvalidPingResult on EnqueuePingRecord, got %v", err)
	}

	now := time.Now()
	const total = 270 // exceeds 256 batch threshold to exercise both threshold flush and explicit flush
	for i := 0; i < total; i++ {
		ts := now.Add(-time.Duration(i) * time.Second)
		if i == 0 {
			ts = now.Add(24 * time.Hour) // future timestamp should be clamped
		}
		var enqErr error
		if i%2 == 0 {
			enqErr = EnqueuePingRecord(models.PingRecord{
				Client: clientA,
				TaskId: taskID,
				Value:  i % 100,
				Time:   models.FromTime(ts),
			})
		} else {
			enqErr = SavePingRecordAsync(models.PingRecord{
				Client: clientA,
				TaskId: taskID,
				Value:  i % 100,
				Time:   models.FromTime(ts),
			})
		}
		if enqErr != nil {
			t.Fatalf("enqueue %d failed: %v", i, enqErr)
		}
	}

	flushCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := FlushPingRecordWriter(flushCtx); err != nil {
		t.Fatalf("FlushPingRecordWriter: %v", err)
	}

	var count int64
	if err := db.Model(&models.PingRecord{}).Where("client = ? AND task_id = ?", clientA, taskID).Count(&count).Error; err != nil {
		t.Fatal(err)
	}
	if count != total {
		t.Fatalf("expected %d persisted ping records after flush, got %d", total, count)
	}

	// Verify the future timestamp sample was clamped.
	var newest models.PingRecord
	if err := db.Where("client = ? AND task_id = ?", clientA, taskID).Order("time DESC").First(&newest).Error; err != nil {
		t.Fatal(err)
	}
	if newest.Time.ToTime().After(time.Now().Add(2 * time.Second)) {
		t.Fatalf("expected future timestamp to be clamped, got %v", newest.Time.ToTime())
	}
}
