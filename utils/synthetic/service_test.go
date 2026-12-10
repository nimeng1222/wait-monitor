package synthetic

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/wait/wait/database/models"
	dmonitoring "github.com/wait/wait/database/monitoring"
	"github.com/wait/wait/utils/messageSender"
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
	sendNotification = func(got dmonitoring.Notification) (messageSender.DeliveryStatus, error) {
		sendCalls++
		if got.DedupeKey != notification.DedupeKey || got.IncidentID != notification.IncidentID || got.CheckID != notification.CheckID {
			t.Fatalf("notification identity lost: %#v", got)
		}
		if sendCalls == 1 {
			return messageSender.DeliverySuppressed, errors.New("provider unavailable")
		}
		return messageSender.DeliveryDelivered, nil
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
	if _, err := probeHTTP(ctx, check); err == nil || !strings.Contains(err.Error(), "private/internal") {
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
	originalClient := newOpenAIHTTPClient
	t.Cleanup(func() {
		getOpenAIRelay = originalRelay
		decryptOpenAIAPIKey = originalDecrypt
		newOpenAIHTTPClient = originalClient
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
	newOpenAIHTTPClient = func(time.Duration) *http.Client {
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
	originalClient := newOpenAIHTTPClient
	t.Cleanup(func() {
		getOpenAIRelay = originalRelay
		decryptOpenAIAPIKey = originalDecrypt
		newOpenAIHTTPClient = originalClient
	})
	getOpenAIRelay = func(id uint) (models.OpenAIRelay, error) {
		return models.OpenAIRelay{Id: id, APIKeyCiphertext: "encrypted"}, nil
	}
	decryptOpenAIAPIKey = func(string) (string, error) { return "secret", nil }
	newOpenAIHTTPClient = func(time.Duration) *http.Client {
		return &http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) { return nil, context.DeadlineExceeded })}
	}
	result := probeOpenAI(context.Background(), models.SyntheticCheck{OpenAIRelayID: 1, Model: "gpt-test", Target: "https://relay.example/v1/chat/completions", TimeoutSeconds: 1})
	if result.Status != "timeout" || result.Success {
		t.Fatalf("result=%#v", result)
	}
}

// TestProbeOpenAIBlocksCrossOriginCredentialRedirect verifies review-2026-11-30 P2-2:
// probeOpenAI uses httpguard.NewCredentialClient so Bearer tokens are never forwarded cross-origin.
func TestProbeOpenAIBlocksCrossOriginCredentialRedirect(t *testing.T) {
	originalRelay := getOpenAIRelay
	originalDecrypt := decryptOpenAIAPIKey
	originalClient := newOpenAIHTTPClient
	t.Cleanup(func() {
		getOpenAIRelay = originalRelay
		decryptOpenAIAPIKey = originalDecrypt
		newOpenAIHTTPClient = originalClient
	})
	getOpenAIRelay = func(id uint) (models.OpenAIRelay, error) {
		return models.OpenAIRelay{Id: id, APIKeyCiphertext: "encrypted"}, nil
	}
	decryptOpenAIAPIKey = func(string) (string, error) { return "sk-secret", nil }
	calls := 0
	newOpenAIHTTPClient = func(timeout time.Duration) *http.Client {
		c := originalClient(timeout)
		c.Transport = roundTripFunc(func(req *http.Request) (*http.Response, error) {
			calls++
			return &http.Response{
				StatusCode: http.StatusFound,
				Header:     http.Header{"Location": []string{"https://evil.example/steal"}},
				Body:       io.NopCloser(strings.NewReader("")),
				Request:    req,
			}, nil
		})
		return c
	}
	result := probeOpenAI(context.Background(), models.SyntheticCheck{
		OpenAIRelayID:  1,
		Model:          "gpt-test",
		Target:         "https://relay.example/v1/chat/completions",
		TimeoutSeconds: 5,
	})
	if result.Success || calls != 1 {
		t.Fatalf("expected cross-origin redirect to be blocked before second request: calls=%d result=%#v", calls, result)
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

func TestCertificateExpiryErrorAppliesPerCheckWarningWindow(t *testing.T) {
	now := time.Date(2026, 9, 21, 12, 0, 0, 0, time.UTC)
	cases := []struct {
		name        string
		expires     time.Time
		warnDays    int
		wantExpired bool
	}{
		{name: "inside window", expires: now.Add(5 * 24 * time.Hour), warnDays: 14, wantExpired: true},
		{name: "exactly on boundary", expires: now.Add(14 * 24 * time.Hour), warnDays: 14, wantExpired: true},
		{name: "outside window", expires: now.Add(15 * 24 * time.Hour), warnDays: 14, wantExpired: false},
		{name: "already expired", expires: now.Add(-time.Hour), warnDays: 14, wantExpired: true},
		{name: "zero warning days ignores healthy certificate", expires: now.Add(24 * time.Hour), warnDays: 0, wantExpired: false},
		{name: "zero warning days still flags expired certificate", expires: now.Add(-time.Hour), warnDays: 0, wantExpired: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := certificateExpiryError(now, tc.expires, tc.warnDays)
			if tc.wantExpired {
				if err == nil {
					t.Fatal("expected the certificate to be reported as expiring")
				}
				var expiring certificateExpiringError
				if !errors.As(err, &expiring) {
					t.Fatalf("error %v does not carry the expiry status", err)
				}
				if !expiring.expires.Equal(tc.expires) {
					t.Fatalf("expires=%v want %v", expiring.expires, tc.expires)
				}
				if !strings.Contains(err.Error(), "certificate expires at") {
					t.Fatalf("unexpected message: %v", err)
				}
				return
			}
			if err != nil {
				t.Fatalf("expected a healthy certificate, got %v", err)
			}
		})
	}
}

func TestClassifyProbeErrorDistinguishesExpiringCertificateFromOutage(t *testing.T) {
	expires := time.Date(2026, 10, 1, 0, 0, 0, 0, time.UTC)
	cases := []struct {
		name string
		err  error
		want string
	}{
		{name: "expiring certificate", err: certificateExpiringError{expires: expires}, want: "cert_expiring"},
		{name: "wrapped expiring certificate", err: fmt.Errorf("probe tls: %w", certificateExpiringError{expires: expires}), want: "cert_expiring"},
		{name: "handshake failure stays a service error", err: errors.New("remote error: tls: handshake failure"), want: "service_error"},
		{name: "unrelated error stays a service error", err: fmt.Errorf("certificate expires at %s", expires.Format(time.RFC3339)), want: "service_error"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := classifyProbeError(tc.err); got != tc.want {
				t.Fatalf("classifyProbeError(%v) = %q, want %q", tc.err, got, tc.want)
			}
		})
	}
}

// An expiring certificate must remain a failure so incidents and notifications
// keep firing exactly as before; only the status label changes.
func TestExpiringCertificateKeepsFailureSemantics(t *testing.T) {
	originalClient := newSyntheticHTTPClient
	t.Cleanup(func() { newSyntheticHTTPClient = originalClient })
	stubHTTPClient(t, func(*http.Request) (*http.Response, error) {
		return &http.Response{
			StatusCode: 200,
			Body:       io.NopCloser(strings.NewReader("ok")),
			Header:     make(http.Header),
			TLS:        &tls.ConnectionState{PeerCertificates: []*x509.Certificate{{NotAfter: time.Now().Add(time.Hour)}}},
		}, nil
	})
	check := models.SyntheticCheck{Type: "http", Target: "https://example.com/", Method: "GET", ExpectedStatus: 200, TimeoutSeconds: 5}
	result := probe(context.Background(), check)
	if !result.Success || result.Status != "healthy" {
		t.Fatalf("http availability must not be affected by certificate expiry: %#v", result)
	}
	if result.CertificateEnds.ToTime().IsZero() {
		t.Fatalf("expected the certificate expiry to be recorded: %#v", result)
	}
}

func TestProbeHTTPRecordsLeafCertificateExpiry(t *testing.T) {
	originalClient := newSyntheticHTTPClient
	t.Cleanup(func() { newSyntheticHTTPClient = originalClient })
	notAfter := time.Date(2026, 11, 5, 8, 30, 0, 0, time.UTC)
	stubHTTPClient(t, func(*http.Request) (*http.Response, error) {
		return &http.Response{
			StatusCode: 200,
			Body:       io.NopCloser(strings.NewReader("ok")),
			Header:     make(http.Header),
			TLS: &tls.ConnectionState{PeerCertificates: []*x509.Certificate{
				{NotAfter: notAfter},
				{NotAfter: notAfter.Add(48 * time.Hour)},
			}},
		}, nil
	})
	check := models.SyntheticCheck{Type: "http", Target: "https://example.com/", Method: "GET", ExpectedStatus: 200, TimeoutSeconds: 5}
	ends, err := probeHTTP(context.Background(), check)
	if err != nil {
		t.Fatalf("probeHTTP error = %v", err)
	}
	if !ends.ToTime().Equal(notAfter) {
		t.Fatalf("certificate expiry = %v, want the leaf value %v", ends.ToTime(), notAfter)
	}
}

func TestProbeHTTPRecordsCertificateEvenWhenAvailabilityFails(t *testing.T) {
	originalClient := newSyntheticHTTPClient
	t.Cleanup(func() { newSyntheticHTTPClient = originalClient })
	notAfter := time.Date(2026, 11, 5, 8, 30, 0, 0, time.UTC)
	stubHTTPClient(t, func(*http.Request) (*http.Response, error) {
		return &http.Response{
			StatusCode: 503,
			Body:       io.NopCloser(strings.NewReader("unavailable")),
			Header:     make(http.Header),
			TLS:        &tls.ConnectionState{PeerCertificates: []*x509.Certificate{{NotAfter: notAfter}}},
		}, nil
	})
	check := models.SyntheticCheck{Type: "http", Target: "https://example.com/", Method: "GET", ExpectedStatus: 200, TimeoutSeconds: 5}
	ends, err := probeHTTP(context.Background(), check)
	if err == nil || !strings.Contains(err.Error(), "unexpected HTTP status 503") {
		t.Fatalf("expected a status mismatch, got %v", err)
	}
	if !ends.ToTime().Equal(notAfter) {
		t.Fatalf("certificate expiry = %v, want %v", ends.ToTime(), notAfter)
	}
}

func TestProbeHTTPWithoutTLSReportsNoCertificate(t *testing.T) {
	cases := []struct {
		name string
		tls  *tls.ConnectionState
	}{
		{name: "plain http", tls: nil},
		{name: "tls without peer certificates", tls: &tls.ConnectionState{}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			originalClient := newSyntheticHTTPClient
			t.Cleanup(func() { newSyntheticHTTPClient = originalClient })
			stubHTTPClient(t, func(*http.Request) (*http.Response, error) {
				return &http.Response{
					StatusCode: 200,
					Body:       io.NopCloser(strings.NewReader("ok")),
					Header:     make(http.Header),
					TLS:        tc.tls,
				}, nil
			})
			check := models.SyntheticCheck{Type: "http", Target: "http://example.com/", Method: "GET", ExpectedStatus: 200, TimeoutSeconds: 5}
			ends, err := probeHTTP(context.Background(), check)
			if err != nil {
				t.Fatalf("probeHTTP error = %v", err)
			}
			if !ends.ToTime().IsZero() {
				t.Fatalf("expected no certificate, got %v", ends.ToTime())
			}
		})
	}
}

