package cmd

import (
	"bytes"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/wait/wait/api"
)

func TestCSPIncludesFormActionSelfAndSecurityHeadersRunBeforeAborts(t *testing.T) {
	gin.SetMode(gin.TestMode)
	if !strings.Contains(defaultContentSecurityPolicy, "form-action 'self'") {
		t.Fatalf("CSP missing form-action 'self': %q", defaultContentSecurityPolicy)
	}

	origCORS := DynamicCorsEnabled.Load()
	DynamicCorsEnabled.Store(true)
	t.Cleanup(func() { DynamicCorsEnabled.Store(origCORS) })

	r := gin.New()
	r.Use(SecurityHeadersMiddleware())
	r.Use(DynamicCORSMiddleware())
	r.GET("/api/test", func(c *gin.Context) { c.Status(http.StatusOK) })

	// Disallowed OPTIONS preflight aborts with 403, yet must carry security headers AND Vary: Origin.
	req := httptest.NewRequest(http.MethodOptions, "/api/test", nil)
	req.Header.Set("Origin", "https://evil.example")
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)
	if w.Code != http.StatusForbidden {
		t.Fatalf("expected 403 for disallowed CORS preflight, got %d", w.Code)
	}
	if got := w.Header().Get("Vary"); got != "Origin" {
		t.Fatalf("expected Vary: Origin even on non-allowlisted origin, got %q", got)
	}
	if got := w.Header().Get("X-Content-Type-Options"); got != "nosniff" {
		t.Fatalf("aborted 403 missing X-Content-Type-Options: got %q", got)
	}
	if got := w.Header().Get("Content-Security-Policy"); !strings.Contains(got, "form-action 'self'") {
		t.Fatalf("aborted 403 missing CSP form-action: got %q", got)
	}
}

func TestBuildTrustedProxiesMergesEnvAndCloudflared(t *testing.T) {
	t.Setenv("WAIT_TRUSTED_PROXIES", "")
	if got := buildTrustedProxies(false); got != nil {
		t.Fatalf("expected nil when unset and cloudflared disabled, got %v", got)
	}
	cfOnly := buildTrustedProxies(true)
	if len(cfOnly) != 2 || cfOnly[0] != "127.0.0.1/32" || cfOnly[1] != "::1/128" {
		t.Fatalf("expected loopback proxies for cloudflared, got %v", cfOnly)
	}

	t.Setenv("WAIT_TRUSTED_PROXIES", "10.0.0.0/8, 127.0.0.1/32")
	merged := buildTrustedProxies(true)
	if len(merged) != 3 {
		t.Fatalf("expected deduplicated merged proxies [10.0.0.0/8 127.0.0.1/32 ::1/128], got %v", merged)
	}
}

func TestRoutesEnforceCSRFAndRemoveLegacyGET2FAGenerate(t *testing.T) {
	gin.SetMode(gin.TestMode)
	r := gin.New()
	r.Use(func(c *gin.Context) {
		if c.GetHeader("X-Test-Admin") == "1" {
			c.Set("role", api.RoleAdmin)
			c.Set("uuid", "admin-1")
		}
		c.Next()
	})
	RegisterRoutes(r)

	// Legacy GET /api/admin/2fa/generate must not be registered.
	for _, route := range r.Routes() {
		if route.Method == http.MethodGet && route.Path == "/api/admin/2fa/generate" {
			t.Fatal("legacy GET /api/admin/2fa/generate route must be removed")
		}
	}

	// POST /api/rpc2, /api/oauth/2fa, /api/oauth/2fa/cancel reject session-cookie requests missing CSRF header.
	for _, path := range []string{"/api/rpc2", "/api/oauth/2fa", "/api/oauth/2fa/cancel"} {
		req := httptest.NewRequest(http.MethodPost, path, bytes.NewBufferString(`{}`))
		req.Header.Set("Content-Type", "application/json")
		req.AddCookie(&http.Cookie{Name: "session_token", Value: "sess-1"})
		req.AddCookie(&http.Cookie{Name: "csrf_token", Value: "tok-1"})
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)
		if w.Code != http.StatusForbidden {
			t.Fatalf("POST %s without X-CSRF-Token: expected 403, got %d (%s)", path, w.Code, w.Body.String())
		}
	}
}
