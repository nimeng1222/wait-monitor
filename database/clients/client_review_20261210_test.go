package clients

import (
	"strings"
	"testing"

	"github.com/wait/wait/database/dbcore"
	"github.com/wait/wait/database/models"
	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
)

// review-2026-12-10: verify MigrateLegacyClientTokens hashes plaintext tokens and
// automatically re-runs when the underlying DB instance pointer changes.
func TestMigrateLegacyClientTokensResetsAcrossDBSwaps(t *testing.T) {
	openFresh := func() *gorm.DB {
		db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{})
		if err != nil {
			t.Fatalf("open memory db: %v", err)
		}
		if err := db.AutoMigrate(&models.Client{}); err != nil {
			t.Fatalf("automigrate: %v", err)
		}
		return db
	}

	db1 := openFresh()
	if err := db1.Create(&models.Client{UUID: "node-db1", Name: "n1", Token: "plain-tok-1"}).Error; err != nil {
		t.Fatal(err)
	}
	restore1 := dbcore.OverrideDBForTest(db1)
	defer restore1()

	if err := MigrateLegacyClientTokens(); err != nil {
		t.Fatalf("MigrateLegacyClientTokens db1: %v", err)
	}
	var c1 models.Client
	if err := db1.First(&c1, "uuid = ?", "node-db1").Error; err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(c1.Token, tokenHashPrefix) {
		t.Fatalf("expected db1 token to be hashed, got %q", c1.Token)
	}

	// Swap to a brand-new DB instance containing another plaintext token.
	db2 := openFresh()
	if err := db2.Create(&models.Client{UUID: "node-db2", Name: "n2", Token: "plain-tok-2"}).Error; err != nil {
		t.Fatal(err)
	}
	restore2 := dbcore.OverrideDBForTest(db2)
	defer restore2()

	if err := MigrateLegacyClientTokens(); err != nil {
		t.Fatalf("MigrateLegacyClientTokens db2: %v", err)
	}
	var c2 models.Client
	if err := db2.First(&c2, "uuid = ?", "node-db2").Error; err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(c2.Token, tokenHashPrefix) {
		t.Fatalf("expected db2 token to be hashed after DB swap, got %q", c2.Token)
	}
}

// review-2026-12-10: verify GetHiddenClientUUIDMapCached returns hidden UUIDs from
// the shared clientCacheEntry and invalidates cleanly on SaveClient/DeleteClient.
func TestGetHiddenClientUUIDMapCachedAndInvalidation(t *testing.T) {
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{})
	if err != nil {
		t.Fatal(err)
	}
	if err := db.AutoMigrate(&models.Client{}); err != nil {
		t.Fatal(err)
	}
	restore := dbcore.OverrideDBForTest(db)
	defer restore()
	InvalidateClientCache()
	t.Cleanup(InvalidateClientCache)

	u1, _, err := CreateClientWithName("visible-node")
	if err != nil {
		t.Fatal(err)
	}
	u2, _, err := CreateClientWithName("hidden-node")
	if err != nil {
		t.Fatal(err)
	}

	if err := SaveClient(map[string]interface{}{"uuid": u2, "hidden": true}); err != nil {
		t.Fatalf("SaveClient hide u2: %v", err)
	}

	hidden, err := GetHiddenClientUUIDMapCached()
	if err != nil {
		t.Fatalf("GetHiddenClientUUIDMapCached: %v", err)
	}
	if _, ok := hidden[u2]; !ok {
		t.Fatalf("expected %s to be hidden, got %v", u2, hidden)
	}
	if _, ok := hidden[u1]; ok {
		t.Fatalf("expected %s to be visible, got %v", u1, hidden)
	}

	// Mutating the returned map must not corrupt the internal cache.
	hidden["mutated-uuid"] = struct{}{}
	hiddenAgain, err := GetHiddenClientUUIDMapCached()
	if err != nil {
		t.Fatal(err)
	}
	if _, leaked := hiddenAgain["mutated-uuid"]; leaked {
		t.Fatal("mutating caller map corrupted shared hidden cache")
	}

	// Unhiding via SaveClient invalidates cache immediately.
	if err := SaveClient(map[string]interface{}{"uuid": u2, "hidden": false}); err != nil {
		t.Fatal(err)
	}
	hiddenAfter, err := GetHiddenClientUUIDMapCached()
	if err != nil {
		t.Fatal(err)
	}
	if len(hiddenAfter) != 0 {
		t.Fatalf("expected empty hidden map after unhiding, got %v", hiddenAfter)
	}
}
