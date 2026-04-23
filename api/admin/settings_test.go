package admin

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
)

func TestEditSettingsRejectsUnknownKeys(t *testing.T) {
	gin.SetMode(gin.TestMode)

	router := gin.New()
	router.POST("/api/admin/settings/", func(c *gin.Context) {
		c.Set("uuid", "admin-1")
		EditSettings(c)
	})

	payload := map[string]any{
		"unknown_key": "value",
	}
	body, _ := json.Marshal(payload)
	req, _ := http.NewRequest(http.MethodPost, "/api/admin/settings/", bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	router.ServeHTTP(w, req)

	if w.Code != http.StatusBadRequest {
		t.Fatalf("expected unknown settings key to be rejected, got %d: %s", w.Code, w.Body.String())
	}
}

func TestEditSettingsRejectsOversizedCustomInjection(t *testing.T) {
	gin.SetMode(gin.TestMode)

	router := gin.New()
	router.POST("/api/admin/settings/", func(c *gin.Context) {
		c.Set("uuid", "admin-1")
		EditSettings(c)
	})

	payload := map[string]any{
		"custom_head": strings.Repeat("a", maxCustomInjectionLength+1),
	}
	body, _ := json.Marshal(payload)
	req, _ := http.NewRequest(http.MethodPost, "/api/admin/settings/", bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	router.ServeHTTP(w, req)

	if w.Code != http.StatusBadRequest {
		t.Fatalf("expected oversized custom_head to be rejected, got %d: %s", w.Code, w.Body.String())
	}
}
