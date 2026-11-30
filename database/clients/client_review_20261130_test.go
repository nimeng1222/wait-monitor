package clients

import (
	"testing"
	"time"

	"github.com/wait/wait/database/dbcore"
	"github.com/wait/wait/database/models"
	"github.com/wait/wait/database/trafficstate"
	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
)

// review-2026-11-30 P2-15: O(1) GetClientBasicInfoCachedByUUID lookup and cache invalidation.
func TestGetClientBasicInfoCachedByUUID(t *testing.T) {
	_ = dbcore.GetDBInstance()
	InvalidateClientCache()
	t.Cleanup(InvalidateClientCache)

	clientUUID, _, err := CreateClientWithName("cached-lookup-node")
	if err != nil {
		t.Fatalf("CreateClientWithName: %v", err)
	}
	t.Cleanup(func() { _ = DeleteClient(clientUUID) })

	got, found, err := GetClientBasicInfoCachedByUUID(clientUUID)
	if err != nil {
		t.Fatalf("GetClientBasicInfoCachedByUUID: %v", err)
	}
	if !found || got.UUID != clientUUID || got.Name != "cached-lookup-node" {
		t.Fatalf("unexpected cached client lookup: found=%v client=%+v", found, got)
	}

	_, missingFound, err := GetClientBasicInfoCachedByUUID("non-existent-uuid-review")
	if err != nil {
		t.Fatalf("unexpected error on missing uuid: %v", err)
	}
	if missingFound {
		t.Fatal("expected found=false for unknown uuid")
	}
}

// review-2026-11-30: migrateLegacyClientTokens retries if an earlier DB query failed.
func TestMigrateLegacyClientTokensRetriesAfterInitialError(t *testing.T) {
	// Reset migration state safely after test.
	tokenMigrationMu.Lock()
	prevDone := tokenMigrationDone
	tokenMigrationDone = false
	tokenMigrationMu.Unlock()
	t.Cleanup(func() {
		tokenMigrationMu.Lock()
		tokenMigrationDone = prevDone
		tokenMigrationMu.Unlock()
	})

	// An empty in-memory DB without a clients table forces a DB query error.
	brokenDB, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{})
	if err != nil {
		t.Fatal(err)
	}
	migrateLegacyClientTokens(brokenDB)
	tokenMigrationMu.Lock()
	doneAfterErr := tokenMigrationDone
	tokenMigrationMu.Unlock()
	if doneAfterErr {
		t.Fatal("expected tokenMigrationDone to remain false after DB query failure")
	}

	// Next call against a healthy migrated DB succeeds and migrates plaintext token.
	goodDB, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{})
	if err != nil {
		t.Fatal(err)
	}
	if err := goodDB.AutoMigrate(&models.Client{}); err != nil {
		t.Fatal(err)
	}
	if err := goodDB.Create(&models.Client{UUID: "legacy-tok-node", Name: "legacy", Token: "plaintext-secret"}).Error; err != nil {
		t.Fatal(err)
	}
	migrateLegacyClientTokens(goodDB)

	tokenMigrationMu.Lock()
	doneAfterOK := tokenMigrationDone
	tokenMigrationMu.Unlock()
	if !doneAfterOK {
		t.Fatal("expected tokenMigrationDone=true after healthy DB migration")
	}

	var stored models.Client
	if err := goodDB.First(&stored, "uuid = ?", "legacy-tok-node").Error; err != nil {
		t.Fatal(err)
	}
	if stored.Token == "plaintext-secret" || stored.Token == "" {
		t.Fatalf("expected plaintext token to be hashed on retry, got %q", stored.Token)
	}
}

