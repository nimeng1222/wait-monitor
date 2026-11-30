package config

import (
	"errors"
	"regexp"
	"strings"
	"time"
)

var (
	unsafeCustomHTMLScriptPattern           = regexp.MustCompile(`(?is)<\s*/?\s*script\b`)
	unsafeCustomHTMLEventAttributePattern   = regexp.MustCompile(`(?i)\bon[a-z0-9_-]+\s*=`)
	unsafeCustomHTMLJavascriptURLPattern    = regexp.MustCompile(`(?i)javascript\s*:`)
	unsafeCustomHTMLExternalResourcePattern = regexp.MustCompile(`(?i)\b(?:src|href)\s*=\s*['"]?\s*(?:https?:)?//`)
)

func ValidateCustomHTML(value string) error {
	trimmed := strings.TrimSpace(value)
	if trimmed == "" {
		return nil
	}
	if unsafeCustomHTMLScriptPattern.MatchString(trimmed) {
		return errors.New("custom HTML must not contain script tags")
	}
	if unsafeCustomHTMLEventAttributePattern.MatchString(trimmed) {
		return errors.New("custom HTML must not contain inline event handlers")
	}
	if unsafeCustomHTMLJavascriptURLPattern.MatchString(trimmed) {
		return errors.New("custom HTML must not contain javascript: URLs")
	}
	if unsafeCustomHTMLExternalResourcePattern.MatchString(trimmed) {
		return errors.New("custom HTML must not load external http(s) resources")
	}
	return nil
}

type Legacy struct {
	ID                uint   `json:"id,omitempty"`                                        // 1
	Sitename          string `json:"sitename" default:"wait"`                             // 站点名称，默认 "wait"
	Description       string `json:"description" default:"A simple server monitor tool."` // 站点描述
	AllowCors         bool   `json:"allow_cors" default:"false"`                          // 是否允许跨域，默认 false
	Theme             string `json:"theme" default:"default"`                             // 主题名称，默认 'default'
	PrivateSite       bool   `json:"private_site" default:"false"`                        // 是否为私有站点，默认 false
	ApiKey            string `json:"api_key" default:""`                                  // API 密钥，默认空字符串
	AutoDiscoveryKey  string `json:"auto_discovery_key" default:""`                       // 自动发现密钥
	ScriptDomain      string `json:"script_domain" default:""`                            // 自定义脚本域名
	EulaAccepted      bool   `json:"eula_accepted" default:"false"`
	BaseScriptsURLKey string `json:"base_scripts_url" default:""`
	// GeoIP 配置
	// 外部查询需要单独授权，旧配置升级后也不会默认向第三方发送节点 IP。
	// review-2026-10-24 S06
	GeoIpEnabled               bool   `json:"geo_ip_enabled" default:"false"`
	GeoIpProvider              string `json:"geo_ip_provider" default:"mmdb"` // empty, mmdb, ipinfo, geojs; legacy ip-api is disabled
	GeoIpAllowExternal         bool   `json:"geo_ip_allow_external" default:"false"`
	AllowExternalExchangeRates bool   `json:"allow_external_exchange_rates" default:"false"`
	// OAuth 配置
	OAuthEnabled         bool   `json:"o_auth_enabled" default:"false"`
	OAuthProvider        string `json:"o_auth_provider" default:"github"`
	DisablePasswordLogin bool   `json:"disable_password_login" default:"false"`
	// 自定义美化
	CustomHead string `json:"custom_head" default:""`
	CustomBody string `json:"custom_body" default:""`
	// 通知
	NotificationEnabled        bool    `json:"notification_enabled" default:"false"` // 通知总开关（默认关闭，避免新装即推送）
	NotificationMethod         string  `json:"notification_method" default:"none"`
	NotificationTemplate       string  `json:"notification_template" default:"{{emoji}}{{emoji}}{{emoji}}\nEvent: {{event}}\nClients: {{client}}\nMessage: {{message}}\nTime: {{time}}"`
	ExpireNotificationEnabled  bool    `json:"expire_notification_enabled" default:"false"` // 是否启用过期通知（默认关闭）
	ExpireNotificationLeadDays int     `json:"expire_notification_lead_days" default:"7"`   // 过期前多少天通知，默认7天
	LoginNotification          bool    `json:"login_notification" default:"false"`          // 登录通知（默认关闭）
	TrafficLimitPercentage     float64 `json:"traffic_limit_percentage" default:"80.00"`    // 流量限制百分比，默认80.00%
	// Record
	RecordEnabled          bool `json:"record_enabled" default:"true"`          // 是否启用记录功能
	RecordPreserveTime     int  `json:"record_preserve_time" default:"720"`     // 记录保留时间，单位小时，默认30天
	PingRecordPreserveTime int  `json:"ping_record_preserve_time" default:"24"` // Ping 记录保留时间，单位小时，默认1天
	UpdatedAt              time.Time
}

