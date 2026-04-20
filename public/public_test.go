package public

import (
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/wait/wait/config"
	"github.com/wait/wait/database/dbcore"
)

func TestStaticTempKeySetsHttpOnlyCookie(t *testing.T) {
	gin.SetMode(gin.TestMode)
	_ = dbcore.GetDBInstance()

	originalToken, _ := config.GetAs[string]("tempory_share_token", "")
	originalExpireAt, _ := config.GetAs[int64]("tempory_share_token_expire_at", 0)
	defer func() {
		_ = config.SetMany(map[string]any{
			"tempory_share_token":           originalToken,
			"tempory_share_token_expire_at": originalExpireAt,
		})
	}()

	expiresAt := time.Now().Add(5 * time.Minute).Unix()
	if err := config.SetMany(map[string]any{
		"tempory_share_token":           "temporary-share-token",
		"tempory_share_token_expire_at": expiresAt,
	}); err != nil {
		t.Fatalf("failed to seed temporary share token config: %v", err)
	}

	router := gin.New()
	group := router.Group("/")
	Static(group, router.NoRoute)

	req, _ := http.NewRequest(http.MethodGet, "/dashboard?temp_key=temporary-share-token", nil)
	req.Host = "panel.example.test"
	req.RemoteAddr = "127.0.0.1:1234"
	req.Header.Set("X-Forwarded-Proto", "https")
	w := httptest.NewRecorder()
	router.ServeHTTP(w, req)

	if w.Code != http.StatusOK {
		t.Fatalf("expected temp key request to serve spa index, got %d", w.Code)
	}

	var tempCookie *http.Cookie
	for _, cookie := range w.Result().Cookies() {
		if cookie.Name == "temp_key" {
			tempCookie = cookie
			break
		}
	}
	if tempCookie == nil {
		t.Fatal("expected temp_key cookie to be set")
	}
	if !tempCookie.HttpOnly {
		t.Fatalf("expected temp_key cookie to be httpOnly, got %#v", tempCookie)
	}
	if tempCookie.SameSite != http.SameSiteLaxMode {
		t.Fatalf("expected temp_key cookie to use lax same-site, got %#v", tempCookie)
	}
	if !tempCookie.Secure {
		t.Fatalf("expected temp_key cookie to be secure behind forwarded https, got %#v", tempCookie)
	}
}
