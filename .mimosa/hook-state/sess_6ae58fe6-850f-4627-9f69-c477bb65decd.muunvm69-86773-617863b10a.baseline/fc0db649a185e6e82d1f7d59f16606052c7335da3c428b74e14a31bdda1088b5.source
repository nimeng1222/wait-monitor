package api

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/wait/wait/config"
	"github.com/wait/wait/database/dbcore"
	"github.com/wait/wait/utils/sharetoken"
)

func TestHasTempAccessUsesTempKeyCookie(t *testing.T) {
	gin.SetMode(gin.TestMode)
	_ = dbcore.GetDBInstance()

	originalToken, _ := config.GetAs[string]("tempory_share_token", "")
	originalExpire, _ := config.GetAs[int64]("tempory_share_token_expire_at", 0)
	defer func() {
		_ = config.SetMany(map[string]any{
			"tempory_share_token":           originalToken,
			"tempory_share_token_expire_at": originalExpire,
		})
	}()

	allowKey := strings.Repeat("A", sharetoken.EncodedLength)
	_ = config.SetMany(map[string]any{
		"tempory_share_token":           allowKey,
		"tempory_share_token_expire_at": time.Now().Add(5 * time.Minute).Unix(),
	})

	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	req, _ := http.NewRequest(http.MethodGet, "/", nil)
	req.AddCookie(&http.Cookie{Name: "temp_key", Value: allowKey})
	c.Request = req

	if !hasTempAccess(c) {
		t.Fatal("expected hasTempAccess to accept matching temp_key cookie")
	}
}

func TestRequireCSRFMiddlewareRejectsMismatchedToken(t *testing.T) {
	gin.SetMode(gin.TestMode)
	_ = dbcore.GetDBInstance()

	router := gin.New()
	router.POST("/csrf", RequireCSRF(), func(c *gin.Context) {
		c.Status(http.StatusNoContent)
	})

	req, _ := http.NewRequest(http.MethodPost, "/csrf", nil)
	req.Header.Set("X-CSRF-Token", "header-token")
	req.AddCookie(&http.Cookie{Name: "session_token", Value: "sess-token"})
	req.AddCookie(&http.Cookie{Name: "csrf_token", Value: "cookie-token"})
	w := httptest.NewRecorder()
	router.ServeHTTP(w, req)

	if w.Code != http.StatusForbidden {
		t.Fatalf("expected 403 when csrf header/cookie mismatch, got %d", w.Code)
	}
}
