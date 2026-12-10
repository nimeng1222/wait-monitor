package clients

import (
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/wait/wait/common"
	"github.com/wait/wait/database/dbcore"
	"github.com/wait/wait/database/models"
	"github.com/wait/wait/database/trafficstate"
	"github.com/wait/wait/utils"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"

	"github.com/google/uuid"
)

// --- client token 哈希存储（audit-M1，参照 accounts/sessions.go 的成熟模式） ---
//
// client token 是 agent 认证的唯一凭据。原先以明文存库（DB 泄露即全员沦陷），
// 现改为存 sha256 哈希，明文 token 仅在创建时一次性返回。
// 存量明文 token 在首次认证查询时惰性迁移为哈希，迁移完成前兼容明文比对。

const tokenHashPrefix = "sha256:"

var (
	// review-2026-11-30 / review-2026-12-10: allow migrateLegacyClientTokens to retry
	// if an earlier DB query or update failed, and track the DB pointer so test DB
	// swaps via OverrideDBForTest do not skip migration.
	tokenMigrationMu   sync.Mutex
	tokenMigrationDone bool
	tokenMigrationDB   *gorm.DB
)

// tokenStorageValue 返回 token 的存储值：已哈希则原样，否则计算 sha256 哈希。
func tokenStorageValue(token string) string {
	if token == "" {
		return ""
	}
	if strings.HasPrefix(token, tokenHashPrefix) {
		return token
	}
	sum := sha256.Sum256([]byte(token))
	return tokenHashPrefix + base64.RawURLEncoding.EncodeToString(sum[:])
}

// tokenLookupCandidates 返回明文凭据的认证查询候选值：优先哈希值，兼容未迁移的明文。
// 已带存储前缀的值只能来自数据库，绝不能作为 agent 出示的凭据使用，否则数据库
// 泄露后攻击者可直接提交摘要完成 pass-the-hash。
func tokenLookupCandidates(token string) []string {
	if token == "" || strings.HasPrefix(token, tokenHashPrefix) {
		return nil
	}
	return []string{tokenStorageValue(token), token}
}

// TokenMatches 判断库中存储值 stored 与请求出示的 token presented 是否匹配：
// 明文 presented 的哈希或原值与 stored 相等即视为匹配（兼容未迁移的明文记录）。
// presented 若已经是存储摘要则始终拒绝，防止 pass-the-hash。
func TokenMatches(stored, presented string) bool {
	for _, candidate := range tokenLookupCandidates(presented) {
		if subtle.ConstantTimeCompare([]byte(stored), []byte(candidate)) == 1 {
			return true
		}
	}
	return false
}

// migrateLegacyClientTokensErr hashes any legacy plaintext client tokens in db.
// Idempotent per *gorm.DB pointer; retries on transient errors until all rows succeed.
// review-2026-12-10
func migrateLegacyClientTokensErr(db *gorm.DB) error {
	tokenMigrationMu.Lock()
	defer tokenMigrationMu.Unlock()
	if db == nil {
		return nil
	}
	if tokenMigrationDone && tokenMigrationDB == db {
		return nil
	}
	var clients []models.Client
	if err := db.Select("uuid, token").Find(&clients).Error; err != nil {
		return err
	}
	var firstErr error
	for _, c := range clients {
		if c.Token == "" || strings.HasPrefix(c.Token, tokenHashPrefix) {
			continue
		}
		if err := db.Model(&models.Client{}).Where("uuid = ?", c.UUID).Update("token", tokenStorageValue(c.Token)).Error; err != nil {
			if firstErr == nil {
				firstErr = err
			}
		}
	}
	if firstErr != nil {
		return firstErr
	}
	tokenMigrationDone = true
	tokenMigrationDB = db
	return nil
}

// migrateLegacyClientTokens 一次性将存量明文 token 迁移为哈希（幂等）。
// review-2026-11-30: retries on transient DB errors until every row succeeds.
func migrateLegacyClientTokens(db *gorm.DB) {
	_ = migrateLegacyClientTokensErr(db)
}

