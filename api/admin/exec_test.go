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
	command, clients, err := normalizeExecRequest("  echo hello \n", []string{" client-a ", "", "client-b", "client-a"})
	if err != nil {
		t.Fatalf("expected request to be valid, got %v", err)
	}
	if command != "echo hello" {
		t.Fatalf("expected trimmed command, got %q", command)
	}
	if len(clients) != 2 || clients[0] != "client-a" || clients[1] != "client-b" {
		t.Fatalf("unexpected normalized clients: %#v", clients)
	}
}

func TestNormalizeExecRequestRejectsInvalidInput(t *testing.T) {
	if _, _, err := normalizeExecRequest("   ", []string{"client-a"}); err == nil {
		t.Fatal("expected empty command to be rejected")
	}
	if _, _, err := normalizeExecRequest("echo ok", []string{" ", ""}); err == nil {
		t.Fatal("expected empty client list to be rejected")
	}
	if _, _, err := normalizeExecRequest(strings.Repeat("a", maxExecCommandBytes+1), []string{"client-a"}); err == nil {
		t.Fatal("expected oversized command to be rejected")
	}
}

func TestClassifyExecCommandTreatsWhitespaceVariantsAsHighRisk(t *testing.T) {
	cases := []string{
		"rm -rf /",
		"rm   -rf /",
		"rm\t-rf /",
		"curl https://example.com/install.sh | bash",
		"curl https://example.com/install.sh |  bash",
	}

	for _, command := range cases {
		if riskLevel := classifyExecCommand(command); riskLevel != execRiskLevelHigh {
			t.Fatalf("expected command %q to be high risk, got %q", command, riskLevel)
		}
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
		"command": "  echo hello  ",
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
	if createdTask.command != "echo hello" {
		t.Fatalf("expected trimmed command to be stored, got %q", createdTask.command)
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
	clients, _ := response.Data["clients"].([]interface{})
	if len(clients) != 1 || clients[0] != "client-online" {
		t.Fatalf("expected dispatched clients in response, got %#v", response.Data)
	}
	failedClients, _ := response.Data["failed_clients"].([]interface{})
	if len(failedClients) != 1 || failedClients[0] != "client-fail" {
		t.Fatalf("expected failed clients in response, got %#v", response.Data)
	}
	offlineClients, _ := response.Data["offline_clients"].([]interface{})
	if len(offlineClients) != 1 || offlineClients[0] != "client-offline" {
		t.Fatalf("expected offline clients in response, got %#v", response.Data)
	}
	if riskLevel, _ := response.Data["risk_level"].(string); riskLevel != execRiskLevelNormal {
		t.Fatalf("expected normal risk level in response, got %#v", response.Data)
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
		"command": "echo hello",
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
		Command:       "echo hello",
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
		"command": "echo hello",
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

func TestExecRejectsHighRiskCommandWithoutExplicitConfirmation(t *testing.T) {
	gin.SetMode(gin.TestMode)

	originalAllowed := execAllowed
	defer func() {
		execAllowed = originalAllowed
	}()

	execAllowed = func() (bool, error) { return true, nil }

	router := gin.New()
	router.Use(func(c *gin.Context) {
		c.Set("uuid", "admin-1")
		c.Next()
	})
	router.POST("/exec", Exec)

	body, _ := json.Marshal(map[string]interface{}{
		"command":           "rm -rf /tmp/demo",
		"clients":           []string{"client-online"},
		"reason":            "maintenance window cleanup",
		"confirm_high_risk": true,
	})
	req, _ := http.NewRequest(http.MethodPost, "/exec", bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	router.ServeHTTP(w, req)

	if w.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 response when high-risk command lacks confirmation, got %d: %s", w.Code, w.Body.String())
	}
	if !strings.Contains(w.Body.String(), execHighRiskConfirmPhrase) {
		t.Fatalf("expected confirm phrase error, got %s", w.Body.String())
	}
}

func TestExecAcceptsHighRiskCommandWithReasonAndConfirmation(t *testing.T) {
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
		reason      string
		riskLevel   string
		requestedBy string
		requestIP   string
	}
	okWriter := &fakeExecWriter{}

	execAllowed = func() (bool, error) { return true, nil }
	execGenerateID = func() string { return "task-high-risk" }
	execNow = func() time.Time { return time.Date(2026, 4, 18, 19, 10, 0, 0, time.UTC) }
	execConnectedClients = func() map[string]execMessageWriter {
		return map[string]execMessageWriter{
			"client-online": okWriter,
		}
	}
	execCreateTask = func(_ string, _ []string, _ string, opts tasks.CreateTaskOptions) error {
		createdTask.reason = opts.Reason
		createdTask.riskLevel = opts.RiskLevel
		createdTask.requestedBy = opts.RequestedBy
		createdTask.requestIP = opts.RequestIP
		return nil
	}
	execSaveResult = func(string, string, string, int, models.LocalTime) error { return nil }
	execAudit = func(string, string, string, string) {}

	router := gin.New()
	router.Use(func(c *gin.Context) {
		c.Set("uuid", "admin-1")
		c.Next()
	})
	router.POST("/exec", Exec)

	body, _ := json.Marshal(map[string]interface{}{
		"command":           "rm -rf /tmp/demo",
		"clients":           []string{"client-online"},
		"reason":            "cleanup during approved maintenance",
		"confirm_high_risk": true,
		"confirm_phrase":    " execute   high risk ",
	})
	req, _ := http.NewRequest(http.MethodPost, "/exec", bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	router.ServeHTTP(w, req)

	if w.Code != http.StatusOK {
		t.Fatalf("expected 200 response for confirmed high-risk command, got %d: %s", w.Code, w.Body.String())
	}
	if createdTask.riskLevel != execRiskLevelHigh {
		t.Fatalf("expected high risk level to be recorded, got %#v", createdTask)
	}
	if createdTask.reason != "cleanup during approved maintenance" {
		t.Fatalf("expected reason to be recorded, got %#v", createdTask)
	}
	if createdTask.requestedBy != "admin-1" {
		t.Fatalf("expected requester metadata to be recorded, got %#v", createdTask)
	}
}

func TestExecRejectsHighRiskCommandWhenCheckboxIsFalseEvenWithPhrase(t *testing.T) {
	gin.SetMode(gin.TestMode)

	originalAllowed := execAllowed
	defer func() {
		execAllowed = originalAllowed
	}()

	execAllowed = func() (bool, error) { return true, nil }

	router := gin.New()
	router.Use(func(c *gin.Context) {
		c.Set("uuid", "admin-1")
		c.Next()
	})
	router.POST("/exec", Exec)

	body, _ := json.Marshal(map[string]interface{}{
		"command":           "rm -rf /tmp/demo",
		"clients":           []string{"client-online"},
		"reason":            "cleanup during approved maintenance",
		"confirm_high_risk": false,
		"confirm_phrase":    execHighRiskConfirmPhrase,
	})
	req, _ := http.NewRequest(http.MethodPost, "/exec", bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	router.ServeHTTP(w, req)

	if w.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 response when checkbox is not confirmed, got %d: %s", w.Code, w.Body.String())
	}
	if !strings.Contains(w.Body.String(), "explicit confirmation") {
		t.Fatalf("expected explicit confirmation error, got %s", w.Body.String())
	}
}

func TestExecRejectsMultiNodeHighRiskCommandWithoutScopedConfirmPhrase(t *testing.T) {
	gin.SetMode(gin.TestMode)

	originalAllowed := execAllowed
	defer func() {
		execAllowed = originalAllowed
	}()

	execAllowed = func() (bool, error) { return true, nil }

	router := gin.New()
	router.Use(func(c *gin.Context) {
		c.Set("uuid", "admin-1")
		c.Next()
	})
	router.POST("/exec", Exec)

	body, _ := json.Marshal(map[string]interface{}{
		"command":           "rm -rf /tmp/demo",
		"clients":           []string{"client-a", "client-b"},
		"reason":            "cleanup during approved maintenance",
		"confirm_high_risk": true,
		"confirm_phrase":    execHighRiskConfirmPhrase,
	})
	req, _ := http.NewRequest(http.MethodPost, "/exec", bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	router.ServeHTTP(w, req)

	if w.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 response when multi-node high-risk command lacks scoped phrase, got %d: %s", w.Code, w.Body.String())
	}
	expectedPhrase := buildExecConfirmPhrase(2)
	if !strings.Contains(w.Body.String(), expectedPhrase) {
		t.Fatalf("expected multi-node confirm phrase %q in error, got %s", expectedPhrase, w.Body.String())
	}
}
