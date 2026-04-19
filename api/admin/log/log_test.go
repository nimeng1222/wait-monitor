package log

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

func TestGetLogsAppliesFilters(t *testing.T) {
	gin.SetMode(gin.TestMode)

	db := dbcore.GetDBInstance()
	suffix := fmt.Sprintf("log-filter-%d", time.Now().UnixNano())
	records := []models.Log{
		{
			IP:      "10.0.0.11",
			UUID:    "admin-" + suffix,
			Message: "exec task created: task_id=task-1 requested=1 dispatched=1 failed=0 offline=0",
			MsgType: "warn",
		},
		{
			IP:      "10.0.0.12",
			UUID:    "client-" + suffix,
			Message: "request terminal: id=terminal-1, client=node-a",
			MsgType: "terminal",
		},
		{
			IP:      "10.0.0.13",
			UUID:    "admin-" + suffix,
			Message: "logged in (password)",
			MsgType: "login",
		},
	}

	createdIDs := make([]uint, 0, len(records))
	for _, record := range records {
		if err := db.Create(&record).Error; err != nil {
			t.Fatalf("failed to create audit log fixture: %v", err)
		}
		createdIDs = append(createdIDs, record.ID)
	}
	defer func() {
		_ = db.Where("id IN ?", createdIDs).Delete(&models.Log{}).Error
	}()

	router := gin.New()
	router.GET("/logs", GetLogs)

	search := url.Values{
		"page":     []string{"1"},
		"limit":    []string{"10"},
		"msg_type": []string{"TERMINAL"},
		"uuid":     []string{"client-" + suffix},
		"keyword":  []string{"request terminal"},
	}
	req, _ := http.NewRequest(http.MethodGet, "/logs?"+search.Encode(), nil)
	w := httptest.NewRecorder()
	router.ServeHTTP(w, req)

	if w.Code != http.StatusOK {
		t.Fatalf("expected 200 response, got %d: %s", w.Code, w.Body.String())
	}

	var response struct {
		Status string `json:"status"`
		Data   struct {
			Logs  []models.Log `json:"logs"`
			Total int64        `json:"total"`
		} `json:"data"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &response); err != nil {
		t.Fatalf("failed to decode response: %v", err)
	}

	if response.Status != "success" {
		t.Fatalf("expected success response, got %#v", response)
	}
	if response.Data.Total != 1 {
		t.Fatalf("expected filtered total to be 1, got %d", response.Data.Total)
	}
	if len(response.Data.Logs) != 1 {
		t.Fatalf("expected one filtered log, got %#v", response.Data.Logs)
	}
	if response.Data.Logs[0].MsgType != "terminal" {
		t.Fatalf("expected terminal log to be returned, got %#v", response.Data.Logs[0])
	}
	if response.Data.Logs[0].UUID != "client-"+suffix {
		t.Fatalf("expected uuid filter to match inserted log, got %#v", response.Data.Logs[0])
	}
}
