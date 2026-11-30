package api

import (
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/wait/wait/config"
	"github.com/wait/wait/database/dbcore"
)

// review-2026-07-26 P1-4
//
// "/api/recent" 曾经在 publicPaths 里。PrivateSiteMiddleware 是前缀匹配，且在
// privateSite 判断**之前**就 c.Next()，所以私有站点模式对该端点完全无效：
// 任何知道节点 UUID 的人不带 cookie 也能读到完整实时遥测（CPU/内存/磁盘/负载/
// 网络计数器/进程与连接数）。它的同类接口都不在白名单里，行为本就不一致。

func TestRecentEndpointIsNotPublicAllowlisted(t *testing.T) {
	if isPublicPath("/api/recent/some-uuid") {
		t.Fatal("/api/recent is still covered by public allowlist; private-site mode would not protect it")
	}
}

// 同类的遥测端点与子路径都必须一并受私有站点保护（review-2026-11-30 P2-3）。
func TestTelemetryEndpointsAreNotPublicAllowlisted(t *testing.T) {
	protected := []string{
		"/api/recent/abc",
		"/api/nodes",
		"/api/records/load",
		"/api/records/ping",
		"/api/task/ping",
		"/api/rpc2",
		"/api/clients",
		"/api/mjpeg_live",
		"/api/public/incidents/summary",
		"/api/public/future-endpoint",
	}
	for _, path := range protected {
		if isPublicPath(path) {
			t.Errorf("%s is allowlisted; private-site mode will not protect it", path)
		}
	}
}

// 反向保护：登录与 OAuth 必须留在白名单里，否则私有站点会把人锁在门外。
func TestAuthEndpointsRemainPublicAllowlisted(t *testing.T) {
	required := []string{
		"/api/login",
		"/api/me",
		"/api/public",
		"/api/version",
		"/api/oauth",
		"/api/oauth_callback",
		"/api/oauth/2fa",
		"/api/oauth/2fa/cancel",
		"/ping",
	}
	for _, path := range required {
		if !isPublicPath(path) {
			t.Errorf("%s must stay in public allowlist, otherwise private-site mode locks users out of signing in", path)
		}
	}
}

// TestPrivateSiteBlocksPublicIncidentsSummaryAndAllowsExactPublic verifies review-2026-11-30 P2-3.
func TestPrivateSiteBlocksPublicIncidentsSummaryAndAllowsExactPublic(t *testing.T) {
	gin.SetMode(gin.TestMode)
	_ = dbcore.GetDBInstance()
	origPrivate, _ := config.GetAs[bool](config.PrivateSiteKey, false)
	if err := config.Set(config.PrivateSiteKey, true); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = config.Set(config.PrivateSiteKey, origPrivate) })

	router := gin.New()
	router.Use(PrivateSiteMiddleware())
	router.GET("/api/public", func(c *gin.Context) { c.Status(http.StatusOK) })
	router.GET("/api/public/incidents/summary", func(c *gin.Context) { c.Status(http.StatusOK) })

	wPublic := httptest.NewRecorder()
	router.ServeHTTP(wPublic, httptest.NewRequest(http.MethodGet, "/api/public", nil))
	if wPublic.Code != http.StatusOK {
		t.Fatalf("expected /api/public to remain accessible (200), got %d", wPublic.Code)
	}

	wIncidents := httptest.NewRecorder()
	router.ServeHTTP(wIncidents, httptest.NewRequest(http.MethodGet, "/api/public/incidents/summary", nil))
	if wIncidents.Code != http.StatusUnauthorized {
		t.Fatalf("expected /api/public/incidents/summary to require auth under private_site (401), got %d", wIncidents.Code)
	}
}

// TestPrivateSiteTempKeyCookieRateLimitsFailures verifies review-2026-11-30 P3.
func TestPrivateSiteTempKeyCookieRateLimitsFailures(t *testing.T) {
	gin.SetMode(gin.TestMode)
	_ = dbcore.GetDBInstance()
	tempKeyCookieLimiter.ResetForTests()
	t.Cleanup(tempKeyCookieLimiter.ResetForTests)

	origPrivate, _ := config.GetAs[bool](config.PrivateSiteKey, false)
	origToken, _ := config.GetAs[string](config.TemporyShareTokenKey, "")
	origExp, _ := config.GetAs[int64](config.TemporyShareTokenExpireAtKey, 0)
	if err := config.SetMany(map[string]any{
		config.PrivateSiteKey:               true,
		config.TemporyShareTokenKey:         "valid-secret-share-token",
		config.TemporyShareTokenExpireAtKey: time.Now().Add(time.Hour).Unix(),
	}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = config.SetMany(map[string]any{
			config.PrivateSiteKey:               origPrivate,
			config.TemporyShareTokenKey:         origToken,
			config.TemporyShareTokenExpireAtKey: origExp,
		})
	})

	router := gin.New()
	router.Use(PrivateSiteMiddleware())
	router.GET("/api/nodes", func(c *gin.Context) { c.Status(http.StatusOK) })

	for i := 0; i < 10; i++ {
		req := httptest.NewRequest(http.MethodGet, "/api/nodes", nil)
		req.RemoteAddr = "198.51.100.42:1234"
		req.AddCookie(&http.Cookie{Name: "temp_key", Value: "wrong-guess"})
		w := httptest.NewRecorder()
		router.ServeHTTP(w, req)
		if w.Code != http.StatusUnauthorized {
			t.Fatalf("attempt %d: expected 401, got %d", i+1, w.Code)
		}
	}

	req := httptest.NewRequest(http.MethodGet, "/api/nodes", nil)
	req.RemoteAddr = "198.51.100.42:1234"
	req.AddCookie(&http.Cookie{Name: "temp_key", Value: "wrong-guess"})
	w := httptest.NewRecorder()
	router.ServeHTTP(w, req)
	if w.Code != http.StatusTooManyRequests {
		t.Fatalf("expected 429 after repeated invalid temp_key cookie attempts, got %d", w.Code)
	}
	if w.Header().Get("Retry-After") == "" {
		t.Fatal("expected Retry-After header on rate-limited temp_key response")
	}
}