// MigrateLegacyClientTokens performs startup migration of any legacy plaintext
// client tokens to SHA-256 hashes. Resets automatically when the underlying DB
// instance pointer changes (e.g., OverrideDBForTest). review-2026-12-10
func MigrateLegacyClientTokens() error {
	return migrateLegacyClientTokensErr(dbcore.GetDBInstance())
}

const (
	legacyTrafficLimitThreshold int64 = 1024 * 1024
	legacyTrafficLimitUnitScale int64 = 1024 * 1024 * 1024
)

// normalizeTrafficLimit keeps backward compatibility with the old admin UI,
// which sent plain GB numbers instead of bytes.
func normalizeTrafficLimit(limit int64) int64 {
	if limit <= 0 || limit >= legacyTrafficLimitThreshold {
		return limit
	}
	if limit > math.MaxInt64/legacyTrafficLimitUnitScale {
		return limit
	}
	return limit * legacyTrafficLimitUnitScale
}

func normalizeClientTrafficLimit(client *models.Client) {
	if client == nil {
		return
	}
	client.TrafficLimit = normalizeTrafficLimit(client.TrafficLimit)
}

func normalizeClientTrafficLimits(clients []models.Client) {
	for index := range clients {
		normalizeClientTrafficLimit(&clients[index])
	}
}

// Deprecated: DeleteClientConfig is deprecated and will be removed in a future release. Use DeleteClient instead.
func DeleteClientConfig(clientUuid string) error {
	db := dbcore.GetDBInstance()
	err := db.Delete(&common.ClientConfig{ClientUUID: clientUuid}).Error
	if err != nil {
		return err
	}
	return nil
}
const clientCleanupBatchSize = 1000

// deleteClientRowsInBatches deletes rows matching client = clientUuid in bounded
// batches using SQLite rowid subqueries (never GORM .Limit() on DELETE).
// review-2026-11-30 P2-6
func deleteClientRowsInBatches(db *gorm.DB, tableName, clientUUID string) error {
	if !db.Migrator().HasTable(tableName) {
		return nil
	}
	stmt := fmt.Sprintf(`DELETE FROM "%s" WHERE rowid IN (SELECT rowid FROM "%s" WHERE client = ? LIMIT ?)`, tableName, tableName)
	for {
		var affected int64
		err := db.Transaction(func(tx *gorm.DB) error {
			r := tx.Exec(stmt, clientUUID, clientCleanupBatchSize)
			affected = r.RowsAffected
			return r.Error
		})
		if err != nil {
			return err
		}
		if affected < clientCleanupBatchSize {
			return nil
		}
	}
}

func DeleteClient(clientUuid string) error {
	db := dbcore.GetDBInstance()
	err := db.Delete(&models.Client{}, "uuid = ?", clientUuid).Error
	if err != nil {
		return err
	}
	invalidateTokenCacheByClientUUID(clientUuid) // review-2026-10-24 S02
	InvalidateClientCache()

	// review-2026-11-30 P2-6: remove dependent persisted and in-memory state for the
	// deleted client so FlushDirty cannot resurrect traffic_states and orphan rows
	// do not linger across monitoring tables.
	if err := trafficstate.Delete(clientUuid); err != nil {
		return err
	}
	if db.Migrator().HasTable(&models.OfflineNotification{}) {
		if err := db.Where("client = ?", clientUuid).Delete(&models.OfflineNotification{}).Error; err != nil {
			return err
		}
	}
	for _, table := range []string{"records", "records_long_term", "gpu_records", "gpu_records_long_term", "ping_records"} {
		if err := deleteClientRowsInBatches(db, table, clientUuid); err != nil {
			return err
		}
	}
	return nil
}

