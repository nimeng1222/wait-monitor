package api

import (
	"bytes"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/wait/wait/config"
	"github.com/wait/wait/database/dbcore"
)

func TestLimitRequestBodyEnforcesMaxSize(t *testing.T) {
	gin.SetMode(gin.TestMode)

	limitBytes := int64(64)

	router := gin.New()
	router.POST("/test", LimitRequestBody(limitBytes), func(c *gin.Context) {
		body := make([]byte, 1024)
		n, _ := c.Request.Body.Read(body)
		c.String(http.StatusOK, "read %d bytes", n)
	})

	// Just under limit
	underBody := bytes.NewReader(make([]byte, 60))
	req := httptest.NewRequest(http.MethodPost, "/test", underBody)
	w := httptest.NewRecorder()
	router.ServeHTTP(w, req)

	if w.Code != http.StatusOK {
		t.Fatalf("expected 200 for body under limit, got %d", w.Code)
	}

	// Over limit
	overBody := bytes.NewReader(make([]byte, 128))
	req2 := httptest.NewRequest(http.MethodPost, "/test", overBody)
	w2 := httptest.NewRecorder()
	router.ServeHTTP(w2, req2)

	if w2.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("expected 413 for oversized body, got %d", w2.Code)
	}
}

func TestPrivateSiteMiddlewareAllowsGetMePathForGuest(t *testing.T) {
	gin.SetMode(gin.TestMode)

	router := gin.New()
	// role stays guest
	router.Use(PrivateSiteMiddleware())
	router.GET("/api/me", func(c *gin.Context) {
		c.Status(http.StatusOK)
	})

	req := httptest.NewRequest(http.MethodGet, "/api/me", nil)
	w := httptest.NewRecorder()
	router.ServeHTTP(w, req)

	// /api/me is in publicPaths list
	if w.Code != http.StatusOK {
		t.Fatalf("expected 200 for /api/me (public path), got %d", w.Code)
	}
}

func TestPrivateSiteMiddlewareBlocksRpc2PathForGuest(t *testing.T) {
	gin.SetMode(gin.TestMode)
	_ = dbcore.GetDBInstance()

	// Enable private site mode
	original, _ := config.GetAs[bool](config.PrivateSiteKey, false)
	_ = config.Set(config.PrivateSiteKey, true)
	defer func() { _ = config.Set(config.PrivateSiteKey, original) }()

	router := gin.New()
	router.Use(PrivateSiteMiddleware())
	router.GET("/api/rpc2", func(c *gin.Context) {
		c.Status(http.StatusOK)
	})

	req := httptest.NewRequest(http.MethodGet, "/api/rpc2", nil)
	w := httptest.NewRecorder()
	router.ServeHTTP(w, req)

	// /api/rpc2 not in publicPaths — guest should be blocked when private site is enabled
	if w.Code != http.StatusUnauthorized && w.Code != http.StatusForbidden {
		t.Fatalf("expected 401/403 for /api/rpc2 as guest with private site, got %d", w.Code)
	}
}

func TestRequireCSRFRejectsMismatchBetweenHeaderAndCookie(t *testing.T) {
	gin.SetMode(gin.TestMode)

	router := gin.New()
	router.POST("/api/admin/task", RequireCSRF(), func(c *gin.Context) {
		c.Status(http.StatusNoContent)
	})

	req := httptest.NewRequest(http.MethodPost, "/api/admin/task", nil)
	req.Header.Set("X-CSRF-Token", "header-token")
	req.AddCookie(&http.Cookie{Name: "session_token", Value: "valid-session"})
	req.AddCookie(&http.Cookie{Name: "csrf_token", Value: "cookie-token"})
	w := httptest.NewRecorder()
	router.ServeHTTP(w, req)

	if w.Code != http.StatusForbidden {
		t.Fatalf("expected 403 when CSRF header != cookie, got %d", w.Code)
	}
}

func TestRequireRoleAdminRouteRejectsGuest(t *testing.T) {
	gin.SetMode(gin.TestMode)

	router := gin.New()
	router.GET("/admin-only", RequireRole(RoleAdmin), func(c *gin.Context) {
		c.Status(http.StatusOK)
	})

	req := httptest.NewRequest(http.MethodGet, "/admin-only", nil)
	w := httptest.NewRecorder()
	router.ServeHTTP(w, req)

	if w.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 for guest on admin route, got %d", w.Code)
	}
}

func TestRequireRoleAdminRouteRejectsClient(t *testing.T) {
	gin.SetMode(gin.TestMode)

	router := gin.New()
	router.Use(func(c *gin.Context) {
		c.Set("role", RoleClient)
		c.Next()
	})
	router.GET("/admin-only", RequireRole(RoleAdmin), func(c *gin.Context) {
		c.Status(http.StatusOK)
	})

	req := httptest.NewRequest(http.MethodGet, "/admin-only", nil)
	w := httptest.NewRecorder()
	router.ServeHTTP(w, req)

	if w.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 for client on admin route, got %d", w.Code)
	}
}

func TestRequireRoleAdminRouteAllowsAdmin(t *testing.T) {
	gin.SetMode(gin.TestMode)

	router := gin.New()
	router.Use(func(c *gin.Context) {
		c.Set("role", RoleAdmin)
		c.Next()
	})
	router.GET("/admin-only", RequireRole(RoleAdmin), func(c *gin.Context) {
		c.Status(http.StatusOK)
	})

	req := httptest.NewRequest(http.MethodGet, "/admin-only", nil)
	w := httptest.NewRecorder()
	router.ServeHTTP(w, req)

	if w.Code != http.StatusOK {
		t.Fatalf("expected 200 for admin on admin route, got %d", w.Code)
	}
}

func TestRequireRoleMultiRoleAllowsClient(t *testing.T) {
	gin.SetMode(gin.TestMode)

	router := gin.New()
	router.Use(func(c *gin.Context) {
		c.Set("role", RoleClient)
		c.Next()
	})
	router.GET("/agent-route", RequireRole(RoleAdmin, RoleClient), func(c *gin.Context) {
		c.Status(http.StatusOK)
	})

	req := httptest.NewRequest(http.MethodGet, "/agent-route", nil)
	w := httptest.NewRecorder()
	router.ServeHTTP(w, req)

	if w.Code != http.StatusOK {
		t.Fatalf("expected 200 for client on admin+client route, got %d", w.Code)
	}
}
