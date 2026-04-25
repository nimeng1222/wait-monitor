package admin

import (
	"bytes"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/wait/wait/database/models"
	"github.com/wait/wait/database/tasks"
)

type fakeExecWriter struct {
	writes [][]byte
	err    error
}

func (f *fakeExecWriter) WriteMessage(_ int, data []byte) error {
	if f.err != nil {
		return f.err
	}
	f.writes = append(f.writes, append([]byte(nil), data...))
	return nil
}

func TestNormalizeExecRequestTrimsDeduplicatesAndValidates(t *testing.T) {
	actionSpec, clients, err := normalizeExecRequest("  system_info \n", []string{" client-a ", "", "client-b", "client-a"})
	if err != nil {
		t.Fatalf("expected request to be valid, got %v", err)
	}
	if actionSpec.Action != execActionSystemInfo {
		t.Fatalf("expected normalized action, got %#v", actionSpec)
	}
	if len(clients) != 2 || clients[0] != "client-a" || clients[1] != "client-b" {
		t.Fatalf("unexpected normalized clients: %#v", clients)
	}
}

func TestNormalizeExecRequestRejectsInvalidInput(t *testing.T) {
	if _, _, err := normalizeExecRequest("   ", []string{"client-a"}); err == nil {
		t.Fatal("expected empty action to be rejected")
	}
	if _, _, err := normalizeExecRequest("system_info", []string{" ", ""}); err == nil {
		t.Fatal("expected empty client list to be rejected")
	}
	if _, _, err := normalizeExecRequest(strings.Repeat("a", maxExecActionBytes+1), []string{"client-a"}); err == nil {
		t.Fatal("expected oversized action to be rejected")
	}
	if _, _, err := normalizeExecRequest("rm -rf /", []string{"client-a"}); err == nil {
		t.Fatal("expected unsupported action to be rejected")
	}
	if _, _, err := normalizeExecRequest(execActionUninstallAgent, []string{"client-a"}); err == nil {
		t.Fatal("expected uninstall action to be rejected from generic exec endpoint")
	}
}

