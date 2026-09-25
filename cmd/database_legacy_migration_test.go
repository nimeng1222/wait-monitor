package cmd

import (
	"database/sql"
	"path/filepath"
	"strings"
	"testing"

	"github.com/wait/wait/cmd/flags"
	"github.com/wait/wait/database/dbcore"
	"github.com/wait/wait/database/models"
	"github.com/wait/wait/utils/messageSender"
	"github.com/wait/wait/utils/secretstore"
)

// createLegacyDatabase 造一个二期之前的旧库：只有 message_sender_providers
// 表，凭据是明文，且没有 notification_routes 表。
func createLegacyDatabase(t *testing.T) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "wait.db")
	db, err := sql.Open("sqlite3", path)
	if err != nil {
		t.Fatalf("open legacy fixture: %v", err)
	}
	defer db.Close()
	statements := []string{
		`CREATE TABLE message_sender_providers (name TEXT PRIMARY KEY, addition TEXT)`,
		`INSERT INTO message_sender_providers (name, addition) VALUES ('telegram', '{"bot_token":"123456:legacy-plaintext-token","chat_id":"-100","endpoint":"https://api.telegram.org/bot"}')`,
	}
	for _, statement := range statements {
		if _, err := db.Exec(statement); err != nil {
			t.Fatalf("seed legacy fixture: %v", err)
		}
	}
	return path
}

// TestLegacyDatabaseStartupMigration 走真实启动路径：旧库启动后新表建成、
// 旧明文行仍可读（双读），凭据迁移成密文，且可回滚成明文。
func TestLegacyDatabaseStartupMigration(t *testing.T) {
	t.Setenv("WAIT_SECRET_KEY_FILE", filepath.Join(t.TempDir(), "secret.key"))
	t.Setenv("WAIT_SECRET_ENCRYPTION_KEY", "")

	legacyPath := createLegacyDatabase(t)
	oldDatabaseFile := flags.DatabaseFile
	flags.DatabaseFile = legacyPath
	t.Cleanup(func() { flags.DatabaseFile = oldDatabaseFile })

	// 与 RunServer 的 InitDatabase 同一入口：AutoMigrate + MergeDatabase。
	db := dbcore.GetDBInstance()
	if db == nil {
		t.Fatal("database not initialized")
	}

	// 1) 新表建成，兼容旧库。
	if !db.Migrator().HasTable(&models.NotificationRoute{}) {
		t.Fatal("notification_routes table was not created on an existing database")
	}
	if !db.Migrator().HasColumn(&models.NotificationRoute{}, "escalation_providers") {
		t.Fatal("notification_routes is missing the escalation_providers column")
	}

	// 2) 旧明文行在迁移前可读（双读：解密函数对明文原样返回）。
	var addition string
	if err := db.Raw(`SELECT addition FROM message_sender_providers WHERE name = 'telegram'`).Scan(&addition).Error; err != nil {
		t.Fatalf("read legacy provider row: %v", err)
	}
	if !strings.Contains(addition, "123456:legacy-plaintext-token") {
		t.Fatalf("legacy plaintext credential was lost: %s", addition)
	}
	decoded, err := messageSender.DecryptSensitiveFields("telegram", addition)
	if err != nil {
		t.Fatalf("decrypt legacy addition: %v", err)
	}
	if decoded != addition {
		t.Fatalf("legacy plaintext document was rewritten: %s", decoded)
	}

	// 3) 旧配置仍能构造出可用实例（单渠道兼容）。
	if err := messageSender.RegisterProviderInstance("telegram", decoded); err != nil {
		t.Fatalf("legacy provider configuration failed to load: %v", err)
	}

	// 4) 启动迁移把明文凭据改写为密文。
	migrated, err := messageSender.MigrateProviderCredentials()
	if err != nil {
		t.Fatalf("MigrateProviderCredentials: %v", err)
	}
	if migrated != 1 {
		t.Fatalf("migrated rows = %d, want 1", migrated)
	}
	if err := db.Raw(`SELECT addition FROM message_sender_providers WHERE name = 'telegram'`).Scan(&addition).Error; err != nil {
		t.Fatalf("read migrated row: %v", err)
	}
	if strings.Contains(addition, "123456:legacy-plaintext-token") {
		t.Fatalf("plaintext credential survived migration: %s", addition)
	}
	if !strings.Contains(addition, secretstore.CipherPrefix) {
		t.Fatalf("migrated row is not ciphertext: %s", addition)
	}

	// 5) 回滚：解密写回明文，供降级到旧版本。
	restored, err := messageSender.RestoreProviderCredentialsPlaintext()
	if err != nil {
		t.Fatalf("RestoreProviderCredentialsPlaintext: %v", err)
	}
	if restored != 1 {
		t.Fatalf("restored rows = %d, want 1", restored)
	}
	if err := db.Raw(`SELECT addition FROM message_sender_providers WHERE name = 'telegram'`).Scan(&addition).Error; err != nil {
		t.Fatalf("read restored row: %v", err)
	}
	if !strings.Contains(addition, "123456:legacy-plaintext-token") {
		t.Fatalf("rollback did not restore the plaintext credential: %s", addition)
	}
}
