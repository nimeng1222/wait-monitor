package cmd

import (
	"crypto/tls"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/gin-gonic/gin"
)

// TestSecurityHeadersMiddlewareAlwaysAddsBaselineHeaders 验证 review B2：所有响应
// 必须携带 X-Content-Type-Options / Referrer-Policy / X-Frame-Options 三个无条件头。
func TestSecurityHeadersMiddlewareAlwaysAddsBaselineHeaders(t *testing.T) {
	gin.SetMode(gin.TestMode)

	router := gin.New()
	router.Use(SecurityHeadersMiddleware())
	router.GET("/api/ping", func(c *gin.Context) { c.String(http.StatusOK, "pong") })
	router.GET("/page", func(c *gin.Context) { c.String(http.StatusOK, "page") })

	for _, path := range []string{"/api/ping", "/page"} {
		req, _ := http.NewRequest(http.MethodGet, path, nil)
		req.RemoteAddr = "192.0.2.1:1234" // 非 loopback/private，IsSecure 必为 false
		w := httptest.NewRecorder()
		router.ServeHTTP(w, req)

		if got := w.Header().Get("X-Content-Type-Options"); got != "nosniff" {
			t.Errorf("%s: X-Content-Type-Options = %q, want nosniff", path, got)
		}
		if got := w.Header().Get("Referrer-Policy"); got != "strict-origin-when-cross-origin" {
			t.Errorf("%s: Referrer-Policy = %q, want strict-origin-when-cross-origin", path, got)
		}
		if got := w.Header().Get("X-Frame-Options"); got != "SAMEORIGIN" {
			t.Errorf("%s: X-Frame-Options = %q, want SAMEORIGIN", path, got)
		}
		if got := w.Header().Get("Content-Security-Policy"); got == "" {
			t.Errorf("%s: expected Content-Security-Policy to be set", path)
		}
	}
}

// TestSecurityHeadersMiddlewareHstsOnlyOnHttps 验证 HSTS 仅在 https 链路下发，
// 避免在 HTTP 下把用户锁死。
func TestSecurityHeadersMiddlewareHstsOnlyOnHttps(t *testing.T) {
	gin.SetMode(gin.TestMode)

	router := gin.New()
	router.Use(SecurityHeadersMiddleware())
	router.GET("/", func(c *gin.Context) { c.String(http.StatusOK, "ok") })

	// HTTP 请求（非 TLS、RemoteAddr 非 loopback/private）：不应下发 HSTS
	httpReq, _ := http.NewRequest(http.MethodGet, "/", nil)
	httpReq.RemoteAddr = "192.0.2.1:1234"
	httpW := httptest.NewRecorder()
	router.ServeHTTP(httpW, httpReq)
	if got := httpW.Header().Get("Strict-Transport-Security"); got != "" {
		t.Errorf("http request: HSTS must not be set, got %q", got)
	}

	// HTTPS 请求（c.Request.TLS != nil）：应下发 HSTS
	httpsReq, _ := http.NewRequest(http.MethodGet, "/", nil)
	httpsReq.TLS = &tls.ConnectionState{} // utils.IsSecure 据此返回 https
	httpsW := httptest.NewRecorder()
	router.ServeHTTP(httpsW, httpsReq)
	if got := httpsW.Header().Get("Strict-Transport-Security"); got == "" {
		t.Errorf("https request: expected HSTS header to be set, got empty")
	}
}