// Deprecated: UpdateOrInsertBasicInfo is deprecated and will be removed in a future release. Use SaveClientInfo instead.
func UpdateOrInsertBasicInfo(cbi common.ClientInfo) error {
	db := dbcore.GetDBInstance()
	updates := make(map[string]interface{})

	if cbi.Name != "" {
		updates["name"] = cbi.Name
	}
	if cbi.CpuName != "" {
		updates["cpu_name"] = cbi.CpuName
	}
	if cbi.Arch != "" {
		updates["arch"] = cbi.Arch
	}
	// 原实现 cbi.CpuCores > 0 || cbi.CpuCores < math.MaxInt-1 是恒真条件
	// （任何 int 都满足），等价于总是写入。改为只在校验通过时写入（review-P3 #57）。
	if cbi.CpuCores > 0 {
		updates["cpu_cores"] = cbi.CpuCores
	}
	if cbi.OS != "" {
		updates["os"] = cbi.OS
	}
	if cbi.GpuName != "" {
		updates["gpu_name"] = cbi.GpuName
	}
	if cbi.IPv4 != "" {
		updates["ipv4"] = cbi.IPv4
	}
	if cbi.IPv6 != "" {
		updates["ipv6"] = cbi.IPv6
	}
	if cbi.Region != "" {
		updates["region"] = cbi.Region
	}
	if cbi.Remark != "" {
		updates["remark"] = cbi.Remark
	}
	updates["mem_total"] = cbi.MemTotal
	updates["swap_total"] = cbi.SwapTotal
	updates["disk_total"] = cbi.DiskTotal
	updates["version"] = cbi.Version
	updates["updated_at"] = models.Now() // review-2026-11-30 P1-8

	// 转换为更新Client表
	client := models.Client{
		UUID: cbi.UUID,
	}

	err := db.Model(&client).Clauses(clause.OnConflict{
		Columns:   []clause.Column{{Name: "uuid"}},
		DoUpdates: clause.Assignments(updates),
	}).Create(map[string]interface{}{
		"uuid":       cbi.UUID,
		"name":       cbi.Name,
		"cpu_name":   cbi.CpuName,
		"arch":       cbi.Arch,
		"cpu_cores":  cbi.CpuCores,
		"os":         cbi.OS,
		"gpu_name":   cbi.GpuName,
		"ipv4":       cbi.IPv4,
		"ipv6":       cbi.IPv6,
		"region":     cbi.Region,
		"remark":     cbi.Remark,
		"mem_total":  cbi.MemTotal,
		"swap_total": cbi.SwapTotal,
		"disk_total": cbi.DiskTotal,
		"version":    cbi.Version,
		"updated_at": models.Now(), // review-2026-11-30 P1-8
	}).Error

	if err != nil {
		return err
	}
	return nil
}

var ErrInvalidClientInfoInput = errors.New("invalid client info input")

func invalidClientInfoInput(format string, args ...interface{}) error {
	return fmt.Errorf("%w: %s", ErrInvalidClientInfoInput, fmt.Sprintf(format, args...))
}

func parseRequiredIntegerField(update map[string]interface{}, key string, max int64) (int64, error) {
	raw, exists := update[key]
	if !exists {
		return 0, invalidClientInfoInput("missing %s", key)
	}

	var value float64
	switch typed := raw.(type) {
	case float64:
		value = typed
	case float32:
		value = float64(typed)
	case int:
		value = float64(typed)
	case int8:
		value = float64(typed)
	case int16:
		value = float64(typed)
	case int32:
		value = float64(typed)
	case int64:
		value = float64(typed)
	case uint:
		value = float64(typed)
	case uint8:
		value = float64(typed)
	case uint16:
		value = float64(typed)
	case uint32:
		value = float64(typed)
	case uint64:
		value = float64(typed)
	case json.Number:
		parsed, err := typed.Float64()
		if err != nil {
			return 0, invalidClientInfoInput("%s must be a number", key)
		}
		value = parsed
	default:
		return 0, invalidClientInfoInput("%s must be a number", key)
	}

	if math.IsNaN(value) || math.IsInf(value, 0) {
		return 0, invalidClientInfoInput("%s must be a finite number", key)
	}
	if math.Trunc(value) != value {
		return 0, invalidClientInfoInput("%s must be an integer", key)
	}
	if value < 0 {
		return 0, invalidClientInfoInput("%s must be non-negative", key)
	}
	if value > float64(max) {
		return 0, invalidClientInfoInput("%s exceeds maximum allowed value", key)
	}

	return int64(value), nil
}

