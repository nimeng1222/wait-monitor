package admin

import (
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/wait/wait/api"
	"github.com/wait/wait/config"
	"github.com/wait/wait/database/accounts"
	"github.com/wait/wait/database/auditlog"
	"github.com/wait/wait/database/records"
	"github.com/wait/wait/database/tasks"
	"github.com/wait/wait/utils/connectionregistry"

	"github.com/gin-gonic/gin"
)

const maxCustomInjectionLength = 16 * 1024

var allowedSettingsKeys = map[string]struct{}{
	config.SitenameKey:                   {},
	config.DescriptionKey:                {},
	config.AllowCorsKey:                  {},
	config.ThemeKey:                      {},
	config.PrivateSiteKey:                {},
	config.ApiKeyKey:                     {},
	config.AutoDiscoveryKeyKey:           {},
	config.ScriptDomainKey:               {},
	config.SendIpAddrToGuestKey:          {},
	config.EulaAcceptedKey:               {},
	config.BaseScriptsURLKey:             {},
	config.GeoIpEnabledKey:               {},
	config.GeoIpProviderKey:              {},
	config.NezhaCompatEnabledKey:         {},
	config.NezhaCompatListenKey:          {},
	config.OAuthEnabledKey:               {},
	config.OAuthProviderKey:              {},
	config.DisablePasswordLoginKey:       {},
	config.AllowRemoteExecKey:            {},
	config.AllowTerminalAccessKey:        {},
	config.CustomHeadKey:                 {},
	config.CustomBodyKey:                 {},
	config.NotificationEnabledKey:        {},
	config.NotificationMethodKey:         {},
	config.NotificationTemplateKey:       {},
	config.ExpireNotificationEnabledKey:  {},
	config.ExpireNotificationLeadDaysKey: {},
	config.LoginNotificationKey:          {},
	config.TrafficLimitPercentageKey:     {},
	config.RecordEnabledKey:              {},
	config.RecordPreserveTimeKey:         {},
	config.PingRecordPreserveTimeKey:     {},
	// 临时分享链接：前端「生成/撤销分享链接」只会 POST 这两个键。
	// 它们此前不在白名单里，于是 EditSettings 一律 400，整个分享功能从未可用过，
	// hasTempAccess 永远返回 false。已有测试之所以是绿的，是因为它们直接调
	// config.SetMany 绕过了 HTTP 处理器。review-2026-07-26 P0-8
	config.TemporyShareTokenKey:         {},
	config.TemporyShareTokenExpireAtKey: {},
}

// maxShareTokenLength 限制分享 token 长度：前端生成的是 32 字符随机串。
const maxShareTokenLength = 128

// maxShareTokenLifetime 限制分享链接的最长有效期，避免写入一个实际上永不过期的值。
const maxShareTokenLifetime = 90 * 24 * time.Hour

func validateSettingsUpdate(cfg map[string]interface{}) error {
	unknownKeys := make([]string, 0)
	for key := range cfg {
		if _, ok := allowedSettingsKeys[key]; !ok {
			unknownKeys = append(unknownKeys, key)
		}
	}
	if len(unknownKeys) > 0 {
		sort.Strings(unknownKeys)
		return fmt.Errorf("unknown settings keys: %s", strings.Join(unknownKeys, ", "))
	}
	for _, key := range []string{config.CustomHeadKey, config.CustomBodyKey} {
		raw, exists := cfg[key]
		if !exists {
			continue
		}
		value, ok := raw.(string)
		if !ok {
			return fmt.Errorf("%s must be a string", key)
		}
		if len(value) > maxCustomInjectionLength {
			return fmt.Errorf("%s exceeds %d bytes", key, maxCustomInjectionLength)
		}
		if err := config.ValidateCustomHTML(value); err != nil {
			return fmt.Errorf("%s %w", key, err)
		}
	}

	if err := validateShareTokenSettings(cfg); err != nil {
		return err
	}
	if err := validateThemeSetting(cfg); err != nil {
		return err
	}
	return nil
}

