package config

import (
	"fmt"
	"strings"
	"sync"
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