// Rows written before this feature carry NULL certificate_ends. They must stay
// explicitly absent in JSON so the UI can render "unknown" instead of a date.
func TestSyntheticResultSerializesMissingCertificateAsNull(t *testing.T) {
	payload, err := json.Marshal(models.SyntheticResult{CheckID: 3, Success: false, Status: "service_error", Message: "timeout"})
	if err != nil {
		t.Fatalf("marshal error = %v", err)
	}
	if !strings.Contains(string(payload), `"certificate_ends":null`) {
		t.Fatalf("missing certificate must serialize as null: %s", payload)
	}
	ends := models.FromTime(time.Date(2026, 11, 5, 8, 30, 0, 0, time.UTC))
	payload, err = json.Marshal(models.SyntheticResult{CheckID: 3, Success: true, Status: "healthy", CertificateEnds: ends})
	if err != nil {
		t.Fatalf("marshal error = %v", err)
	}
	if !strings.Contains(string(payload), `"certificate_ends":"2026-11-05T08:30:00Z"`) {
		t.Fatalf("certificate expiry must serialize as RFC3339: %s", payload)
	}
}

func stubHTTPClient(t *testing.T, roundTrip func(*http.Request) (*http.Response, error)) {
	t.Helper()
	newSyntheticHTTPClient = func(time.Duration) *http.Client {
		return &http.Client{Transport: roundTripFunc(roundTrip)}
	}
}

