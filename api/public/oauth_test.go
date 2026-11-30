package public

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/wait/wait/config"
	"github.com/wait/wait/database/dbcore"
)

func TestOAuthSetsStateCookieWithHttpOnlyAndLaxSameSite(t *testing.T) {
	gin.SetMode(gin.TestMode)
	_ = dbcore.GetDBInstance()

	originalOAuthEnabled, _ := config.GetAs[bool](config.OAuthEnabledKey, false)
	defer func() {
		_ = config.Set(config.OAuthEnabledKey, originalOAuthEnabled)
	}()
	if err := config.Set(config.OAuthEnabledKey, true); err != nil {
		t.Fatalf("failed to enable oauth: %v", err)
	}

	router := gin.New()
	router.GET("/api/oauth", OAuth)

	req, _ := http.NewRequest(http.MethodGet, "/api/oauth", nil)
	req.Host = "panel.example.test"
	req.RemoteAddr = "127.0.0.1:1234"
	req.Header.Set("X-Forwarded-Proto", "https")
	w := httptest.NewRecorder()
	router.ServeHTTP(w, req)

	if w.Code != http.StatusFound {
		t.Fatalf("expected oauth start to redirect, got %d", w.Code)
	}

	var oauthStateCookie *http.Cookie
	for _, cookie := range w.Result().Cookies() {
		if cookie.Name == "oauth_state" {
			oauthStateCookie = cookie
			break
		}
	}
	if oauthStateCookie == nil {
		t.Fatal("expected oauth_state cookie to be set")
	}
	if oauthStateCookie.Value == "" {
		t.Fatal("expected oauth_state cookie to contain a state value")
	}
	if !oauthStateCookie.HttpOnly {
		t.Fatalf("expected oauth_state cookie to be httpOnly, got %#v", oauthStateCookie)
	}
	if oauthStateCookie.SameSite != http.SameSiteLaxMode {
		t.Fatalf("expected oauth_state cookie to use lax same-site, got %#v", oauthStateCookie)
	}
	if !oauthStateCookie.Secure {
		t.Fatalf("expected oauth_state cookie to respect forwarded https, got %#v", oauthStateCookie)
	}
}

func TestOAuthCallbackRejectsMismatchedStateAndClearsCookie(t *testing.T) {
	gin.SetMode(gin.TestMode)
	_ = dbcore.GetDBInstance()

	originalOAuthEnabled, _ := config.GetAs[bool](config.OAuthEnabledKey, false)
	defer func() {
		_ = config.Set(config.OAuthEnabledKey, originalOAuthEnabled)
	}()
	if err := config.Set(config.OAuthEnabledKey, true); err != nil {
		t.Fatalf("failed to enable oauth: %v", err)
	}

	router := gin.New()
	router.GET("/api/oauth_callback", OAuthCallback)

	req, _ := http.NewRequest(http.MethodGet, "/api/oauth_callback?state=wrong-state", nil)
	req.AddCookie(&http.Cookie{Name: "oauth_state", Value: "expected-state"})
	w := httptest.NewRecorder()
	router.ServeHTTP(w, req)

	if w.Code != http.StatusBadRequest {
		t.Fatalf("expected mismatched state to be rejected, got %d: %s", w.Code, w.Body.String())
	}

	var clearedCookie *http.Cookie
	for _, cookie := range w.Result().Cookies() {
		if cookie.Name == "oauth_state" {
			clearedCookie = cookie
			break
		}
	}
	if clearedCookie == nil {
		t.Fatal("expected oauth_state cookie to be cleared on callback")
	}
	if clearedCookie.MaxAge >= 0 {
		t.Fatalf("expected oauth_state cookie to be expired, got %#v", clearedCookie)
	}
	if !clearedCookie.HttpOnly {
		t.Fatalf("expected cleared oauth_state cookie to remain httpOnly, got %#v", clearedCookie)
	}
	if clearedCookie.SameSite != http.SameSiteLaxMode {
		t.Fatalf("expected cleared oauth_state cookie to keep lax same-site, got %#v", clearedCookie)
	}
}

// TestOAuthCallbackRejectsWhenOAuthDisabled verifies review-2026-11-30 P1-5:
// /api/oauth_callback must refuse requests when o_auth_enabled=false.
func TestOAuthCallbackRejectsWhenOAuthDisabled(t *testing.T) {
	gin.SetMode(gin.TestMode)
	_ = dbcore.GetDBInstance()

	originalOAuthEnabled, _ := config.GetAs[bool](config.OAuthEnabledKey, false)
	defer func() {
		_ = config.Set(config.OAuthEnabledKey, originalOAuthEnabled)
	}()
	if err := config.Set(config.OAuthEnabledKey, false); err != nil {
		t.Fatalf("failed to disable oauth: %v", err)
	}

	router := gin.New()
	router.GET("/api/oauth_callback", OAuthCallback)

	req, _ := http.NewRequest(http.MethodGet, "/api/oauth_callback?state=s1", nil)
	req.AddCookie(&http.Cookie{Name: "oauth_state", Value: "s1"})
	w := httptest.NewRecorder()
	router.ServeHTTP(w, req)

	if w.Code != http.StatusForbidden {
		t.Fatalf("expected disabled OAuth callback to return 403, got %d: %s", w.Code, w.Body.String())
	}
}

// TestOAuthCallbackRejectsUnboundBindingToken verifies review-2026-11-30 P2-7:
// a binding_external_account cookie whose token was not bound to the callback's
// oauth_state must be rejected before calling the OAuth provider.
func TestOAuthCallbackRejectsUnboundBindingToken(t *testing.T) {
	gin.SetMode(gin.TestMode)
	_ = dbcore.GetDBInstance()

	originalOAuthEnabled, _ := config.GetAs[bool](config.OAuthEnabledKey, false)
	defer func() {
		_ = config.Set(config.OAuthEnabledKey, originalOAuthEnabled)
	}()
	if err := config.Set(config.OAuthEnabledKey, true); err != nil {
		t.Fatalf("failed to enable oauth: %v", err)
	}

	router := gin.New()
	router.GET("/api/oauth_callback", OAuthCallback)

	linkBindingTokenToOAuthState("bind-token-1", "state-from-victim-flow")
	req, _ := http.NewRequest(http.MethodGet, "/api/oauth_callback?state=different-state", nil)
	req.AddCookie(&http.Cookie{Name: "oauth_state", Value: "different-state"})
	req.AddCookie(&http.Cookie{Name: "binding_external_account", Value: "bind-token-1"})
	w := httptest.NewRecorder()
	router.ServeHTTP(w, req)

	if w.Code != http.StatusBadRequest {
		t.Fatalf("expected mismatched binding state to return 400, got %d: %s", w.Code, w.Body.String())
	}
}
