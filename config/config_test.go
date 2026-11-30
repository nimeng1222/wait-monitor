package config

import (
	"errors"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
)

func TestSetDbReturnsErrorWhenMigrationFails(t *testing.T) {
	dbPath := t.TempDir() + "/config-readonly.db"
	seedDB, err := gorm.Open(sqlite.Open(dbPath), &gorm.Config{})
	if err != nil {
		t.Fatalf("failed to open sqlite db: %v", err)
	}
	if err := seedDB.Exec("CREATE TABLE configs (id integer primary key autoincrement, \"Sitename\" text)").Error; err != nil {
		t.Fatalf("failed to create legacy configs table: %v", err)
	}
	if err := seedDB.Exec("INSERT INTO configs (\"Sitename\") VALUES ('legacy-site')").Error; err != nil {
		t.Fatalf("failed to seed legacy configs table: %v", err)
	}
	sqlDB, err := seedDB.DB()
	if err != nil {
		t.Fatalf("failed to get seed db handle: %v", err)
	}
	_ = sqlDB.Close()

	readOnlyDB, err := gorm.Open(sqlite.Open("file:"+dbPath+"?mode=ro"), &gorm.Config{})
	if err != nil {
		t.Fatalf("failed to open readonly sqlite db: %v", err)
	}
	roSQLDB, err := readOnlyDB.DB()
	if err != nil {
		t.Fatalf("failed to get readonly db handle: %v", err)
	}
	defer roSQLDB.Close()

	oldDB := db
	t.Cleanup(func() {
		db = oldDB
		clearConfigCache()
	})

	err = SetDb(readOnlyDB)
	if err == nil {
		t.Fatal("expected SetDb to return an error when migration fails")
	}
	msg := fmt.Sprint(err)
	if !strings.Contains(msg, "config migration failed") {
		t.Fatalf("expected error message to contain config migration failed, got %q", msg)
	}
	if !strings.Contains(msg, "attempt to write a readonly database") {
		t.Fatalf("expected error message to include readonly write failure, got %q", msg)
	}
}

func TestLegacyAPIKeyMigrationCannotUndoConcurrentRotation(t *testing.T) {
	db := setupConfigTestDB(t)
	const oldKey = "synthetic-legacy-key-before"
	const newKey = "synthetic-admin-key-after"
	if err := SetMany(map[string]any{ApiKeyKey: oldKey, ApiKeyHashKey: ""}); err != nil {
		t.Fatal(err)
	}
	arrived, resume := make(chan struct{}), make(chan struct{})
	var paused atomic.Bool
	const callback = "security_legacy_api_key_migration_barrier"
	if err := db.Callback().Query().After("gorm:query").Register(callback, func(tx *gorm.DB) {
		if rows, ok := tx.Statement.Dest.(*[]ConfigItem); ok && len(*rows) == 2 && paused.CompareAndSwap(false, true) {
			close(arrived)
			<-resume
		}
	}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Callback().Query().Remove(callback) })
	finished := make(chan error, 1)
	go func() { _, _, err := ValidateAPIKey(oldKey); finished <- err }()
	select {
	case <-arrived:
	case <-time.After(2 * time.Second):
		close(resume)
		t.Fatal("legacy authentication barrier not reached")
	}
	err := StoreAPIKey(newKey)
	close(resume)
	if err != nil {
		t.Fatal(err)
	}
	if err := <-finished; err == nil {
		t.Fatal("legacy auth succeeded after key rotation")
	}
	if valid, _, err := ValidateAPIKey(oldKey); err != nil || valid {
		t.Fatalf("old key was restored: %v", err)
	}
	if valid, _, err := ValidateAPIKey(newKey); err != nil || !valid {
		t.Fatalf("new key was overwritten: %v", err)
	}
}

func setupConfigTestDB(t *testing.T) *gorm.DB {
	t.Helper()

	gdb, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{})
	if err != nil {
		t.Fatalf("failed to open sqlite db: %v", err)
	}

	oldDB := db
	if err := SetDb(gdb); err != nil {
		t.Fatalf("failed to initialize config db: %v", err)
	}
	t.Cleanup(func() {
		db = oldDB
		clearConfigCache()
	})
	return gdb
}