func ValidateClientBasicInfoUpdate(update map[string]interface{}) error {
	if update == nil {
		return invalidClientInfoInput("empty payload")
	}

	cpuCores, err := parseRequiredIntegerField(update, "cpu_cores", int64(math.MaxInt-1))
	if err != nil {
		return err
	}
	memTotal, err := parseRequiredIntegerField(update, "mem_total", math.MaxInt64-1)
	if err != nil {
		return err
	}
	swapTotal, err := parseRequiredIntegerField(update, "swap_total", math.MaxInt64-1)
	if err != nil {
		return err
	}
	diskTotal, err := parseRequiredIntegerField(update, "disk_total", math.MaxInt64-1)
	if err != nil {
		return err
	}

	update["cpu_cores"] = int(cpuCores)
	update["mem_total"] = memTotal
	update["swap_total"] = swapTotal
	update["disk_total"] = diskTotal
	return nil
}

// clientInfoUpdatableFields 是 agent 上报时可写入的字段白名单。
// 仅允许 agent 更新自身硬件/系统/网络等信息字段，
// 严禁写入 token/hidden/weight/price/group/tags 等管理字段（防 mass-assignment）。
var clientInfoUpdatableFields = map[string]struct{}{
	"name":           {},
	"cpu_name":       {},
	"virtualization": {},
	"arch":           {},
	"cpu_cores":      {},
	"os":             {},
	"kernel_version": {},
	"gpu_name":       {},
	"ipv4":           {},
	"ipv6":           {},
	"region":         {},
	"mem_total":      {},
	"swap_total":     {},
	"disk_total":     {},
	"version":        {},
	"updated_at":     {},
}

// applyClientInfoWhitelist 按白名单过滤 agent 上报的字段，返回只含可写字段的新 map。
// 丢弃 token/hidden/weight/price/group/tags 等管理字段（防 mass-assignment）。
// 不修改传入的 update（避免副作用）。
func applyClientInfoWhitelist(update map[string]interface{}) map[string]interface{} {
	filtered := make(map[string]interface{}, len(update))
	for key, value := range update {
		if _, allowed := clientInfoUpdatableFields[key]; allowed {
			filtered[key] = value
		}
	}
	return filtered
}

func SaveClientInfo(update map[string]interface{}) error {
	db := dbcore.GetDBInstance()
	clientUUID, ok := update["uuid"].(string)
	if !ok || clientUUID == "" {
		return fmt.Errorf("invalid client UUID")
	}

	if len(update) == 0 {
		return fmt.Errorf("no fields to update")
	}

	if err := ValidateClientBasicInfoUpdate(update); err != nil {
		return err
	}

	// 白名单过滤：只保留 agent 可写的字段。
	filtered := applyClientInfoWhitelist(update)
	if len(filtered) == 0 {
		return fmt.Errorf("no updatable fields provided")
	}
	filtered["updated_at"] = models.Now() // review-2026-11-30 P1-8

	err := db.Model(&models.Client{}).Where("uuid = ?", clientUUID).Updates(filtered).Error
	if err != nil {
		return err
	}
	return nil
}

// 更新客户端设置
func UpdateClientConfig(config common.ClientConfig) error {
	db := dbcore.GetDBInstance()
	err := db.Save(&config).Error
	if err != nil {
		return err
	}
	return nil
}