func validateLoginMethodSettings(cfg map[string]interface{}) error {
	_, changesPasswordLogin := cfg[config.DisablePasswordLoginKey]
	_, changesOAuth := cfg[config.OAuthEnabledKey]
	if !changesPasswordLogin && !changesOAuth {
		return nil
	}

	disablePassword, err := config.GetAs[bool](config.DisablePasswordLoginKey, false)
	if err != nil {
		return fmt.Errorf("read %s: %w", config.DisablePasswordLoginKey, err)
	}
	oauthEnabled, err := config.GetAs[bool](config.OAuthEnabledKey, false)
	if err != nil {
		return fmt.Errorf("read %s: %w", config.OAuthEnabledKey, err)
	}
	if raw, ok := cfg[config.DisablePasswordLoginKey]; ok {
		value, valid := raw.(bool)
		if !valid {
			return fmt.Errorf("%s must be a boolean", config.DisablePasswordLoginKey)
		}
		disablePassword = value
	}
	if raw, ok := cfg[config.OAuthEnabledKey]; ok {
		value, valid := raw.(bool)
		if !valid {
			return fmt.Errorf("%s must be a boolean", config.OAuthEnabledKey)
		}
		oauthEnabled = value
	}

	if disablePassword && !oauthEnabled {
		return fmt.Errorf("at least one administrator login method must remain enabled")
	}
	if disablePassword {
		hasBinding, err := accounts.HasSSOBoundAccount()
		if err != nil {
			return fmt.Errorf("check SSO bindings: %w", err)
		}
		if !hasBinding {
			return fmt.Errorf("cannot disable password login without an SSO-bound account")
		}
	}
	return nil
}

func prepareSettingsUpdate(cfg map[string]interface{}) (map[string]interface{}, error) {
	if err := validateSettingsUpdate(cfg); err != nil {
		return nil, err
	}
	if err := validateLoginMethodSettings(cfg); err != nil {
		return nil, err
	}

	prepared := make(map[string]interface{}, len(cfg)+1)
	for key, value := range cfg {
		prepared[key] = value
	}
	if rawAPIKey, exists := prepared[config.ApiKeyKey]; exists {
		apiKey, ok := rawAPIKey.(string)
		if !ok {
			return nil, fmt.Errorf("%s must be a string", config.ApiKeyKey)
		}
		apiKey = strings.TrimSpace(apiKey)
		prepared[config.ApiKeyKey] = ""
		if apiKey == "" {
			prepared[config.ApiKeyHashKey] = ""
		} else {
			prepared[config.ApiKeyHashKey] = config.HashAPIKey(apiKey)
		}
	}
	return prepared, nil
}

// validateThemeSetting 校验 theme 键的值。
//
// SetTheme 加了 isValidThemeShort/resolveThemeDir 的校验，但 theme 这个配置键
// 同样可以经 POST /api/admin/settings 写入，那条路径原本不做任何值校验 ——
// 于是 SetTheme 上的防线可以被绕过，写进一个带路径穿越的主题名，
// 后续按该名字拼路径的代码（public.go 的主题解析）就会拿到越界路径。
// 两个写入口必须用同一套规则。review-2026-07-26 复审
func validateThemeSetting(cfg map[string]interface{}) error {
	raw, exists := cfg[config.ThemeKey]
	if !exists {
		return nil
	}
	theme, ok := raw.(string)
	if !ok {
		return fmt.Errorf("%s must be a string", config.ThemeKey)
	}
	// "default" 是内置主题，不落在 ./data/theme 下，isValidThemeShort 会拒绝它。
	if theme == "default" {
		return nil
	}
	if !isValidThemeShort(theme) {
		return fmt.Errorf("%s must contain only letters, digits, underscore or hyphen", config.ThemeKey)
	}
	return nil
}

