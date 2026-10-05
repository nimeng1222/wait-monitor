package admin

import (
	"bytes"
	"encoding/json"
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

// review-2026-08-16 P3-16: only the dedicated server-side generator may write
// a non-empty credential. The generic settings endpoint cannot bypass it.
func TestShareTokenKeysRequireDedicatedEndpoint(t *testing.T) {
	for _, key := range []string{config.TemporyShareTokenKey, config.TemporyShareTokenExpireAtKey} {
		if _, ok := allowedSettingsKeys[key]; ok {
			t.Errorf("%q must not be writable through generic settings", key)
		}
		if err := validateSettingsUpdate(map[string]interface{}{key: "client-controlled"}); err == nil {
			t.Errorf("generic settings accepted %q", key)
		}
	}
}

// 键名是历史数据里的拼写，改了会让已有部署的分享链接失效。
func TestShareTokenKeyNamesMatchStoredSpelling(t *testing.T) {
	if config.TemporyShareTokenKey != "tempory_share_token" {
		t.Errorf("TemporyShareTokenKey = %q, want tempory_share_token (the spelling already in existing databases)", config.TemporyShareTokenKey)
	}
	if config.TemporyShareTokenExpireAtKey != "tempory_share_token_expire_at" {
		t.Errorf("TemporyShareTokenExpireAtKey = %q, want tempory_share_token_expire_at", config.TemporyShareTokenExpireAtKey)
	}
}

func TestShareTokenLifetimeValidation(t *testing.T) {
	for _, seconds := range []int64{-1, 0, 59, int64(maxShareTokenLifetime/time.Second) + 1} {
		if _, err := validateShareTokenLifetime(seconds); err == nil {
			t.Errorf("lifetime %d unexpectedly accepted", seconds)
		}
	}
	for _, seconds := range []int64{60, 3600, int64(maxShareTokenLifetime / time.Second)} {
		if _, err := validateShareTokenLifetime(seconds); err != nil {
			t.Errorf("lifetime %d rejected: %v", seconds, err)
		}
	}
}

func preserveShareSettings(t *testing.T) {
	t.Helper()
	_ = dbcore.GetDBInstance()
	originalToken, _ := config.GetAs[string](config.TemporyShareTokenKey, "")
	originalExpiry, _ := config.GetAs[int64](config.TemporyShareTokenExpireAtKey, 0)
	t.Cleanup(func() {
		_ = config.SetMany(map[string]any{
			config.TemporyShareTokenKey:         originalToken,
			config.TemporyShareTokenExpireAtKey: originalExpiry,
		})
	})
}

func TestCreateShareTokenGeneratesPersistsAndAudits(t *testing.T) {
	gin.SetMode(gin.TestMode)
	preserveShareSettings(t)
	fixedToken := strings.Repeat("A", sharetoken.EncodedLength)
	fixedNow := time.Unix(1_800_000_000, 0)
	originalGenerate, originalNow, originalAudit := generateShareToken, shareTokenNow, auditShareToken
	t.Cleanup(func() {
		generateShareToken, shareTokenNow, auditShareToken = originalGenerate, originalNow, originalAudit
	})
	generateShareToken = func() (string, error) { return fixedToken, nil }
	shareTokenNow = func() time.Time { return fixedNow }
	var auditMessage string
	auditShareToken = func(_, _, message, _ string) { auditMessage = message }

	router := gin.New()
	router.POST("/api/admin/settings/share-token", func(c *gin.Context) {
		c.Set("uuid", "admin-1")
		CreateShareToken(c)
	})
	body, _ := json.Marshal(map[string]any{"expires_in_seconds": 3600})
	req := httptest.NewRequest(http.MethodPost, "/api/admin/settings/share-token", bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	router.ServeHTTP(w, req)

	if w.Code != http.StatusOK {
		t.Fatalf("status = %d: %s", w.Code, w.Body.String())
	}
	storedToken, _ := config.GetAs[string](config.TemporyShareTokenKey, "")
	storedExpiry, _ := config.GetAs[int64](config.TemporyShareTokenExpireAtKey, 0)
	if storedToken != fixedToken || storedExpiry != fixedNow.Add(time.Hour).Unix() {
		t.Fatalf("stored token state = (%q, %d)", storedToken, storedExpiry)
	}
	if auditMessage != "generated temporary share token" {
		t.Fatalf("audit message = %q", auditMessage)
	}
	if strings.Contains(w.Body.String(), "expires_in_seconds") || !strings.Contains(w.Body.String(), fixedToken) {
		t.Fatalf("unexpected response: %s", w.Body.String())
	}
}

func TestRevokeShareTokenClearsCredentialAndAudits(t *testing.T) {
	gin.SetMode(gin.TestMode)
	preserveShareSettings(t)
	if err := config.SetMany(map[string]any{
		config.TemporyShareTokenKey:         strings.Repeat("A", sharetoken.EncodedLength),
		config.TemporyShareTokenExpireAtKey: time.Now().Add(time.Hour).Unix(),
	}); err != nil {
		t.Fatalf("seed share settings: %v", err)
	}
	originalAudit := auditShareToken
	t.Cleanup(func() { auditShareToken = originalAudit })
	var auditMessage string
	auditShareToken = func(_, _, message, _ string) { auditMessage = message }

	router := gin.New()
	router.DELETE("/api/admin/settings/share-token", func(c *gin.Context) {
		c.Set("uuid", "admin-1")
		RevokeShareToken(c)
	})
	w := httptest.NewRecorder()
	router.ServeHTTP(w, httptest.NewRequest(http.MethodDelete, "/api/admin/settings/share-token", nil))
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d: %s", w.Code, w.Body.String())
	}
	storedToken, _ := config.GetAs[string](config.TemporyShareTokenKey, "missing")
	storedExpiry, _ := config.GetAs[int64](config.TemporyShareTokenExpireAtKey, -1)
	if storedToken != "" || storedExpiry != 0 {
		t.Fatalf("share state not cleared: (%q, %d)", storedToken, storedExpiry)
	}
	if auditMessage != "revoked temporary share token" {
		t.Fatalf("audit message = %q", auditMessage)
	}
}

// 未知键仍然必须被拒绝——放开白名单不等于放开一切。
func TestUnknownSettingsKeyStillRejected(t *testing.T) {
	err := validateSettingsUpdate(map[string]interface{}{"definitely_not_a_setting": "x"})
	if err == nil {
		t.Fatal("unknown keys must still be rejected")
	}
	if !strings.Contains(err.Error(), "definitely_not_a_setting") {
		t.Errorf("error should name the offending key, got: %v", err)
	}
}

// review-2026-07-26 复审
//
// SetTheme 上加的路径校验可以被 POST /api/admin/settings 绕过 —— 它写的是同一个
// theme 配置键，而那条路径原本对值不做任何校验。两个写入口必须用同一套规则。
func TestThemeSettingRejectsTraversal(t *testing.T) {
	for _, theme := range []string{"..", "../..", "a/../..", "foo/bar", `foo\bar`, "théme", ""} {
		err := validateSettingsUpdate(map[string]interface{}{config.ThemeKey: theme})
		if err == nil {
			t.Errorf("theme=%q must be rejected by validateSettingsUpdate", theme)
		}
	}
}

func TestThemeSettingAcceptsValidNames(t *testing.T) {
	for _, theme := range []string{"default", "dark", "my-theme", "my_theme", "Theme2"} {
		if err := validateSettingsUpdate(map[string]interface{}{config.ThemeKey: theme}); err != nil {
			t.Errorf("theme=%q should be accepted, got %v", theme, err)
		}
	}
}

func TestThemeSettingRejectsNonString(t *testing.T) {
	if err := validateSettingsUpdate(map[string]interface{}{config.ThemeKey: 42}); err == nil {
		t.Error("a non-string theme must be rejected")
	}
}
