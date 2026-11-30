package dbcore

import (
	"archive/zip"
	"database/sql"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/wait/wait/cmd/flags"
	"github.com/wait/wait/database/models"
	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
)

func TestRecordsCompositeIndexExistsAfterAutoMigrate(t *testing.T) {
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{})
	if err != nil {
		t.Fatalf("failed to open sqlite db: %v", err)
	}

	if err := db.AutoMigrate(&models.Record{}); err != nil {
		t.Fatalf("failed to auto-migrate records table: %v", err)
	}

	indexes, err := db.Migrator().GetIndexes(&models.Record{})
	if err != nil {
		t.Fatalf("failed to read record indexes: %v", err)
	}

	hasComposite := false
	for _, index := range indexes {
		cols := index.Columns()
		if len(cols) == 2 && cols[0] == "client" && cols[1] == "time" {
			hasComposite = true
			break
		}
	}
	if !hasComposite {
		t.Fatal("expected a composite (client,time) index on records table")
	}
}

func writeZipFixture(t *testing.T, entries map[string]string) string {
	t.Helper()

	zipPath := filepath.Join(t.TempDir(), "fixture.zip")
	file, err := os.Create(zipPath)
	if err != nil {
		t.Fatalf("failed to create zip: %v", err)
	}
	defer file.Close()

	zw := zip.NewWriter(file)
	for name, content := range entries {
		w, err := zw.Create(name)
		if err != nil {
			t.Fatalf("failed to add zip entry %q: %v", name, err)
		}
		if _, err := w.Write([]byte(content)); err != nil {
			t.Fatalf("failed to write zip entry %q: %v", name, err)
		}
	}
	if err := zw.Close(); err != nil {
		t.Fatalf("failed to finalize zip: %v", err)
	}

	return zipPath
}

func TestUnzipToDirWithLimitsRejectsTooManyEntries(t *testing.T) {
	zipPath := writeZipFixture(t, map[string]string{
		"theme/demo/1.txt": "a",
		"theme/demo/2.txt": "b",
		"theme/demo/3.txt": "c",
	})

	err := unzipToDirWithLimits(zipPath, t.TempDir(), 2, 1024, 4096)
	if err == nil || !strings.Contains(err.Error(), "too many entries") {
		t.Fatalf("expected too many entries error, got %v", err)
	}
}

func TestUnzipToDirWithLimitsRejectsOversizedFile(t *testing.T) {
	zipPath := writeZipFixture(t, map[string]string{
		"theme/demo/big.txt": strings.Repeat("a", 16),
	})

	err := unzipToDirWithLimits(zipPath, t.TempDir(), 10, 8, 64)
	if err == nil || !strings.Contains(err.Error(), "exceeds max size") {
		t.Fatalf("expected oversized file error, got %v", err)
	}
}

func TestUnzipToDirWithLimitsRejectsOversizedTotal(t *testing.T) {
	zipPath := writeZipFixture(t, map[string]string{
		"theme/demo/1.txt": "12345678",
		"theme/demo/2.txt": "ABCDEFGH",
	})

	err := unzipToDirWithLimits(zipPath, t.TempDir(), 10, 16, 12)
	if err == nil || !strings.Contains(err.Error(), "total decompressed size") {
		t.Fatalf("expected total size error, got %v", err)
	}
}

func TestUnzipToDirWithLimitsCreatesOwnerOnlyPermissions(t *testing.T) {
	zipPath := writeZipFixture(t, map[string]string{
		"theme/nested/file.txt": "payload",
	})
	dstDir := filepath.Join(t.TempDir(), "restore")

	if err := unzipToDirWithLimits(zipPath, dstDir, 10, 1024, 4096); err != nil {
		t.Fatalf("expected unzip success, got %v", err)
	}

	dirInfo, err := os.Stat(filepath.Join(dstDir, "theme", "nested"))
	if err != nil {
		t.Fatalf("expected extracted directory to exist, got %v", err)
	}
	if perms := dirInfo.Mode().Perm(); perms != 0o700 {
		t.Fatalf("expected extracted directory permissions 0700, got %#o", perms)
	}

	fileInfo, err := os.Stat(filepath.Join(dstDir, "theme", "nested", "file.txt"))
	if err != nil {
		t.Fatalf("expected extracted file to exist, got %v", err)
	}
	if perms := fileInfo.Mode().Perm(); perms != 0o600 {
		t.Fatalf("expected extracted file permissions 0600, got %#o", perms)
	}
}

