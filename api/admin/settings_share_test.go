package admin

import (
	"strings"
	"testing"
	"time"

	"github.com/wait/wait/config"
)

// review-2026-07-26 P0-8
//
// 前端「生成/撤销分享链接」只会 POST tempory_share_token 与
// tempory_share_token_expire_at 这两个键。它们此前不在 allowedSettingsKeys 里，
// EditSettings 一律 400，所以 hasTempAccess 永远返回 false、整个临时分享功能是死的。
//
// 关键在于：既有测试（public/public_test.go）之所以是绿的，是因为它们直接调
// config.SetMany 绕过了 HTTP 处理器。这里刻意走 validateSettingsUpdate ——
// 也就是处理器真正用的那条校验路径。

// 前端 handleGenerateShareLink 发出的确切载荷。
func generatePayload(hours int) map[string]interface{} {
	return map[string]interface{}{
		config.TemporyShareTokenKey:         "0123456789abcdef0123456789abcdef",
		config.TemporyShareTokenExpireAtKey: float64(time.Now().Add(time.Duration(hours) * time.Hour).Unix()),
	}
}

// 前端 handleRevokeShareLink 发出的确切载荷。
func revokePayload() map[string]interface{} {
	return map[string]interface{}{
		config.TemporyShareTokenKey:         "",
		config.TemporyShareTokenExpireAtKey: float64(0),
	}
}

func TestGenerateShareLinkPayloadIsAccepted(t *testing.T) {
	for _, hours := range []int{1, 4, 24, 24 * 7} {
		if err := validateSettingsUpdate(generatePayload(hours)); err != nil {
			t.Fatalf("the exact payload SiteSettingsPage sends for %dh was rejected: %v", hours, err)
		}
	}
}

func TestRevokeShareLinkPayloadIsAccepted(t *testing.T) {
	if err := validateSettingsUpdate(revokePayload()); err != nil {
		t.Fatalf("the exact revoke payload SiteSettingsPage sends was rejected: %v", err)
	}
}

// 固定住回归的形状本身：这两个键必须在白名单里。
func TestShareTokenKeysAreAllowlisted(t *testing.T) {
	for _, key := range []string{config.TemporyShareTokenKey, config.TemporyShareTokenExpireAtKey} {
		if _, ok := allowedSettingsKeys[key]; !ok {
			t.Errorf("%q missing from allowedSettingsKeys; the share-link feature is unreachable without it", key)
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

func TestShareTokenValidationRejectsBadInput(t *testing.T) {
	cases := map[string]map[string]interface{}{
		"token is not a string": {
			config.TemporyShareTokenKey: 12345,
		},
		"token too long": {
			config.TemporyShareTokenKey: strings.Repeat("a", maxShareTokenLength+1),
		},
		"expiry is not a number": {
			config.TemporyShareTokenExpireAtKey: "soon",
		},
		"expiry in the past": {
			config.TemporyShareTokenExpireAtKey: float64(time.Now().Add(-time.Hour).Unix()),
		},
		"expiry effectively never": {
			config.TemporyShareTokenExpireAtKey: float64(time.Now().Add(maxShareTokenLifetime + 24*time.Hour).Unix()),
		},
	}
	for name, payload := range cases {
		if err := validateSettingsUpdate(payload); err == nil {
			t.Errorf("%s: expected rejection, got nil", name)
		}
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