// validateShareTokenSettings 校验临时分享链接的两个字段。
//
// token 必须是字符串且长度有界；过期时间必须是数字，且要么是 0（表示撤销），
// 要么落在「现在 ~ 现在+maxShareTokenLifetime」之间——否则一次误写就能造出一个
// 事实上永不过期的公开访问入口。review-2026-07-26 P0-8
func validateShareTokenSettings(cfg map[string]interface{}) error {
	if raw, exists := cfg[config.TemporyShareTokenKey]; exists {
		token, ok := raw.(string)
		if !ok {
			return fmt.Errorf("%s must be a string", config.TemporyShareTokenKey)
		}
		if len(token) > maxShareTokenLength {
			return fmt.Errorf("%s exceeds %d characters", config.TemporyShareTokenKey, maxShareTokenLength)
		}
	}

	raw, exists := cfg[config.TemporyShareTokenExpireAtKey]
	if !exists {
		return nil
	}
	var expireAt int64
	switch v := raw.(type) {
	case float64: // encoding/json 把数字解成 float64
		expireAt = int64(v)
	case int64:
		expireAt = v
	case int:
		expireAt = int64(v)
	default:
		return fmt.Errorf("%s must be a unix timestamp in seconds", config.TemporyShareTokenExpireAtKey)
	}
	if expireAt == 0 { // 撤销
		return nil
	}
	now := time.Now()
	if expireAt < now.Unix() {
		return fmt.Errorf("%s must not be in the past", config.TemporyShareTokenExpireAtKey)
	}
	if expireAt > now.Add(maxShareTokenLifetime).Unix() {
		return fmt.Errorf("%s must be within %s from now", config.TemporyShareTokenExpireAtKey, maxShareTokenLifetime)
	}
	return nil
}

// GetSettings 获取自定义配置
func GetSettings(c *gin.Context) {
	cst, err := config.GetAll()
	if err != nil {
		api.RespondErrorInternal(c, 500, "Failed to get settings", err)
		return
	}
	delete(cst, config.ApiKeyHashKey)
	cst[config.ApiKeyKey] = ""
	api.RespondSuccess(c, cst)
}

// EditSettings 更新自定义配置
func EditSettings(c *gin.Context) {
	cfg := make(map[string]interface{})
	if err := c.ShouldBindJSON(&cfg); err != nil {
		api.RespondErrorInternal(c, 400, "Invalid or missing request body", err)
		return
	}
	releaseLoginMethodLock := func() {}
	if _, changesPasswordLogin := cfg[config.DisablePasswordLoginKey]; changesPasswordLogin {
		releaseLoginMethodLock = accounts.AcquireLoginMethodChangeLock()
	} else if _, changesOAuth := cfg[config.OAuthEnabledKey]; changesOAuth {
		releaseLoginMethodLock = accounts.AcquireLoginMethodChangeLock()
	}
	defer releaseLoginMethodLock()

	_, rotatesAPIKey := cfg[config.ApiKeyKey]
	prepared, err := prepareSettingsUpdate(cfg)
	if err != nil {
		api.RespondErrorInternal(c, 400, "Invalid settings payload", err)
		return
	}

	if err := config.SetMany(prepared); err != nil {
		api.RespondErrorInternal(c, 500, "Failed to update settings", err)
		return
	}
	if rotatesAPIKey {
		connectionregistry.RevokeAPIKeyAdmins()
	}

	requesterUUID := api.RequesterUUIDFromContext(c)
	if requesterUUID == "" {
		api.RespondError(c, 401, "Unauthorized")
		return
	}
	message := "update settings: "
	for key := range cfg {
		message += key + ", "
	}
	if len(message) > 2 {
		message = message[:len(message)-2]
	}
	auditlog.Log(c.ClientIP(), requesterUUID, message, "info")
	api.RespondSuccess(c, nil)
}

func ClearAllRecords(c *gin.Context) {
	records.DeleteAll()
	tasks.DeleteAllPingRecords()
	requesterUUID := api.RequesterUUIDFromContext(c)
	if requesterUUID == "" {
		api.RespondError(c, 401, "Unauthorized")
		return
	}
	auditlog.Log(c.ClientIP(), requesterUUID, "clear all records", "info")
	api.RespondSuccess(c, nil)
}
