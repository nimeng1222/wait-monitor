package synthetic

import (
	"context"
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/wait/wait/database/models"
	dmonitoring "github.com/wait/wait/database/monitoring"
)

type roundTripFunc func(*http.Request) (*http.Response, error)

func (fn roundTripFunc) RoundTrip(request *http.Request) (*http.Response, error) {
	return fn(request)
}

func TestNormalizeAndValidateRejectsUnsafeOrInvalidConfiguration(t *testing.T) {
	cases := []models.SyntheticCheck{
		{Name: "bad", Type: "http", Target: "file:///etc/passwd", IntervalSeconds: 60, TimeoutSeconds: 10, FailureThreshold: 1, RecoveryThreshold: 1},
		{Name: "bad", Type: "openai", Target: "http://relay.example/v1/chat/completions", Model: "gpt-test", OpenAIRelayID: 1, LatencyThresholdMS: 1000, IntervalSeconds: 60, TimeoutSeconds: 10, FailureThreshold: 1, RecoveryThreshold: 1},
		{Name: "bad", Type: "tcp", Target: "example.com", IntervalSeconds: 60, TimeoutSeconds: 10, FailureThreshold: 1, RecoveryThreshold: 1},
		{Name: "bad", Type: "dns", Target: "https://example.com", IntervalSeconds: 60, TimeoutSeconds: 10, FailureThreshold: 1, RecoveryThreshold: 1},
	}
	for _, check := range cases {
		check := check
		if err := NormalizeAndValidate(&check); err == nil {
			t.Fatalf("expected invalid check to fail: %#v", check)
		}
	}
}

func TestDeliverNotificationConfirmsOnlyAfterSenderSuccess(t *testing.T) {
	originalSend := sendNotification
	originalConfirm := confirmNotification
	t.Cleanup(func() {
		sendNotification = originalSend
		confirmNotification = originalConfirm
		notificationDeliveries.Delete("synthetic:test:alert:1")
		deliveredUnconfirmed.Delete("synthetic:test:alert:1")
	})

	notification := dmonitoring.Notification{
		IncidentID: 1,
		CheckID:    2,
		Kind:       dmonitoring.NotificationKindAlert,
		Sequence:   1,
		DedupeKey:  "synthetic:test:alert:1",
		Title:      "check unavailable",
		Message:    "timeout",
	}
	sendCalls := 0
	confirmCalls := 0
	sendNotification = func(_, _ string) error {
		sendCalls++
		if sendCalls == 1 {
			return errors.New("provider unavailable")
		}
		return nil
	}
	confirmNotification = func(got dmonitoring.Notification, _ time.Time) error {
		confirmCalls++
		if got.DedupeKey != notification.DedupeKey {
			t.Fatalf("notification=%#v", got)
		}
		if got.Message != notification.Message {
			t.Fatalf("confirmed message %q, want delivered message %q", got.Message, notification.Message)
		}
		if confirmCalls == 1 {
			return errors.New("database temporarily unavailable")
		}
		return nil
	}

	if err := deliverNotification(notification); err == nil {
		t.Fatal("expected the failed sender attempt to remain unconfirmed")
	}
	if confirmCalls != 0 {
		t.Fatalf("confirm calls after sender failure = %d", confirmCalls)
	}
	err := deliverNotification(notification)
	if err == nil || !strings.Contains(err.Error(), "database temporarily unavailable") {
		t.Fatalf("expected confirmation error, got %v", err)
	}
	if sendCalls != 2 || confirmCalls != 1 {
		t.Fatalf("send calls=%d confirm calls=%d", sendCalls, confirmCalls)
	}
	retry := notification
	retry.Message = "newer probe failure"
	if err := deliverNotification(retry); err != nil {
		t.Fatalf("confirmation retry failed: %v", err)
	}
	if sendCalls != 2 || confirmCalls != 2 {
		t.Fatalf("send calls=%d confirm calls=%d", sendCalls, confirmCalls)
	}
}

func TestProbesRejectLoopbackTargets(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	if err := probeTCP(ctx, "127.0.0.1:80"); err == nil || !strings.Contains(err.Error(), "private/internal") {
		t.Fatalf("TCP loopback error = %v", err)
	}
	check := models.SyntheticCheck{Type: "http", Target: "http://127.0.0.1/", Method: "GET", ExpectedStatus: 200, TimeoutSeconds: 1}
	if err := probeHTTP(ctx, check); err == nil || !strings.Contains(err.Error(), "private/internal") {
		t.Fatalf("HTTP loopback error = %v", err)
	}
}

