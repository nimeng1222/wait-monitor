package admin

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/wait/wait/database/dbcore"
	"github.com/wait/wait/database/models"
)

func TestGetTasksAppliesFiltersLimitAndSummary(t *testing.T) {
	gin.SetMode(gin.TestMode)

	db := dbcore.GetDBInstance()
	suffix := fmt.Sprintf("task-filter-%d", time.Now().UnixNano())
	requestedBy := "admin-" + suffix
	taskIDs := []string{
		"task-old-" + suffix,
		"task-new-" + suffix,
		"task-other-" + suffix,
	}
	createdAtOld := models.FromTime(time.Date(2026, 4, 18, 19, 0, 0, 0, time.UTC))
	createdAtNew := models.FromTime(time.Date(2026, 4, 18, 20, 0, 0, 0, time.UTC))

	fixtureTasks := []models.Task{
		{
			TaskId:      taskIDs[0],
			Clients:     models.StringArray{"node-shared-" + suffix},
			Command:     "rm -rf /tmp/old-disk",
			Reason:      "disk cleanup for previous maintenance",
			RiskLevel:   "high",
			RequestedBy: requestedBy,
			RequestIP:   "10.0.0.10",
			CreatedAt:   createdAtOld,
		},
		{
			TaskId:      taskIDs[1],
			Clients:     models.StringArray{"node-shared-" + suffix, "node-extra-" + suffix},
			Command:     "dd if=/dev/zero of=/tmp/disk-check.img count=1",
			Reason:      "disk repair verification during maintenance window",
			RiskLevel:   "high",
			RequestedBy: requestedBy,
			RequestIP:   "10.0.0.11",
			CreatedAt:   createdAtNew,
		},
		{
			TaskId:      taskIDs[2],
			Clients:     models.StringArray{"node-other-" + suffix},
			Command:     "uname -a",
			Reason:      "routine inspection",
			RiskLevel:   "normal",
			RequestedBy: "other-" + suffix,
			RequestIP:   "10.0.0.12",
			CreatedAt:   createdAtNew,
		},
	}
	for _, task := range fixtureTasks {
		if err := db.Create(&task).Error; err != nil {
			t.Fatalf("failed to create task fixture: %v", err)
		}
	}

	fixtureResults := []models.TaskResult{
		{
			TaskId:     taskIDs[0],
			Client:     "node-shared-" + suffix,
			Result:     "failed",
			ExitCode:   intPointer(1),
			FinishedAt: localTimePointer(createdAtOld),
			CreatedAt:  createdAtOld,
		},
		{
			TaskId:     taskIDs[1],
			Client:     "node-shared-" + suffix,
			Result:     "ok",
			ExitCode:   intPointer(0),
			FinishedAt: localTimePointer(createdAtNew),
			CreatedAt:  createdAtNew,
		},
		{
			TaskId:     taskIDs[1],
			Client:     "node-extra-" + suffix,
			Result:     "",
			ExitCode:   nil,
			FinishedAt: nil,
			CreatedAt:  createdAtNew,
		},
		{
			TaskId:     taskIDs[2],
			Client:     "node-other-" + suffix,
			Result:     "ok",
			ExitCode:   intPointer(0),
			FinishedAt: localTimePointer(createdAtNew),
			CreatedAt:  createdAtNew,
		},
	}
	for _, result := range fixtureResults {
		if err := db.Create(&result).Error; err != nil {
			t.Fatalf("failed to create task result fixture: %v", err)
		}
	}
	defer func() {
		_ = db.Where("task_id IN ?", taskIDs).Delete(&models.TaskResult{}).Error
		_ = db.Where("task_id IN ?", taskIDs).Delete(&models.Task{}).Error
	}()

	router := gin.New()
	router.GET("/tasks", GetTasks)

	search := url.Values{
		"risk_level":   []string{"HIGH"},
		"requested_by": []string{requestedBy},
		"client":       []string{"node-shared-" + suffix},
		"keyword":      []string{"disk"},
		"limit":        []string{"1"},
	}
	req, _ := http.NewRequest(http.MethodGet, "/tasks?"+search.Encode(), nil)
	w := httptest.NewRecorder()
	router.ServeHTTP(w, req)

	if w.Code != http.StatusOK {
		t.Fatalf("expected 200 response, got %d: %s", w.Code, w.Body.String())
	}

	var response struct {
		Status string `json:"status"`
		Data   []struct {
			TaskID         string `json:"task_id"`
			RiskLevel      string `json:"risk_level"`
			RequestedBy    string `json:"requested_by"`
			Status         string `json:"status"`
			RequestedCount int    `json:"requested_count"`
			FinishedCount  int    `json:"finished_count"`
			SuccessCount   int    `json:"success_count"`
			FailedCount    int    `json:"failed_count"`
			PendingCount   int    `json:"pending_count"`
			Reason         string `json:"reason"`
			Command        string `json:"command"`
		} `json:"data"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &response); err != nil {
		t.Fatalf("failed to decode response: %v", err)
	}

	if response.Status != "success" {
		t.Fatalf("expected success response, got %#v", response)
	}
	if len(response.Data) != 1 {
		t.Fatalf("expected exactly one filtered task, got %#v", response.Data)
	}
	task := response.Data[0]
	if task.TaskID != taskIDs[1] {
		t.Fatalf("expected latest matching task to be returned, got %#v", task)
	}
	if task.RiskLevel != "high" || task.RequestedBy != requestedBy {
		t.Fatalf("expected risk/requester fields to be preserved, got %#v", task)
	}
	if task.Status != "running" {
		t.Fatalf("expected running summary status, got %#v", task)
	}
	if task.RequestedCount != 2 || task.FinishedCount != 1 || task.SuccessCount != 1 || task.FailedCount != 0 || task.PendingCount != 1 {
		t.Fatalf("unexpected summary counters: %#v", task)
	}
	if task.Reason == "" || task.Command == "" {
		t.Fatalf("expected task reason and command to be returned, got %#v", task)
	}
}

func TestGetTasksReturnsEmptyArrayWhenNoTasksMatch(t *testing.T) {
	gin.SetMode(gin.TestMode)

	router := gin.New()
	router.GET("/tasks", GetTasks)

	req, _ := http.NewRequest(http.MethodGet, "/tasks?risk_level=no-such-risk-level", nil)
	w := httptest.NewRecorder()
	router.ServeHTTP(w, req)

	if w.Code != http.StatusOK {
		t.Fatalf("expected 200 response, got %d: %s", w.Code, w.Body.String())
	}

	var response struct {
		Status string            `json:"status"`
		Data   []json.RawMessage `json:"data"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &response); err != nil {
		t.Fatalf("failed to decode response: %v", err)
	}

	if response.Status != "success" {
		t.Fatalf("expected success response, got %#v", response)
	}
	if response.Data == nil {
		t.Fatalf("expected empty task list to be encoded as [], got %s", w.Body.String())
	}
	if len(response.Data) != 0 {
		t.Fatalf("expected no matching tasks, got %#v", response.Data)
	}
}

func intPointer(value int) *int {
	return &value
}

func localTimePointer(value models.LocalTime) *models.LocalTime {
	copyValue := value
	return &copyValue
}
