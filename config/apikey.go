package config

import (
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"strings"
	"sync"
	"unicode"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

const (
	apiKeyHashPrefix = "sha256:"
	// review-2026-12-10: minimum key strength thresholds for admin configuration.
	MinAPIKeyLength           = 32
	MinAutoDiscoveryKeyLength = 16
)

var (
	// review-2026-12-10: thread-safe cache for api_key_hash with generation guard
	// against stale in-flight fills (S02) and DB pointer tracking for tests.
	apiKeyCacheMu         sync.RWMutex
	apiKeyCacheLoaded     bool
	apiKeyCacheHash       string
	apiKeyCacheDB         *gorm.DB
	apiKeyCacheGeneration uint64
)

func init() {
	Subscribe(func(event ConfigEvent) {
		if event.IsChanged(ApiKeyHashKey) || event.IsChanged(ApiKeyKey) {
			ResetAPIKeyCache()
		}
	})
}

// ResetAPIKeyCache invalidates the cached api_key_hash and increments the
// generation counter so concurrent pre-rotation reads cannot repopulate stale state.
// review-2026-12-10
func ResetAPIKeyCache() {
	apiKeyCacheMu.Lock()
	apiKeyCacheGeneration++
	apiKeyCacheLoaded = false
	apiKeyCacheHash = ""
	apiKeyCacheDB = nil
	apiKeyCacheMu.Unlock()
}

func getCachedAPIKeyHash(curDB *gorm.DB) (string, bool) {
	if curDB == nil {
		return "", false
	}
	apiKeyCacheMu.RLock()
	defer apiKeyCacheMu.RUnlock()
	if !apiKeyCacheLoaded || apiKeyCacheDB != curDB {
		return "", false
	}
	return apiKeyCacheHash, true
}

func currentAPIKeyCacheGeneration() uint64 {
	apiKeyCacheMu.RLock()
	gen := apiKeyCacheGeneration
	apiKeyCacheMu.RUnlock()
	return gen
}

func setCachedAPIKeyHash(curDB *gorm.DB, hash string, generation uint64) {
	if curDB == nil {
		return
	}
	apiKeyCacheMu.Lock()
	defer apiKeyCacheMu.Unlock()
	if db != curDB || apiKeyCacheGeneration != generation {
		return
	}
	apiKeyCacheLoaded = true
	apiKeyCacheHash = hash
	apiKeyCacheDB = curDB
}

// ValidateAPIKeyStrength enforces minimum length and character hygiene on admin API keys.
// review-2026-12-10
func ValidateAPIKeyStrength(key string) error {
	trimmed := strings.TrimSpace(key)
	if len(trimmed) < MinAPIKeyLength {
		return fmt.Errorf("api_key must be at least %d characters", MinAPIKeyLength)
	}
	if strings.IndexFunc(trimmed, unicode.IsControl) >= 0 {
		return fmt.Errorf("api_key must not contain control characters")
	}
	return nil
}

// ValidateAutoDiscoveryKeyStrength enforces minimum length and character hygiene on auto-discovery keys.
// review-2026-12-10
func ValidateAutoDiscoveryKeyStrength(key string) error {
	trimmed := strings.TrimSpace(key)
	if len(trimmed) < MinAutoDiscoveryKeyLength {
		return fmt.Errorf("auto_discovery_key must be at least %d characters", MinAutoDiscoveryKeyLength)
	}
	if strings.IndexFunc(trimmed, unicode.IsControl) >= 0 {
		return fmt.Errorf("auto_discovery_key must not contain control characters")
	}
	return nil
}

// IsAPIKeyConfigured reports whether a valid hashed or legacy API key is configured.
// review-2026-12-10
func IsAPIKeyConfigured() bool {
	curDB := db
	if curDB == nil {
		return false
	}
	if cachedHash, ok := getCachedAPIKeyHash(curDB); ok {
		return IsAPIKeyHash(cachedHash)
	}
	gen := currentAPIKeyCacheGeneration()
	values, err := readAPIKeyValues(curDB)
	if err != nil {
		return false
	}
	if hash := values[ApiKeyHashKey]; IsAPIKeyHash(hash) {
		setCachedAPIKeyHash(curDB, hash, gen)
		return true
	}
	legacy := strings.TrimSpace(values[ApiKeyKey])
	if legacy == "" {
		setCachedAPIKeyHash(curDB, "", gen)
		return false
	}
	return len(legacy) >= 12
}

// IsAutoDiscoveryKeyConfigured reports whether a non-empty auto_discovery_key is stored.
// review-2026-12-10
func IsAutoDiscoveryKeyConfigured() bool {
	if db == nil {
		return false
	}
	val, err := GetAs[string](AutoDiscoveryKeyKey)
	return err == nil && strings.TrimSpace(val) != ""
}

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
	var err error
	if normalized == "" {
		err = SetMany(map[string]any{
			ApiKeyKey:     "",
			ApiKeyHashKey: "",
		})
	} else {
		err = SetMany(map[string]any{
			ApiKeyKey:     "",
			ApiKeyHashKey: HashAPIKey(normalized),
		})
	}
	ResetAPIKeyCache()
	return err
}

// APIKeyMatchesCurrent performs a read-only storage check after stream
// registration. Ordinary config caches may be filled by an in-flight read
// started before rotation; they cannot authorize a new stream. review-2026-10-24 S02
func APIKeyMatchesCurrent(candidate string) (bool, error) {
	candidate = strings.TrimSpace(candidate)
	if candidate == "" {
		return false, nil
	}
	curDB := db
	values, err := readAPIKeyValues(curDB)
	if err != nil {
		ResetAPIKeyCache()
		return false, err
	}
	// If storage diverged from the in-memory cache (e.g., direct DB update),
	// drop the stale cache entry immediately.
	if cachedHash, ok := getCachedAPIKeyHash(curDB); ok && cachedHash != values[ApiKeyHashKey] {
		ResetAPIKeyCache()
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

	curDB := db
	if cachedHash, ok := getCachedAPIKeyHash(curDB); ok {
		if IsAPIKeyHash(cachedHash) {
			return subtle.ConstantTimeCompare([]byte(cachedHash), []byte(HashAPIKey(normalized))) == 1, false, nil
		}
		return false, false, nil
	}

	gen := currentAPIKeyCacheGeneration()
	values, err := readAPIKeyValues(curDB)
	if err != nil {
		return false, false, err
	}
	storedHash := values[ApiKeyHashKey]
	if IsAPIKeyHash(storedHash) {
		setCachedAPIKeyHash(curDB, storedHash, gen)
		return subtle.ConstantTimeCompare([]byte(strings.TrimSpace(storedHash)), []byte(HashAPIKey(normalized))) == 1, false, nil
	}

	legacyValue := strings.TrimSpace(values[ApiKeyKey])
	if legacyValue == "" {
		setCachedAPIKeyHash(curDB, "", gen)
		return false, false, nil
	}
	if len(legacyValue) < 12 {
		return false, false, nil
	}
	if subtle.ConstantTimeCompare([]byte(legacyValue), []byte(normalized)) != 1 {
		return false, false, nil
	}
	// A legacy authentication request must not overwrite a newly rotated key
	// while migrating plaintext storage. Recheck and write in one transaction.
	// A concurrent SQLite writer either wins before this check or causes the
	// transaction to fail closed. review-2026-10-24 S02
	err = curDB.Transaction(func(tx *gorm.DB) error {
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
	ResetAPIKeyCache()
	return true, true, nil
}