// review-2026-11-30 P2-6: DeleteClient removes traffic_states, offline_notifications,
// records, records_long_term, gpu_records, gpu_records_long_term, and ping_records
// for the deleted client without affecting other clients.
func TestDeleteClientCleansUpDependentTables(t *testing.T) {
	db := dbcore.GetDBInstance()
	victimUUID, _, err := CreateClientWithName("victim-node")
	if err != nil {
		t.Fatal(err)
	}
	survivorUUID, _, err := CreateClientWithName("survivor-node")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = DeleteClient(survivorUUID) })

	now := models.Now()
	for _, cid := range []string{victimUUID, survivorUUID} {
		_ = db.Create(&models.TrafficState{ClientUUID: cid, CycleUp: 100}).Error
		_ = db.Create(&models.OfflineNotification{Client: cid, Enable: true}).Error
		_ = db.Create(&models.Record{Client: cid, Time: now, Cpu: 10}).Error
		_ = db.Table("records_long_term").Create(&models.Record{Client: cid, Time: now, Cpu: 10}).Error
		_ = db.Create(&models.GPURecord{Client: cid, DeviceID: "g0", DeviceIndex: 0, DeviceName: "G", Time: now}).Error
		_ = db.Table("gpu_records_long_term").Create(&models.GPURecord{Client: cid, DeviceID: "g0", DeviceIndex: 0, DeviceName: "G", Time: now}).Error
		_ = db.Create(&models.PingRecord{Client: cid, TaskId: 1, Time: now, Value: 12}).Error
	}

	if err := DeleteClient(victimUUID); err != nil {
		t.Fatalf("DeleteClient: %v", err)
	}
	if err := trafficstate.FlushDirty(); err != nil {
		t.Fatalf("FlushDirty after DeleteClient: %v", err)
	}

	assertCount := func(table, col, cid string, want int64) {
		t.Helper()
		var cnt int64
		if err := db.Table(table).Where(col+" = ?", cid).Count(&cnt).Error; err != nil {
			t.Fatalf("count %s: %v", table, err)
		}
		if cnt != want {
			t.Fatalf("table %s for %s: got %d rows, want %d", table, cid, cnt, want)
		}
	}

	assertCount("traffic_states", "client_uuid", victimUUID, 0)
	assertCount("offline_notifications", "client", victimUUID, 0)
	assertCount("records", "client", victimUUID, 0)
	assertCount("records_long_term", "client", victimUUID, 0)
	assertCount("gpu_records", "client", victimUUID, 0)
	assertCount("gpu_records_long_term", "client", victimUUID, 0)
	assertCount("ping_records", "client", victimUUID, 0)

	// Survivor rows must remain intact.
	assertCount("traffic_states", "client_uuid", survivorUUID, 1)
	assertCount("offline_notifications", "client", survivorUUID, 1)
	assertCount("records", "client", survivorUUID, 1)
	assertCount("records_long_term", "client", survivorUUID, 1)
	assertCount("gpu_records", "client", survivorUUID, 1)
	assertCount("gpu_records_long_term", "client", survivorUUID, 1)
	assertCount("ping_records", "client", survivorUUID, 1)
}

// review-2026-11-30: RenewClientIfExpiryMatches prevents concurrent double-renewal
// by requiring the expected expired_at to match atomically.
func TestRenewClientIfExpiryMatchesOptimisticLock(t *testing.T) {
	_ = dbcore.GetDBInstance()
	clientUUID, _, err := CreateClientWithName("renew-optimistic")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = DeleteClient(clientUUID) })

	oldExp := time.Now().Truncate(time.Second).Add(-time.Hour)
	if err := SaveClient(map[string]interface{}{
		"uuid":       clientUUID,
		"expired_at": oldExp.Format(time.RFC3339),
	}); err != nil {
		t.Fatal(err)
	}

	newPurchase := oldExp
	newExp := oldExp.AddDate(0, 1, 0)

	updated1, err := RenewClientIfExpiryMatches(clientUUID, oldExp, newPurchase, newExp)
	if err != nil || !updated1 {
		t.Fatalf("first renewal expected updated=true, got updated=%v err=%v", updated1, err)
	}

	// Second caller with stale oldExp must see updated=false (no double renewal).
	updated2, err := RenewClientIfExpiryMatches(clientUUID, oldExp, newPurchase, newExp.AddDate(0, 1, 0))
	if err != nil || updated2 {
		t.Fatalf("stale renewal expected updated=false, got updated=%v err=%v", updated2, err)
	}
}