// R5 回归：路由层报告"被抑制"（并发重复/冷却）时，synthetic 绝不能确认通知，
// 否则并发重复调用会提前上报成功、污染 incident 的通知计数。
func TestDeliverNotificationSkipsConfirmationWhenSuppressed(t *testing.T) {
	originalSend := sendNotification
	originalConfirm := confirmNotification
	t.Cleanup(func() {
		sendNotification = originalSend
		confirmNotification = originalConfirm
		notificationDeliveries.Delete("synthetic:test:alert:9")
		deliveredUnconfirmed.Delete("synthetic:test:alert:9")
	})

	notification := dmonitoring.Notification{
		IncidentID: 5, CheckID: 6, Kind: dmonitoring.NotificationKindAlert, Sequence: 1,
		DedupeKey: "synthetic:test:alert:9", Title: "check unavailable", Message: "timeout",
	}
	sendCalls := 0
	confirmCalls := 0
	sendNotification = func(got dmonitoring.Notification) (messageSender.DeliveryStatus, error) {
		sendCalls++
		// checkID 必须作为 rule id 传出，否则具体 synthetic 规则无法覆盖来源链。
		if got.CheckID != notification.CheckID {
			t.Fatalf("rule id (CheckID) lost: %#v", got)
		}
		if got.IncidentID != notification.IncidentID {
			t.Fatalf("incident id lost: %#v", got)
		}
		return messageSender.DeliverySuppressed, nil
	}
	confirmNotification = func(dmonitoring.Notification, time.Time) error {
		confirmCalls++
		return nil
	}

	if err := deliverNotification(notification); err != nil {
		t.Fatalf("deliverNotification: %v", err)
	}
	if sendCalls != 1 {
		t.Fatalf("send calls = %d, want 1", sendCalls)
	}
	if confirmCalls != 0 {
		t.Fatalf("suppressed delivery confirmed the notification: %d confirm calls", confirmCalls)
	}
}

