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
	if err := CreateTask(taskID, []string{clientID}, "echo test", CreateTaskOptions{CreatedAt: now}); err != nil {
		t.Fatalf("failed to create test task: %v", err)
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

func TestGetTasksByClientIdMatchesExactClientFromTaskResults(t *testing.T) {
	now := models.FromTime(time.Now())
	db := dbcore.GetDBInstance()

	targetClient := "client-target-" + uuid.NewString()
	otherClient := "client-other-" + uuid.NewString()
	for _, clientID := range []string{targetClient, otherClient} {
		client := models.Client{UUID: clientID, Token: "token-" + clientID, Name: "node", CreatedAt: now, UpdatedAt: now}
		if err := db.Create(&client).Error; err != nil {
			t.Fatalf("failed to create client fixture: %v", err)
		}
	}

	taskA := "task-a-" + uuid.NewString()
	taskB := "task-b-" + uuid.NewString()
	if err := CreateTask(taskA, []string{targetClient}, "echo a", CreateTaskOptions{CreatedAt: now}); err != nil {
		t.Fatalf("failed to create task A: %v", err)
	}
	if err := CreateTask(taskB, []string{otherClient}, "echo b", CreateTaskOptions{CreatedAt: now}); err != nil {
		t.Fatalf("failed to create task B: %v", err)
	}
	defer func() {
		_ = db.Where("task_id IN ?", []string{taskA, taskB}).Delete(&models.TaskResult{}).Error
		_ = db.Where("task_id IN ?", []string{taskA, taskB}).Delete(&models.Task{}).Error
		_ = db.Where("uuid IN ?", []string{targetClient, otherClient}).Delete(&models.Client{}).Error
	}()

	tasks, err := GetTasksByClientId(targetClient)
	if err != nil {
		t.Fatalf("expected query success, got %v", err)
	}
	if len(tasks) != 1 || tasks[0].TaskId != taskA {
		t.Fatalf("expected only task A for target client, got %#v", tasks)
	}
}

func TestGetTasksByClientIdDoesNotMatchSubstringUUID(t *testing.T) {
	now := models.FromTime(time.Now())
	db := dbcore.GetDBInstance()

	shortUUID := "abc123"
	longUUID := "abc123-extended-" + uuid.NewString()
	for _, clientID := range []string{shortUUID, longUUID} {
		client := models.Client{UUID: clientID, Token: "token-" + clientID, Name: "node", CreatedAt: now, UpdatedAt: now}
		if err := db.Create(&client).Error; err != nil {
			t.Fatalf("failed to create client fixture: %v", err)
		}
	}

	taskShort := "task-short-" + uuid.NewString()
	taskLong := "task-long-" + uuid.NewString()
	if err := CreateTask(taskShort, []string{shortUUID}, "echo short", CreateTaskOptions{CreatedAt: now}); err != nil {
		t.Fatalf("failed to create short task: %v", err)
	}
	if err := CreateTask(taskLong, []string{longUUID}, "echo long", CreateTaskOptions{CreatedAt: now}); err != nil {
		t.Fatalf("failed to create long task: %v", err)
	}
	defer func() {
		_ = db.Where("task_id IN ?", []string{taskShort, taskLong}).Delete(&models.TaskResult{}).Error
		_ = db.Where("task_id IN ?", []string{taskShort, taskLong}).Delete(&models.Task{}).Error
		_ = db.Where("uuid IN ?", []string{shortUUID, longUUID}).Delete(&models.Client{}).Error
	}()

	tasks, err := GetTasksByClientId(shortUUID)
	if err != nil {
		t.Fatalf("expected query success, got %v", err)
	}
	if len(tasks) != 1 || tasks[0].TaskId != taskShort {
		ids := make([]string, len(tasks))
		for i, tsk := range tasks {
			ids[i] = tsk.TaskId
		}
		t.Fatalf("expected only taskShort for shortUUID, got %v", ids)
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

	row, err := GetSpecificTaskResult(taskID, clientID)
	if err != nil {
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
