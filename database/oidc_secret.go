package database

import (
	"encoding/json"
	"fmt"
	"strings"

	"github.com/wait/wait/database/dbcore"
	"github.com/wait/wait/database/models"
	"github.com/wait/wait/utils/secretstore"
)

// OIDC Provider 的 addition（oidc_providers.addition）里可能携带 IdP 凭据
// （github/generic 的 client_secret、qq 的 app_key 等）。处理约定与
// utils/messageSender 的通知渠道保持一致：
//
//   - 落库前用 secretstore 整体加密（带 v1: 前缀）；读取时透明解密，
//     历史明文行原样兼容；
//   - 管理端 GET 把敏感字段值替换为 __masked__，凭据不再回到浏览器；
//   - 管理端 SET 收到 __masked__ 时保留库中旧值，避免"看一眼再保存"清空凭据。
//
// review-2026-10-25 N06

const maskedOidcSecret = "__masked__"

// oidcSensitiveFields 按小写比较的敏感键名（覆盖 github/generic/qq 三种
// addition 结构里可能是凭据的字段）。
var oidcSensitiveFields = map[string]bool{
	"client_secret": true,
	"clientsecret":  true,
	"app_key":       true,
	"appkey":        true,
	"api_key":       true,
	"secret":        true,
	"password":      true,
}

func isOidcSensitiveField(key string) bool {
	return oidcSensitiveFields[strings.ToLower(strings.TrimSpace(key))]
}

// encryptOidcAddition 加密待落库的 addition；已是密文则原样返回（幂等）。
func encryptOidcAddition(addition string) (string, error) {
	if addition == "" || strings.HasPrefix(addition, secretstore.CipherPrefix) {
		return addition, nil
	}
	return secretstore.Encrypt(addition)
}

// decryptOidcAddition 解密读出的 addition；无密文前缀视为历史明文。
func decryptOidcAddition(addition string) (string, error) {
	if !strings.HasPrefix(addition, secretstore.CipherPrefix) {
		return addition, nil
	}
	return secretstore.Decrypt(addition)
}

// MaskOidcAddition 把 addition 中的敏感字段值替换为 __masked__（仅替换非空值，
// 保留空值让管理端能看出"未配置"）。解析失败时整体替换为掩码——宁可让管理员
// 重填，也不回显结构未知的内容。
func MaskOidcAddition(addition string) string {
	// review-2026-11-30 P1-7: empty/whitespace additions represent an unconfigured
	// provider and should return "{}" rather than a literal "__masked__" string.
	if strings.TrimSpace(addition) == "" {
		return "{}"
	}
	var fields map[string]any
	if err := json.Unmarshal([]byte(addition), &fields); err != nil {
		return maskedOidcSecret
	}
	for key, value := range fields {
		if !isOidcSensitiveField(key) {
			continue
		}
		if text, ok := value.(string); ok && text != "" {
			fields[key] = maskedOidcSecret
		}
	}
	masked, err := json.Marshal(fields)
	if err != nil {
		return maskedOidcSecret
	}
	return string(masked)
}

// MergeMaskedOidcAddition 用 existing（库中已解密的 addition）替换 incoming 里
// 所有值为 __masked__ 的敏感字段。incoming 不是合法 JSON 对象时原样返回，
// 交给保存路径按既有行为处理。
func MergeMaskedOidcAddition(incoming, existing string) string {
	var incomingFields map[string]any
	if err := json.Unmarshal([]byte(incoming), &incomingFields); err != nil {
		return incoming
	}
	var existingFields map[string]any
	_ = json.Unmarshal([]byte(existing), &existingFields)

	for key, value := range incomingFields {
		text, ok := value.(string)
		if !ok || text != maskedOidcSecret || !isOidcSensitiveField(key) {
			continue
		}
		restored := ""
		for existingKey, existingValue := range existingFields {
			if strings.EqualFold(existingKey, key) {
				if oldText, ok := existingValue.(string); ok {
					restored = oldText
				}
				break
			}
		}
		incomingFields[key] = restored
	}

	merged, err := json.Marshal(incomingFields)
	if err != nil {
		return incoming
	}
	return string(merged)
}

// MigrateLegacyOidcSecrets performs an idempotent startup migration that encrypts
// any legacy plaintext oidc_providers.addition rows using secretstore.
// Rows that are empty or already prefixed with secretstore.CipherPrefix are untouched.
// review-2026-11-30 P1-7
func MigrateLegacyOidcSecrets() error {
	db := dbcore.GetDBInstance()
	if db == nil || !db.Migrator().HasTable(&models.OidcProvider{}) {
		return nil
	}
	var providers []models.OidcProvider
	if err := db.Find(&providers).Error; err != nil {
		return fmt.Errorf("list oidc providers for secret migration: %w", err)
	}
	for _, provider := range providers {
		if strings.TrimSpace(provider.Addition) == "" || strings.HasPrefix(provider.Addition, secretstore.CipherPrefix) {
			continue
		}
		encrypted, err := encryptOidcAddition(provider.Addition)
		if err != nil {
			return fmt.Errorf("encrypt legacy oidc provider %q: %w", provider.Name, err)
		}
		if err := db.Model(&models.OidcProvider{}).Where("name = ?", provider.Name).Update("addition", encrypted).Error; err != nil {
			return fmt.Errorf("update legacy oidc provider %q: %w", provider.Name, err)
		}
	}
	return nil
}
