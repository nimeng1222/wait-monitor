package admin

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/wait/wait/config"
	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
)

func TestGeoIPPrivacySettingsValidation(t *testing.T) {
	for _, payload := range []map[string]interface{}{
		{config.GeoIpAllowExternalKey: "true"},
		{config.GeoIpEnabledKey: "true"},
		{config.GeoIpProviderKey: "ip-api"},
		{config.GeoIpProviderKey: "unexpected"},
	} {
		if err := validateSettingsUpdate(payload); err == nil {
			t.Fatalf("invalid GeoIP settings accepted: %v", payload)
		}
	}
	if err := validateSettingsUpdate(map[string]interface{}{config.GeoIpProviderKey: "mmdb", config.GeoIpAllowExternalKey: false}); err != nil {
		t.Fatal(err)
	}
}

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

func TestEditSettingsValidationFailureDoesNotRotateAPIKey(t *testing.T) {
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{})
	if err != nil {
		t.Fatalf("open config database: %v", err)
	}
	if err := config.SetDb(db); err != nil {
		t.Fatalf("initialize config database: %v", err)
	}
	const oldKey = "old-api-key-value-0123456789abcdef0123"
	const newKey = "new-api-key-value-0123456789abcdef0123"
	if err := config.StoreAPIKey(oldKey); err != nil {
		t.Fatalf("store old API key: %v", err)
	}
	t.Cleanup(func() { _ = config.StoreAPIKey("") })

	router := gin.New()
	router.POST("/api/admin/settings/", func(c *gin.Context) {
		c.Set("uuid", "admin-1")
		EditSettings(c)
	})
	body, _ := json.Marshal(map[string]any{
		config.ApiKeyKey: newKey,
		"unknown_key":    "reject the entire request",
	})
	req, _ := http.NewRequest(http.MethodPost, "/api/admin/settings/", bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	router.ServeHTTP(w, req)
	if w.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400: %s", w.Code, w.Body.String())
	}
	if valid, _, err := config.ValidateAPIKey(oldKey); err != nil || !valid {
		t.Fatalf("old key no longer valid: valid=%v err=%v", valid, err)
	}
	if valid, _, err := config.ValidateAPIKey(newKey); err != nil || valid {
		t.Fatalf("new key became valid after rejected request: valid=%v err=%v", valid, err)
	}
}

func TestPrepareSettingsUpdateHashesAPIKeyInSameBatch(t *testing.T) {
	const strongKey = "new-api-key-value-0123456789abcdef0123"
	prepared, err := prepareSettingsUpdate(map[string]interface{}{
		config.ApiKeyKey:   strongKey,
		config.SitenameKey: "example",
	})
	if err != nil {
		t.Fatalf("prepare settings: %v", err)
	}
	if got := prepared[config.ApiKeyKey]; got != "" {
		t.Fatalf("plaintext API key retained: %#v", got)
	}
	if got := prepared[config.ApiKeyHashKey]; got != config.HashAPIKey(strongKey) {
		t.Fatalf("API key hash = %#v", got)
	}
	if got := prepared[config.SitenameKey]; got != "example" {
		t.Fatalf("unrelated setting lost: %#v", got)
	}
}

func TestPrepareSettingsUpdateEnforcesKeyStrengthAndGetSettingsMasks(t *testing.T) {
	if _, err := prepareSettingsUpdate(map[string]interface{}{
		config.ApiKeyKey: "too-short-api-key",
	}); err == nil {
		t.Fatal("expected weak api_key (<32 chars) to be rejected")
	}
	if _, err := prepareSettingsUpdate(map[string]interface{}{
		config.AutoDiscoveryKeyKey: "short-adk",
	}); err == nil {
		t.Fatal("expected weak auto_discovery_key (<16 chars) to be rejected")
	}
	if prepared, err := prepareSettingsUpdate(map[string]interface{}{
		config.ApiKeyKey:           "",
		config.AutoDiscoveryKeyKey: "",
	}); err != nil {
		t.Fatalf("clearing keys should succeed: %v", err)
	} else if prepared[config.ApiKeyHashKey] != "" || prepared[config.AutoDiscoveryKeyKey] != "" {
		t.Fatalf("unexpected cleared payload: %#v", prepared)
	}

	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{})
	if err != nil {
		t.Fatalf("open db: %v", err)
	}
	if err := config.SetDb(db); err != nil {
		t.Fatalf("set db: %v", err)
	}
	const strongAPIKey = "strong-api-key-0123456789abcdef01234567"
	const strongADK = "strong-adk-0123456789"
	if err := config.StoreAPIKey(strongAPIKey); err != nil {
		t.Fatalf("store api key: %v", err)
	}
	if err := config.Set(config.AutoDiscoveryKeyKey, strongADK); err != nil {
		t.Fatalf("store adk: %v", err)
	}

	gin.SetMode(gin.TestMode)
	router := gin.New()
	router.GET("/settings", GetSettings)
	w := httptest.NewRecorder()
	router.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/settings", nil))
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d: %s", w.Code, w.Body.String())
	}
	if strings.Contains(w.Body.String(), strongADK) || strings.Contains(w.Body.String(), strongAPIKey) {
		t.Fatalf("GetSettings leaked secret keys: %s", w.Body.String())
	}
	var env struct {
		Data map[string]any `json:"data"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &env); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if env.Data[config.ApiKeyKey] != "" || env.Data["api_key_configured"] != true {
		t.Fatalf("unexpected api_key fields: %#v", env.Data)
	}
	if env.Data[config.AutoDiscoveryKeyKey] != "" || env.Data["auto_discovery_key_configured"] != true {
		t.Fatalf("unexpected auto_discovery_key fields: %#v", env.Data)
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
