package webhook

import (
	"errors"
	"net/http"
	"net/http/httptest"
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

// review-2026-12-10: webhook validates http(s) URL scheme, handles +json and
// x-www-form-urlencoded safely, avoids multi-pass placeholder injection, and
// truncates remote error bodies to 512 bytes.
func TestWebhookHardeningSchemesMediaTypesSinglePassAndTruncation(t *testing.T) {
	// Reject non-http(s) scheme.
	bad := &WebhookSender{Addition: Addition{URL: "file:///etc/passwd", Method: "POST"}}
	if err := bad.SendTextMessage("msg", "title"); err == nil || !strings.Contains(err.Error(), "http") {
		t.Fatalf("expected file:// scheme rejection, got %v", err)
	}

	// Single-pass template replacement prevents {{title}} inside message from expanding.
	got := (&WebhookSender{}).replaceTemplate("title={{title}} msg={{message}}", "{{title}}", "REAL_TITLE")
	if got != "title=REAL_TITLE msg={{title}}" {
		t.Fatalf("single-pass replacement failed: got %q", got)
	}

	// +json media type escapes JSON payloads.
	jsonSender := &WebhookSender{
		Addition: Addition{
			URL:         "https://example.com/hook",
			Method:      "POST",
			ContentType: "application/problem+json; charset=utf-8",
			Body:        `{"title":"{{title}}","msg":"{{message}}"}`,
		},
	}
	req, err := jsonSender.createPOSTRequest(`hello "quoted"`, "t")
	if err != nil {
		t.Fatalf("createPOSTRequest +json failed: %v", err)
	}
	bodyBytes := make([]byte, 256)
	n, _ := req.Body.Read(bodyBytes)
	if !strings.Contains(string(bodyBytes[:n]), `\u0022quoted\u0022`) {
		t.Fatalf("expected +json body escaping, got %q", string(bodyBytes[:n]))
	}

	// application/x-www-form-urlencoded URL-encodes substitutions.
	formSender := &WebhookSender{
		Addition: Addition{
			URL:         "https://example.com/hook",
			Method:      "POST",
			ContentType: "application/x-www-form-urlencoded",
			Body:        "title={{title}}&msg={{message}}",
		},
	}
	formReq, err := formSender.createPOSTRequest("a=1&injected=2", "t&x=1")
	if err != nil {
		t.Fatalf("createPOSTRequest form failed: %v", err)
	}
	formBuf := make([]byte, 256)
	fn, _ := formReq.Body.Read(formBuf)
	parsedForm, err := url.ParseQuery(string(formBuf[:fn]))
	if err != nil {
		t.Fatalf("parse form body: %v", err)
	}
	if parsedForm.Get("msg") != "a=1&injected=2" || parsedForm.Get("injected") != "" {
		t.Fatalf("form encoding failed: %q -> %v", string(formBuf[:fn]), parsedForm)
	}

	// Private webhook mode must still use explicit transport with DisableKeepAlives: true.
	t.Setenv("WAIT_ALLOW_PRIVATE_WEBHOOK", "true")
	client := newWebhookClient()
	tr, ok := client.Transport.(*http.Transport)
	if !ok || !tr.DisableKeepAlives {
		t.Fatalf("expected private webhook client to use explicit *http.Transport with DisableKeepAlives=true")
	}

	// Truncation of remote error bodies at 512 bytes.
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusBadGateway)
		_, _ = w.Write([]byte(strings.Repeat("E", 2048)))
	}))
	defer srv.Close()
	privSender := &WebhookSender{Addition: Addition{URL: srv.URL, Method: "POST", Body: `{"m":"{{message}}"}`}}
	err = privSender.SendTextMessage("hi", "t")
	if err == nil {
		t.Fatal("expected 502 error")
	}
	if len(err.Error()) > 600 {
		t.Fatalf("expected truncated remote error body, got len=%d", len(err.Error()))
	}
}
