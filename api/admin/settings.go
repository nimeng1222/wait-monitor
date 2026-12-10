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
	api.APIKeyScopeKey:                   {}, // review-2026-11-30 D1
	config.AutoDiscoveryKeyKey:           {},
	config.ScriptDomainKey:               {},
	config.EulaAcceptedKey:               {},
	config.BaseScriptsURLKey:             {},
	config.GeoIpEnabledKey:               {},
	config.GeoIpProviderKey:              {},
	config.GeoIpAllowExternalKey:         {},
	config.AllowExternalExchangeRatesKey: {},
	config.OAuthEnabledKey:               {},
	config.OAuthProviderKey:              {},
	config.DisablePasswordLoginKey:       {},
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
}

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
	for _, key := range []string{config.GeoIpEnabledKey, config.GeoIpAllowExternalKey, config.AllowExternalExchangeRatesKey} {
		if value, exists := cfg[key]; exists {
			if _, ok := value.(bool); !ok {
				return fmt.Errorf("%s must be a boolean", key)
			}
		}
	}
	if value, exists := cfg[config.GeoIpProviderKey]; exists {
		provider, ok := value.(string)
		if !ok {
			return fmt.Errorf("%s must be a string", config.GeoIpProviderKey)
		}
		switch provider {
		case "", "empty", "mmdb", "ipinfo", "geojs":
		default:
			return fmt.Errorf("unsupported GeoIP provider; use local MMDB or an HTTPS provider")
		}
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

	if rawTpl, exists := cfg[config.NotificationTemplateKey]; exists {
		tpl, ok := rawTpl.(string)
		if !ok {
			return fmt.Errorf("%s must be a string", config.NotificationTemplateKey)
		}
		if len(tpl) > 8*1024 {
			return fmt.Errorf("%s exceeds 8192 bytes", config.NotificationTemplateKey)
		}
	}

	if value, exists := cfg[api.APIKeyScopeKey]; exists {
		scope, ok := value.(string)
		if !ok {
			return fmt.Errorf("%s must be a string", api.APIKeyScopeKey)
		}
		switch strings.ToLower(strings.TrimSpace(scope)) {
		case "", api.APIKeyScopeFull, api.APIKeyScopeReadOnly:
		default:
			return fmt.Errorf("%s must be %q or %q", api.APIKeyScopeKey, api.APIKeyScopeFull, api.APIKeyScopeReadOnly)
		}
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
			// review-2026-12-10 M-H3: enforce minimum API key strength.
			if err := config.ValidateAPIKeyStrength(apiKey); err != nil {
				return nil, err
			}
			prepared[config.ApiKeyHashKey] = config.HashAPIKey(apiKey)
		}
	}
	if rawADK, exists := prepared[config.AutoDiscoveryKeyKey]; exists {
		adk, ok := rawADK.(string)
		if !ok {
			return nil, fmt.Errorf("%s must be a string", config.AutoDiscoveryKeyKey)
		}
		adk = strings.TrimSpace(adk)
		if adk != "" {
			// review-2026-12-10 M-H3: enforce minimum auto-discovery key strength.
			if err := config.ValidateAutoDiscoveryKeyStrength(adk); err != nil {
				return nil, err
			}
		}
		prepared[config.AutoDiscoveryKeyKey] = adk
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

// GetSettings 获取自定义配置
func GetSettings(c *gin.Context) {
	cst, err := config.GetAll()
	if err != nil {
		api.RespondErrorInternal(c, 500, "Failed to get settings", err)
		return
	}
	delete(cst, config.ApiKeyHashKey)
	// review-2026-12-10 M-H2: always mask secrets and report boolean configured flags.
	cst[config.ApiKeyKey] = ""
	cst["api_key_configured"] = config.IsAPIKeyConfigured()
	cst[config.AutoDiscoveryKeyKey] = ""
	cst["auto_discovery_key_configured"] = config.IsAutoDiscoveryKeyConfigured()

	// 分享令牌不回显（review-2026-10-25 D3）：库里只有哈希，明文仅在创建响应
	// 中出现一次；设置页改用派生字段判断"是否已生成/是否过期"。
	delete(cst, config.TemporyShareTokenKey)
	shareActive := false
	if stored, err := config.GetAs[string](config.TemporyShareTokenKey, ""); err == nil && stored != "" {
		if expiresAt, err := config.GetAs[int64](config.TemporyShareTokenExpireAtKey, 0); err == nil {
			shareActive = expiresAt > time.Now().Unix()
		}
	}
	cst[config.TemporyShareTokenActiveKey] = shareActive

	api.RespondSuccess(c, cst)
}

// EditSettings 更新自定义配置
func EditSettings(c *gin.Context) {
	requesterUUID := api.RequesterUUIDFromContext(c)
	if requesterUUID == "" {
		api.RespondError(c, 401, "Unauthorized")
		return
	}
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
	requesterUUID := api.RequesterUUIDFromContext(c)
	if requesterUUID == "" {
		api.RespondError(c, 401, "Unauthorized")
		return
	}
	records.DeleteAll()
	tasks.DeleteAllPingRecords()
	auditlog.Log(c.ClientIP(), requesterUUID, "clear all records", "info")
	api.RespondSuccess(c, nil)
}
