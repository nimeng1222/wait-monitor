package config

import (
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"strings"
)

const apiKeyHashPrefix = "sha256:"

// HashAPIKey 将 API Key 转换为单向摘要，用于持久化存储。
func HashAPIKey(raw string) string {
	normalized := strings.TrimSpace(raw)
	sum := sha256.Sum256([]byte(normalized))
	return apiKeyHashPrefix + hex.EncodeToString(sum[:])
}

// IsAPIKeyHash 判断配置值是否为当前支持的 API Key 哈希格式。
func IsAPIKeyHash(value string) bool {
	trimmed := strings.TrimSpace(value)
	return strings.HasPrefix(trimmed, apiKeyHashPrefix) && len(trimmed) == len(apiKeyHashPrefix)+sha256.Size*2
}

// StoreAPIKey 将 API Key 保存为单向摘要，并清理遗留明文值。
func StoreAPIKey(raw string) error {
	normalized := strings.TrimSpace(raw)
	if normalized == "" {
		return SetMany(map[string]any{
			ApiKeyKey:     "",
			ApiKeyHashKey: "",
		})
	}

	return SetMany(map[string]any{
		ApiKeyKey:     "",
		ApiKeyHashKey: HashAPIKey(normalized),
	})
}

// ValidateAPIKey 校验 API Key，并在命中遗留明文配置时自动迁移到哈希存储。
func ValidateAPIKey(candidate string) (valid bool, migrated bool, err error) {
	normalized := strings.TrimSpace(candidate)
	if normalized == "" {
		return false, false, nil
	}

	storedHash, err := GetAs[string](ApiKeyHashKey, "")
	if err != nil {
		return false, false, err
	}
	if IsAPIKeyHash(storedHash) {
		return subtle.ConstantTimeCompare([]byte(strings.TrimSpace(storedHash)), []byte(HashAPIKey(normalized))) == 1, false, nil
	}

	legacyValue, err := GetAs[string](ApiKeyKey, "")
	if err != nil {
		return false, false, err
	}
	legacyValue = strings.TrimSpace(legacyValue)
	if legacyValue == "" || len(legacyValue) < 12 {
		return false, false, nil
	}
	if subtle.ConstantTimeCompare([]byte(legacyValue), []byte(normalized)) != 1 {
		return false, false, nil
	}
	if err := StoreAPIKey(legacyValue); err != nil {
		return true, false, err
	}
	return true, true, nil
}
