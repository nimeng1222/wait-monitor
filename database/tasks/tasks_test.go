package tasks

import (
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/wait/wait/database/dbcore"
	"github.com/wait/wait/database/models"
)

// createTaskResultRowForTest 直接插入 Task/TaskResult 行。
// 远程 exec 移除后 CreateTask 一并删除，测试改为手工造行（review-2026-10-05）。
func createTaskResultRowForTest(t *testing.T, taskID, clientID string) {
	t.Helper()

	db := dbcore.GetDBInstance()
	now := models.FromTime(time.Now())
	client := models.Client{
		UUID:      clientID,
		Token:     fmt.Sprintf("token-%s", clientID),
		Name:      "task-test-node",
		CreatedAt: now,
		UpdatedAt: now,
	}
	if err := db.Create(&client).Error; err != nil {
		t.Fatalf("failed to create test client: %v", err)
	}
	task := models.Task{
		TaskId:    taskID,
		Clients:   models.StringArray([]string{clientID}),
		Command:   "echo test",
		CreatedAt: now,
	}
	if err := db.Create(&task).Error; err != nil {
		t.Fatalf("failed to create test task: %v", err)
	}
	result := models.TaskResult{
		TaskId:    taskID,
		Client:    clientID,
		Result:    "",
		CreatedAt: now,
	}
	if err := db.Create(&result).Error; err != nil {
		t.Fatalf("failed to create test task result: %v", err)
	}
	t.Cleanup(func() {
		_ = db.Where("task_id = ?", taskID).Delete(&models.TaskResult{}).Error
		_ = db.Where("task_id = ?", taskID).Delete(&models.Task{}).Error
		_ = db.Where("uuid = ?", clientID).Delete(&models.Client{}).Error
	})
}

func TestSaveTaskResultReturnsNotFoundWhenNoRowsMatched(t *testing.T) {
	err := SaveTaskResult("missing-task", "missing-client", "output", 0, models.FromTime(time.Now()))
	if !errors.Is(err, ErrTaskResultNotFound) {
		t.Fatalf("expected ErrTaskResultNotFound, got %v", err)
	}
}

func TestTaskResultUniqueConstraintPreventsDuplicate(t *testing.T) {
	taskID := "task-dup-" + uuid.NewString()
	clientID := uuid.NewString()
	createTaskResultRowForTest(t, taskID, clientID)

	db := dbcore.GetDBInstance()
	dup := models.TaskResult{
		TaskId:    taskID,
		Client:    clientID,
		Result:    "duplicate",
		CreatedAt: models.FromTime(time.Now()),
	}
	err := db.Create(&dup).Error
	if err == nil {
		t.Fatal("expected unique constraint violation when inserting duplicate (task_id, client), but got nil")
	}
}

func TestSaveTaskResultUpdatesExistingRow(t *testing.T) {
	taskID := "task-save-result-" + uuid.NewString()
	clientID := uuid.NewString()
	createTaskResultRowForTest(t, taskID, clientID)

	finishedAt := models.FromTime(time.Now())
	if err := SaveTaskResult(taskID, clientID, "updated output", 0, finishedAt); err != nil {
		t.Fatalf("expected successful update, got %v", err)
	}

	var row models.TaskResult
	if err := dbcore.GetDBInstance().Where("task_id = ? AND client = ?", taskID, clientID).First(&row).Error; err != nil {
		t.Fatalf("failed to load updated row: %v", err)
	}
	if row.Result != "updated output" {
		t.Fatalf("expected result to be updated, got %q", row.Result)
	}
	if row.ExitCode == nil || *row.ExitCode != 0 {
		t.Fatalf("expected exit code 0, got %#v", row.ExitCode)
	}
	if row.FinishedAt == nil {
		t.Fatalf("expected finished_at to be set")
	}
}