func TestClassifyOpenAIResponse(t *testing.T) {
	cases := []struct {
		name       string
		statusCode int
		body       string
		wantStatus string
		wantOK     bool
	}{
		{name: "healthy", statusCode: 200, body: `{"choices":[{"message":{"content":"OK"}}]}`, wantStatus: "healthy", wantOK: true},
		{name: "empty choice", statusCode: 200, body: `{"choices":[{}]}`, wantStatus: "invalid_response"},
		{name: "invalid json", statusCode: 200, body: `{`, wantStatus: "invalid_response"},
		{name: "missing choices", statusCode: 200, body: `{}`, wantStatus: "invalid_response"},
		{name: "authentication", statusCode: 401, body: `{"error":{"message":"secret rejected"}}`, wantStatus: "auth_error"},
		{name: "rate limit", statusCode: 429, body: `{}`, wantStatus: "rate_limited"},
		{name: "not found", statusCode: 404, body: `{}`, wantStatus: "model_unavailable"},
		{name: "model rejected", statusCode: 400, body: `{"error":{"code":"model_not_found","message":"unknown model"}}`, wantStatus: "model_unavailable"},
		{name: "bad request", statusCode: 400, body: `{"error":{"message":"invalid input"}}`, wantStatus: "service_error"},
		{name: "server error", statusCode: 503, body: `upstream secret body`, wantStatus: "service_error"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			response := &http.Response{StatusCode: tc.statusCode, Body: io.NopCloser(strings.NewReader(tc.body))}
			result := classifyOpenAIResponse(response)
			if result.Status != tc.wantStatus || result.Success != tc.wantOK || strings.Contains(result.Message, "secret") {
				t.Fatalf("result=%#v want status=%q success=%v", result, tc.wantStatus, tc.wantOK)
			}
		})
	}
}

func TestProbeOpenAISendsMinimalAuthenticatedRequestWithoutLeakingSecret(t *testing.T) {
	originalRelay := getOpenAIRelay
	originalDecrypt := decryptOpenAIAPIKey
	originalClient := newSyntheticHTTPClient
	t.Cleanup(func() {
		getOpenAIRelay = originalRelay
		decryptOpenAIAPIKey = originalDecrypt
		newSyntheticHTTPClient = originalClient
	})
	getOpenAIRelay = func(id uint) (models.OpenAIRelay, error) {
		return models.OpenAIRelay{Id: id, APIKeyCiphertext: "encrypted"}, nil
	}
	decryptOpenAIAPIKey = func(ciphertext string) (string, error) {
		if ciphertext != "encrypted" {
			t.Fatalf("ciphertext=%q", ciphertext)
		}
		return "sk-super-secret", nil
	}
	newSyntheticHTTPClient = func(time.Duration) *http.Client {
		return &http.Client{Transport: roundTripFunc(func(request *http.Request) (*http.Response, error) {
			if request.Header.Get("Authorization") != "Bearer sk-super-secret" || request.Header.Get("Content-Type") != "application/json" {
				t.Fatalf("unexpected headers: %#v", request.Header)
			}
			body, err := io.ReadAll(request.Body)
			if err != nil {
				t.Fatal(err)
			}
			if strings.Contains(string(body), "sk-super-secret") || !strings.Contains(string(body), `"model":"gpt-test"`) {
				t.Fatalf("unexpected request body: %s", body)
			}
			return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(`{"choices":[{"message":{"content":"O"}}]}`)), Header: make(http.Header)}, nil
		})}
	}
	check := models.SyntheticCheck{OpenAIRelayID: 7, Model: "gpt-test", Target: "https://relay.example/v1/chat/completions", TimeoutSeconds: 5}
	result := probeOpenAI(context.Background(), check)
	if !result.Success || result.Status != "healthy" || strings.Contains(result.Message, "sk-super-secret") {
		t.Fatalf("result=%#v", result)
	}
}

func TestProbeOpenAIClassifiesTimeout(t *testing.T) {
	originalRelay := getOpenAIRelay
	originalDecrypt := decryptOpenAIAPIKey
	originalClient := newSyntheticHTTPClient
	t.Cleanup(func() {
		getOpenAIRelay = originalRelay
		decryptOpenAIAPIKey = originalDecrypt
		newSyntheticHTTPClient = originalClient
	})
	getOpenAIRelay = func(id uint) (models.OpenAIRelay, error) {
		return models.OpenAIRelay{Id: id, APIKeyCiphertext: "encrypted"}, nil
	}
	decryptOpenAIAPIKey = func(string) (string, error) { return "secret", nil }
	newSyntheticHTTPClient = func(time.Duration) *http.Client {
		return &http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) { return nil, context.DeadlineExceeded })}
	}
	result := probeOpenAI(context.Background(), models.SyntheticCheck{OpenAIRelayID: 1, Model: "gpt-test", Target: "https://relay.example/v1/chat/completions", TimeoutSeconds: 1})
	if result.Status != "timeout" || result.Success {
		t.Fatalf("result=%#v", result)
	}
}

func TestProbeOpenAIRejectsHTTPBeforeDecryptingAPIKey(t *testing.T) {
	originalDecrypt := decryptOpenAIAPIKey
	t.Cleanup(func() { decryptOpenAIAPIKey = originalDecrypt })
	decryptOpenAIAPIKey = func(string) (string, error) {
		t.Fatal("API key must not be decrypted for an HTTP relay")
		return "", nil
	}
	result := probeOpenAI(context.Background(), models.SyntheticCheck{
		OpenAIRelayID:  1,
		Target:         "http://relay.example/v1/chat/completions",
		TimeoutSeconds: 1,
	})
	if result.Status != "network_error" || result.Success {
		t.Fatalf("result=%#v", result)
	}
}
