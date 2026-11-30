package tasks

import (
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/wait/wait/database/dbcore"
	"github.com/wait/wait/database/models"
	"gorm.io/gorm"
)

func altReviewTZ() *time.Location {
	_, appOff := time.Now().In(models.GetAppLocation()).Zone()
	altOff := appOff + 5*3600
	if altOff > 12*3600 {
		altOff = appOff - 5*3600
	}
	return time.FixedZone("AltTasksTZ", altOff)
}

// review-2026-11-30 P1-8: verify ping & task SQLite queries bind LocalTime
// accurately even when callers pass timestamps in a non-app timezone.
func TestTasksAndPingQueriesNonUTCTimezoneAccuracy(t *testing.T) {
	db := dbcore.GetDBInstance()
	clientID := "review-tasks-tz-" + uuid.NewString()
	taskID := uint(990001)
	oldExecTaskID := "task-old-" + uuid.NewString()
	newExecTaskID := "task-new-" + uuid.NewString()

	t.Cleanup(func() {
		_ = db.Where("client = ?", clientID).Delete(&models.PingRecord{}).Error
		_ = db.Where("task_id IN ?", []string{oldExecTaskID, newExecTaskID}).Delete(&models.TaskResult{}).Error
		_ = db.Where("task_id IN ?", []string{oldExecTaskID, newExecTaskID}).Delete(&models.Task{}).Error
	})

	altLoc := altReviewTZ()
	base := time.Now().Truncate(time.Second).Add(-30 * time.Minute)
	tOld := base.Add(-10 * time.Minute)
	tMid := base
	tNew := base.Add(10 * time.Minute)

	for _, ts := range []time.Time{tOld, tMid, tNew} {
		if err := db.Create(&models.PingRecord{
			Client: clientID,
			TaskId: taskID,
			Time:   models.FromTime(ts),
			Value:  25,
		}).Error; err != nil {
			t.Fatalf("create ping record: %v", err)
		}
	}

	startAlt := base.Add(-1 * time.Minute).In(altLoc)
	endAlt := base.Add(1 * time.Minute).In(altLoc)

	recs, err := GetPingRecords(clientID, int(taskID), startAlt, endAlt)
	if err != nil {
		t.Fatalf("GetPingRecords: %v", err)
	}
	if len(recs) != 1 || !recs[0].Time.ToTime().Equal(tMid) {
		t.Fatalf("GetPingRecords non-UTC mismatch: got %d records, want 1 at %v", len(recs), tMid)
	}

	batchRecs, err := GetPingRecordsByClients([]string{clientID}, startAlt, endAlt)
	if err != nil {
		t.Fatalf("GetPingRecordsByClients: %v", err)
	}
	if len(batchRecs) != 1 || !batchRecs[0].Time.ToTime().Equal(tMid) {
		t.Fatalf("GetPingRecordsByClients non-UTC mismatch: got %d records", len(batchRecs))
	}

	// DeletePingRecordsBefore with altLoc cutoff should delete ONLY tOld
	if err := DeletePingRecordsBefore(startAlt); err != nil {
		t.Fatalf("DeletePingRecordsBefore: %v", err)
	}
	afterDel, err := GetPingRecords(clientID, int(taskID), base.Add(-20*time.Minute).In(altLoc), base.Add(20*time.Minute).In(altLoc))
	if err != nil {
		t.Fatalf("GetPingRecords after delete: %v", err)
	}
	if len(afterDel) != 2 {
		t.Fatalf("expected 2 ping records remaining after non-UTC cutoff delete, got %d", len(afterDel))
	}

	// ClearTasksByTimeBefore & ClearTaskResultsByTimeBefore with altLoc cutoff
	// Use very old timestamps (10 years ago) so we don't affect any unrelated rows.
	ancient := time.Now().Truncate(time.Second).AddDate(-10, 0, 0)
	ancientCutoff := ancient.Add(5 * time.Minute).In(altLoc)
	if err := db.Create(&models.Task{TaskId: oldExecTaskID, Command: "echo old", CreatedAt: models.FromTime(ancient)}).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Create(&models.Task{TaskId: newExecTaskID, Command: "echo new", CreatedAt: models.FromTime(ancient.Add(10 * time.Minute))}).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Create(&models.TaskResult{TaskId: oldExecTaskID, Client: clientID, CreatedAt: models.FromTime(ancient)}).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Create(&models.TaskResult{TaskId: newExecTaskID, Client: clientID, CreatedAt: models.FromTime(ancient.Add(10 * time.Minute))}).Error; err != nil {
		t.Fatal(err)
	}

	if err := ClearTaskResultsByTimeBefore(ancientCutoff); err != nil {
		t.Fatalf("ClearTaskResultsByTimeBefore: %v", err)
	}
	if err := ClearTasksByTimeBefore(ancientCutoff); err != nil {
		t.Fatalf("ClearTasksByTimeBefore: %v", err)
	}

	var taskCount int64
	db.Model(&models.Task{}).Where("task_id = ?", oldExecTaskID).Count(&taskCount)
	if taskCount != 0 {
		t.Fatalf("expected old task to be deleted")
	}
	db.Model(&models.Task{}).Where("task_id = ?", newExecTaskID).Count(&taskCount)
	if taskCount != 1 {
		t.Fatalf("expected newer task to be preserved, got %d", taskCount)
	}
	var resCount int64
	db.Model(&models.TaskResult{}).Where("task_id = ?", oldExecTaskID).Count(&resCount)
	if resCount != 0 {
		t.Fatalf("expected old task result to be deleted")
	}
	db.Model(&models.TaskResult{}).Where("task_id = ?", newExecTaskID).Count(&resCount)
	if resCount != 1 {
		t.Fatalf("expected newer task result to be preserved, got %d", resCount)
	}
}

// review-2026-11-30: DeletePingTask returns gorm.ErrRecordNotFound only when no
// DB error occurred and 0 rows matched, and handles empty ID list safely.
func TestDeletePingTaskNotFoundAndEmptySlice(t *testing.T) {
	_ = dbcore.GetDBInstance()
	if err := DeletePingTask(nil); err != gorm.ErrRecordNotFound {
		t.Fatalf("expected gorm.ErrRecordNotFound on empty id slice, got %v", err)
	}
	if err := DeletePingTask([]uint{99999999}); err != gorm.ErrRecordNotFound {
		t.Fatalf("expected ErrRecordNotFound for non-existent task id, got %v", err)
	}
}