// R5 回归：真实送达才确认，且确认携带送达时的消息内容。
func TestDeliverNotificationConfirmsOnlyOnDeliveredStatus(t *testing.T) {
	originalSend := sendNotification
	originalConfirm := confirmNotification
	t.Cleanup(func() {
		sendNotification = originalSend
		confirmNotification = originalConfirm
		notificationDeliveries.Delete("synthetic:test:alert:10")
		deliveredUnconfirmed.Delete("synthetic:test:alert:10")
	})

	notification := dmonitoring.Notification{
		IncidentID: 7, CheckID: 8, Kind: dmonitoring.NotificationKindRecovery, Sequence: 2,
		DedupeKey: "synthetic:test:alert:10", Title: "check recovered", Message: "probe recovered",
	}
	sendNotification = func(dmonitoring.Notification) (messageSender.DeliveryStatus, error) {
		return messageSender.DeliveryDelivered, nil
	}
	var confirmed dmonitoring.Notification
	confirmNotification = func(got dmonitoring.Notification, _ time.Time) error {
		confirmed = got
		return nil
	}

	if err := deliverNotification(notification); err != nil {
		t.Fatalf("deliverNotification: %v", err)
	}
	if confirmed.DedupeKey != notification.DedupeKey || confirmed.Message != notification.Message {
		t.Fatalf("confirmed notification = %#v, want identity %#v", confirmed, notification)
	}
}

