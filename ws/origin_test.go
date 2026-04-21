package ws

import (
	"net/http/httptest"
	"testing"
)

func TestOriginInCORSAllowlist(t *testing.T) {
	t.Setenv("WAIT_CORS_ALLOWLIST", "https://panel.example.com, https://ops.example.com")

	if !OriginInCORSAllowlist("https://panel.example.com") {
		t.Fatalf("expected exact allowlisted origin to be accepted")
	}
	if OriginInCORSAllowlist("https://evil.example.com") {
		t.Fatalf("expected non-allowlisted origin to be rejected")
	}
}

func TestCheckOriginWithCORSAllowsSameOrigin(t *testing.T) {
	req := httptest.NewRequest("GET", "http://wait.local/ws", nil)
	req.Host = "wait.local"
	req.Header.Set("Origin", "http://wait.local")

	if !CheckOriginWithCORS(req, false) {
		t.Fatalf("expected same-origin websocket request to be accepted")
	}
}

func TestCheckOriginWithCORSHonorsAllowlist(t *testing.T) {
	t.Setenv("WAIT_CORS_ALLOWLIST", "https://panel.example.com")

	req := httptest.NewRequest("GET", "http://wait.local/ws", nil)
	req.Host = "wait.local"
	req.Header.Set("Origin", "https://panel.example.com")

	if !CheckOriginWithCORS(req, true) {
		t.Fatalf("expected allowlisted cross-origin websocket request to be accepted when CORS is enabled")
	}
	if CheckOriginWithCORS(req, false) {
		t.Fatalf("expected allowlisted cross-origin websocket request to be rejected when CORS is disabled")
	}
}

func TestCheckOriginWithCORSRejectsUnlistedOrigin(t *testing.T) {
	t.Setenv("WAIT_CORS_ALLOWLIST", "https://panel.example.com")

	req := httptest.NewRequest("GET", "http://wait.local/ws", nil)
	req.Host = "wait.local"
	req.Header.Set("Origin", "https://evil.example.com")

	if CheckOriginWithCORS(req, true) {
		t.Fatalf("expected unlisted cross-origin websocket request to be rejected")
	}
}

func TestCheckAgentOriginAllowsMissingOrigin(t *testing.T) {
	req := httptest.NewRequest("GET", "http://wait.local/ws", nil)
	req.Host = "wait.local"

	if !CheckAgentOrigin(req) {
		t.Fatalf("expected agent websocket request without Origin to be accepted")
	}
}

func TestCheckAgentOriginRejectsCrossOriginBrowser(t *testing.T) {
	req := httptest.NewRequest("GET", "http://wait.local/ws", nil)
	req.Host = "wait.local"
	req.Header.Set("Origin", "https://evil.example.com")

	if CheckAgentOrigin(req) {
		t.Fatalf("expected cross-origin browser request via agent endpoint to be rejected")
	}
}

func TestCheckOriginWithCORSRejectsEmptyOrigin(t *testing.T) {
	req := httptest.NewRequest("GET", "http://wait.local/ws", nil)
	req.Host = "wait.local"

	if CheckOriginWithCORS(req, true) {
		t.Fatalf("expected request without Origin header to be rejected by CheckOriginWithCORS")
	}
}

func TestCheckOriginWithCORSDisableBypassFlag(t *testing.T) {
	t.Setenv("WAIT_WS_DISABLE_ORIGIN", "true")

	req := httptest.NewRequest("GET", "http://wait.local/ws", nil)
	req.Host = "wait.local"
	req.Header.Set("Origin", "https://anything.example.com")

	if !CheckOriginWithCORS(req, false) {
		t.Fatalf("expected WAIT_WS_DISABLE_ORIGIN=true to bypass origin check")
	}
}

func TestOriginInCORSAllowlistEmptyEnvRejectsAll(t *testing.T) {
	t.Setenv("WAIT_CORS_ALLOWLIST", "")

	if OriginInCORSAllowlist("https://panel.example.com") {
		t.Fatalf("expected empty allowlist to reject all origins")
	}
}
