package public

import (
	"bytes"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/pquerna/otp/totp"
	"github.com/wait/wait/config"
	"github.com/wait/wait/database/accounts"
	"github.com/wait/wait/database/dbcore"
	"github.com/wait/wait/database/models"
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

func TestOAuthRejectsInvalidHostAndBoundsBindingStateMap(t *testing.T) {
	gin.SetMode(gin.TestMode)
	_ = dbcore.GetDBInstance()
	originalOAuthEnabled, _ := config.GetAs[bool](config.OAuthEnabledKey, false)
	t.Cleanup(func() { _ = config.Set(config.OAuthEnabledKey, originalOAuthEnabled) })
	if err := config.Set(config.OAuthEnabledKey, true); err != nil {
		t.Fatalf("enable oauth: %v", err)
	}

	router := gin.New()
	router.GET("/api/oauth", OAuth)
	req := httptest.NewRequest(http.MethodGet, "/api/oauth", nil)
	req.Host = "evil.com/injected"
	w := httptest.NewRecorder()
	router.ServeHTTP(w, req)
	if w.Code != http.StatusBadRequest {
		t.Fatalf("expected invalid Host on /api/oauth to return 400, got %d", w.Code)
	}

	// Verify bindingStateLinks is bounded to maxBindingStateLinks.
	bindingStateMu.Lock()
	bindingStateLinks = map[string]bindingStateLink{}
	bindingStateMu.Unlock()
	t.Cleanup(func() {
		bindingStateMu.Lock()
		bindingStateLinks = map[string]bindingStateLink{}
		bindingStateMu.Unlock()
	})
	for i := 0; i < maxBindingStateLinks+10; i++ {
		linkBindingTokenToOAuthState("tok-"+string(rune('a'+(i%26)))+string(rune('0'+(i/26)%10))+string(rune('0'+(i/260)%10))+string(rune('0'+(i/2600)%10)), "st")
	}
	bindingStateMu.Lock()
	count := len(bindingStateLinks)
	bindingStateMu.Unlock()
	if count > maxBindingStateLinks {
		t.Fatalf("bindingStateLinks exceeded cap: %d > %d", count, maxBindingStateLinks)
	}
}

// review-2026-12-10: OAuth2FAVerify rotates the csrf_token cookie and deletes
// initialAdminCredentialsPath after a successful 2FA login.
func TestOAuth2FAVerifyRotatesCSRFAndRemovesInitialCredentials(t *testing.T) {
	gin.SetMode(gin.TestMode)
	db := dbcore.GetDBInstance()
	userUUID := "oauth-2fa-verify-user"
	secretKey, err := totp.Generate(totp.GenerateOpts{Issuer: "wait-test", AccountName: "oauth-2fa"})
	if err != nil {
		t.Fatal(err)
	}
	user := models.User{UUID: userUUID, Username: "oauth2fa-user", Passwd: "!", TwoFactor: secretKey.Secret()}
	if err := db.Create(&user).Error; err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		db.Unscoped().Delete(&models.User{}, "uuid = ?", userUUID)
		db.Unscoped().Delete(&models.Session{}, "uuid = ?", userUUID)
	})

	credFile := filepath.Join(t.TempDir(), "initial-admin-credentials.json")
	if err := os.WriteFile(credFile, []byte(`{"username":"admin"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	prevCredPath := initialAdminCredentialsPath
	initialAdminCredentialsPath = credFile
	t.Cleanup(func() { initialAdminCredentialsPath = prevCredPath })

	pendingToken, err := accounts.StorePendingOAuth2FA(userUUID)
	if err != nil {
		t.Fatal(err)
	}
	code, err := totp.GenerateCode(secretKey.Secret(), time.Now())
	if err != nil {
		t.Fatal(err)
	}

	router := gin.New()
	router.POST("/api/oauth/2fa", OAuth2FAVerify)
	req := httptest.NewRequest(http.MethodPost, "/api/oauth/2fa", bytes.NewBufferString(`{"2fa_code":"`+code+`"}`))
	req.Header.Set("Content-Type", "application/json")
	req.AddCookie(&http.Cookie{Name: accounts.PendingOAuth2FACookie, Value: pendingToken})
	req.AddCookie(&http.Cookie{Name: "csrf_token", Value: "pre-login-stale-csrf"})
	w := httptest.NewRecorder()
	router.ServeHTTP(w, req)

	if w.Code != http.StatusOK {
		t.Fatalf("OAuth2FAVerify status=%d body=%s", w.Code, w.Body.String())
	}
	rotatedCSRF := ""
	for _, cookie := range w.Result().Cookies() {
		if cookie.Name == "csrf_token" {
			rotatedCSRF = cookie.Value
		}
	}
	if rotatedCSRF == "" || rotatedCSRF == "pre-login-stale-csrf" {
		t.Fatalf("expected rotated csrf_token cookie, got %q", rotatedCSRF)
	}
	if _, err := os.Stat(credFile); !os.IsNotExist(err) {
		t.Fatalf("expected initialAdminCredentialsPath to be removed after OAuth 2FA login, stat err=%v", err)
	}
}
