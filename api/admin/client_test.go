package admin

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/wait/wait/database/models"
	"github.com/wait/wait/database/tasks"
)

func TestEditClientRejectsUnsupportedFields(t *testing.T) {
	gin.SetMode(gin.TestMode)

	router := gin.New()
	router.POST("/api/admin/client/:uuid/edit", func(c *gin.Context) {
		c.Set("uuid", "admin-1")
		EditClient(c)
	})

	payload := map[string]any{
		"name":  "renamed-client",
		"token": "forbidden-token-update",
	}
	body, _ := json.Marshal(payload)
	req, _ := http.NewRequest(http.MethodPost, "/api/admin/client/client-1/edit", bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	router.ServeHTTP(w, req)

	if w.Code != http.StatusBadRequest {
		t.Fatalf("expected unsupported client field to be rejected, got %d: %s", w.Code, w.Body.String())
	}
}

func TestListClientsOmitsTokenFromResponse(t *testing.T) {
	gin.SetMode(gin.TestMode)

	originalListClients := adminListClientBasicInfo
	defer func() {
		adminListClientBasicInfo = originalListClients
	}()

	adminListClientBasicInfo = func(limit, offset int, keyword string) ([]models.Client, int64, int64, error) {
		if limit != defaultClientListLimit || offset != 0 || keyword != "" {
			t.Fatalf("unexpected pagination query: limit=%d offset=%d keyword=%q", limit, offset, keyword)
		}
		return []models.Client{
			{
				UUID:  "client-1",
				Token: "secret-token",
				Name:  "demo-node",
			},
		}, 1, 1, nil
	}

	router := gin.New()
	router.GET("/clients", ListClients)

	req, _ := http.NewRequest(http.MethodGet, "/clients", nil)
	w := httptest.NewRecorder()
	router.ServeHTTP(w, req)

	if w.Code != http.StatusOK {
		t.Fatalf("expected 200 response, got %d: %s", w.Code, w.Body.String())
	}
	if strings.Contains(w.Body.String(), "secret-token") || strings.Contains(w.Body.String(), "\"token\"") {
		t.Fatalf("expected client list response to omit token, got %s", w.Body.String())
	}
	if total := w.Header().Get("X-Total-Count"); total != "1" {
		t.Fatalf("expected X-Total-Count header, got %q", total)
	}
	if total := w.Header().Get("X-Total-Unfiltered-Count"); total != "1" {
		t.Fatalf("expected X-Total-Unfiltered-Count header, got %q", total)
	}
}

func TestListClientsAppliesPaginationHeadersAndKeyword(t *testing.T) {
	gin.SetMode(gin.TestMode)

	originalListClients := adminListClientBasicInfo
	defer func() {
		adminListClientBasicInfo = originalListClients
	}()

	adminListClientBasicInfo = func(limit, offset int, keyword string) ([]models.Client, int64, int64, error) {
		if limit != 50 {
			t.Fatalf("expected capped limit 50, got %d", limit)
		}
		if offset != 100 {
			t.Fatalf("expected offset 100, got %d", offset)
		}
		if keyword != "node-a" {
			t.Fatalf("expected keyword to be forwarded, got %q", keyword)
		}
		return []models.Client{
			{UUID: "client-101", Name: "node-a-101"},
			{UUID: "client-102", Name: "node-a-102"},
		}, 275, 402, nil
	}

	router := gin.New()
	router.GET("/clients", ListClients)

	req, _ := http.NewRequest(http.MethodGet, "/clients?page=3&limit=50&keyword=node-a", nil)
	w := httptest.NewRecorder()
	router.ServeHTTP(w, req)

	if w.Code != http.StatusOK {
		t.Fatalf("expected 200 response, got %d: %s", w.Code, w.Body.String())
	}
	if got := w.Header().Get("X-Page"); got != "3" {
		t.Fatalf("expected X-Page header to be 3, got %q", got)
	}
	if got := w.Header().Get("X-Limit"); got != "50" {
		t.Fatalf("expected X-Limit header to be 50, got %q", got)
	}
	if got := w.Header().Get("X-Total-Count"); got != "275" {
		t.Fatalf("expected X-Total-Count header to be 275, got %q", got)
	}
	if got := w.Header().Get("X-Total-Unfiltered-Count"); got != "402" {
		t.Fatalf("expected X-Total-Unfiltered-Count header to be 402, got %q", got)
	}
}

func TestForceRemoveRequiresRemoteExecToBeEnabled(t *testing.T) {
	gin.SetMode(gin.TestMode)

	originalAllowed := execAllowed
	defer func() {
		execAllowed = originalAllowed
	}()

	execAllowed = func() (bool, error) { return false, nil }

	router := gin.New()
	router.Use(func(c *gin.Context) {
		c.Set("uuid", "admin-1")
		c.Next()
	})
	router.POST("/force-remove/:uuid", ForceRemoveClient)

	body, _ := json.Marshal(map[string]string{
		"reason":         "approved uninstall request",
		"confirm_phrase": execHighRiskConfirmPhrase,
	})
	req, _ := http.NewRequest(http.MethodPost, "/force-remove/client-1", bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	router.ServeHTTP(w, req)

	if w.Code != http.StatusForbidden {
		t.Fatalf("expected 403 response when remote exec is disabled, got %d: %s", w.Code, w.Body.String())
	}
}

func TestForceRemoveCreatesExecTaskAfterHighRiskConfirmation(t *testing.T) {
	gin.SetMode(gin.TestMode)

	originalAllowed := execAllowed
	originalGetClientByUUID := adminGetClientByUUID
	originalCreateTask := execCreateTask
	originalSaveResult := execSaveResult
	originalGenerateID := execGenerateID
	originalAudit := execAudit
	originalNow := execNow
	originalConnectedClients := execConnectedClients
	defer func() {
		execAllowed = originalAllowed
		adminGetClientByUUID = originalGetClientByUUID
		execCreateTask = originalCreateTask
		execSaveResult = originalSaveResult
		execGenerateID = originalGenerateID
		execAudit = originalAudit
		execNow = originalNow
		execConnectedClients = originalConnectedClients
	}()

	var createdTask struct {
		taskID      string
		clients     []string
		command     string
		reason      string
		riskLevel   string
		requestedBy string
	}
	var auditMessage string
	okWriter := &fakeExecWriter{}

	execAllowed = func() (bool, error) { return true, nil }
	adminGetClientByUUID = func(uuid string) (models.Client, error) {
		return models.Client{UUID: uuid, OS: "Ubuntu 24.04"}, nil
	}
	execGenerateID = func() string { return "task-uninstall-1" }
	execNow = func() time.Time { return time.Date(2026, 4, 18, 21, 0, 0, 0, time.UTC) }
	execConnectedClients = func() map[string]execMessageWriter {
		return map[string]execMessageWriter{
			"client-1": okWriter,
		}
	}
	execCreateTask = func(taskID string, clients []string, command string, opts tasks.CreateTaskOptions) error {
		createdTask.taskID = taskID
		createdTask.clients = append([]string(nil), clients...)
		createdTask.command = command
		createdTask.reason = opts.Reason
		createdTask.riskLevel = opts.RiskLevel
		createdTask.requestedBy = opts.RequestedBy
		return nil
	}
	execSaveResult = func(string, string, string, int, models.LocalTime) error { return nil }
	execAudit = func(_ string, _ string, message string, _ string) {
		auditMessage = message
	}

	router := gin.New()
	router.Use(func(c *gin.Context) {
		c.Set("uuid", "admin-1")
		c.Next()
	})
	router.POST("/force-remove/:uuid", ForceRemoveClient)

	body, _ := json.Marshal(map[string]string{
		"reason":         "approved uninstall request",
		"confirm_phrase": " execute  high   risk ",
	})
	req, _ := http.NewRequest(http.MethodPost, "/force-remove/client-1", bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	router.ServeHTTP(w, req)

	if w.Code != http.StatusOK {
		t.Fatalf("expected 200 response for confirmed uninstall, got %d: %s", w.Code, w.Body.String())
	}
	if createdTask.taskID != "task-uninstall-1" {
		t.Fatalf("expected uninstall task to be created, got %#v", createdTask)
	}
	if createdTask.riskLevel != execRiskLevelHigh {
		t.Fatalf("expected uninstall task to be forced high risk, got %#v", createdTask)
	}
	if createdTask.reason != "approved uninstall request" {
		t.Fatalf("expected uninstall reason to be stored, got %#v", createdTask)
	}
	if len(okWriter.writes) != 1 {
		t.Fatalf("expected uninstall payload to be dispatched once, got %d", len(okWriter.writes))
	}
	if createdTask.command != execActionUninstallAgent {
		t.Fatalf("expected uninstall action to be dispatched, got %q", createdTask.command)
	}
	if !strings.Contains(auditMessage, "task_id=task-uninstall-1") {
		t.Fatalf("expected uninstall to emit exec audit message, got %q", auditMessage)
	}
}

// TestRemoveClientAbortsBeforeDeleteWhenUnauthorized 验证：当请求上下文中缺少
// 请求者身份时，RemoveClient 必须在调用 adminDeleteClient 之前就返回 401，
// 不得先删除数据再校验身份（plan-1.3）。
func TestRemoveClientAbortsBeforeDeleteWhenUnauthorized(t *testing.T) {
	gin.SetMode(gin.TestMode)

	originalDelete := adminDeleteClient
	defer func() { adminDeleteClient = originalDelete }()

	deleteCalled := false
	adminDeleteClient = func(uuid string) error {
		deleteCalled = true
		return nil
	}

	router := gin.New()
	// 故意不设置 "uuid"，模拟缺少请求者上下文（未授权）。
	router.POST("/remove/:uuid", RemoveClient)

	req, _ := http.NewRequest(http.MethodPost, "/remove/client-1", nil)
	w := httptest.NewRecorder()
	router.ServeHTTP(w, req)

	if w.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 for unauthorized remove, got %d: %s", w.Code, w.Body.String())
	}
	if deleteCalled {
		t.Fatalf("expected adminDeleteClient NOT to be called when requester is missing, but it was")
	}
}

// TestRemoveClientDeletesOnAuthorizedRequest 验证：授权请求下删除流程正常执行。
func TestRemoveClientDeletesOnAuthorizedRequest(t *testing.T) {
	gin.SetMode(gin.TestMode)

	originalDelete := adminDeleteClient
	defer func() { adminDeleteClient = originalDelete }()

	deletedUUID := ""
	adminDeleteClient = func(uuid string) error {
		deletedUUID = uuid
		return nil
	}

	router := gin.New()
	router.Use(func(c *gin.Context) {
		c.Set("uuid", "admin-1")
		c.Next()
	})
	router.POST("/remove/:uuid", RemoveClient)

	req, _ := http.NewRequest(http.MethodPost, "/remove/client-42", nil)
	w := httptest.NewRecorder()
	router.ServeHTTP(w, req)

	if w.Code != http.StatusOK {
		t.Fatalf("expected 200 for authorized remove, got %d: %s", w.Code, w.Body.String())
	}
	if deletedUUID != "client-42" {
		t.Fatalf("expected client-42 to be deleted, got %q", deletedUUID)
	}
}
