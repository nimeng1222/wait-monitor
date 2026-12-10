package config

import (
	"errors"
	"fmt"
	"io"
	"strings"
	"time"
	"unicode"

	"golang.org/x/net/html"
)

// review-2026-12-10: strict golang.org/x/net/html tokenizer allowlist validator
// replacing the bypassable 4-regex denylist.
var (
	allowedCustomHTMLTags = map[string]bool{
		"div": true, "span": true, "p": true, "a": true,
		"br": true, "hr": true,
		"strong": true, "em": true, "b": true, "i": true, "u": true, "small": true,
		"code": true, "pre": true,
		"ul": true, "ol": true, "li": true,
		"h1": true, "h2": true, "h3": true, "h4": true, "h5": true, "h6": true,
		"section": true, "footer": true, "header": true, "nav": true, "article": true, "aside": true,
		"img":   true,
		"meta":  true,
		"title": true,
		"link":  true,
	}

	allowedCustomHTMLGlobalAttrs = map[string]bool{
		"class": true,
		"id":    true,
		"title": true,
		"style": true,
	}

	allowedCustomHTMLAnchorTargets = map[string]bool{
		"_blank":  true,
		"_self":   true,
		"_parent": true,
		"_top":    true,
	}

	allowedCustomHTMLLinkRels = map[string]bool{
		"icon":             true,
		"shortcut icon":    true,
		"apple-touch-icon": true,
	}
)

func validateCustomHTMLStyle(raw string) error {
	if strings.IndexFunc(raw, unicode.IsControl) >= 0 {
		return errors.New("custom HTML style must not contain control characters")
	}
	// Reject CSS escapes and comments that can obfuscate url()/expression()/@import.
	if strings.ContainsRune(raw, '\\') || strings.Contains(raw, "/*") || strings.Contains(raw, "*/") {
		return errors.New("custom HTML style must not contain CSS escapes or comments")
	}
	lower := strings.ToLower(raw)
	for _, forbidden := range []string{"url", "expression", "@import", "behavior", "-moz-binding", "javascript", "vbscript", "data:"} {
		if strings.Contains(lower, forbidden) {
			return fmt.Errorf("custom HTML style must not contain %q", forbidden)
		}
	}
	return nil
}

func validateCustomHTMLURL(attrName, raw string, allowMailtoAndFragment bool) error {
	for _, r := range raw {
		if r < 0x20 || r == 0x7f {
			return fmt.Errorf("custom HTML %s must not contain control characters", attrName)
		}
	}
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		if !allowMailtoAndFragment {
			return fmt.Errorf("custom HTML %s must not be empty", attrName)
		}
		return nil
	}
	lower := strings.ToLower(trimmed)
	if strings.HasPrefix(lower, "javascript:") {
		return errors.New("custom HTML must not contain javascript: URLs")
	}
	if strings.HasPrefix(lower, "data:") || strings.HasPrefix(lower, "vbscript:") {
		return errors.New("custom HTML must not contain unsafe URL schemes")
	}
	if strings.HasPrefix(lower, "http://") || strings.HasPrefix(lower, "https://") ||
		strings.HasPrefix(trimmed, "//") || strings.ContainsRune(trimmed, '\\') {
		return errors.New("custom HTML must not load external http(s) resources")
	}
	if allowMailtoAndFragment {
		if strings.HasPrefix(trimmed, "#") {
			return nil
		}
		if strings.HasPrefix(lower, "mailto:") {
			addr := trimmed[len("mailto:"):]
			if addr == "" || strings.ContainsAny(addr, " \t:") {
				return errors.New("custom HTML contains invalid mailto: URL")
			}
			return nil
		}
	} else if strings.HasPrefix(trimmed, "#") {
		return fmt.Errorf("custom HTML %s must be a relative resource path", attrName)
	}

	// Reject any other URI scheme (colon before '/', '?', '#').
	if colonIdx := strings.IndexByte(trimmed, ':'); colonIdx >= 0 {
		slashIdx := strings.IndexByte(trimmed, '/')
		queryIdx := strings.IndexByte(trimmed, '?')
		hashIdx := strings.IndexByte(trimmed, '#')
		if (slashIdx < 0 || colonIdx < slashIdx) &&
			(queryIdx < 0 || colonIdx < queryIdx) &&
			(hashIdx < 0 || colonIdx < hashIdx) {
			return errors.New("custom HTML must not contain unsafe URL schemes")
		}
	}
	return nil
}

