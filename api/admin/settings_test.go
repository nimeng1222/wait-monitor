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

func TestEditSettingsRejectsUnsafeCustomInjection(t *testing.T) {
	gin.SetMode(gin.TestMode)

	tests := []struct {
		name    string
		payload map[string]any
	}{
		{
			name: "script tag",
			payload: map[string]any{
				"custom_head": `<script>alert(1)</script>`,
			},
		},
		{
			name: "inline event handler",
			payload: map[string]any{
				"custom_body": `<div onclick="alert(1)"></div>`,
			},
		},
		{
			name: "javascript url",
			payload: map[string]any{
				"custom_head": `<a href="javascript:alert(1)">x</a>`,
			},
		},
		{
			name: "external resource",
			payload: map[string]any{
				"custom_body": `<img src="https://example.com/x.png" />`,
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			router := gin.New()
			router.POST("/api/admin/settings/", func(c *gin.Context) {
				c.Set("uuid", "admin-1")
				EditSettings(c)
			})

			body, _ := json.Marshal(tt.payload)
			req, _ := http.NewRequest(http.MethodPost, "/api/admin/settings/", bytes.NewReader(body))
			req.Header.Set("Content-Type", "application/json")
			w := httptest.NewRecorder()
			router.ServeHTTP(w, req)

			if w.Code != http.StatusBadRequest {
				t.Fatalf("expected unsafe custom injection to be rejected, got %d: %s", w.Code, w.Body.String())
			}
		})
	}
}
