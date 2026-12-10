package accounts

import (
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/pquerna/otp/totp"
	"github.com/wait/wait/database/dbcore"
	"github.com/wait/wait/database/models"
	"github.com/wait/wait/utils/secretstore"
	"golang.org/x/crypto/bcrypt"
	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
)

func setupAccountsTestDB(t *testing.T) *gorm.DB {
	t.Helper()
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{})
	if err != nil {
		t.Fatalf("open memory db: %v", err)
	}
	if err := db.AutoMigrate(&models.User{}, &models.Session{}); err != nil {
		t.Fatalf("automigrate: %v", err)
	}
	restore := dbcore.OverrideDBForTest(db)
	t.Cleanup(restore)
	return db
}

func use2FATestSecretKey(t *testing.T) {
	t.Helper()
	t.Setenv("WAIT_SECRET_KEY_FILE", filepath.Join(t.TempDir(), "secret.key"))
	t.Setenv("WAIT_SECRET_ENCRYPTION_KEY", "")
}

// review-2026-12-10: verify 2FA secret encryption at rest, idempotency, fail-closed
// decrypt errors, legacy plaintext compatibility, and startup migration.
func Test2FAEncryptionVerifyAndMigration(t *testing.T) {
	use2FATestSecretKey(t)
	db := setupAccountsTestDB(t)

	user, err := CreateAccount("totp-enc-user", "strong-pass-1234")
	if err != nil {
		t.Fatalf("CreateAccount: %v", err)
	}
	if user.CreatedAt.ToTime().IsZero() || user.UpdatedAt.ToTime().IsZero() {
		t.Fatalf("expected CreateAccount to populate CreatedAt/UpdatedAt, got %+v", user)
	}

	key, err := totp.Generate(totp.GenerateOpts{Issuer: TwoFactorIssuer, AccountName: "enc"})
	if err != nil {
		t.Fatalf("totp generate: %v", err)
	}

	// Enable2Fa must encrypt with v1: prefix.
	if err := Enable2Fa(user.UUID, key.Secret()); err != nil {
		t.Fatalf("Enable2Fa: %v", err)
	}
	var stored models.User
	if err := db.First(&stored, "uuid = ?", user.UUID).Error; err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(stored.TwoFactor, secretstore.CipherPrefix) {
		t.Fatalf("expected encrypted two_factor with %q prefix, got %q", secretstore.CipherPrefix, stored.TwoFactor)
	}
	if strings.Contains(stored.TwoFactor, key.Secret()) {
		t.Fatal("stored two_factor leaks plaintext secret")
	}

	// Calling Enable2Fa with an already-encrypted value must be idempotent (no double-encryption).
	firstCipher := stored.TwoFactor
	if err := Enable2Fa(user.UUID, firstCipher); err != nil {
		t.Fatalf("Enable2Fa idempotent: %v", err)
	}
	var afterIdempotent models.User
	if err := db.First(&afterIdempotent, "uuid = ?", user.UUID).Error; err != nil {
		t.Fatal(err)
	}
	if afterIdempotent.TwoFactor != firstCipher {
		t.Fatal("Enable2Fa double-encrypted an already-encrypted secret")
	}

	// Verify2Fa decrypts and validates TOTP code.
	reset2FAReplayState(user.UUID)
	code, err := totp.GenerateCode(key.Secret(), time.Now())
	if err != nil {
		t.Fatalf("generate totp code: %v", err)
	}
	ok, err := Verify2Fa(user.UUID, code)
	if err != nil || !ok {
		t.Fatalf("Verify2Fa with encrypted secret failed: ok=%v err=%v", ok, err)
	}

	// Fail closed on corrupt ciphertext.
	if err := db.Model(&models.User{}).Where("uuid = ?", user.UUID).Update("two_factor", secretstore.CipherPrefix+"corrupt-ciphertext").Error; err != nil {
		t.Fatal(err)
	}
	ok, err = Verify2Fa(user.UUID, code)
	if err == nil || ok {
		t.Fatalf("expected Verify2Fa to fail closed on corrupt ciphertext, got ok=%v err=%v", ok, err)
	}

	// Legacy plaintext user + MigrateLegacy2FASecrets.
	legacyKey, err := totp.Generate(totp.GenerateOpts{Issuer: TwoFactorIssuer, AccountName: "legacy"})
	if err != nil {
		t.Fatal(err)
	}
	legacyUser := models.User{
		UUID:      uuid.NewString(),
		Username:  "totp-legacy-user",
		Passwd:    "x",
		TwoFactor: legacyKey.Secret(),
	}
	if err := db.Create(&legacyUser).Error; err != nil {
		t.Fatal(err)
	}
	no2FAUser := models.User{
		UUID:      uuid.NewString(),
		Username:  "totp-none-user",
		Passwd:    "x",
		TwoFactor: "",
	}
	if err := db.Create(&no2FAUser).Error; err != nil {
		t.Fatal(err)
	}

	// Restore first user to valid ciphertext before migration check.
	if err := db.Model(&models.User{}).Where("uuid = ?", user.UUID).Update("two_factor", firstCipher).Error; err != nil {
		t.Fatal(err)
	}

	if err := MigrateLegacy2FASecrets(); err != nil {
		t.Fatalf("MigrateLegacy2FASecrets: %v", err)
	}

	var migratedLegacy models.User
	if err := db.First(&migratedLegacy, "uuid = ?", legacyUser.UUID).Error; err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(migratedLegacy.TwoFactor, secretstore.CipherPrefix) {
		t.Fatalf("expected legacy 2FA secret to be encrypted, got %q", migratedLegacy.TwoFactor)
	}
	// Verify migrated secret works.
	reset2FAReplayState(legacyUser.UUID)
	legacyCode, err := totp.GenerateCode(legacyKey.Secret(), time.Now())
	if err != nil {
		t.Fatal(err)
	}
	if ok, err := Verify2Fa(legacyUser.UUID, legacyCode); err != nil || !ok {
		t.Fatalf("Verify2Fa failed after migration: ok=%v err=%v", ok, err)
	}

	// Migration must be idempotent and leave empty users untouched.
	migratedCipher := migratedLegacy.TwoFactor
	if err := MigrateLegacy2FASecrets(); err != nil {
		t.Fatalf("second MigrateLegacy2FASecrets: %v", err)
	}
	var afterSecond models.User
	_ = db.First(&afterSecond, "uuid = ?", legacyUser.UUID)
	if afterSecond.TwoFactor != migratedCipher {
		t.Fatal("MigrateLegacy2FASecrets was not idempotent")
	}
	var stillEmpty models.User
	_ = db.First(&stillEmpty, "uuid = ?", no2FAUser.UUID)
	if stillEmpty.TwoFactor != "" {
		t.Fatalf("expected empty two_factor to stay empty, got %q", stillEmpty.TwoFactor)
	}
}