func EditClientName(clientUUID, clientName string) error {
	db := dbcore.GetDBInstance()
	err := db.Model(&models.Client{}).Where("uuid = ?", clientUUID).Update("name", clientName).Error
	if err != nil {
		return err
	}
	InvalidateClientCache()
	return nil
}

/*
// UpdateClientByUUID 更新指定 UUID 的客户端配置

	func UpdateClientByUUID(config common.ClientConfig) error {
		db := dbcore.GetDBInstance()
		result := db.Model(&common.ClientConfig{}).Where("client_uuid = ?", config.ClientUUID).Updates(config)
		if result.Error != nil {
			return result.Error
		}
		if result.RowsAffected == 0 {
			return gorm.ErrRecordNotFound
		}
		return nil
	}
*/
func EditClientToken(clientUUID, token string) error {
	db := dbcore.GetDBInstance()
	// 存储哈希而非明文（audit-M1）。
	err := db.Model(&models.Client{}).Where("uuid = ?", clientUUID).Update("token", tokenStorageValue(token)).Error
	if err != nil {
		return err
	}
	invalidateTokenCacheByClientUUID(clientUUID)
	invalidateTokenCache(token)
	InvalidateClientCache()
	return nil
}

// ResetClientToken 为指定客户端生成新的明文 token 并返回（仅此一次），库中存其哈希（audit-M1）。
// token 哈希化后无法还原明文，因此 admin"获取 token"语义改为"重置并返回新明文"。
// ErrClientNotFound 表示目标 client 不存在。
//
// GORM 的 Update 在命中 0 行时返回 nil error，所以原实现对一个不存在的 UUID 会
// "成功"并返回一个刚生成的、不属于任何 client 的 token。
// review-2026-07-26 P1-1
var ErrClientNotFound = errors.New("client not found")

func ResetClientToken(clientUUID string) (string, error) {
	db := dbcore.GetDBInstance()
	plainToken := utils.GenerateToken()
	result := db.Model(&models.Client{}).Where("uuid = ?", clientUUID).Update("token", tokenStorageValue(plainToken))
	if result.Error != nil {
		return "", result.Error
	}
	if result.RowsAffected == 0 {
		return "", ErrClientNotFound
	}
	invalidateTokenCacheByClientUUID(clientUUID)
	InvalidateClientCache()
	return plainToken, nil
}

// CreateClient 创建新客户端。返回明文 token（仅此一次），库中存其 sha256 哈希（audit-M1）。
func CreateClient() (clientUUID, token string, err error) {
	db := dbcore.GetDBInstance()
	token = utils.GenerateToken()
	clientUUID = uuid.New().String()

	client := models.Client{
		UUID:      clientUUID,
		Token:     tokenStorageValue(token),
		Name:      "client_" + clientUUID[0:8],
		CreatedAt: models.FromTime(time.Now()),
		UpdatedAt: models.FromTime(time.Now()),
	}

	err = db.Create(&client).Error
	if err != nil {
		return "", "", err
	}
	InvalidateClientCache()
	return clientUUID, token, nil
}

func CreateClientWithName(name string) (clientUUID, token string, err error) {
	if name == "" {
		return CreateClient()
	}
	db := dbcore.GetDBInstance()
	token = utils.GenerateToken()
	clientUUID = uuid.New().String()
	client := models.Client{
		UUID:      clientUUID,
		Token:     tokenStorageValue(token),
		Name:      name,
		CreatedAt: models.FromTime(time.Now()),
		UpdatedAt: models.FromTime(time.Now()),
	}

	err = db.Create(&client).Error
	if err != nil {
		return "", "", err
	}
	InvalidateClientCache()
	return clientUUID, token, nil
}

/*
// GetAllClients 获取所有客户端配置

	func getAllClients() (clients []models.Client, err error) {
		db := dbcore.GetDBInstance()
		err = db.Find(&clients).Error
		if err != nil {
			return nil, err
		}
		return clients, nil
	}
*/
func GetClientByUUID(uuid string) (client models.Client, err error) {
	db := dbcore.GetDBInstance()
	err = db.Where("uuid = ?", uuid).First(&client).Error
	if err != nil {
		return models.Client{}, err
	}
	normalizeClientTrafficLimit(&client)
	return client, nil
}

