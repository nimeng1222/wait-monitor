package oauth

import (
	"path/filepath"
	"sync"
	"testing"

	"github.com/wait/wait/config"
	"github.com/wait/wait/database/dbcore"
	"github.com/wait/wait/database/models"
	"github.com/wait/wait/utils/secretstore"
	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
)

func TestCurrentProviderFallsBackToDefault(t *testing.T) {
	All()
	currentProvider = nil

	provider := CurrentProvider()
	if provider == nil {
		t.Fatalf("expected default provider to be initialized")
	}
	if provider.GetName() != defaultProviderName {
		t.Fatalf("expected default provider %q, got %q", defaultProviderName, provider.GetName())
	}
	if provider.GetConfiguration() == nil {
		t.Fatalf("expected default provider configuration to be initialized")
	}
}

// TestInitializeDoesNotOverwriteCorruptOrUndecryptableProviderRow verifies review-2026-11-30 P1-7:
// Initialize must only seed default config when ErrRecordNotFound is returned, never when
// decrypting an existing row fails.
func TestInitializeDoesNotOverwriteCorruptOrUndecryptableProviderRow(t *testing.T) {
	All()
	keyFile := filepath.Join(t.TempDir(), "secret.key")
	t.Setenv("WAIT_SECRET_KEY_FILE", keyFile)
	t.Setenv("WAIT_SECRET_ENCRYPTION_KEY", "")

	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{})
	if err != nil {
		t.Fatal(err)
	}
	if err := db.AutoMigrate(&models.OidcProvider{}); err != nil {
		t.Fatal(err)
	}
	if err := config.SetDb(db); err != nil {
		t.Fatal(err)
	}
	restore := dbcore.OverrideDBForTest(db)
	t.Cleanup(restore)

	const badCipher = secretstore.CipherPrefix + "corrupt-ciphertext-must-survive"
	if err := db.Create(&models.OidcProvider{Name: "github", Addition: badCipher}).Error; err != nil {
		t.Fatal(err)
	}

	// Reset once for this isolated test.
	once = sync.Once{}
	t.Cleanup(func() { once = sync.Once{} })

	_ = Initialize()

	var after models.OidcProvider
	if err := db.First(&after, "name = ?", "github").Error; err != nil {
		t.Fatal(err)
	}
	if after.Addition != badCipher {
		t.Fatalf("existing undecryptable OIDC row was overwritten: got %q, want %q", after.Addition, badCipher)
	}
}
