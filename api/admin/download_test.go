package admin

import (
	"archive/zip"
	"database/sql"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	"github.com/gin-gonic/gin"
)

func TestBackupExcludesSecretKeyFiles(t *testing.T) {
	custom := filepath.Join(t.TempDir(), "relay.key")
	if !shouldExcludeBackupFile(custom, "relay.key", custom) {
		t.Fatal("custom secret key path was not excluded")
	}
	if !shouldExcludeBackupFile(filepath.Join(t.TempDir(), ".wait-secrets.key"), ".wait-secrets.key", "") {
		t.Fatal("default secret key file was not excluded")
	}
	// 首次初始化写入的明文管理员凭据文件必须排除：zip 不保留 0600，
	// "脱敏导出"不能携带可直接登录的口令（review-2026-10-25 N05）。
	if !shouldExcludeBackupFile(filepath.Join(t.TempDir(), initialAdminCredentialsFile), initialAdminCredentialsFile, "") {
		t.Fatal("initial admin credentials file was not excluded")
	}
	if shouldExcludeBackupFile(filepath.Join(t.TempDir(), "asset.png"), "asset.png", custom) {
		t.Fatal("ordinary data file was excluded")
	}
}

func createBackupSanitizerFixture(t *testing.T) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "wait.db")
	db, err := sql.Open("sqlite3", path)
	if err != nil {
		t.Fatalf("open sqlite fixture: %v", err)
	}
	for _, statement := range []string{
		`CREATE TABLE clients (uuid TEXT PRIMARY KEY, token TEXT)`,
		`CREATE TABLE sessions (session TEXT PRIMARY KEY)`,
		`CREATE TABLE users (uuid TEXT PRIMARY KEY, passwd TEXT, sso_id TEXT, sso_type TEXT, two_factor TEXT)`,
		`CREATE TABLE configs (key TEXT PRIMARY KEY, value TEXT)`,
		`CREATE TABLE oidc_providers (name TEXT PRIMARY KEY, addition TEXT)`,
		`CREATE TABLE message_sender_providers (name TEXT PRIMARY KEY, addition TEXT)`,
		`CREATE TABLE open_ai_relays (id INTEGER PRIMARY KEY, api_key_ciphertext TEXT NOT NULL)`,
		`INSERT INTO clients (uuid, token) VALUES ('client-1', 'sha256:agent-token-hash')`,
		`INSERT INTO sessions (session) VALUES ('sha256:admin-session-hash')`,
		`INSERT INTO users (uuid, passwd, sso_id, sso_type, two_factor) VALUES ('user-1', 'bcrypt-hash', 'sso-id', 'github', 'totp-secret')`,
		`INSERT INTO configs (key, value) VALUES ('api_key_hash', '"sha256:api-key-hash"')`,
		`INSERT INTO oidc_providers (name, addition) VALUES ('github', '{"client_secret":"secret"}')`,
		`INSERT INTO message_sender_providers (name, addition) VALUES ('webhook', '{"token":"secret"}')`,
		`INSERT INTO open_ai_relays (id, api_key_ciphertext) VALUES (1, 'v1:encrypted-secret')`,
	} {
		if _, err := db.Exec(statement); err != nil {
			db.Close()
			t.Fatalf("seed sqlite fixture: %v", err)
		}
	}
	if err := db.Close(); err != nil {
		t.Fatalf("close sqlite fixture: %v", err)
	}
	return path
}

func readBackupCredentials(t *testing.T, path string) (token string, sessionCount int) {
	t.Helper()
	db, err := sql.Open("sqlite3", path)
	if err != nil {
		t.Fatalf("open sanitized fixture: %v", err)
	}
	defer db.Close()
	if err := db.QueryRow(`SELECT token FROM clients WHERE uuid = 'client-1'`).Scan(&token); err != nil {
		t.Fatalf("read client token: %v", err)
	}
	if err := db.QueryRow(`SELECT COUNT(*) FROM sessions`).Scan(&sessionCount); err != nil {
		t.Fatalf("count sessions: %v", err)
	}
	return token, sessionCount
}

