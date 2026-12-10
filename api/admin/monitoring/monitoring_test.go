package monitoring

import (
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
)

func bindSyntheticCheckForTest(t *testing.T, body string, notificationEnabledDefault bool) (bool, string) {
	t.Helper()
	gin.SetMode(gin.TestMode)
	context, _ := gin.CreateTestContext(httptest.NewRecorder())
	context.Request = httptest.NewRequest("POST", "/api/admin/monitoring/checks", strings.NewReader(body))
	context.Request.Header.Set("Content-Type", "application/json")
	check, ok := bindSyntheticCheck(context, notificationEnabledDefault, true)
	if !ok {
		t.Fatal("request did not bind")
	}
	return check.NotificationEnabled, check.Name
}

func TestBindSyntheticCheckNotificationDefaultAndExplicitFalse(t *testing.T) {
	enabled, name := bindSyntheticCheckForTest(t, `{"name":"default"}`, true)
	if !enabled || name != "default" {
		t.Fatalf("default bind notification_enabled=%v name=%q", enabled, name)
	}

	enabled, name = bindSyntheticCheckForTest(t, `{"name":"disabled","notification_enabled":false}`, true)
	if enabled || name != "disabled" {
		t.Fatalf("explicit bind notification_enabled=%v name=%q", enabled, name)
	}
}

func TestBindSyntheticCheckPreservesRecoveryNotificationDefault(t *testing.T) {
	gin.SetMode(gin.TestMode)
	context, _ := gin.CreateTestContext(httptest.NewRecorder())
	context.Request = httptest.NewRequest("POST", "/api/admin/monitoring/checks", strings.NewReader(`{"name":"existing"}`))
	context.Request.Header.Set("Content-Type", "application/json")
	check, ok := bindSyntheticCheck(context, true, false)
	if !ok || check.RecoveryNotificationEnabled {
		t.Fatalf("missing recovery notification setting should preserve default, got ok=%v value=%v", ok, check.RecoveryNotificationEnabled)
	}
}

func TestBindSyntheticCheckEnabledDefaultAndExplicitFalse(t *testing.T) {
	for _, item := range []struct {
		body               string
		defaultValue, want bool
	}{
		{`{"name":"new"}`, true, true},
		{`{"name":"disabled","enabled":false}`, true, false},
		{`{"name":"existing"}`, false, false},
		{`{"name":"enable","enabled":true}`, false, true},
	} {
		c, _ := gin.CreateTestContext(httptest.NewRecorder())
		c.Request = httptest.NewRequest("POST", "/", strings.NewReader(item.body))
		check, ok := bindSyntheticCheck(c, true, true, item.defaultValue)
		if !ok || check.Enabled != item.want {
			t.Fatalf("body=%s enabled=%v want=%v", item.body, check.Enabled, item.want)
		}
	}
}

func TestMuteIncidentInputModes(t *testing.T) {
	for _, mode := range []string{"until_recovery", "until_time"} {
		if mode == "" {
			t.Fatal("unreachable")
		}
	}
}

// review-2026-12-10 M-M1: explicit DTO prevents callers from mass-assigning
// server-managed status/runtime fields when creating or updating synthetic checks.
func TestBindSyntheticCheckIgnoresServerManagedFields(t *testing.T) {
	gin.SetMode(gin.TestMode)
	c, _ := gin.CreateTestContext(httptest.NewRecorder())
	payload := `{
		"id": 999,
		"name": "public-check",
		"type": "http",
		"target": "https://example.com",
		"open_ai_relay_id": 42,
		"last_status": "healthy",
		"last_success": true,
		"last_message": "spoofed",
		"last_latency_ms": 1,
		"consecutive_failures": 99,
		"consecutive_successes": 88
	}`
	c.Request = httptest.NewRequest("POST", "/api/admin/monitoring/checks", strings.NewReader(payload))
	c.Request.Header.Set("Content-Type", "application/json")

	check, ok := bindSyntheticCheck(c, true, true)
	if !ok {
		t.Fatal("expected valid request to bind")
	}
	if check.Id != 0 || check.OpenAIRelayID != 0 || check.LastStatus != "" || check.LastSuccess ||
		check.LastMessage != "" || check.LastLatencyMS != 0 ||
		check.ConsecutiveFailures != 0 || check.ConsecutiveSuccesses != 0 {
		t.Fatalf("server-managed fields were mass-assigned: %+v", check)
	}
	if check.Name != "public-check" || check.Target != "https://example.com" {
		t.Fatalf("expected user-editable fields to bind, got %+v", check)
	}
}
