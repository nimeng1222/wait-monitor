package config

import (
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"strings"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"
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

// APIKeyMatchesCurrent performs a read-only storage check after stream
// registration. Ordinary config caches may be filled by an in-flight read
// started before rotation; they cannot authorize a new stream. review-2026-10-24 S02
func APIKeyMatchesCurrent(candidate string) (bool, error) {
	candidate = strings.TrimSpace(candidate)
	if candidate == "" {
		return false, nil
	}
	values, err := currentAPIKeyValues()
	if err != nil {
		return false, err
	}
	if hash := values[ApiKeyHashKey]; IsAPIKeyHash(hash) {
		return subtle.ConstantTimeCompare([]byte(hash), []byte(HashAPIKey(candidate))) == 1, nil
	}
	legacy := values[ApiKeyKey]
	return len(legacy) >= 12 && subtle.ConstantTimeCompare([]byte(legacy), []byte(candidate)) == 1, nil
}

func currentAPIKeyValues() (map[string]string, error) {
	return readAPIKeyValues(db)
}

func readAPIKeyValues(database *gorm.DB) (map[string]string, error) {
	if database == nil {
		return nil, fmt.Errorf("API key configuration unavailable")
	}
	var items []ConfigItem
	if err := database.Where("key IN ?", []string{ApiKeyHashKey, ApiKeyKey}).Find(&items).Error; err != nil {
		return nil, err
	}
	values := make(map[string]string, len(items))
	for _, item := range items {
		var value string
		if err := json.Unmarshal([]byte(item.Value), &value); err != nil {
			return nil, fmt.Errorf("invalid API key configuration")
		}
		values[item.Key] = strings.TrimSpace(value)
	}
	return values, nil
}

// ValidateAPIKey 校验 API Key，并在命中遗留明文配置时自动迁移到哈希存储。
func ValidateAPIKey(candidate string) (valid bool, migrated bool, err error) {
	normalized := strings.TrimSpace(candidate)
	if normalized == "" {
		return false, false, nil
	}

	values, err := currentAPIKeyValues()
	if err != nil {
		return false, false, err
	}
	storedHash := values[ApiKeyHashKey]
	if IsAPIKeyHash(storedHash) {
		return subtle.ConstantTimeCompare([]byte(strings.TrimSpace(storedHash)), []byte(HashAPIKey(normalized))) == 1, false, nil
	}

	legacyValue := values[ApiKeyKey]
	legacyValue = strings.TrimSpace(legacyValue)
	if legacyValue == "" || len(legacyValue) < 12 {
		return false, false, nil
	}
	if subtle.ConstantTimeCompare([]byte(legacyValue), []byte(normalized)) != 1 {
		return false, false, nil
	}
	// A legacy authentication request must not overwrite a newly rotated key
	// while migrating plaintext storage. Recheck and write in one transaction.
	// A concurrent SQLite writer either wins before this check or causes the
	// transaction to fail closed. review-2026-10-24 S02
	err = db.Transaction(func(tx *gorm.DB) error {
		current, err := readAPIKeyValues(tx)
		if err != nil {
			return err
		}
		if current[ApiKeyKey] != values[ApiKeyKey] || current[ApiKeyHashKey] != values[ApiKeyHashKey] {
			return fmt.Errorf("API key changed during authentication")
		}
		hashJSON, err := json.Marshal(HashAPIKey(legacyValue))
		if err != nil {
			return err
		}
		items := []ConfigItem{{Key: ApiKeyKey, Value: `""`}, {Key: ApiKeyHashKey, Value: string(hashJSON)}}
		return tx.Clauses(clause.OnConflict{Columns: []clause.Column{{Name: "key"}}, DoUpdates: clause.AssignmentColumns([]string{"value"})}).Create(&items).Error
	})
	if err != nil {
		return true, false, err
	}
	invalidateConfigCacheKey(ApiKeyKey)
	invalidateConfigCacheKey(ApiKeyHashKey)
	return true, true, nil
}