func hasDuplicateRawAttributes(raw []byte) bool {
	n := len(raw)
	i := 0
	if i < n && raw[i] == '<' {
		i++
	}
	// Skip tag name.
	for i < n && raw[i] != ' ' && raw[i] != '\t' && raw[i] != '\n' && raw[i] != '\r' && raw[i] != '\f' && raw[i] != '/' && raw[i] != '>' {
		i++
	}
	seen := make(map[string]bool)
	for i < n {
		// Skip whitespace and stray slashes.
		for i < n && (raw[i] == ' ' || raw[i] == '\t' || raw[i] == '\n' || raw[i] == '\r' || raw[i] == '\f' || raw[i] == '/') {
			i++
		}
		if i >= n || raw[i] == '>' {
			break
		}
		// Read attribute name.
		start := i
		for i < n && raw[i] != '=' && raw[i] != ' ' && raw[i] != '\t' && raw[i] != '\n' && raw[i] != '\r' && raw[i] != '\f' && raw[i] != '/' && raw[i] != '>' {
			i++
		}
		if i > start {
			name := strings.ToLower(string(raw[start:i]))
			if seen[name] {
				return true
			}
			seen[name] = true
		}
		// Skip whitespace before '='.
		for i < n && (raw[i] == ' ' || raw[i] == '\t' || raw[i] == '\n' || raw[i] == '\r' || raw[i] == '\f') {
			i++
		}
		if i < n && raw[i] == '=' {
			i++
			for i < n && (raw[i] == ' ' || raw[i] == '\t' || raw[i] == '\n' || raw[i] == '\r' || raw[i] == '\f') {
				i++
			}
			if i < n && (raw[i] == '"' || raw[i] == '\'') {
				quote := raw[i]
				i++
				for i < n && raw[i] != quote {
					i++
				}
				if i < n {
					i++
				}
			} else {
				for i < n && raw[i] != ' ' && raw[i] != '\t' && raw[i] != '\n' && raw[i] != '\r' && raw[i] != '\f' && raw[i] != '>' {
					i++
				}
			}
		}
	}
	return false
}