// review-2026-12-10: verify bcrypt cost 12, short legacy password upgrade, >72 byte
// legacy rejection, and legacy wrong-password timing equalization.
func TestPasswordBcryptCost12AndLegacyUpgradeFixes(t *testing.T) {
	db := setupAccountsTestDB(t)

	// New account uses bcrypt cost 12.
	newUser, err := CreateAccount("cost12-user", "strong-password-123")
	if err != nil {
		t.Fatalf("CreateAccount: %v", err)
	}
	cost, err := bcrypt.Cost([]byte(newUser.Passwd))
	if err != nil {
		t.Fatalf("bcrypt.Cost: %v", err)
	}
	if cost != 12 {
		t.Fatalf("expected bcrypt cost 12, got %d", cost)
	}

	// Short legacy SHA-256 password (< MinPasswordLength) MUST upgrade to bcrypt on login.
	shortPass := "12345"
	shortUser := models.User{
		UUID:     uuid.NewString(),
		Username: "short-legacy-user",
		Passwd:   legacyHashPasswd(shortPass),
	}
	if err := db.Create(&shortUser).Error; err != nil {
		t.Fatal(err)
	}
	// Wrong password on legacy user must run dummy bcrypt (timing equalization).
	_ = getDummyBcryptHash()
	start := time.Now()
	if gotUUID, ok := CheckPassword("short-legacy-user", "wrong"); ok || gotUUID != "" {
		t.Fatalf("expected wrong legacy password to fail, got uuid=%q ok=%v", gotUUID, ok)
	}
	if elapsed := time.Since(start); elapsed < 5*time.Millisecond {
		t.Fatalf("wrong legacy password returned suspiciously fast (%v); dummy bcrypt may not have run", elapsed)
	}

	// Correct short legacy password upgrades to bcrypt cost 12.
	gotUUID, ok := CheckPassword("short-legacy-user", shortPass)
	if !ok || gotUUID != shortUser.UUID {
		t.Fatalf("expected short legacy password to authenticate, ok=%v uuid=%q", ok, gotUUID)
	}
	var upgraded models.User
	if err := db.First(&upgraded, "uuid = ?", shortUser.UUID).Error; err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(upgraded.Passwd, "$2") {
		t.Fatalf("expected short legacy password to be upgraded to bcrypt, still got %q", upgraded.Passwd)
	}
	if err := bcrypt.CompareHashAndPassword([]byte(upgraded.Passwd), []byte(shortPass)); err != nil {
		t.Fatalf("upgraded bcrypt hash did not verify short password: %v", err)
	}

	// >72-byte legacy SHA-256 password must be rejected cleanly rather than staying SHA-256.
	longPass := strings.Repeat("A", 80)
	longUser := models.User{
		UUID:     uuid.NewString(),
		Username: "long-legacy-user",
		Passwd:   legacyHashPasswd(longPass),
	}
	if err := db.Create(&longUser).Error; err != nil {
		t.Fatal(err)
	}
	if gotUUID, ok := CheckPassword("long-legacy-user", longPass); ok || gotUUID != "" {
		t.Fatalf("expected >72-byte legacy password to be rejected cleanly, got uuid=%q ok=%v", gotUUID, ok)
	}
}

