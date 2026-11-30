package accounts

import (
	"testing"
	"time"

	"github.com/wait/wait/database/dbcore"
	"github.com/wait/wait/database/models"
	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
)

// TestGetUserBySessionRejectsExpiredSession verifies review-2026-11-30 P2-6.
func TestGetUserBySessionRejectsExpiredSession(t *testing.T) {
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{})
	if err != nil {
		t.Fatal(err)
	}
	if err := db.AutoMigrate(&models.User{}, &models.Session{}); err != nil {
		t.Fatal(err)
	}
	restore := dbcore.OverrideDBForTest(db)
	t.Cleanup(restore)

	user, err := CreateAccount("expired-session-user", "strong-password-123")
	if err != nil {
		t.Fatalf("CreateAccount: %v", err)
	}
	token := "expired-raw-session-token-1234567890"
	if err := db.Create(&models.Session{
		UUID:         user.UUID,
		Session:      sessionStorageValue(token),
		Expires:      models.FromTime(time.Now().Add(-time.Minute)),
		LatestOnline: models.FromTime(time.Now().Add(-time.Hour)),
	}).Error; err != nil {
		t.Fatalf("seed expired session: %v", err)
	}

	if _, err := GetUserBySession(token); err == nil {
		t.Fatal("expected GetUserBySession to reject expired session")
	}
	var remaining int64
	if err := db.Model(&models.Session{}).Where("uuid = ?", user.UUID).Count(&remaining).Error; err != nil {
		t.Fatal(err)
	}
	if remaining != 0 {
		t.Fatalf("expected expired session row to be deleted, remaining=%d", remaining)
	}
}

// TestCheckPasswordEqualizesUnknownUserTiming verifies review-2026-11-30 N21.
func TestCheckPasswordEqualizesUnknownUserTiming(t *testing.T) {
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{})
	if err != nil {
		t.Fatal(err)
	}
	if err := db.AutoMigrate(&models.User{}); err != nil {
		t.Fatal(err)
	}
	restore := dbcore.OverrideDBForTest(db)
	t.Cleanup(restore)

	// Warm up dummy hash once, then measure unknown-user check to confirm bcrypt ran.
	_ = getDummyBcryptHash()
	start := time.Now()
	uuid, ok := CheckPassword("nonexistent-user-for-timing-test", "wrong-password")
	elapsed := time.Since(start)
	if ok || uuid != "" {
		t.Fatalf("expected unknown user to fail, got uuid=%q ok=%v", uuid, ok)
	}
	if len(dummyBcryptHash) == 0 {
		t.Fatal("expected dummy bcrypt hash to be initialized")
	}
	if elapsed < 5*time.Millisecond {
		t.Fatalf("unknown user password check returned suspiciously fast (%v); dummy bcrypt may not have run", elapsed)
	}
}

// TestMigrateLegacySessionsRetriesAfterError verifies review-2026-11-30 P2-6.
func TestMigrateLegacySessionsRetriesAfterError(t *testing.T) {
	sessionMigrationMu.Lock()
	prevDone := sessionMigrationDone
	sessionMigrationDone = false
	sessionMigrationMu.Unlock()
	t.Cleanup(func() {
		sessionMigrationMu.Lock()
		sessionMigrationDone = prevDone
		sessionMigrationMu.Unlock()
	})

	// Database without sessions table -> Find errors; migration must NOT mark done.
	badDB, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{})
	if err != nil {
		t.Fatal(err)
	}
	migrateLegacySessions(badDB)

	sessionMigrationMu.Lock()
	doneAfterErr := sessionMigrationDone
	sessionMigrationMu.Unlock()
	if doneAfterErr {
		t.Fatal("sessionMigrationDone became true despite DB error")
	}

	// Now migrate table and retry: legacy session should be hashed and done set true.
	if err := badDB.AutoMigrate(&models.Session{}); err != nil {
		t.Fatal(err)
	}
	if err := badDB.Create(&models.Session{UUID: "u1", Session: "legacy-plain-token", Expires: models.FromTime(time.Now().Add(time.Hour))}).Error; err != nil {
		t.Fatal(err)
	}
	migrateLegacySessions(badDB)

	var rec models.Session
	if err := badDB.First(&rec, "uuid = ?", "u1").Error; err != nil {
		t.Fatal(err)
	}
	if rec.Session != sessionStorageValue("legacy-plain-token") {
		t.Fatalf("expected retry to hash legacy session, got %q", rec.Session)
	}
}