func ValidateCustomHTML(value string) error {
	trimmed := strings.TrimSpace(value)
	if trimmed == "" {
		return nil
	}
	if strings.ContainsRune(trimmed, '\x00') {
		return errors.New("custom HTML must not contain null bytes")
	}

	z := html.NewTokenizer(strings.NewReader(trimmed))
	inTitle := false

	for {
		tt := z.Next()
		switch tt {
		case html.ErrorToken:
			if z.Err() == io.EOF {
				if inTitle {
					return errors.New("custom HTML contains unclosed <title> tag")
				}
				return nil
			}
			return fmt.Errorf("invalid custom HTML: %w", z.Err())

		case html.TextToken:
			continue

		case html.CommentToken:
			raw := string(z.Raw())
			if len(raw) < 7 || !strings.HasPrefix(raw, "<!--") || !strings.HasSuffix(raw, "-->") {
				return errors.New("custom HTML contains unclosed comment")
			}
			if strings.Contains(strings.ToLower(raw), "[if") {
				return errors.New("custom HTML must not contain conditional comments")
			}

		case html.DoctypeToken:
			return errors.New("custom HTML must not contain DOCTYPE declarations")

		case html.EndTagToken:
			tn, _ := z.TagName()
			tag := strings.ToLower(string(tn))
			if !allowedCustomHTMLTags[tag] {
				if tag == "script" {
					return errors.New("custom HTML must not contain script tags")
				}
				return fmt.Errorf("custom HTML tag <%s> is not allowed", tag)
			}
			if tag == "title" {
				inTitle = false
			}

		case html.StartTagToken, html.SelfClosingTagToken:
			if hasDuplicateRawAttributes(z.Raw()) {
				return errors.New("custom HTML tag must not contain duplicate attributes")
			}
			tn, hasAttr := z.TagName()
			tag := strings.ToLower(string(tn))
			if !allowedCustomHTMLTags[tag] {
				if tag == "script" {
					return errors.New("custom HTML must not contain script tags")
				}
				return fmt.Errorf("custom HTML tag <%s> is not allowed", tag)
			}
			if tag == "title" {
				if tt == html.SelfClosingTagToken {
					return errors.New("custom HTML <title> tag must not be self-closing")
				}
				inTitle = true
			}

			var metaHasName bool
			var linkHasValidRel bool
			var linkHref string

			for hasAttr {
				keyBytes, valBytes, more := z.TagAttr()
				hasAttr = more
				attrKey := strings.ToLower(strings.TrimSpace(string(keyBytes)))
				attrVal := string(valBytes)

				if strings.HasPrefix(attrKey, "on") {
					return errors.New("custom HTML must not contain inline event handlers")
				}
				if attrKey == "formaction" || attrKey == "srcdoc" {
					return fmt.Errorf("custom HTML attribute %q is not allowed", attrKey)
				}

				switch tag {
				case "meta":
					if attrKey == "http-equiv" {
						return errors.New("custom HTML <meta> must not contain http-equiv")
					}
					if attrKey != "name" && attrKey != "content" {
						return fmt.Errorf("custom HTML attribute %q is not allowed on <meta>", attrKey)
					}
					if attrKey == "name" && strings.TrimSpace(attrVal) != "" {
						metaHasName = true
					}
				case "title":
					return fmt.Errorf("custom HTML attribute %q is not allowed on <title>", attrKey)
				case "link":
					switch attrKey {
					case "rel":
						normalizedRel := strings.ToLower(strings.TrimSpace(attrVal))
						if !allowedCustomHTMLLinkRels[normalizedRel] {
							return fmt.Errorf("custom HTML <link rel=%q> is not allowed", attrVal)
						}
						linkHasValidRel = true
					case "href":
						if err := validateCustomHTMLURL("href", attrVal, false); err != nil {
							return err
						}
						linkHref = strings.TrimSpace(attrVal)
					case "type", "sizes":
						// safe icon metadata attributes
					default:
						return fmt.Errorf("custom HTML attribute %q is not allowed on <link>", attrKey)
					}
				default:
					if allowedCustomHTMLGlobalAttrs[attrKey] {
						if attrKey == "style" {
							if err := validateCustomHTMLStyle(attrVal); err != nil {
								return err
							}
						}
						continue
					}
					switch tag {
					case "a":
						switch attrKey {
						case "href":
							if err := validateCustomHTMLURL("href", attrVal, true); err != nil {
								return err
							}
						case "target":
							if !allowedCustomHTMLAnchorTargets[strings.ToLower(strings.TrimSpace(attrVal))] {
								return fmt.Errorf("custom HTML <a target=%q> is not allowed", attrVal)
							}
						case "rel":
							// safe link relation attribute on <a>
						default:
							return fmt.Errorf("custom HTML attribute %q is not allowed on <a>", attrKey)
						}
					case "img":
						switch attrKey {
						case "src":
							if err := validateCustomHTMLURL("src", attrVal, false); err != nil {
								return err
							}
						case "alt", "width", "height":
							// safe image attributes
						default:
							return fmt.Errorf("custom HTML attribute %q is not allowed on <img>", attrKey)
						}
					default:
						return fmt.Errorf("custom HTML attribute %q is not allowed on <%s>", attrKey, tag)
					}
				}
			}

			if tag == "meta" && !metaHasName {
				return errors.New("custom HTML <meta> must include a non-empty name attribute")
			}
			if tag == "link" {
				if !linkHasValidRel {
					return errors.New("custom HTML <link> must include an allowed icon rel attribute")
				}
				if linkHref == "" {
					return errors.New("custom HTML <link> must include a relative href attribute")
				}
			}
		}
	}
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