// review-2026-12-10: verify ForceResetPassword revokes target user's sessions and
// stores LocalTime updated_at, and DeleteExpiredSessions binds LocalTime accurately.
func TestForceResetPasswordRevokesSessionsAndExpiredSessionLocalTime(t *testing.T) {
	db := setupAccountsTestDB(t)

	targetUser, err := CreateAccount("reset-target", "initial-pass-1234")
	if err != nil {
		t.Fatal(err)
	}
	otherUser, err := CreateAccount("reset-other", "initial-pass-1234")
	if err != nil {
		t.Fatal(err)
	}

	targetSess, err := CreateSession(targetUser.UUID, 3600, "ua-1", "127.0.0.1", "password")
	if err != nil {
		t.Fatal(err)
	}
	otherSess, err := CreateSession(otherUser.UUID, 3600, "ua-2", "127.0.0.1", "password")
	if err != nil {
		t.Fatal(err)
	}

	// Verify CreateSession populated CreatedAt.
	var sessRow models.Session
	if err := db.First(&sessRow, "session = ?", SessionPublicID(targetSess)).Error; err != nil {
		t.Fatal(err)
	}
	if sessRow.CreatedAt.ToTime().IsZero() {
		t.Fatal("expected CreateSession to populate CreatedAt")
	}

	// ForceResetPassword must revoke target user's sessions while preserving other user's sessions.
	if err := ForceResetPassword("reset-target", "new-strong-pass-5678"); err != nil {
		t.Fatalf("ForceResetPassword: %v", err)
	}
	if _, err := GetSession(targetSess); err == nil {
		t.Fatal("expected ForceResetPassword to revoke target user's existing session")
	}
	if gotUUID, err := GetSession(otherSess); err != nil || gotUUID != otherUser.UUID {
		t.Fatalf("ForceResetPassword must not revoke unrelated user's session: uuid=%q err=%v", gotUUID, err)
	}

	// Verify ForceResetPassword wrote LocalTime format to updated_at (no monotonic clock/TZ suffix).
	var rawUpdatedAt string
	if err := db.Raw("SELECT updated_at FROM users WHERE uuid = ?", targetUser.UUID).Scan(&rawUpdatedAt).Error; err != nil {
		t.Fatal(err)
	}
	if strings.Contains(rawUpdatedAt, "m=") || strings.Contains(rawUpdatedAt, "+") {
		t.Fatalf("expected LocalTime format in users.updated_at, got %q", rawUpdatedAt)
	}

	// Verify UpdateUser writes LocalTime format to updated_at.
	newName := "reset-target-renamed"
	if err := UpdateUser(targetUser.UUID, &newName, nil, nil); err != nil {
		t.Fatalf("UpdateUser: %v", err)
	}
	if err := db.Raw("SELECT updated_at FROM users WHERE uuid = ?", targetUser.UUID).Scan(&rawUpdatedAt).Error; err != nil {
		t.Fatal(err)
	}
	if strings.Contains(rawUpdatedAt, "m=") || strings.Contains(rawUpdatedAt, "+") {
		t.Fatalf("expected LocalTime format in users.updated_at after UpdateUser, got %q", rawUpdatedAt)
	}

	// Verify DeleteExpiredSessions binds LocalTime accurately.
	expiredToken := "expired-session-" + uuid.NewString()
	if err := db.Create(&models.Session{
		UUID:         otherUser.UUID,
		Session:      sessionStorageValue(expiredToken),
		Expires:      models.FromTime(time.Now().Add(-5 * time.Minute)),
		LatestOnline: models.Now(),
		CreatedAt:    models.Now(),
	}).Error; err != nil {
		t.Fatal(err)
	}
	if err := DeleteExpiredSessions(); err != nil {
		t.Fatalf("DeleteExpiredSessions: %v", err)
	}
	var expiredCount int64
	db.Model(&models.Session{}).Where("session = ?", sessionStorageValue(expiredToken)).Count(&expiredCount)
	if expiredCount != 0 {
		t.Fatalf("expected expired session to be deleted, count=%d", expiredCount)
	}
	var activeCount int64
	db.Model(&models.Session{}).Where("session = ?", SessionPublicID(otherSess)).Count(&activeCount)
	if activeCount != 1 {
		t.Fatalf("expected active session to survive DeleteExpiredSessions, count=%d", activeCount)
	}
}
