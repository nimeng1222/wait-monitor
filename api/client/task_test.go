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
	"github.com/wait/wait/database/tasks"
)

func TestTaskResultRequiresAuthenticatedClientUUID(t *testing.T) {
	gin.SetMode(gin.TestMode)

	// Case: request without client_uuid set by middleware (no IdentityMiddleware)
	router := gin.New()
	router.POST("/api/clients/task/result", TaskResult)

	body := map[string]interface{}{
		"task_id":     "task-001",
		"result":      "command output",
		"exit_code":   0,
		"finished_at": time.Now().Format(time.RFC3339),
	}
	payload, _ := json.Marshal(body)
	req, _ := http.NewRequest("POST", "/api/clients/task/result", bytes.NewReader(payload))
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	router.ServeHTTP(w, req)

	if w.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 when client_uuid is missing, got %d: %s", w.Code, w.Body.String())
	}
}

func TestTaskResultRejectsInvalidClientUUID(t *testing.T) {
	gin.SetMode(gin.TestMode)

	router := gin.New()
	// Set empty string as client_uuid (invalid identity despite middleware running)
	router.Use(func(c *gin.Context) {
		c.Set("client_uuid", "")
		c.Next()
	})
	router.POST("/api/clients/task/result", TaskResult)

	body := map[string]interface{}{
		"task_id":     "task-001",
		"result":      "command output",
		"exit_code":   0,
		"finished_at": time.Now().Format(time.RFC3339),
	}
	payload, _ := json.Marshal(body)
	req, _ := http.NewRequest("POST", "/api/clients/task/result", bytes.NewReader(payload))
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	router.ServeHTTP(w, req)

	if w.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 when client_uuid is empty string, got %d: %s", w.Code, w.Body.String())
	}
}

func TestTaskResultWritesResultForAuthenticatedClient(t *testing.T) {
	gin.SetMode(gin.TestMode)

	const clientUUID = "task-result-test-client"
	const taskID = "task-001"

	// Clean up any pre-existing result
	_ = tasks.DeleteTaskByTaskId(taskID)
	defer func() { _ = tasks.DeleteTaskByTaskId(taskID) }()

	// Pre-create the task and result record (SaveTaskResult uses Updates, needs existing row)
	_ = tasks.CreateTask(taskID, []string{clientUUID}, "echo test", tasks.CreateTaskOptions{})

	router := gin.New()
	router.Use(func(c *gin.Context) {
		c.Set("client_uuid", clientUUID)
		c.Next()
	})
	router.POST("/api/clients/task/result", TaskResult)

	body := map[string]interface{}{
		"task_id":     taskID,
		"result":      "hello from client",
		"exit_code":   0,
		"finished_at": time.Now().Format(time.RFC3339),
	}
	payload, _ := json.Marshal(body)
	req, _ := http.NewRequest("POST", "/api/clients/task/result", bytes.NewReader(payload))
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	router.ServeHTTP(w, req)

	if w.Code != http.StatusOK {
		t.Fatalf("expected 200 for valid authenticated request, got %d: %s", w.Code, w.Body.String())
	}

	taskResult, err := tasks.GetSpecificTaskResult(taskID, clientUUID)
	if err != nil {
		t.Fatalf("failed to read task result: %v", err)
	}
	if taskResult.Result != "hello from client" {
		t.Fatalf("expected stored result %q, got %q", "hello from client", taskResult.Result)
	}
}

func TestTaskResultReturnsNotFoundWhenTaskResultRowMissing(t *testing.T) {
	gin.SetMode(gin.TestMode)

	router := gin.New()
	router.Use(func(c *gin.Context) {
		c.Set("client_uuid", "task-result-missing-client")
		c.Next()
	})
	router.POST("/api/clients/task/result", TaskResult)

	body := map[string]interface{}{
		"task_id":     "task-result-missing-row",
		"result":      "hello from client",
		"exit_code":   0,
		"finished_at": time.Now().Format(time.RFC3339),
	}
	payload, _ := json.Marshal(body)
	req, _ := http.NewRequest("POST", "/api/clients/task/result", bytes.NewReader(payload))
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	router.ServeHTTP(w, req)

	if w.Code != http.StatusNotFound {
		t.Fatalf("expected 404 when task result row is missing, got %d: %s", w.Code, w.Body.String())
	}
}

func TestTaskResultRejectsOversizedBody(t *testing.T) {
	gin.SetMode(gin.TestMode)

	router := gin.New()
	router.Use(func(c *gin.Context) {
		c.Set("client_uuid", "client-oversize")
		c.Next()
	})
	router.POST("/api/clients/task/result", TaskResult)

	oversized := `{"task_id":"task-oversize","result":"ok","exit_code":0,"finished_at":"` + time.Now().Format(time.RFC3339) + `","padding":"` + strings.Repeat("x", 1<<20) + `"}`
	req, _ := http.NewRequest(http.MethodPost, "/api/clients/task/result", bytes.NewBufferString(oversized))
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	router.ServeHTTP(w, req)

	if w.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for oversized task result body, got %d: %s", w.Code, w.Body.String())
	}
}

func TestTaskResultRejectsMissingRequiredFields(t *testing.T) {
	gin.SetMode(gin.TestMode)

	router := gin.New()
	router.Use(func(c *gin.Context) {
		c.Set("client_uuid", "client-001")
		c.Next()
	})
	router.POST("/api/clients/task/result", TaskResult)

	cases := []struct {
		name string
		body map[string]interface{}
	}{
		{
			name: "missing task_id",
			body: map[string]interface{}{
				"result":      "output",
				"exit_code":   0,
				"finished_at": time.Now().Format(time.RFC3339),
			},
		},
		{
			name: "missing result",
			body: map[string]interface{}{
				"task_id":     "task-001",
				"exit_code":   0,
				"finished_at": time.Now().Format(time.RFC3339),
			},
		},
		{
			name: "missing finished_at",
			body: map[string]interface{}{
				"task_id":   "task-001",
				"result":    "output",
				"exit_code": 0,
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			payload, _ := json.Marshal(tc.body)
			req, _ := http.NewRequest("POST", "/api/clients/task/result", bytes.NewReader(payload))
			req.Header.Set("Content-Type", "application/json")
			w := httptest.NewRecorder()
			router.ServeHTTP(w, req)

			if w.Code == http.StatusOK {
				t.Fatalf("expected non-200 for invalid request, got %d", w.Code)
			}
		})
	}
}