const (
	SitenameKey                   = "sitename"
	DescriptionKey                = "description"
	AllowCorsKey                  = "allow_cors"
	ThemeKey                      = "theme"
	PrivateSiteKey                = "private_site"
	ApiKeyKey                     = "api_key"
	ApiKeyHashKey                 = "api_key_hash"
	AutoDiscoveryKeyKey           = "auto_discovery_key"
	ScriptDomainKey               = "script_domain"
	EulaAcceptedKey               = "eula_accepted"
	BaseScriptsURLKey             = "base_scripts_url"
	GeoIpEnabledKey               = "geo_ip_enabled"
	GeoIpProviderKey              = "geo_ip_provider"
	GeoIpAllowExternalKey         = "geo_ip_allow_external"
	AllowExternalExchangeRatesKey = "allow_external_exchange_rates"
	OAuthEnabledKey               = "o_auth_enabled"
	OAuthProviderKey              = "o_auth_provider"
	DisablePasswordLoginKey       = "disable_password_login"
	CustomHeadKey                 = "custom_head"
	CustomBodyKey                 = "custom_body"
	NotificationEnabledKey        = "notification_enabled"
	NotificationMethodKey         = "notification_method"
	NotificationTemplateKey       = "notification_template"
	ExpireNotificationEnabledKey  = "expire_notification_enabled"
	ExpireNotificationLeadDaysKey = "expire_notification_lead_days"
	LoginNotificationKey          = "login_notification"
	TrafficLimitPercentageKey     = "traffic_limit_percentage"
	RecordEnabledKey              = "record_enabled"
	RecordPreserveTimeKey         = "record_preserve_time"
	PingRecordPreserveTimeKey     = "ping_record_preserve_time"
	UpdatedAtKey                  = "updated_at"

	// 临时分享链接。拼写沿用历史数据里已有的 "tempory"（而非 temporary），
	// 改名会让已有部署的分享链接失效。消费方见 api/Auth.go 的 hasTempAccess
	// 与 public/public.go 的 temp_key cookie 逻辑。review-2026-07-26 P0-8
	TemporyShareTokenKey         = "tempory_share_token"
	TemporyShareTokenExpireAtKey = "tempory_share_token_expire_at"
	// TemporyShareTokenActiveKey 是设置接口的**派生**只读字段：令牌本身只存
	// 哈希且不回显（review-2026-10-25 D3），前端据它显示"是否已生成"。
	TemporyShareTokenActiveKey = "tempory_share_token_active"
)

func (Legacy) TableName() string {
	return "configs"
}

// Decrepted
/*
func Update(cst map[string]interface{}) error {
	oldConfig, _ := GetManyAs[Legacy]()
	// Proceed with update
	cst["updated_at"] = time.Now().Unix()
	delete(cst, "created_at")
	delete(cst, "CreatedAt")

	// 至少有一种登录方式启用
	newDisablePasswordLogin := oldConfig.DisablePasswordLogin
	newOAuthEnabled := oldConfig.OAuthEnabled
	if val, exists := cst["disable_password_login"]; exists {
		newDisablePasswordLogin = val.(bool)
	}
	if val, exists := cst["o_auth_enabled"]; exists {
		newOAuthEnabled = val.(bool)
	}
	if newDisablePasswordLogin && !newOAuthEnabled {
		return errors.New("at least one login method must be enabled (password/oauth)")
	}
	// 没绑定账号也不能禁用
	if newDisablePasswordLogin {
		usr := &models.User{}
		if err := Db.Model(&models.User{}).First(usr).Error; err != nil {
			return errors.Join(err, errors.New("failed to retrieve user"))
		}
		if usr.SSOID == "" {
			return errors.New("cannot disable password login when no SSO-bound account exists")
		}
	}
	err := Db.Transaction(func(tx *gorm.DB) error {
		if err := tx.Model(&models.Config{}).Where("id = ?", oldConfig.ID).Updates(cst).Error; err != nil {
			return errors.Join(err, errors.New("failed to update configuration"))
		}
		newConfig := &models.Config{}
		if err := tx.Where("id = ?", oldConfig.ID).First(newConfig).Error; err != nil {
			return errors.Join(err, errors.New("failed to retrieve updated configuration"))
		}
		//publishEvent(oldConfig, *newConfig)
		return nil
	})
	if err != nil {
		return err
	}
	return nil
}
*/