func GetClientsByUUIDs(uuids []string) (clients []models.Client, err error) {
	if len(uuids) == 0 {
		return []models.Client{}, nil
	}

	seen := make(map[string]struct{}, len(uuids))
	filtered := make([]string, 0, len(uuids))
	for _, uuid := range uuids {
		uuid = strings.TrimSpace(uuid)
		if uuid == "" {
			continue
		}
		if _, exists := seen[uuid]; exists {
			continue
		}
		seen[uuid] = struct{}{}
		filtered = append(filtered, uuid)
	}
	if len(filtered) == 0 {
		return []models.Client{}, nil
	}

	db := dbcore.GetDBInstance()
	if err := db.Where("uuid IN ?", filtered).Find(&clients).Error; err != nil {
		return nil, err
	}
	normalizeClientTrafficLimits(clients)
	return clients, nil
}

// GetClientBasicInfo 获取指定 UUID 的客户端基本信息
func GetClientBasicInfo(uuid string) (client models.Client, err error) {
	db := dbcore.GetDBInstance()
	err = db.Where("uuid = ?", uuid).First(&client).Error
	if err != nil {
		if err == gorm.ErrRecordNotFound {
			return models.Client{}, fmt.Errorf("client not found: %s", uuid)
		}
		return models.Client{}, err
	}
	normalizeClientTrafficLimit(&client)
	return client, nil
}

func GetClientTokenByUUID(uuid string) (token string, err error) {
	db := dbcore.GetDBInstance()
	var client models.Client
	err = db.Where("uuid = ?", uuid).First(&client).Error
	if err != nil {
		return "", err
	}
	return client.Token, nil
}

type ClientListOptions struct {
	Limit   int
	Offset  int
	Keyword string
}

func ListClientBasicInfo(opts ClientListOptions) (clients []models.Client, filteredCount int64, totalCount int64, err error) {
	db := dbcore.GetDBInstance()
	baseQuery := db.Model(&models.Client{})
	if err := baseQuery.Count(&totalCount).Error; err != nil {
		return nil, 0, 0, err
	}

	query := db.Model(&models.Client{})
	keyword := strings.ToLower(strings.TrimSpace(opts.Keyword))
	hasKeyword := keyword != ""
	if hasKeyword {
		likeKeyword := "%" + keyword + "%"
		query = query.Where(
			"LOWER(name) LIKE ? OR LOWER(uuid) LIKE ? OR LOWER(ipv4) LIKE ? OR LOWER(ipv6) LIKE ? OR LOWER(`group`) LIKE ? OR LOWER(remark) LIKE ? OR LOWER(public_remark) LIKE ?",
			likeKeyword,
			likeKeyword,
			likeKeyword,
			likeKeyword,
			likeKeyword,
			likeKeyword,
			likeKeyword,
		)
	}
	if hasKeyword {
		// 仅在有关键词过滤时才单独 COUNT；无过滤时 filteredCount 等于 totalCount，
		// 省掉一次全表 COUNT（review-fix P-M4）。
		if err := query.Count(&filteredCount).Error; err != nil {
			return nil, 0, totalCount, err
		}
	} else {
		filteredCount = totalCount
	}

	query = query.Order("weight ASC").Order("created_at DESC").Order("uuid ASC")
	if opts.Limit > 0 {
		query = query.Limit(opts.Limit)
	}
	if opts.Offset > 0 {
		query = query.Offset(opts.Offset)
	}
	if err := query.Find(&clients).Error; err != nil {
		return nil, 0, totalCount, err
	}

	normalizeClientTrafficLimits(clients)
	return clients, filteredCount, totalCount, nil
}