func TestAPIKeyStreamAdmissionBypassesStaleConfigCache(t *testing.T) {
	db := setupConfigTestDB(t)
	const oldKey = "synthetic-old-admin-key"
	if err := StoreAPIKey(oldKey); err != nil {
		t.Fatal(err)
	}
	if valid, _, err := ValidateAPIKey(oldKey); err != nil || !valid {
		t.Fatalf("invalid fixture: %v", err)
	}
	// Deliberately retain the cached old value while storage already has the
	// new key, matching an in-flight read completing after invalidation.
	value := fmt.Sprintf("%q", HashAPIKey("synthetic-new-admin-key"))
	if err := db.Model(&ConfigItem{}).Where("key = ?", ApiKeyHashKey).Update("value", value).Error; err != nil {
		t.Fatal(err)
	}
	if valid, err := APIKeyMatchesCurrent(oldKey); err != nil || valid {
		t.Fatalf("stale API key authorized: valid=%t err=%v", valid, err)
	}
	if valid, _, err := ValidateAPIKey(oldKey); err != nil || valid {
		t.Fatalf("HTTP auth accepted stale API key: valid=%t err=%v", valid, err)
	}
	if valid, err := APIKeyMatchesCurrent("synthetic-new-admin-key"); err != nil || !valid {
		t.Fatalf("current API key rejected: %v", err)
	}
	if err := db.Model(&ConfigItem{}).Where("key = ?", ApiKeyHashKey).Update("value", `{broken`).Error; err != nil {
		t.Fatal(err)
	}
	if valid, err := APIKeyMatchesCurrent(oldKey); err == nil || valid {
		t.Fatal("corrupt credential storage did not fail closed")
	}
}

func TestGetAsPersistsDefaultOnlyWhenConfigIsMissing(t *testing.T) {
	testDB := setupConfigTestDB(t)
	key := fmt.Sprintf("missing_default_%d", time.Now().UnixNano())

	got, err := GetAs[bool](key, true)
	if err != nil {
		t.Fatalf("GetAs returned error for missing config: %v", err)
	}
	if !got {
		t.Fatal("expected supplied default value")
	}

	var stored ConfigItem
	if err := testDB.First(&stored, "key = ?", key).Error; err != nil {
		t.Fatalf("default was not persisted: %v", err)
	}
	if stored.Value != "true" {
		t.Fatalf("expected persisted JSON true, got %q", stored.Value)
	}
}

func TestGetAsDoesNotOverwriteCorruptConfigWithDefault(t *testing.T) {
	testDB := setupConfigTestDB(t)
	key := fmt.Sprintf("corrupt_default_%d", time.Now().UnixNano())
	const corruptValue = `{not-json`
	if err := testDB.Create(&ConfigItem{Key: key, Value: corruptValue}).Error; err != nil {
		t.Fatalf("failed to seed corrupt config: %v", err)
	}
	clearConfigCache()

	if _, err := GetAs[bool](key, false); err == nil {
		t.Fatal("expected corrupt JSON to propagate an error")
	}

	var stored ConfigItem
	if err := testDB.First(&stored, "key = ?", key).Error; err != nil {
		t.Fatalf("failed to reload corrupt config: %v", err)
	}
	if stored.Value != corruptValue {
		t.Fatalf("corrupt config was overwritten with a default: got %q", stored.Value)
	}
}

func TestGetManyDoesNotOverwriteCorruptConfigWithDefault(t *testing.T) {
	testDB := setupConfigTestDB(t)
	key := fmt.Sprintf("corrupt_many_default_%d", time.Now().UnixNano())
	const corruptValue = `{not-json`
	if err := testDB.Create(&ConfigItem{Key: key, Value: corruptValue}).Error; err != nil {
		t.Fatalf("failed to seed corrupt config: %v", err)
	}
	if _, err := GetMany(map[string]any{key: false}); err == nil {
		t.Fatal("expected corrupt JSON to propagate from GetMany")
	}
	var stored ConfigItem
	if err := testDB.First(&stored, "key = ?", key).Error; err != nil {
		t.Fatalf("failed to reload corrupt config: %v", err)
	}
	if stored.Value != corruptValue {
		t.Fatalf("corrupt config was overwritten with a default: %q", stored.Value)
	}
}

