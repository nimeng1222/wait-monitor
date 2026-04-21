package client

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/wait/wait/config"
	"github.com/wait/wait/database/dbcore"
)

func TestRegisterClientRejectsMismatchedAuthorization(t *testing.T) {
	gin.SetMode(gin.TestMode)
	_ = dbcore.GetDBInstance()

	originalKey, _ := config.GetAs[string](config.AutoDiscoveryKeyKey, "")
	defer func() {
		_ = config.SetMany(map[string]any{config.AutoDiscoveryKeyKey: originalKey})
	}()

	_ = config.SetMany(map[string]any{config.AutoDiscoveryKeyKey: "auto-key-123456"})

	router := gin.New()
	router.POST("/register", RegisterClient)

	req, _ := http.NewRequest(http.MethodPost, "/register", nil)
	req.Header.Set("Authorization", "Bearer auto-key-xxxxxx")
	w := httptest.NewRecorder()
	router.ServeHTTP(w, req)

	if w.Code != http.StatusForbidden {
		t.Fatalf("expected 403 for invalid autodiscovery authorization, got %d", w.Code)
	}
}
