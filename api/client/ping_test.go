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
	t.Cleanup(func() { db.Delete(&task) })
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