// TestBackupRestoreRejectsDisallowedPaths verifies review-2026-11-30 P1-3:
// backup validation and extraction enforce a strict ./data/ allowlist so
// archives cannot drop cloudflared binaries, .wait-secrets.key, or arbitrary files.
func TestBackupRestoreRejectsDisallowedPaths(t *testing.T) {
	disallowed := []string{
		"cloudflared",
		"cloudflared.tgz",
		"cloudflared.exe",
		".wait-secrets.key",
		"initial-admin-credentials.json",
		"backup.zip",
		"evil.sh",
		"theme/bad name/index.html",
		"theme/../cloudflared",
		"theme/plainfile",
	}
	for _, entry := range disallowed {
		t.Run(entry, func(t *testing.T) {
			zipPath := writeZipFixture(t, map[string]string{
				backupMarkupFileName:   "markup",
				backupDatabaseFileName: "db",
				entry:                  "payload",
			})
			if err := ValidateBackupArchive(zipPath); err == nil {
				t.Fatalf("ValidateBackupArchive accepted disallowed path %q", entry)
			}
			if err := unzipToDirWithLimits(zipPath, t.TempDir(), 10, 1024, 4096); err == nil {
				t.Fatalf("unzipToDirWithLimits accepted disallowed path %q", entry)
			}
		})
	}

	// Valid allowlisted entries must continue to pass.
	validZip := writeZipFixture(t, map[string]string{
		backupMarkupFileName:          "markup",
		backupDatabaseFileName:        "db",
		backupFaviconFileName:         "ico",
		"theme/my-theme_1.0/index.js": "ok",
	})
	if err := ValidateBackupArchive(validZip); err != nil {
		t.Fatalf("ValidateBackupArchive rejected allowlisted archive: %v", err)
	}
	if err := unzipToDirWithLimits(validZip, t.TempDir(), 10, 1024, 4096); err != nil {
		t.Fatalf("unzipToDirWithLimits rejected allowlisted archive: %v", err)
	}
}

// TestStageBackupRestorePreservesSecretKeyFile verifies review-2026-11-30 P1-3:
// restoring a backup preserves the existing ./data/.wait-secrets.key.
func TestStageBackupRestorePreservesSecretKeyFile(t *testing.T) {
	root := t.TempDir()
	dataDir := filepath.Join(root, "data")
	backupDir := filepath.Join(root, "backup")
	if err := os.MkdirAll(dataDir, 0o700); err != nil {
		t.Fatalf("create data dir: %v", err)
	}
	wantKey := []byte("0123456789abcdef0123456789abcdef")
	if err := os.WriteFile(filepath.Join(dataDir, secretKeyFileName), wantKey, 0o600); err != nil {
		t.Fatalf("write secret key: %v", err)
	}
	validDB, err := os.ReadFile(createBackupSQLiteFixture(t, true))
	if err != nil {
		t.Fatalf("read sqlite fixture: %v", err)
	}
	archive := writeZipFixture(t, map[string]string{
		backupMarkupFileName:   "markup",
		backupDatabaseFileName: string(validDB),
	})
	backupZipPath := filepath.Join(dataDir, "backup.zip")
	if err := os.Rename(archive, backupZipPath); err != nil {
		t.Fatalf("move archive fixture: %v", err)
	}

	pending, err := stageBackupRestore(backupZipPath, dataDir, backupDir)
	if err != nil {
		t.Fatalf("stage restore: %v", err)
	}
	defer pending.commit()

	gotKey, err := os.ReadFile(filepath.Join(dataDir, secretKeyFileName))
	if err != nil {
		t.Fatalf("preserved secret key missing after restore: %v", err)
	}
	if string(gotKey) != string(wantKey) {
		t.Fatalf("preserved secret key mismatch: got %q want %q", gotKey, wantKey)
	}
}

