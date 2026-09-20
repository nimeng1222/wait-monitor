package tasks

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/wait/wait/database/dbcore"
	"github.com/wait/wait/database/models"
)

func TestPublicPingHistoryBudgetAndCancellation(t *testing.T) {
	db := dbcore.GetDBInstance()
	client := uuid.NewString()
	now := time.Now()
	t.Cleanup(func() { db.Where("client = ?", client).Delete(&models.PingRecord{}) })
	rows := make([]models.PingRecord, MaxPublicPingRecords+1)
	for i := range rows {
		rows[i] = models.PingRecord{Client: client, TaskId: 123, Value: 10, Time: models.FromTime(now)}
	}
	if err := db.CreateInBatches(rows, 500).Error; err != nil {
		t.Fatal(err)
	}
	// review-2026-09-20 R04-CI: race instrumentation on shared CI runners may
	// exceed the public three-second deadline before reaching the row budget.
	// Verify the actual production row limit independently of that deadline.
	if records, err := queryPublicPingRecords(context.Background(), []string{client}, -1, now.Add(-time.Hour), now.Add(time.Second)); !errors.Is(err, ErrPingHistoryTooLarge) || records != nil {
		t.Fatalf("budget err=%v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := PublicPingRecords(ctx, []string{client}, -1, now.Add(-time.Hour), now.Add(time.Second)); !errors.Is(err, context.Canceled) {
		t.Fatalf("cancellation err=%v", err)
	}
	ctx, cancel = context.WithDeadline(context.Background(), now.Add(-time.Second))
	defer cancel()
	if records, err := PublicPingRecords(ctx, []string{client}, -1, now.Add(-time.Hour), now.Add(time.Second)); !errors.Is(err, context.DeadlineExceeded) || records != nil {
		t.Fatalf("deadline err=%v", err)
	}
}

func TestPingResultRejectsUnassignedNodeAndQuotaExhaustion(t *testing.T) {
	db := dbcore.GetDBInstance()
	node := uuid.NewString()
	task := models.PingTask{Name: t.Name(), Target: "example.com", Clients: models.StringArray{"another-node"}}
	if err := db.Create(&task).Error; err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Delete(&task); pingNodeLimiter.Reset(node) })
	record := models.PingRecord{Client: node, TaskId: task.Id, Value: 10, Time: models.FromTime(time.Now())}
	if err := SavePingRecord(record); !errors.Is(err, ErrInvalidPingResult) {
		t.Fatalf("assignment err=%v", err)
	}
	for i := 0; i < 1200; i++ {
		pingNodeLimiter.Allow(node)
	}
	if err := SavePingRecord(record); !errors.Is(err, ErrPingRateLimited) {
		t.Fatalf("quota err=%v", err)
	}
}

// TestSavePingRecordClampsFutureFinishedAt 验证 review-P2 #41 的 clamp 已下沉到
// SavePingRecord：agent 上报未来时间戳时，写入库的记录被 clamp 到服务端 now，
// HTTP/WS 两条路径（都经此函数）行为一致。
func TestSavePingRecordClampsFutureFinishedAt(t *testing.T) {
	db := dbcore.GetDBInstance()
	if db == nil {
		t.Fatal("database not initialized")
	}
	clientUUID := uuid.NewString()
	const taskID = 424242
	if err := db.Create(&models.PingTask{Id: taskID, Name: t.Name(), Target: "example.com", Clients: models.StringArray{clientUUID}}).Error; err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Delete(&models.PingTask{}, taskID) })

	future := time.Now().Add(24 * time.Hour)
	rec := models.PingRecord{
		Client: clientUUID,
		TaskId: taskID,
		Value:  123,
		Time:   models.FromTime(future),
	}
	before := time.Now()
	if err := SavePingRecord(rec); err != nil {
		t.Fatalf("SavePingRecord failed: %v", err)
	}
	after := time.Now()

	var got models.PingRecord
	if err := db.Where("client = ? AND task_id = ?", clientUUID, taskID).First(&got).Error; err != nil {
		t.Fatalf("failed to load saved ping record: %v", err)
	}
	t.Cleanup(func() {
		_ = db.Where("client = ?", clientUUID).Delete(&models.PingRecord{}).Error
	})

	gotTime := got.Time.ToTime()
	if gotTime.After(after.Add(time.Second)) {
		t.Fatalf("expected future FinishedAt to be clamped to server now, got %v", gotTime)
	}
	if gotTime.Before(before.Add(-time.Second)) {
		t.Fatalf("clamped time should be close to server now [%v, %v], got %v", before, after, gotTime)
	}
}

// TestSavePingRecordKeepsPastFinishedAt 验证 clamp 不影响正常的过去时间戳。
func TestSavePingRecordKeepsPastFinishedAt(t *testing.T) {
	db := dbcore.GetDBInstance()
	if db == nil {
		t.Fatal("database not initialized")
	}
	clientUUID := uuid.NewString()
	const taskID = 424243
	if err := db.Create(&models.PingTask{Id: taskID, Name: t.Name(), Target: "example.com", Clients: models.StringArray{clientUUID}}).Error; err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Delete(&models.PingTask{}, taskID) })

	past := time.Now().Add(-time.Hour)
	rec := models.PingRecord{
		Client: clientUUID,
		TaskId: taskID,
		Value:  55,
		Time:   models.FromTime(past),
	}
	if err := SavePingRecord(rec); err != nil {
		t.Fatalf("SavePingRecord failed: %v", err)
	}

	var got models.PingRecord
	if err := db.Where("client = ? AND task_id = ?", clientUUID, taskID).First(&got).Error; err != nil {
		t.Fatalf("failed to load saved ping record: %v", err)
	}
	t.Cleanup(func() {
		_ = db.Where("client = ?", clientUUID).Delete(&models.PingRecord{}).Error
	})

	// LocalTime 落库精度到秒级小数，按 Unix 秒比较即可。
	if got.Time.ToTime().Unix() != past.Unix() {
		t.Fatalf("expected past FinishedAt to be preserved (%v), got %v", past, got.Time.ToTime())
	}
}

func TestGetPingRecordsLimitedAppliesLimitInDatabaseQuery(t *testing.T) {
	db := dbcore.GetDBInstance()
	clientUUID := uuid.NewString()
	const taskID = 424244
	if err := db.Create(&models.PingTask{Id: taskID, Name: t.Name(), Target: "example.com", Clients: models.StringArray{clientUUID}}).Error; err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Delete(&models.PingTask{}, taskID) })
	now := time.Now()
	t.Cleanup(func() {
		_ = db.Where("client = ?", clientUUID).Delete(&models.PingRecord{}).Error
	})

	for i := 0; i < 20; i++ {
		if err := SavePingRecord(models.PingRecord{
			Client: clientUUID,
			TaskId: taskID,
			Value:  i,
			Time:   models.FromTime(now.Add(-time.Duration(i) * time.Minute)),
		}); err != nil {
			t.Fatalf("failed to seed ping record %d: %v", i, err)
		}
	}

	records, err := GetPingRecordsLimited(context.Background(), clientUUID, int(taskID), now.Add(-time.Hour), now.Add(time.Second), 5)
	if err != nil {
		t.Fatalf("limited ping query failed: %v", err)
	}
	if len(records) != 5 {
		t.Fatalf("expected database query to return at most 5 rows, got %d", len(records))
	}
	for i := 1; i < len(records); i++ {
		if records[i].Time.ToTime().After(records[i-1].Time.ToTime()) {
			t.Fatalf("records are not ordered newest-first at indexes %d/%d", i-1, i)
		}
	}
}