func GetAllClientBasicInfo() (clients []models.Client, err error) {
	clients, _, _, err = ListClientBasicInfo(ClientListOptions{})
	if err != nil {
		return nil, err
	}
	return clients, nil
}

func GetHiddenClientUUIDMap() (map[string]bool, error) {
	db := dbcore.GetDBInstance()
	var hiddenClients []models.Client
	if err := db.Select("uuid").Where("hidden = ?", true).Find(&hiddenClients).Error; err != nil {
		return nil, err
	}

	hiddenMap := make(map[string]bool, len(hiddenClients))
	for _, cli := range hiddenClients {
		hiddenMap[cli.UUID] = true
	}

	return hiddenMap, nil
}

func parseLocalTimeUpdate(value interface{}) (models.LocalTime, error) {
	switch typed := value.(type) {
	case nil:
		return models.LocalTime{}, nil
	case models.LocalTime:
		return typed, nil
	case time.Time:
		return models.FromTime(typed), nil
	case string:
		var parsed models.LocalTime
		if err := parsed.Scan(strings.TrimSpace(typed)); err != nil {
			return models.LocalTime{}, err
		}
		return parsed, nil
	case []byte:
		var parsed models.LocalTime
		if err := parsed.Scan(typed); err != nil {
			return models.LocalTime{}, err
		}
		return parsed, nil
	default:
		return models.LocalTime{}, fmt.Errorf("unsupported time value type %T", value)
	}
}

func normalizeLocalTimeUpdate(updates map[string]interface{}, key string) (models.LocalTime, bool, error) {
	value, exists := updates[key]
	if !exists {
		return models.LocalTime{}, false, nil
	}

	parsed, err := parseLocalTimeUpdate(value)
	if err != nil {
		return models.LocalTime{}, true, fmt.Errorf("%s must be a valid date/time: %w", key, err)
	}

	updates[key] = parsed
	return parsed, true, nil
}

func normalizeBillingCycleUpdate(updates map[string]interface{}) (int, bool, error) {
	value, exists := updates["billing_cycle"]
	if !exists {
		return 0, false, nil
	}

	var normalized int
	switch typed := value.(type) {
	case int:
		normalized = typed
	case int8:
		normalized = int(typed)
	case int16:
		normalized = int(typed)
	case int32:
		normalized = int(typed)
	case int64:
		normalized = int(typed)
	case float32:
		normalized = int(math.Round(float64(typed)))
	case float64:
		normalized = int(math.Round(typed))
	case string:
		trimmed := strings.TrimSpace(typed)
		if trimmed == "" {
			return 0, true, errors.New("billing_cycle cannot be empty")
		}
		parsed, err := strconv.Atoi(trimmed)
		if err != nil {
			return 0, true, fmt.Errorf("billing_cycle must be a valid integer: %w", err)
		}
		normalized = parsed
	default:
		return 0, true, fmt.Errorf("billing_cycle must be a valid integer, got %T", value)
	}

	updates["billing_cycle"] = normalized
	return normalized, true, nil
}

func normalizeBillingUpdates(db *gorm.DB, clientUUID string, updates map[string]interface{}) error {
	var current models.Client
	if err := db.Select("uuid", "billing_cycle", "purchase_date").Where("uuid = ?", clientUUID).First(&current).Error; err != nil {
		return err
	}

	purchaseDate, purchaseDateProvided, err := normalizeLocalTimeUpdate(updates, "purchase_date")
	if err != nil {
		return err
	}
	if _, _, err := normalizeLocalTimeUpdate(updates, "expired_at"); err != nil {
		return err
	}

	billingCycle := current.BillingCycle
	billingCycleChanged := false
	if normalizedCycle, provided, err := normalizeBillingCycleUpdate(updates); err != nil {
		return err
	} else if provided {
		billingCycle = normalizedCycle
		billingCycleChanged = true
	}

	if _, hasExplicitExpiry := updates["expired_at"]; hasExplicitExpiry {
		return nil
	}

	basePurchaseDate := current.PurchaseDate
	if purchaseDateProvided {
		basePurchaseDate = purchaseDate
	}

	if !purchaseDateProvided && !billingCycleChanged {
		return nil
	}
	if basePurchaseDate.ToTime().IsZero() || billingCycle <= 0 {
		return nil
	}

	derivedExpiry, ok := CalculateExpiryTime(basePurchaseDate.ToTime(), billingCycle)
	if !ok {
		return nil
	}
	updates["expired_at"] = models.FromTime(derivedExpiry)
	return nil
}