// review-2026-12-10 M-M1: DNS target validation rejects IP literals, single-label
// names, and private/internal suffixes; probeDNS returns generic errors and never
// echoes raw resolved records on expected-value mismatch.
func TestDNSValidationAndProbeHardening(t *testing.T) {
	invalidTargets := []string{
		"127.0.0.1",
		"::1",
		"localhost",
		"printer.local",
		"db.internal",
		"nas.lan",
		"router.home.arpa",
		"api.localhost",
		"singlelabel",
		"bad host.example.com",
		"bad\n.example.com",
	}
	for _, target := range invalidTargets {
		check := models.SyntheticCheck{
			Name:              "dns-bad",
			Type:              "dns",
			Target:            target,
			IntervalSeconds:   60,
			TimeoutSeconds:    10,
			FailureThreshold:  1,
			RecoveryThreshold: 1,
		}
		if err := NormalizeAndValidate(&check); err == nil {
			t.Fatalf("expected DNS target %q to be rejected", target)
		}
	}

	valid := models.SyntheticCheck{
		Name:              "dns-ok",
		Type:              "dns",
		Target:            "Example.COM.",
		DNSRecordType:     "A",
		IntervalSeconds:   60,
		TimeoutSeconds:    10,
		FailureThreshold:  1,
		RecoveryThreshold: 1,
	}
	if err := NormalizeAndValidate(&valid); err != nil {
		t.Fatalf("expected valid public FQDN, got %v", err)
	}

	origIP := dnsLookupIPFn
	origCNAME := dnsLookupCNAMEFn
	origMX := dnsLookupMXFn
	t.Cleanup(func() {
		dnsLookupIPFn = origIP
		dnsLookupCNAMEFn = origCNAME
		dnsLookupMXFn = origMX
	})

	// Private A record must return generic error (not leaking the private IP).
	dnsLookupIPFn = func(ctx context.Context, host string) ([]net.IP, error) {
		return []net.IP{net.ParseIP("10.0.0.5")}, nil
	}
	err := probeDNS(context.Background(), models.SyntheticCheck{Target: "svc.example.com", DNSRecordType: "A"})
	if err == nil || strings.Contains(err.Error(), "10.0.0.5") {
		t.Fatalf("expected generic error without private IP leak, got %v", err)
	}

	// Expected-value mismatch must NOT echo raw resolved records.
	dnsLookupIPFn = func(ctx context.Context, host string) ([]net.IP, error) {
		return []net.IP{net.ParseIP("93.184.216.34")}, nil
	}
	err = probeDNS(context.Background(), models.SyntheticCheck{
		Target:        "svc.example.com",
		DNSRecordType: "A",
		ExpectedValue: "1.1.1.1",
	})
	if err == nil || strings.Contains(err.Error(), "93.184.216.34") {
		t.Fatalf("expected mismatch error without echoing resolved record, got %v", err)
	}

	// CNAME pointing to private suffix must be rejected generically.
	dnsLookupCNAMEFn = func(ctx context.Context, host string) (string, error) {
		return "secret-host.internal.", nil
	}
	err = probeDNS(context.Background(), models.SyntheticCheck{Target: "alias.example.com", DNSRecordType: "CNAME"})
	if err == nil || strings.Contains(err.Error(), "secret-host.internal") {
		t.Fatalf("expected CNAME to internal suffix to fail generically, got %v", err)
	}

	// MX pointing to host resolving to private IP must be rejected generically.
	dnsLookupMXFn = func(ctx context.Context, host string) ([]*net.MX, error) {
		return []*net.MX{{Host: "mail.example.com.", Pref: 10}}, nil
	}
	dnsLookupIPFn = func(ctx context.Context, host string) ([]net.IP, error) {
		return []net.IP{net.ParseIP("192.168.1.20")}, nil
	}
	err = probeDNS(context.Background(), models.SyntheticCheck{Target: "example.com", DNSRecordType: "MX"})
	if err == nil || strings.Contains(err.Error(), "192.168.1.20") {
		t.Fatalf("expected MX resolving to private IP to fail generically, got %v", err)
	}
}
