package telegram

import (
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
)

// TestTelegramEscapesHTMLAndWrapsErrors verifies review-2026-11-30 P1-6/P2-1/P2-9.
func TestTelegramBlocksPrivateEndpointAndWrapsError(t *testing.T) {
	t.Setenv("WAIT_ALLOW_PRIVATE_WEBHOOK", "")
	sender := &TelegramSender{
		Addition: Addition{
			Endpoint: "http://127.0.0.1:1/bot",
			BotToken: "token",
			ChatID:   "123",
		},
	}
	err := sender.SendTextMessage("msg", "title")
	if err == nil {
		t.Fatal("expected loopback Telegram endpoint to be blocked by httpguard")
	}
	var urlErr *url.Error
	if !errors.As(err, &urlErr) {
		t.Fatalf("expected wrapped *url.Error, got %T: %v", err, err)
	}
	if !strings.Contains(err.Error(), "private/internal") {
		t.Fatalf("expected SSRF rejection, got %v", err)
	}
}

func TestTelegramEscapesHTMLInTitleAndMessage(t *testing.T) {
	t.Setenv("WAIT_ALLOW_PRIVATE_WEBHOOK", "true")
	var gotText string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		values, _ := url.ParseQuery(string(body))
		gotText = values.Get("text")
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"ok":true}`))
	}))
	defer srv.Close()

	sender := &TelegramSender{
		Addition: Addition{
			Endpoint: srv.URL + "/bot",
			BotToken: "tok",
			ChatID:   "1",
		},
	}
	if err := sender.SendTextMessage(`<a href="https://evil">click</a> & more`, `<script>x</script>`); err != nil {
		t.Fatalf("SendTextMessage failed: %v", err)
	}
	want := "<b>&lt;script&gt;x&lt;/script&gt;</b>\n&lt;a href=&#34;https://evil&#34;&gt;click&lt;/a&gt; &amp; more"
	if gotText != want {
		t.Fatalf("escaped telegram text = %q, want %q", gotText, want)
	}
}