func TestValidateBackupArchiveRequiresBothRootFiles(t *testing.T) {
	tests := []struct {
		name    string
		entries map[string]string
		wantErr error
	}{
		{
			name: "missing markup",
			entries: map[string]string{
				backupDatabaseFileName: "db",
			},
			wantErr: ErrBackupArchiveMissingMarkup,
		},
		{
			name: "missing db",
			entries: map[string]string{
				backupMarkupFileName: "markup",
			},
			wantErr: ErrBackupArchiveMissingDB,
		},
		{
			name: "nested files do not count",
			entries: map[string]string{
				"subdir/" + backupMarkupFileName:   "markup",
				"subdir/" + backupDatabaseFileName: "db",
			},
			wantErr: ErrBackupArchiveMissingMarkup,
		},
		{
			name: "valid root files",
			entries: map[string]string{
				backupMarkupFileName:   "markup",
				backupDatabaseFileName: "db",
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			zipPath := writeZipFixture(t, tt.entries)
			err := ValidateBackupArchive(zipPath)
			if tt.wantErr == nil {
				if err != nil {
					t.Fatalf("expected valid backup archive, got %v", err)
				}
				return
			}
			if !errors.Is(err, tt.wantErr) {
				t.Fatalf("expected error %v, got %v", tt.wantErr, err)
			}
		})
	}
}

func createBackupSQLiteFixture(t *testing.T, includeClientTable bool) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "wait.db")
	db, err := sql.Open("sqlite3", path)
	if err != nil {
		t.Fatalf("open sqlite fixture: %v", err)
	}
	statements := []string{
		`CREATE TABLE users (uuid TEXT PRIMARY KEY)`,
		`CREATE TABLE configs (key TEXT PRIMARY KEY, value TEXT)`,
	}
	if includeClientTable {
		statements = append(statements, `CREATE TABLE clients (uuid TEXT PRIMARY KEY, token TEXT)`)
	}
	for _, statement := range statements {
		if _, err := db.Exec(statement); err != nil {
			db.Close()
			t.Fatalf("create sqlite fixture schema: %v", err)
		}
	}
	if err := db.Close(); err != nil {
		t.Fatalf("close sqlite fixture: %v", err)
	}
	return path
}

func TestValidateBackupSQLiteChecksIntegrityAndSchema(t *testing.T) {
	validPath := createBackupSQLiteFixture(t, true)
	if err := validateBackupSQLite(validPath); err != nil {
		t.Fatalf("valid backup rejected: %v", err)
	}

	missingSchemaPath := createBackupSQLiteFixture(t, false)
	if err := validateBackupSQLite(missingSchemaPath); err == nil || !strings.Contains(err.Error(), "expected wait schema") {
		t.Fatalf("missing schema error = %v", err)
	}

	corruptPath := filepath.Join(t.TempDir(), "corrupt.db")
	if err := os.WriteFile(corruptPath, []byte("not a sqlite database"), 0o600); err != nil {
		t.Fatalf("write corrupt fixture: %v", err)
	}
	if err := validateBackupSQLite(corruptPath); err == nil {
		t.Fatal("corrupt sqlite backup was accepted")
	}
}

func TestStageBackupRestorePreservesOldDataUntilCommit(t *testing.T) {
	root := t.TempDir()
	dataDir := filepath.Join(root, "data")
	backupDir := filepath.Join(root, "backup")
	if err := os.MkdirAll(dataDir, 0o700); err != nil {
		t.Fatalf("create data dir: %v", err)
	}
	if err := os.WriteFile(filepath.Join(dataDir, "original.txt"), []byte("original"), 0o600); err != nil {
		t.Fatalf("write original data: %v", err)
	}
	validDB, err := os.ReadFile(createBackupSQLiteFixture(t, true))
	if err != nil {
		t.Fatalf("read sqlite fixture: %v", err)
	}
	archive := writeZipFixture(t, map[string]string{
		backupMarkupFileName:   "markup",
		backupDatabaseFileName: string(validDB),
	})
	backupZipPath := filepath.Join(dataDir, "backup.zip")
	if err := os.Rename(archive, backupZipPath); err != nil {
		t.Fatalf("move archive fixture: %v", err)
	}

	pending, err := stageBackupRestore(backupZipPath, dataDir, backupDir)
	if err != nil {
		t.Fatalf("stage restore: %v", err)
	}
	if _, err := os.Stat(filepath.Join(pending.oldDir, "original.txt")); err != nil {
		t.Fatalf("old data was not preserved: %v", err)
	}
	if err := validateBackupSQLite(filepath.Join(dataDir, backupDatabaseFileName)); err != nil {
		t.Fatalf("staged database is invalid: %v", err)
	}
	if err := pending.rollback(); err != nil {
		t.Fatalf("rollback: %v", err)
	}
	if content, err := os.ReadFile(filepath.Join(dataDir, "original.txt")); err != nil || string(content) != "original" {
		t.Fatalf("original data was not restored: content=%q err=%v", content, err)
	}
	entries, err := os.ReadDir(backupDir)
	if err != nil || len(entries) != 1 {
		t.Fatalf("safety backup was not retained: entries=%d err=%v", len(entries), err)
	}
}