func TestExecSupportsPartialDispatchAndAuditsRequest(t *testing.T) {
	gin.SetMode(gin.TestMode)

	originalCreateTask := execCreateTask
	originalSaveResult := execSaveResult
	originalGenerateID := execGenerateID
	originalAudit := execAudit
	originalNow := execNow
	originalAllowed := execAllowed
	originalConnectedClients := execConnectedClients
	defer func() {
		execCreateTask = originalCreateTask
		execSaveResult = originalSaveResult
		execGenerateID = originalGenerateID
		execAudit = originalAudit
		execNow = originalNow
		execAllowed = originalAllowed
		execConnectedClients = originalConnectedClients
	}()

	var createdTask struct {
		id          string
		clients     []string
		command     string
		reason      string
		riskLevel   string
		requestedBy string
		requestIP   string
	}
	var savedResults []struct {
		taskID   string
		clientID string
		result   string
		exitCode int
	}
	var auditMessage string

	okWriter := &fakeExecWriter{}
	failingWriter := &fakeExecWriter{err: errors.New("socket closed")}

	execAllowed = func() (bool, error) { return true, nil }
	execGenerateID = func() string { return "task-123" }
	execNow = func() time.Time { return time.Date(2026, 4, 18, 18, 0, 0, 0, time.UTC) }
	execConnectedClients = func() map[string]execMessageWriter {
		return map[string]execMessageWriter{
			"client-online": okWriter,
			"client-fail":   failingWriter,
		}
	}
	execCreateTask = func(taskID string, clients []string, command string, opts tasks.CreateTaskOptions) error {
		createdTask.id = taskID
		createdTask.clients = append([]string(nil), clients...)
		createdTask.command = command
		createdTask.reason = opts.Reason
		createdTask.riskLevel = opts.RiskLevel
		createdTask.requestedBy = opts.RequestedBy
		createdTask.requestIP = opts.RequestIP
		return nil
	}
	execSaveResult = func(taskID, clientID, result string, exitCode int, _ models.LocalTime) error {
		savedResults = append(savedResults, struct {
			taskID   string
			clientID string
			result   string
			exitCode int
		}{
			taskID:   taskID,
			clientID: clientID,
			result:   result,
			exitCode: exitCode,
		})
		return nil
	}
	execAudit = func(_ string, _ string, message string, _ string) {
		auditMessage = message
	}

	router := gin.New()
	router.Use(func(c *gin.Context) {
		c.Set("uuid", "admin-1")
		c.Next()
	})
	router.POST("/exec", Exec)

	body, _ := json.Marshal(map[string]interface{}{
		"action":  "  system_info  ",
		"clients": []string{" client-online ", "client-fail", "client-offline", "client-online"},
	})
	req, _ := http.NewRequest(http.MethodPost, "/exec", bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.RemoteAddr = "192.0.2.1:12345"
	w := httptest.NewRecorder()
	router.ServeHTTP(w, req)

	if w.Code != http.StatusOK {
		t.Fatalf("expected 200 response, got %d: %s", w.Code, w.Body.String())
	}

	if createdTask.id != "task-123" {
		t.Fatalf("expected created task id to be captured, got %#v", createdTask)
	}
	if createdTask.command != execActionSystemInfo {
		t.Fatalf("expected action to be stored, got %q", createdTask.command)
	}
	if createdTask.riskLevel != execRiskLevelNormal {
		t.Fatalf("expected normal risk level, got %#v", createdTask)
	}
	if len(createdTask.clients) != 3 {
		t.Fatalf("expected deduplicated clients to be stored, got %#v", createdTask.clients)
	}

	if len(okWriter.writes) != 1 {
		t.Fatalf("expected successful client to receive one payload, got %d", len(okWriter.writes))
	}
	if !bytes.Contains(okWriter.writes[0], []byte(`"action":"system_info"`)) {
		t.Fatalf("expected structured exec payload, got %s", string(okWriter.writes[0]))
	}
	if len(savedResults) != 2 {
		t.Fatalf("expected failure results for failed and offline clients, got %#v", savedResults)
	}
	if !strings.Contains(savedResults[0].result, "Dispatch failed: socket closed") && !strings.Contains(savedResults[1].result, "Dispatch failed: socket closed") {
		t.Fatalf("expected failed dispatch to be recorded, got %#v", savedResults)
	}
	if !strings.Contains(auditMessage, "task_id=task-123") || !strings.Contains(auditMessage, "offline=1") || !strings.Contains(auditMessage, "failed=1") {
		t.Fatalf("unexpected audit message: %q", auditMessage)
	}

	var response struct {
		Status string                 `json:"status"`
		Data   map[string]interface{} `json:"data"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &response); err != nil {
		t.Fatalf("failed to parse response: %v", err)
	}
	if response.Status != "success" {
		t.Fatalf("expected success response, got %#v", response)
	}
	if taskID, _ := response.Data["task_id"].(string); taskID != "task-123" {
		t.Fatalf("expected response task_id, got %#v", response.Data)
	}
	if action, _ := response.Data["action"].(string); action != execActionSystemInfo {
		t.Fatalf("expected response action, got %#v", response.Data)
	}
}

func TestExecReturnsUnauthorizedWhenRequesterUUIDMissing(t *testing.T) {
	gin.SetMode(gin.TestMode)

	originalAllowed := execAllowed
	originalAudit := execAudit
	defer func() {
		execAllowed = originalAllowed
		execAudit = originalAudit
	}()

	execAllowed = func() (bool, error) { return true, nil }
	auditCalled := false
	auditMessage := ""
	execAudit = func(_ string, _ string, message string, _ string) {
		auditCalled = true
		auditMessage = message
	}

	router := gin.New()
	router.POST("/exec", Exec)

	body, _ := json.Marshal(map[string]interface{}{
		"action":  "system_info",
		"clients": []string{"client-online"},
	})
	req, _ := http.NewRequest(http.MethodPost, "/exec", bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	router.ServeHTTP(w, req)

	if w.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 when requester uuid missing, got %d: %s", w.Code, w.Body.String())
	}
	if !auditCalled {
		t.Fatal("expected unauthorized exec request to be audited")
	}
	if !strings.Contains(auditMessage, "missing requester identity") {
		t.Fatalf("unexpected audit message: %q", auditMessage)
	}
}

func TestDispatchExecTaskReturnsErrorWhenAllOnlineDispatchesFail(t *testing.T) {
	originalCreateTask := execCreateTask
	originalSaveResult := execSaveResult
	originalGenerateID := execGenerateID
	originalAudit := execAudit
	originalNow := execNow
	originalConnectedClients := execConnectedClients
	defer func() {
		execCreateTask = originalCreateTask
		execSaveResult = originalSaveResult
		execGenerateID = originalGenerateID
		execAudit = originalAudit
		execNow = originalNow
		execConnectedClients = originalConnectedClients
	}()

	var createdTaskID string
	var savedResults []string
	var auditMessage string

	execGenerateID = func() string { return "task-failed-dispatch" }
	execNow = func() time.Time { return time.Date(2026, 4, 19, 0, 15, 0, 0, time.UTC) }
	execConnectedClients = func() map[string]execMessageWriter {
		return map[string]execMessageWriter{
			"client-fail": &fakeExecWriter{err: errors.New("socket closed")},
		}
	}
	execCreateTask = func(taskID string, clients []string, command string, opts tasks.CreateTaskOptions) error {
		createdTaskID = taskID
		return nil
	}
	execSaveResult = func(taskID, clientID, result string, _ int, _ models.LocalTime) error {
		savedResults = append(savedResults, clientID+":"+result)
		return nil
	}
	execAudit = func(_ string, _ string, message string, _ string) {
		auditMessage = message
	}

	result, err := dispatchExecTask(execDispatchRequest{
		Command:       execActionSystemInfo,
		Payload:       execTaskPayload{Action: execActionSystemInfo},
		Clients:       []string{"client-fail", "client-offline"},
		Reason:        "testing failure path",
		RiskLevel:     execRiskLevelNormal,
		RequesterUUID: "admin-1",
		RequestIP:     "192.0.2.10",
	})
	if !errors.Is(err, errNoSuccessfulExecDispatches) {
		t.Fatalf("expected all-failed dispatch error, got result=%#v err=%v", result, err)
	}
	if result != nil {
		t.Fatalf("expected no dispatch result on total failure, got %#v", result)
	}
	if createdTaskID != "task-failed-dispatch" {
		t.Fatalf("expected task to be created before failure accounting, got %q", createdTaskID)
	}
	if len(savedResults) != 2 {
		t.Fatalf("expected both failed and offline results to be recorded, got %#v", savedResults)
	}
	if !strings.Contains(strings.Join(savedResults, "\n"), "client-fail:Dispatch failed: socket closed") {
		t.Fatalf("expected failed websocket dispatch to be recorded, got %#v", savedResults)
	}
	if !strings.Contains(strings.Join(savedResults, "\n"), "client-offline:Client offline!") {
		t.Fatalf("expected offline client to be recorded, got %#v", savedResults)
	}
	if !strings.Contains(auditMessage, "dispatched=0") || !strings.Contains(auditMessage, "failed=1") || !strings.Contains(auditMessage, "offline=1") {
		t.Fatalf("unexpected audit message for failed dispatch: %q", auditMessage)
	}
}

func TestExecReturnsForbiddenWhenDisabled(t *testing.T) {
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
	router.POST("/exec", Exec)

	body, _ := json.Marshal(map[string]interface{}{
		"action":  "system_info",
		"clients": []string{"client-online"},
	})
	req, _ := http.NewRequest(http.MethodPost, "/exec", bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	router.ServeHTTP(w, req)

	if w.Code != http.StatusForbidden {
		t.Fatalf("expected 403 response when remote exec is disabled, got %d: %s", w.Code, w.Body.String())
	}
}
