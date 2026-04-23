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
