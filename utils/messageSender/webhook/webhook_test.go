package webhook

import (
	"errors"
	"net/url"
	"strings"
	"testing"
)

// TestCreateGETRequestEscapesTemplateParameters verifies review-2026-11-30 P2-9.
func TestCreateGETRequestEscapesTemplateParameters(t *testing.T) {
	sender := &WebhookSender{
		Addition: Addition{
			URL:    "https://example.com/notify?title={{title}}&msg={{message}}",
			Method: "GET",
		},
	}
	req, err := sender.createGETRequest("line1&admin=1#frag", "alert=1&x=2")
	if err != nil {
		t.Fatalf("createGETRequest failed: %v", err)
	}
	q := req.URL.Query()
	if q.Get("title") != "alert=1&x=2" {
		t.Fatalf("title query param = %q, want unsplit escaped value", q.Get("title"))
	}
	if q.Get("msg") != "line1&admin=1#frag" {
		t.Fatalf("msg query param = %q, want unsplit escaped value", q.Get("msg"))
	}
	if q.Get("admin") != "" || q.Get("x") != "" {
		t.Fatalf("injected query params appeared in URL: %s", req.URL.String())
	}
}

// TestWebhookSendWrapsHTTPError verifies review-2026-11-30 P1-6:
// HTTP transport errors are wrapped with %w so callers can unwrap *url.Error.
func TestWebhookSendWrapsHTTPError(t *testing.T) {
	t.Setenv("WAIT_ALLOW_PRIVATE_WEBHOOK", "")
	sender := &WebhookSender{
		Addition: Addition{
			URL:    "http://127.0.0.1:1/hook",
			Method: "POST",
			Body:   `{"msg":"{{message}}"}`,
		},
	}
	err := sender.SendTextMessage("hello", "title")
	if err == nil {
		t.Fatal("expected loopback webhook to fail")
	}
	var urlErr *url.Error
	if !errors.As(err, &urlErr) {
		t.Fatalf("expected error chain to wrap *url.Error, got %T: %v", err, err)
	}
	if !strings.Contains(err.Error(), "private/internal") {
		t.Fatalf("expected SSRF block error, got %v", err)
	}
}