func TestNormalizeTaskResultRowsRemovesDuplicatesBeforeUniqueIndex(t *testing.T) {
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{})
	if err != nil {
		t.Fatalf("failed to open sqlite db: %v", err)
	}

	if err := db.Exec(`
		CREATE TABLE task_results (
			task_id TEXT,
			client TEXT,
			result TEXT,
			exit_code INTEGER,
			finished_at TEXT,
			created_at TEXT
		)
	`).Error; err != nil {
		t.Fatalf("failed to create task_results table: %v", err)
	}

	if err := db.Exec(`
		INSERT INTO task_results (task_id, client, result, exit_code, finished_at, created_at) VALUES
		('task-1', 'client-1', '', NULL, NULL, '2026-04-20T10:00:00Z'),
		('task-1', 'client-1', 'completed', 0, '2026-04-20T10:05:00Z', '2026-04-20T10:00:00Z'),
		('task-2', 'client-2', 'ok', 0, '2026-04-20T11:00:00Z', '2026-04-20T11:00:00Z')
	`).Error; err != nil {
		t.Fatalf("failed to seed task_results table: %v", err)
	}

	if err := normalizeTaskResultRows(db); err != nil {
		t.Fatalf("expected duplicate normalization to succeed, got %v", err)
	}

	var duplicateCount int64
	if err := db.Raw(`
		SELECT COUNT(*) FROM (
			SELECT 1
			FROM task_results
			GROUP BY task_id, client
			HAVING COUNT(*) > 1
		) dup_pairs
	`).Scan(&duplicateCount).Error; err != nil {
		t.Fatalf("failed to count duplicate pairs: %v", err)
	}
	if duplicateCount != 0 {
		t.Fatalf("expected duplicate pairs to be removed, got %d", duplicateCount)
	}

	var kept struct {
		Result     string
		ExitCode   sql.NullInt64
		FinishedAt sql.NullString
	}
	if err := db.Raw(`
		SELECT result, exit_code, finished_at
		FROM task_results
		WHERE task_id = 'task-1' AND client = 'client-1'
	`).Scan(&kept).Error; err != nil {
		t.Fatalf("failed to read normalized task result row: %v", err)
	}
	if kept.Result != "completed" || !kept.ExitCode.Valid || kept.ExitCode.Int64 != 0 || !kept.FinishedAt.Valid {
		t.Fatalf("expected the completed task result row to be preserved, got %#v", kept)
	}

	if err := db.Exec(`CREATE UNIQUE INDEX idx_task_results_task_client ON task_results (task_id, client)`).Error; err != nil {
		t.Fatalf("expected unique index creation to succeed after normalization, got %v", err)
	}
}

func TestInitializeDatabaseRejectsUnsupportedType(t *testing.T) {
	oldType := flags.DatabaseType
	oldFile := flags.DatabaseFile
	oldInstance := instance
	oldInitErr := initErr
	t.Cleanup(func() {
		flags.DatabaseType = oldType
		flags.DatabaseFile = oldFile
		instance = oldInstance
		initErr = oldInitErr
	})

	flags.DatabaseType = "unsupported-db"
	flags.DatabaseFile = filepath.Join(t.TempDir(), "wait.db")
	instance = nil
	initErr = nil

	_, err := initializeDatabase()
	if err == nil || !strings.Contains(err.Error(), "unsupported database type") {
		t.Fatalf("expected unsupported database type error, got %v", err)
	}
}