func readRelayCiphertext(t *testing.T, path string) string {
	t.Helper()
	db, err := sql.Open("sqlite3", path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	var ciphertext string
	if err := db.QueryRow(`SELECT api_key_ciphertext FROM open_ai_relays WHERE id = 1`).Scan(&ciphertext); err != nil {
		t.Fatal(err)
	}
	return ciphertext
}

func TestRecoverableBackupRetainsAgentTokenHash(t *testing.T) {
	path := createBackupSanitizerFixture(t)
	if err := sanitizeBackupDatabase(path, false); err != nil {
		t.Fatalf("sanitize recoverable backup: %v", err)
	}
	token, sessionCount := readBackupCredentials(t, path)
	if token != "sha256:agent-token-hash" {
		t.Fatalf("agent token hash was removed from recoverable backup: %q", token)
	}
	if sessionCount != 0 {
		t.Fatalf("live sessions retained in backup: %d", sessionCount)
	}
	if ciphertext := readRelayCiphertext(t, path); ciphertext != "" {
		t.Fatalf("relay API key ciphertext retained in backup: %q", ciphertext)
	}
}

func TestSanitizedExportRemovesAgentTokenHash(t *testing.T) {
	path := createBackupSanitizerFixture(t)
	if err := sanitizeBackupDatabase(path, true); err != nil {
		t.Fatalf("sanitize export: %v", err)
	}
	token, sessionCount := readBackupCredentials(t, path)
	if token != "sha256:redacted-client-1" || sessionCount != 0 {
		t.Fatalf("sanitized export credentials = token %q sessions %d", token, sessionCount)
	}
	if ciphertext := readRelayCiphertext(t, path); ciphertext != "" {
		t.Fatalf("relay API key ciphertext retained in export: %q", ciphertext)
	}
	db, err := sql.Open("sqlite3", path)
	if err != nil {
		t.Fatalf("open sanitized export: %v", err)
	}
	defer db.Close()
	var passwd, ssoID, twoFactor, apiKeyHash, oidcConfig, senderConfig string
	if err := db.QueryRow(`SELECT passwd, sso_id, two_factor FROM users WHERE uuid = 'user-1'`).Scan(&passwd, &ssoID, &twoFactor); err != nil {
		t.Fatalf("read sanitized user: %v", err)
	}
	if err := db.QueryRow(`SELECT value FROM configs WHERE key = 'api_key_hash'`).Scan(&apiKeyHash); err != nil {
		t.Fatalf("read sanitized API key: %v", err)
	}
	if err := db.QueryRow(`SELECT addition FROM oidc_providers WHERE name = 'github'`).Scan(&oidcConfig); err != nil {
		t.Fatalf("read sanitized OIDC config: %v", err)
	}
	if err := db.QueryRow(`SELECT addition FROM message_sender_providers WHERE name = 'webhook'`).Scan(&senderConfig); err != nil {
		t.Fatalf("read sanitized sender config: %v", err)
	}
	if passwd != "!" || ssoID != "" || twoFactor != "" || apiKeyHash != `""` || oidcConfig != "{}" || senderConfig != "{}" {
		t.Fatalf("sanitized secrets remain: passwd=%q sso=%q 2fa=%q api=%q oidc=%q sender=%q", passwd, ssoID, twoFactor, apiKeyHash, oidcConfig, senderConfig)
	}
}

// TestBackupsNeverCarryMessageSenderCredentials 覆盖第二期凭据加密后的备份
// 行为：message_sender_providers.addition 装的是 secretstore 密文，两种导出
// 一律清空，与 open_ai_relays.api_key_ciphertext 的先例一致。
func TestBackupsNeverCarryMessageSenderCredentials(t *testing.T) {
	for _, sanitizedExport := range []bool{false, true} {
		path := createBackupSanitizerFixture(t)
		// 模拟加密后的存量数据：provider addition 带 secretstore 密文。
		seed, err := sql.Open("sqlite3", path)
		if err != nil {
			t.Fatalf("open fixture: %v", err)
		}
		if _, err := seed.Exec(`UPDATE message_sender_providers SET addition = '{"bot_token":"v1:c2VjcmV0"}' WHERE name = 'webhook'`); err != nil {
			seed.Close()
			t.Fatalf("seed ciphertext: %v", err)
		}
		if err := seed.Close(); err != nil {
			t.Fatalf("close fixture: %v", err)
		}

		if err := sanitizeBackupDatabase(path, sanitizedExport); err != nil {
			t.Fatalf("sanitize (sanitizedExport=%v): %v", sanitizedExport, err)
		}
		db, err := sql.Open("sqlite3", path)
		if err != nil {
			t.Fatalf("open sanitized fixture: %v", err)
		}
		var addition string
		if err := db.QueryRow(`SELECT addition FROM message_sender_providers WHERE name = 'webhook'`).Scan(&addition); err != nil {
			db.Close()
			t.Fatalf("read sender addition: %v", err)
		}
		db.Close()
		if addition != "{}" {
			t.Fatalf("sanitizedExport=%v: sender credentials survived the export: %q", sanitizedExport, addition)
		}
	}
}

// TestBackupsNeverCarryOIDCCredentialsAndSanitizedExportClearsLogs verifies review-2026-11-30 P2-5.
func TestBackupsNeverCarryOIDCCredentialsAndSanitizedExportClearsLogs(t *testing.T) {
	for _, sanitizedExport := range []bool{false, true} {
		path := createBackupSanitizerFixture(t)
		seed, err := sql.Open("sqlite3", path)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := seed.Exec(`CREATE TABLE logs (id INTEGER PRIMARY KEY, ip TEXT, message TEXT); INSERT INTO logs (ip, message) VALUES ('198.51.100.7', 'login')`); err != nil {
			seed.Close()
			t.Fatal(err)
		}
		seed.Close()

		if err := sanitizeBackupDatabase(path, sanitizedExport); err != nil {
			t.Fatalf("sanitize (sanitizedExport=%v): %v", sanitizedExport, err)
		}

		db, err := sql.Open("sqlite3", path)
		if err != nil {
			t.Fatal(err)
		}
		var oidcAddition string
		if err := db.QueryRow(`SELECT addition FROM oidc_providers WHERE name = 'github'`).Scan(&oidcAddition); err != nil {
			db.Close()
			t.Fatal(err)
		}
		var logCount int
		if err := db.QueryRow(`SELECT COUNT(*) FROM logs`).Scan(&logCount); err != nil {
			db.Close()
			t.Fatal(err)
		}
		db.Close()

		if oidcAddition != "{}" {
			t.Fatalf("sanitizedExport=%v: oidc_providers.addition survived: %q", sanitizedExport, oidcAddition)
		}
		if sanitizedExport && logCount != 0 {
			t.Fatalf("sanitizedExport=true: logs table was not cleared (count=%d)", logCount)
		}
	}
}

// TestCopyDataToTempExcludingDBUsesStrictAllowlistAndSkipsSymlinks verifies review-2026-11-30 P2-5.
func TestCopyDataToTempExcludingDBUsesStrictAllowlistAndSkipsSymlinks(t *testing.T) {
	origWD, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	root := t.TempDir()
	if err := os.Chdir(root); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chdir(origWD) })

	// Seed ./data with allowed and disallowed files + symlinks.
	mustWrite := func(rel, content string) {
		full := filepath.Join("data", rel)
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	mustWrite("favicon.ico", "ico")
	mustWrite("theme/dark/wait-theme.json", `{"name":"Dark","short":"dark"}`)
	mustWrite("cloudflared", "binary")
	mustWrite("backup.zip", "old-backup")
	mustWrite(".wait-secrets.key", "secret-key")
	mustWrite(initialAdminCredentialsFile, "admin-pass")
	mustWrite("random.txt", "disallowed")

	outsideSecret := filepath.Join(root, "outside.txt")
	if err := os.WriteFile(outsideSecret, []byte("secret"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outsideSecret, filepath.Join("data", "theme", "dark", "leak.txt")); err != nil {
		t.Fatal(err)
	}

	dest := t.TempDir()
	if err := copyDataToTempExcludingDB(dest); err != nil {
		t.Fatalf("copyDataToTempExcludingDB failed: %v", err)
	}

	for _, allowed := range []string{"favicon.ico", filepath.Join("theme", "dark", "wait-theme.json")} {
		if _, err := os.Stat(filepath.Join(dest, allowed)); err != nil {
			t.Fatalf("expected allowlisted file %s to be copied: %v", allowed, err)
		}
	}
	for _, blocked := range []string{"cloudflared", "backup.zip", ".wait-secrets.key", initialAdminCredentialsFile, "random.txt", filepath.Join("theme", "dark", "leak.txt")} {
		if _, err := os.Lstat(filepath.Join(dest, blocked)); !os.IsNotExist(err) {
			t.Fatalf("expected disallowed/symlink file %s to be skipped, lstat err=%v", blocked, err)
		}
	}
}

// review-2026-12-10 M-M7 (Option 2A): users.two_factor is ALWAYS cleared in both
// recoverable backups and sanitized exports; sanitized exports also clear
// clipboards, tasks, and task_results.
func TestBackupOption2AClears2FAAlwaysAndSanitizedClearsOperationalTables(t *testing.T) {
	for _, sanitizedExport := range []bool{false, true} {
		path := createBackupSanitizerFixture(t)
		seed, err := sql.Open("sqlite3", path)
		if err != nil {
			t.Fatal(err)
		}
		for _, stmt := range []string{
			`CREATE TABLE clipboards (id INTEGER PRIMARY KEY, name TEXT, text TEXT)`,
			`CREATE TABLE tasks (task_id TEXT PRIMARY KEY, command TEXT)`,
			`CREATE TABLE task_results (task_id TEXT, client TEXT, result TEXT)`,
			`INSERT INTO clipboards (id, name, text) VALUES (1, 'deploy', 'secret-cmd')`,
			`INSERT INTO tasks (task_id, command) VALUES ('t1', 'echo secret')`,
			`INSERT INTO task_results (task_id, client, result) VALUES ('t1', 'client-1', 'secret-output')`,
		} {
			if _, err := seed.Exec(stmt); err != nil {
				seed.Close()
				t.Fatal(err)
			}
		}
		seed.Close()

		if err := sanitizeBackupDatabase(path, sanitizedExport); err != nil {
			t.Fatalf("sanitizeBackupDatabase(%v): %v", sanitizedExport, err)
		}

		db, err := sql.Open("sqlite3", path)
		if err != nil {
			t.Fatal(err)
		}
		var twoFactor string
		if err := db.QueryRow(`SELECT two_factor FROM users WHERE uuid = 'user-1'`).Scan(&twoFactor); err != nil {
			db.Close()
			t.Fatal(err)
		}
		if twoFactor != "" {
			db.Close()
			t.Fatalf("sanitizedExport=%v: expected users.two_factor cleared (Option 2A), got %q", sanitizedExport, twoFactor)
		}
		for _, table := range []string{"clipboards", "tasks", "task_results"} {
			var count int
			if err := db.QueryRow("SELECT COUNT(*) FROM " + table).Scan(&count); err != nil {
				db.Close()
				t.Fatal(err)
			}
			if sanitizedExport && count != 0 {
				db.Close()
				t.Fatalf("sanitizedExport=true: expected %s cleared, got %d rows", table, count)
			}
			if !sanitizedExport && count != 1 {
				db.Close()
				t.Fatalf("sanitizedExport=false: expected %s preserved, got %d rows", table, count)
			}
		}
		db.Close()
	}
}

// review-2026-12-10 M-M7: global single-flight lock returns 429 when a backup is
// already running, and buildBackupZipFile produces a valid 0o600 archive with markup.
func TestDownloadBackupSingleFlightLockAndZipBuilder(t *testing.T) {
	gin.SetMode(gin.TestMode)
	downloadBackupMu.Lock()
	defer downloadBackupMu.Unlock()

	rec := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)
	c.Request = httptest.NewRequest(http.MethodGet, "/api/admin/download/backup", nil)
	c.Request.RemoteAddr = "198.51.100.44:12345"

	DownloadBackup(c)
	if rec.Code != http.StatusTooManyRequests {
		t.Fatalf("expected 429 when backup lock is held, got %d (body=%s)", rec.Code, rec.Body.String())
	}

	staging := t.TempDir()
	if err := os.WriteFile(filepath.Join(staging, "wait.db"), []byte("sqlite-bytes"), 0o600); err != nil {
		t.Fatal(err)
	}
	zipPath := filepath.Join(t.TempDir(), "backup.zip")
	if err := buildBackupZipFile(staging, zipPath); err != nil {
		t.Fatalf("buildBackupZipFile failed: %v", err)
	}
	info, err := os.Stat(zipPath)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm()&0o077 != 0 {
		t.Fatalf("expected 0o600 zip permissions, got %o", info.Mode().Perm())
	}
	zr, err := zip.OpenReader(zipPath)
	if err != nil {
		t.Fatalf("open generated zip: %v", err)
	}
	defer zr.Close()
	names := make(map[string]bool)
	for _, f := range zr.File {
		names[f.Name] = true
	}
	if !names["wait.db"] || !names["wait-backup-markup"] {
		t.Fatalf("expected wait.db and wait-backup-markup in zip, got %v", names)
	}
}
