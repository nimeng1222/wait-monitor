package client

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/wait/wait/database/dbcore"
	"github.com/wait/wait/database/models"
	"github.com/wait/wait/database/tasks"
)

func TestUploadPingResultRejectsOversizedBody(t *testing.T) {
	gin.SetMode(gin.TestMode)

	router := gin.New()
	router.POST("/api/clients/ping/result", func(c *gin.Context) {
		c.Set("client_uuid", "client-oversize")
		UploadPingResult(c)
	})

	oversized := `{"task_id":1,"value":10,"ping_type":"icmp","finished_at":"` + time.Now().Format(time.RFC3339) + `","padding":"` + strings.Repeat("x", 1<<20) + `"}`
	req, _ := http.NewRequest(http.MethodPost, "/api/clients/ping/result", bytes.NewBufferString(oversized))
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	router.ServeHTTP(w, req)

	if w.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for oversized ping result body, got %d: %s", w.Code, w.Body.String())
	}
}

func TestUploadPingResultAcceptsValidBody(t *testing.T) {
	db := dbcore.GetDBInstance()
	task := models.PingTask{Name: t.Name(), Target: "example.com", Clients: models.StringArray{"client-valid"}}
	if err := db.Create(&task).Error; err != nil {
		t.Fatal(err)
	}
	tasks.InvalidatePingTaskMembershipCache()
	t.Cleanup(func() {
		db.Delete(&task)
		tasks.InvalidatePingTaskMembershipCache()
	})
	gin.SetMode(gin.TestMode)

	router := gin.New()
	router.POST("/api/clients/ping/result", func(c *gin.Context) {
		c.Set("client_uuid", "client-valid")
		UploadPingResult(c)
	})

	body := map[string]interface{}{
		"task_id":     task.Id,
		"value":       20,
		"ping_type":   "icmp",
		"finished_at": time.Now().Format(time.RFC3339),
	}
	payload, _ := json.Marshal(body)
	req, _ := http.NewRequest(http.MethodPost, "/api/clients/ping/result", bytes.NewReader(payload))
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	router.ServeHTTP(w, req)

	if w.Code != http.StatusOK {
		t.Fatalf("expected 200 for valid ping result body, got %d: %s", w.Code, w.Body.String())
	}
}

func TestUploadPingResultRejectsMissingClientUUID(t *testing.T) {
	gin.SetMode(gin.TestMode)

	router := gin.New()
	router.POST("/api/clients/ping/result", UploadPingResult)

	body := map[string]interface{}{
		"task_id":     1,
		"value":       20,
		"ping_type":   "icmp",
		"finished_at": time.Now().Format(time.RFC3339),
	}
	payload, _ := json.Marshal(body)
	req, _ := http.NewRequest(http.MethodPost, "/api/clients/ping/result", bytes.NewReader(payload))
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	router.ServeHTTP(w, req)

	if w.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 when client_uuid is missing, got %d: %s", w.Code, w.Body.String())
	}
}

// review-2026-12-10: UploadPingResult uses async batched writer and handles
// ErrPingQueueFull gracefully without failing the agent request.
func TestUploadPingResultHandlesAsyncQueueFullGracefully(t *testing.T) {
	gin.SetMode(gin.TestMode)
	prevSave := savePingRecordAsyncFn
	var called bool
	savePingRecordAsyncFn = func(models.PingRecord) error {
		called = true
		return tasks.ErrPingQueueFull
	}
	t.Cleanup(func() { savePingRecordAsyncFn = prevSave })

	router := gin.New()
	router.POST("/api/clients/ping/result", func(c *gin.Context) {
		c.Set("client_uuid", "client-qfull")
		UploadPingResult(c)
	})
	payload, _ := json.Marshal(map[string]any{
		"task_id":     99,
		"value":       12,
		"ping_type":   "icmp",
		"finished_at": time.Now().Format(time.RFC3339),
	})
	req := httptest.NewRequest(http.MethodPost, "/api/clients/ping/result", bytes.NewReader(payload))
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	router.ServeHTTP(w, req)

	if !called {
		t.Fatal("expected savePingRecordAsyncFn to be called")
	}
	if w.Code != http.StatusOK {
		t.Fatalf("expected graceful 200 on ErrPingQueueFull, got %d (%s)", w.Code, w.Body.String())
	}
}
