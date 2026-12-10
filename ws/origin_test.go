package ws

import (
	"crypto/tls"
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

// TestCheckOriginRejectsEmptyHostAndEnforcesSchemeMatch verifies review-2026-11-30 P2-6.
func TestCheckOriginRejectsEmptyHostAndEnforcesSchemeMatch(t *testing.T) {
	// Empty Host + Origin: null must be rejected.
	reqEmptyHost := httptest.NewRequest("GET", "http://wait.local/ws", nil)
	reqEmptyHost.Host = ""
	reqEmptyHost.Header.Set("Origin", "null")
	if CheckOriginWithCORS(reqEmptyHost, false) {
		t.Fatal("expected empty Host with Origin: null to be rejected")
	}

	// TLS request with http:// Origin must be rejected (scheme mismatch).
	reqTLS := httptest.NewRequest("GET", "https://wait.local/ws", nil)
	reqTLS.Host = "wait.local"
	reqTLS.TLS = &tls.ConnectionState{}
	reqTLS.Header.Set("Origin", "http://wait.local")
	if CheckOriginWithCORS(reqTLS, false) {
		t.Fatal("expected http Origin to be rejected on TLS websocket request")
	}
	reqTLS.Header.Set("Origin", "https://wait.local")
	if !CheckOriginWithCORS(reqTLS, false) {
		t.Fatal("expected matching https Origin to be accepted on TLS websocket request")
	}

	// Plain HTTP request without trusted proxy headers must reject https:// Origin.
	reqPlain := httptest.NewRequest("GET", "http://wait.local/ws", nil)
	reqPlain.Host = "wait.local"
	reqPlain.RemoteAddr = "198.51.100.5:1234"
	reqPlain.Header.Set("Origin", "https://wait.local")
	reqPlain.Header.Set("X-Forwarded-Proto", "https")
	if CheckOriginWithCORS(reqPlain, false) {
		t.Fatal("expected untrusted X-Forwarded-Proto not to match https Origin")
	}

	// Behind a loopback reverse proxy with X-Forwarded-Proto: https, https Origin matches.
	reqProxied := httptest.NewRequest("GET", "http://wait.local/ws", nil)
	reqProxied.Host = "wait.local"
	reqProxied.RemoteAddr = "127.0.0.1:1234"
	reqProxied.Header.Set("X-Forwarded-Proto", "https")
	reqProxied.Header.Set("Origin", "https://wait.local")
	if !CheckOriginWithCORS(reqProxied, false) {
		t.Fatal("expected trusted loopback proxy https Origin to match")
	}
}

// review-2026-12-10: verify ws/origin shares the exact proxytrust policy with utils/gin.go:
// RFC1918 private peers are NOT trusted unless listed in WAIT_TRUSTED_PROXIES, and
// multi-hop X-Forwarded-Proto headers are parsed consistently.
func TestCheckOriginUnifiedProxyTrustPolicy(t *testing.T) {
	t.Setenv("WAIT_TRUST_PROXY_HEADERS", "")
	t.Setenv("WAIT_TRUSTED_PROXIES", "")

	// Arbitrary RFC1918 peer must NOT be trusted by default.
	reqRFC1918 := httptest.NewRequest("GET", "http://wait.local/ws", nil)
	reqRFC1918.Host = "wait.local"
	reqRFC1918.RemoteAddr = "10.0.0.9:5555"
	reqRFC1918.Header.Set("X-Forwarded-Proto", "https, http")
	reqRFC1918.Header.Set("Origin", "https://wait.local")
	if CheckOriginWithCORS(reqRFC1918, false) {
		t.Fatal("expected RFC1918 peer not to be trusted by default")
	}

	// Empty RemoteAddr must fail closed.
	reqEmptyRemote := httptest.NewRequest("GET", "http://wait.local/ws", nil)
	reqEmptyRemote.Host = "wait.local"
	reqEmptyRemote.RemoteAddr = ""
	reqEmptyRemote.Header.Set("X-Forwarded-Proto", "https")
	reqEmptyRemote.Header.Set("Origin", "https://wait.local")
	if CheckOriginWithCORS(reqEmptyRemote, false) {
		t.Fatal("expected empty RemoteAddr not to trust forwarded proto")
	}

	// Explicitly trusting the RFC1918 CIDR allows multi-hop X-Forwarded-Proto: https, http.
	t.Setenv("WAIT_TRUSTED_PROXIES", "10.0.0.0/24")
	if !CheckOriginWithCORS(reqRFC1918, false) {
		t.Fatal("expected peer in WAIT_TRUSTED_PROXIES to trust multi-hop X-Forwarded-Proto")
	}
}