func TestGetManyAsFailsClosedOnCorruptStartupSetting(t *testing.T) {
	testDB := setupConfigTestDB(t)
	type startupConfig struct {
		PrivateSite bool `json:"private_site" default:"false"`
	}
	const corruptValue = `{not-json`
	if err := testDB.Create(&ConfigItem{Key: "private_site", Value: corruptValue}).Error; err != nil {
		t.Fatalf("failed to seed corrupt private-site config: %v", err)
	}
	if _, err := GetManyAs[startupConfig](); err == nil {
		t.Fatal("expected corrupt startup setting to fail closed")
	}
	var stored ConfigItem
	if err := testDB.First(&stored, "key = ?", "private_site").Error; err != nil {
		t.Fatalf("failed to reload private-site config: %v", err)
	}
	if stored.Value != corruptValue {
		t.Fatalf("private-site config was overwritten: %q", stored.Value)
	}
}

func TestGetAsDoesNotOverwriteTypeMismatchWithDefault(t *testing.T) {
	testDB := setupConfigTestDB(t)
	key := fmt.Sprintf("wrong_type_default_%d", time.Now().UnixNano())
	const wrongTypeValue = `"not-a-bool"`
	if err := testDB.Create(&ConfigItem{Key: key, Value: wrongTypeValue}).Error; err != nil {
		t.Fatalf("failed to seed wrong-type config: %v", err)
	}
	clearConfigCache()

	if _, err := GetAs[bool](key, false); err == nil {
		t.Fatal("expected type conversion failure to propagate")
	}

	var stored ConfigItem
	if err := testDB.First(&stored, "key = ?", key).Error; err != nil {
		t.Fatalf("failed to reload wrong-type config: %v", err)
	}
	if stored.Value != wrongTypeValue {
		t.Fatalf("wrong-type config was overwritten with a default: got %q", stored.Value)
	}
}

func TestGetAsPropagatesDatabaseErrorsWithoutPersistingDefault(t *testing.T) {
	testDB := setupConfigTestDB(t)
	key := fmt.Sprintf("db_error_default_%d", time.Now().UnixNano())
	wantErr := errors.New("forced config query failure")
	callbackName := "force_config_query_failure_" + key
	if err := testDB.Callback().Query().Before("gorm:query").Register(callbackName, func(tx *gorm.DB) {
		tx.AddError(wantErr)
	}); err != nil {
		t.Fatalf("failed to register query callback: %v", err)
	}
	clearConfigCache()

	_, gotErr := GetAs[bool](key, false)
	if !errors.Is(gotErr, wantErr) {
		t.Fatalf("expected original database error, got %v", gotErr)
	}

	if err := testDB.Callback().Query().Remove(callbackName); err != nil {
		t.Fatalf("failed to remove query callback: %v", err)
	}
	var count int64
	if err := testDB.Model(&ConfigItem{}).Where("key = ?", key).Count(&count).Error; err != nil {
		t.Fatalf("failed to verify config absence: %v", err)
	}
	if count != 0 {
		t.Fatal("database error path persisted a default config value")
	}
}

func TestGetUsesTTLCache(t *testing.T) {
	testDB := setupConfigTestDB(t)
	key := fmt.Sprintf("cache_get_%d", time.Now().UnixNano())

	if err := Set(key, "initial"); err != nil {
		t.Fatalf("failed to set config: %v", err)
	}

	got, err := Get(key)
	if err != nil {
		t.Fatalf("failed to read config: %v", err)
	}
	gotStr, ok := got.(string)
	if !ok || gotStr != "initial" {
		t.Fatalf("expected cached value initial, got %#v", got)
	}

	if err := testDB.Model(&ConfigItem{}).Where("key = ?", key).Update("value", `"updated"`).Error; err != nil {
		t.Fatalf("failed to update config directly in db: %v", err)
	}

	got, err = Get(key)
	if err != nil {
		t.Fatalf("failed to read config from cache: %v", err)
	}
	gotStr, ok = got.(string)
	if !ok || gotStr != "initial" {
		t.Fatalf("expected cached value initial before ttl expiry, got %#v", got)
	}

	time.Sleep(configCacheTTL + 100*time.Millisecond)

	got, err = Get(key)
	if err != nil {
		t.Fatalf("failed to read config after ttl expiry: %v", err)
	}
	gotStr, ok = got.(string)
	if !ok || gotStr != "updated" {
		t.Fatalf("expected refreshed value updated after ttl expiry, got %#v", got)
	}
}

