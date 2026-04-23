package public

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/wait/wait/config"
	"github.com/wait/wait/database/dbcore"
)

func TestGetPublicSettingsAllowsMatchingTempKeyCookie(t *testing.T) {
	gin.SetMode(gin.TestMode)
	_ = dbcore.GetDBInstance()

	originalToken, _ := config.GetAs[string]("tempory_share_token", "")
	originalExpire, _ := config.GetAs[int64]("tempory_share_token_expire_at", 0)
	originalPrivate, _ := config.GetAs[bool](config.PrivateSiteKey, false)
	defer func() {
		_ = config.SetMany(map[string]any{
			"tempory_share_token":           originalToken,
			"tempory_share_token_expire_at": originalExpire,
			config.PrivateSiteKey:           originalPrivate,
		})
	}()

	const allowKey = "share-token-123"
	if err := config.SetMany(map[string]any{
		"tempory_share_token":           allowKey,
		"tempory_share_token_expire_at": time.Now().Add(5 * time.Minute).Unix(),
		config.PrivateSiteKey:           true,
	}); err != nil {
		t.Fatalf("failed to seed public settings config: %v", err)
	}

	router := gin.New()
	router.GET("/api/public", GetPublicSettings)

	req, _ := http.NewRequest(http.MethodGet, "/api/public", nil)
	req.AddCookie(&http.Cookie{Name: "temp_key", Value: allowKey})
	w := httptest.NewRecorder()
	router.ServeHTTP(w, req)

	if w.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", w.Code, w.Body.String())
	}

	var response struct {
		Status string                 `json:"status"`
		Data   map[string]interface{} `json:"data"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &response); err != nil {
		t.Fatalf("failed to decode response: %v", err)
	}

	privateSite, _ := response.Data[config.PrivateSiteKey].(bool)
	if privateSite {
		t.Fatalf("expected matching temp key cookie to expose public view, got %#v", response.Data)
	}
}
