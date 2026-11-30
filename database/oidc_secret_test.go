package database

import (
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"

	"gorm.io/driver/sqlite"
	"gorm.io/gorm"

	"github.com/wait/wait/database/dbcore"
	"github.com/wait/wait/database/models"
	"github.com/wait/wait/utils/secretstore"
)

// OIDC addition 的加密存储与掩码回归（review-2026-10-25 N06）。

func useOidcTestSecretKey(t *testing.T) {
	t.Helper()
	keyFile := filepath.Join(t.TempDir(), "secret.key")
	t.Setenv("WAIT_SECRET_KEY_FILE", keyFile)
	t.Setenv("WAIT_SECRET_ENCRYPTION_KEY", "")
}

func newOidcTestDB(t *testing.T) {
	t.Helper()
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{})
	if err != nil {
		t.Fatalf("open in-memory sqlite: %v", err)
	}
	if err := db.AutoMigrate(&models.OidcProvider{}); err != nil {
		t.Fatalf("auto migrate: %v", err)
	}
	restore := dbcore.OverrideDBForTest(db)
	t.Cleanup(restore)
}

func TestSaveOidcConfigEncryptsAtRestAndReadsBackPlaintext(t *testing.T) {
	useOidcTestSecretKey(t)
	newOidcTestDB(t)

	const secret = "ghs_super_secret_client_value"
	addition, err := json.Marshal(map[string]string{
		"client_id":     "client-123",
		"client_secret": secret,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := SaveOidcConfig(&models.OidcProvider{Name: "github", Addition: string(addition)}); err != nil {
		t.Fatalf("save: %v", err)
	}

	// 落库内容必须是密文：带 v1: 前缀，且不含明文凭据。
	var stored models.OidcProvider
	if err := dbcore.GetDBInstance().First(&stored, "name = ?", "github").Error; err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(stored.Addition, secretstore.CipherPrefix) {
		t.Fatalf("stored addition is not ciphertext: %q", stored.Addition)
	}
	if strings.Contains(stored.Addition, secret) || strings.Contains(stored.Addition, "client-123") {
		t.Fatalf("stored addition leaks plaintext: %q", stored.Addition)
	}

	// 读取路径透明解密。
	loaded, err := GetOidcConfigByName("github")
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	var fields map[string]string
	if err := json.Unmarshal([]byte(loaded.Addition), &fields); err != nil {
		t.Fatalf("decrypted addition is not JSON: %v", err)
	}
	if fields["client_secret"] != secret || fields["client_id"] != "client-123" {
		t.Fatalf("decrypted addition = %#v", fields)
	}

	// 保存不得改写调用方结构体（SetOidcProvider 保存后还要用明文加载 provider）。
	caller := &models.OidcProvider{Name: "github", Addition: string(addition)}
	if err := SaveOidcConfig(caller); err != nil {
		t.Fatal(err)
	}
	if caller.Addition != string(addition) {
		t.Fatal("SaveOidcConfig mutated caller's plaintext addition")
	}
}

func TestGetOidcConfigByNameToleratesLegacyPlaintext(t *testing.T) {
	useOidcTestSecretKey(t)
	newOidcTestDB(t)

	// 历史行是明文 JSON：读取必须原样可用（升级不再要求运维重填）。
	legacy := `{"client_id":"old","client_secret":"legacy-secret"}`
	if err := dbcore.GetDBInstance().Create(&models.OidcProvider{Name: "qq", Addition: legacy}).Error; err != nil {
		t.Fatal(err)
	}
	loaded, err := GetOidcConfigByName("qq")
	if err != nil {
		t.Fatalf("load legacy: %v", err)
	}
	if loaded.Addition != legacy {
		t.Fatalf("legacy addition = %q", loaded.Addition)
	}
}

func TestMaskOidcAdditionHidesCredentials(t *testing.T) {
	in := `{"client_id":"c1","client_secret":"s3cr3t","auth_url":"https://idp.example/authorize","empty_secret":""}`
	masked := MaskOidcAddition(in)

	var fields map[string]string
	if err := json.Unmarshal([]byte(masked), &fields); err != nil {
		t.Fatalf("masked addition is not JSON: %v", err)
	}
	if fields["client_secret"] != maskedOidcSecret {
		t.Fatalf("client_secret not masked: %q", fields["client_secret"])
	}
	if strings.Contains(masked, "s3cr3t") {
		t.Fatal("masked addition leaks the secret")
	}
	// 非敏感字段保持原值。
	if fields["client_id"] != "c1" || fields["auth_url"] != "https://idp.example/authorize" {
		t.Fatalf("non-sensitive fields changed: %#v", fields)
	}
	// 非 JSON 输入整体掩码（不回显未知结构）。
	if got := MaskOidcAddition("not-json"); got != maskedOidcSecret {
		t.Fatalf("unparseable addition masked as %q", got)
	}
}

func TestMergeMaskedOidcAdditionRestoresExistingSecret(t *testing.T) {
	existing := `{"client_id":"c1","client_secret":"old-secret"}`
	incoming := `{"client_id":"c1","client_secret":"__masked__"}`
	merged := MergeMaskedOidcAddition(incoming, existing)

	var fields map[string]string
	if err := json.Unmarshal([]byte(merged), &fields); err != nil {
		t.Fatalf("merged addition is not JSON: %v", err)
	}
	if fields["client_secret"] != "old-secret" {
		t.Fatalf("masked secret not restored: %q", fields["client_secret"])
	}

	// 显式填写的新值必须保留（不能被旧值覆盖）。
	updated := MergeMaskedOidcAddition(`{"client_secret":"new-secret"}`, existing)
	if !strings.Contains(updated, "new-secret") {
		t.Fatalf("explicit new secret was overwritten: %q", updated)
	}

	// 密钥没有匹配的旧字段时恢复为空，不残留占位符。
	empty := MergeMaskedOidcAddition(`{"app_key":"__masked__"}`, existing)
	if strings.Contains(empty, maskedOidcSecret) {
		t.Fatalf("placeholder leaked into stored addition: %q", empty)
	}
}

func TestMaskOidcAdditionEmptyReturnsEmptyJSONObject(t *testing.T) {
	for _, in := range []string{"", "   ", "\n\t"} {
		if got := MaskOidcAddition(in); got != "{}" {
			t.Fatalf("MaskOidcAddition(%q) = %q, want {}", in, got)
		}
	}
}

func TestMigrateLegacyOidcSecretsEncryptsPlaintextRowsIdempotently(t *testing.T) {
	useOidcTestSecretKey(t)
	newOidcTestDB(t)

	legacy := `{"client_id":"legacy-id","client_secret":"legacy-secret-123"}`
	if err := dbcore.GetDBInstance().Create(&models.OidcProvider{Name: "github", Addition: legacy}).Error; err != nil {
		t.Fatal(err)
	}
	if err := dbcore.GetDBInstance().Create(&models.OidcProvider{Name: "empty", Addition: ""}).Error; err != nil {
		t.Fatal(err)
	}

	if err := MigrateLegacyOidcSecrets(); err != nil {
		t.Fatalf("first migration failed: %v", err)
	}

	var stored models.OidcProvider
	if err := dbcore.GetDBInstance().First(&stored, "name = ?", "github").Error; err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(stored.Addition, secretstore.CipherPrefix) {
		t.Fatalf("expected migrated row to be encrypted, got %q", stored.Addition)
	}
	if strings.Contains(stored.Addition, "legacy-secret-123") {
		t.Fatalf("migrated row still contains plaintext secret")
	}

	// Second call is idempotent and does not double-encrypt.
	firstCipher := stored.Addition
	if err := MigrateLegacyOidcSecrets(); err != nil {
		t.Fatalf("second migration failed: %v", err)
	}
	var afterSecond models.OidcProvider
	if err := dbcore.GetDBInstance().First(&afterSecond, "name = ?", "github").Error; err != nil {
		t.Fatal(err)
	}
	if afterSecond.Addition != firstCipher {
		t.Fatalf("migration was not idempotent: ciphertext changed")
	}

	loaded, err := GetOidcConfigByName("github")
	if err != nil {
		t.Fatalf("decrypt after migration failed: %v", err)
	}
	if loaded.Addition != legacy {
		t.Fatalf("decrypted content = %q, want %q", loaded.Addition, legacy)
	}
}