func normalizeTrafficResetTypeUpdate(updates map[string]interface{}) error {
	value, exists := updates["traffic_reset_type"]
	if !exists {
		return nil
	}

	resetType, ok := value.(string)
	if !ok {
		return fmt.Errorf("traffic_reset_type must be a string")
	}
	resetType = strings.TrimSpace(resetType)
	if resetType == "" {
		resetType = "none"
	}

	switch resetType {
	case "none", "month_start", "purchase_day":
		updates["traffic_reset_type"] = resetType
		return nil
	default:
		return fmt.Errorf("traffic_reset_type must be one of none, month_start, purchase_day")
	}
}

func SaveClient(updates map[string]interface{}) error {
	db := dbcore.GetDBInstance()
	clientUUID, ok := updates["uuid"].(string)
	if !ok || clientUUID == "" {
		return fmt.Errorf("invalid client UUID")
	}

	// 确保更新的字段不为空
	if len(updates) == 0 {
		return fmt.Errorf("no fields to update")
	}

	if err := normalizeBillingUpdates(db, clientUUID, updates); err != nil {
		return err
	}
	if err := normalizeTrafficResetTypeUpdate(updates); err != nil {
		return err
	}

	if v, exists := updates["traffic_limit"]; exists {
		if val, ok := v.(float64); ok {
			if val < 0 || val > math.MaxInt64-1 {
				return fmt.Errorf("traffic_limit must be a valid non-negative int64 value, got %v", val)
			}
			updates["traffic_limit"] = float64(normalizeTrafficLimit(int64(math.Round(val))))
		}
	}

	updates["updated_at"] = models.Now() // review-2026-11-30 P1-8

	// admin 重置 token 时存哈希而非明文（audit-M1）。invalidateTokenCache 仍用明文作键。
	plainTokenForCache := ""
	if v, exists := updates["token"]; exists {
		if t, ok := v.(string); ok && t != "" {
			plainTokenForCache = t
			updates["token"] = tokenStorageValue(t)
		}
	}

	err := db.Model(&models.Client{}).Where("uuid = ?", clientUUID).Updates(updates).Error
	if err != nil {
		return err
	}
	if _, tokenChanged := updates["token"]; tokenChanged {
		invalidateTokenCacheByClientUUID(clientUUID)
		if plainTokenForCache != "" {
			invalidateTokenCache(plainTokenForCache)
		}
	}
	InvalidateClientCache()
	return nil
}

// RenewClientIfExpiryMatches performs an optimistic conditional renewal update
// matching expectedExpiredAt so concurrent callers cannot double-renew one client.
// review-2026-11-30
func RenewClientIfExpiryMatches(clientUUID string, expectedExpiredAt, newPurchaseDate, newExpiredAt time.Time) (bool, error) {
	if clientUUID == "" {
		return false, fmt.Errorf("invalid client UUID")
	}
	db := dbcore.GetDBInstance()
	result := db.Model(&models.Client{}).
		Where("uuid = ? AND expired_at = ?", clientUUID, models.FromTime(expectedExpiredAt)).
		Updates(map[string]interface{}{
			"purchase_date": models.FromTime(newPurchaseDate),
			"expired_at":    models.FromTime(newExpiredAt),
			"updated_at":    models.Now(),
		})
	if result.Error != nil {
		return false, result.Error
	}
	if result.RowsAffected == 0 {
		return false, nil
	}
	InvalidateClientCache()
	return true, nil
}