func TestSetManyRefreshesCachedConfigValue(t *testing.T) {
	setupConfigTestDB(t)
	key := fmt.Sprintf("cache_setmany_%d", time.Now().UnixNano())

	if err := Set(key, "before"); err != nil {
		t.Fatalf("failed to seed config: %v", err)
	}
	if _, err := Get(key); err != nil {
		t.Fatalf("failed to prime cache: %v", err)
	}

	if err := SetMany(map[string]any{key: "after"}); err != nil {
		t.Fatalf("failed to set many: %v", err)
	}

	got, err := Get(key)
	if err != nil {
		t.Fatalf("failed to read config after SetMany: %v", err)
	}
	gotStr, ok := got.(string)
	if !ok || gotStr != "after" {
		t.Fatalf("expected refreshed cached value after SetMany, got %#v", got)
	}
}

func TestPublishEventRecoversFromSubscriberPanic(t *testing.T) {
	subscribersMu.Lock()
	origSubs := subscribers
	subscribers = nil
	subscribersMu.Unlock()
	defer func() {
		subscribersMu.Lock()
		subscribers = origSubs
		subscribersMu.Unlock()
	}()

	var called sync.WaitGroup
	called.Add(1)

	Subscribe(func(event ConfigEvent) {
		panic("test panic")
	})
	Subscribe(func(event ConfigEvent) {
		defer called.Done()
	})

	publishEvent(map[string]any{"k": "old"}, map[string]any{"k": "new"})

	done := make(chan struct{})
	go func() {
		called.Wait()
		close(done)
	}()

	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("second subscriber was not called; panic in first subscriber may have propagated")
	}
}

// TestGetAsConcurrentMissesCollapsedBySingleflight 验证 review C1：缓存未命中时，
// 多个 goroutine 同时请求同一 key 应被 singleflight 合并为一次 DB 查询，
// 而非各自打一次（thundering herd）。
//
// 通过 GORM query callback 计数 SELECT 次数，并发 50 goroutine 请求同一 key，
// 断言实际 SELECT 次数远小于 goroutine 数（被 singleflight 合并）。
func TestGetAsConcurrentMissesCollapsedBySingleflight(t *testing.T) {
	testDB, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{})
	if err != nil {
		t.Fatalf("open db: %v", err)
	}
	if err := testDB.AutoMigrate(&ConfigItem{}); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	key := "singleflight-test-key-" + time.Now().Format("150405.000000")
	if err := testDB.Create(&ConfigItem{Key: key, Value: `"singleflight-value"`}).Error; err != nil {
		t.Fatalf("seed: %v", err)
	}

	// 用 query callback 计数针对 configs 表的 SELECT。
	var selectCount int64
	var countMu sync.Mutex
	cbName := "count_selects_for_test_" + key
	testDB.Callback().Query().Before("gorm:query").Register(cbName, func(d *gorm.DB) {
		if d.Statement.Table == "configs" {
			countMu.Lock()
			selectCount++
			countMu.Unlock()
		}
	})

	// 把测试 db 装进全局包级变量 db（测试同包可直接访问），跑完恢复。
	// 不走 SetDb 以避免触发 migrateInPlace 副作用。
	savedDB := db
	db = testDB
	defer func() {
		testDB.Callback().Query().Remove(cbName)
		db = savedDB
	}()
	clearConfigCache()

	const goroutines = 50
	var wg sync.WaitGroup
	start := make(chan struct{})
	wg.Add(goroutines)
	for i := 0; i < goroutines; i++ {
		go func() {
			defer wg.Done()
			<-start
			_, _ = GetAs[string](key, "fallback")
		}()
	}
	close(start)
	wg.Wait()

	countMu.Lock()
	got := selectCount
	countMu.Unlock()
	// 50 个并发 miss 应被 singleflight 合并为个位数查询。允许 <=10 容忍
	// callback 注册时机、缓存写入与读取边界的少量重复。
	if got > 10 {
		t.Fatalf("expected singleflight to collapse concurrent misses to <=10 DB queries, got %d (out of %d goroutines)", got, goroutines)
	}
}
