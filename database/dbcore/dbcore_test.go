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

// review-2026-12-10: verify file-backed SQLite sets 0700 parent dir, 0600 db files,
// tunes PRAGMAs, opens a distinct read-only pool, and drops legacy redundant indexes.
func TestFileBackedSQLiteWALReadWriteSplitPermissionsAndIndexes(t *testing.T) {
	oldType := flags.DatabaseType
	oldFile := flags.DatabaseFile
	t.Cleanup(func() {
		ResetDBForTest()
		flags.DatabaseType = oldType
		flags.DatabaseFile = oldFile
	})

	ResetDBForTest()
	subDir := filepath.Join(t.TempDir(), "dbdata")
	if err := os.MkdirAll(subDir, 0o755); err != nil {
		t.Fatalf("mkdir dbdata: %v", err)
	}
	dbPath := filepath.Join(subDir, "wait.db")
	flags.DatabaseType = "sqlite"
	flags.DatabaseFile = dbPath

	// Pre-seed legacy redundant indexes before startup migration to verify DROP INDEX IF EXISTS.
	preDB, err := sql.Open("sqlite3", dbPath)
	if err != nil {
		t.Fatalf("open pre-seed db: %v", err)
	}
	preStmts := []string{
		`CREATE TABLE records (client TEXT, time TEXT)`,
		`CREATE INDEX idx_records_client ON records (client)`,
		`CREATE TABLE records_long_term (client TEXT, time TEXT)`,
		`CREATE INDEX idx_records_long_term_client ON records_long_term (client)`,
		`CREATE INDEX idx_records_long_term_client_time ON records_long_term (client, time)`,
		`CREATE TABLE ping_records (client TEXT, task_id INTEGER, time TEXT, value INTEGER)`,
		`CREATE INDEX idx_ping_records_client ON ping_records (client)`,
		`CREATE INDEX idx_ping_records_task_id ON ping_records (task_id)`,
		`CREATE TABLE synthetic_results (id INTEGER PRIMARY KEY, check_id INTEGER, checked_at TEXT, success INTEGER, status TEXT)`,
		`CREATE INDEX idx_synthetic_results_check_id ON synthetic_results (check_id)`,
		`CREATE INDEX idx_synthetic_results_success ON synthetic_results (success)`,
		`CREATE INDEX idx_synthetic_results_status ON synthetic_results (status)`,
	}
	for _, stmt := range preStmts {
		if _, err := preDB.Exec(stmt); err != nil {
			preDB.Close()
			t.Fatalf("pre-seed stmt %q: %v", stmt, err)
		}
	}
	if err := preDB.Close(); err != nil {
		t.Fatalf("close pre-seed db: %v", err)
	}

	writer := GetDBInstance()
	if writer == nil {
		t.Fatal("expected non-nil writer DB")
	}
	reader := GetReadDB()
	if reader == nil {
		t.Fatal("expected non-nil read DB")
	}
	if reader == writer {
		t.Fatal("expected file-backed GetReadDB() to return a distinct read-only pool")
	}

	// Verify directory 0o700 and file 0o600 permissions.
	dirInfo, err := os.Stat(subDir)
	if err != nil {
		t.Fatalf("stat db dir: %v", err)
	}
	if perms := dirInfo.Mode().Perm(); perms != 0o700 {
		t.Fatalf("expected db parent dir perms 0700, got %#o", perms)
	}
	for _, candidate := range []string{dbPath, dbPath + "-wal", dbPath + "-shm"} {
		info, statErr := os.Stat(candidate)
		if errors.Is(statErr, os.ErrNotExist) && candidate != dbPath {
			continue
		}
		if statErr != nil {
			t.Fatalf("stat %s: %v", candidate, statErr)
		}
		if perms := info.Mode().Perm(); perms != 0o600 {
			t.Fatalf("expected %s perms 0600, got %#o", candidate, perms)
		}
	}

	// Verify writer PRAGMAs.
	var cacheSize int
	if err := writer.Raw("PRAGMA cache_size;").Scan(&cacheSize).Error; err != nil {
		t.Fatalf("pragma cache_size: %v", err)
	}
	if cacheSize != -16000 {
		t.Fatalf("writer cache_size = %d, want -16000", cacheSize)
	}
	var tempStore int
	if err := writer.Raw("PRAGMA temp_store;").Scan(&tempStore).Error; err != nil {
		t.Fatalf("pragma temp_store: %v", err)
	}
	if tempStore != 2 { // 2 == MEMORY
		t.Fatalf("writer temp_store = %d, want 2 (MEMORY)", tempStore)
	}

	// Verify read pool rejects writes (query_only + mode=ro) while reading writer commits.
	if err := writer.Create(&models.User{UUID: "u-rw-test", Username: "rwtest", Passwd: "x"}).Error; err != nil {
		t.Fatalf("writer insert failed: %v", err)
	}
	var readUser models.User
	if err := reader.Where("uuid = ?", "u-rw-test").First(&readUser).Error; err != nil {
		t.Fatalf("reader select failed: %v", err)
	}
	if readUser.Username != "rwtest" {
		t.Fatalf("reader got username %q, want rwtest", readUser.Username)
	}
	if err := reader.Create(&models.User{UUID: "u-ro-fail", Username: "rofail", Passwd: "x"}).Error; err == nil {
		t.Fatal("expected read-only pool to reject INSERT")
	}

	// Verify RunOptimize runs cleanly.
	RunOptimize()

	// Verify legacy redundant indexes were dropped and no duplicate non-unique records_long_term (client,time) index remains.
	var existingIndexes []string
	if err := writer.Raw(`SELECT name FROM sqlite_master WHERE type = 'index' AND name NOT LIKE 'sqlite_autoindex_%'`).Scan(&existingIndexes).Error; err != nil {
		t.Fatalf("list sqlite indexes: %v", err)
	}
	idxSet := make(map[string]bool, len(existingIndexes))
	for _, name := range existingIndexes {
		idxSet[name] = true
	}
	for _, dropped := range []string{
		"idx_records_client",
		"idx_records_long_term_client",
		"idx_records_long_term_client_time",
		"idx_ping_records_client",
		"idx_ping_records_task_id",
		"idx_synthetic_results_check_id",
		"idx_synthetic_results_success",
		"idx_synthetic_results_status",
	} {
		if idxSet[dropped] {
			t.Fatalf("expected redundant index %q to be dropped; indexes=%v", dropped, existingIndexes)
		}
	}

	// Check records_long_term indexes explicitly: only one composite (client,time) index (the unique one).
	type indexListRow struct {
		Seq     int
		Name    string
		Unique  int
		Origin  string
		Partial int
	}
	var ltIndexes []indexListRow
	if err := writer.Raw(`PRAGMA index_list('records_long_term')`).Scan(&ltIndexes).Error; err != nil {
		t.Fatalf("pragma index_list records_long_term: %v", err)
	}
	nonUniqueClientTime := 0
	uniqueClientTime := 0
	for _, row := range ltIndexes {
		var cols []struct {
			Name string
		}
		_ = writer.Raw(`PRAGMA index_info('` + row.Name + `')`).Scan(&cols)
		if len(cols) == 2 && cols[0].Name == "client" && cols[1].Name == "time" {
			if row.Unique == 1 {
				uniqueClientTime++
			} else {
				nonUniqueClientTime++
			}
		}
	}
	if uniqueClientTime != 1 || nonUniqueClientTime != 0 {
		t.Fatalf("records_long_term (client,time) indexes: unique=%d non_unique=%d list=%+v", uniqueClientTime, nonUniqueClientTime, ltIndexes)
	}

	// Verify required new indexes exist on sessions, tasks, task_results.
	hasColIndex := func(table, col string) bool {
		var list []indexListRow
		_ = writer.Raw(`PRAGMA index_list('` + table + `')`).Scan(&list)
		for _, row := range list {
			var cols []struct {
				Name string
			}
			_ = writer.Raw(`PRAGMA index_info('` + row.Name + `')`).Scan(&cols)
			if len(cols) >= 1 && cols[0].Name == col {
				return true
			}
		}
		return false
	}
	for _, req := range [][2]string{
		{"sessions", "uuid"},
		{"sessions", "expires"},
		{"tasks", "created_at"},
		{"task_results", "created_at"},
	} {
		if !hasColIndex(req[0], req[1]) {
			t.Fatalf("expected index on %s(%s)", req[0], req[1])
		}
	}
}

func TestGetReadDBFallsBackForInMemoryAndOverride(t *testing.T) {
	memDB, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{})
	if err != nil {
		t.Fatalf("open memory db: %v", err)
	}
	restore := OverrideDBForTest(memDB)
	defer restore()

	if got := GetReadDB(); got != memDB {
		t.Fatalf("expected GetReadDB() to fall back to overridden DB, got %p want %p", got, memDB)
	}
}

// review-2026-12-10: verify zipDirectoryExcluding skips symlinks, excludes sensitive
// host files (.wait-secrets.key, initial-admin-credentials.json), and writes 0o600 zip.
func TestZipDirectoryExcludingSkipsSymlinksSecretsAndSets0600(t *testing.T) {
	root := t.TempDir()
	srcDir := filepath.Join(root, "data")
	if err := os.MkdirAll(srcDir, 0o700); err != nil {
		t.Fatalf("mkdir src: %v", err)
	}
	outsideFile := filepath.Join(root, "outside.txt")
	if err := os.WriteFile(outsideFile, []byte("top-secret-outside"), 0o600); err != nil {
		t.Fatalf("write outside: %v", err)
	}
	if err := os.WriteFile(filepath.Join(srcDir, "keep.txt"), []byte("keep-me"), 0o600); err != nil {
		t.Fatalf("write keep: %v", err)
	}
	if err := os.WriteFile(filepath.Join(srcDir, secretKeyFileName), []byte("secret-key-bytes"), 0o600); err != nil {
		t.Fatalf("write secret key: %v", err)
	}
	if err := os.WriteFile(filepath.Join(srcDir, initialAdminCredsFileName), []byte(`{"password":"admin"}`), 0o600); err != nil {
		t.Fatalf("write initial creds: %v", err)
	}
	if err := os.Symlink(outsideFile, filepath.Join(srcDir, "evil-link.txt")); err != nil {
		t.Fatalf("create symlink: %v", err)
	}

	dstZip := filepath.Join(root, "out.zip")
	if err := zipDirectoryExcluding(srcDir, dstZip, nil); err != nil {
		t.Fatalf("zipDirectoryExcluding failed: %v", err)
	}

	info, err := os.Stat(dstZip)
	if err != nil {
		t.Fatalf("stat dstZip: %v", err)
	}
	if perms := info.Mode().Perm(); perms != 0o600 {
		t.Fatalf("expected dstZip perms 0600, got %#o", perms)
	}

	zr, err := zip.OpenReader(dstZip)
	if err != nil {
		t.Fatalf("open dstZip: %v", err)
	}
	defer zr.Close()

	entries := make(map[string]bool, len(zr.File))
	for _, f := range zr.File {
		entries[f.Name] = true
	}
	if !entries["keep.txt"] {
		t.Fatalf("expected keep.txt in zip, got %v", entries)
	}
	for _, forbidden := range []string{"evil-link.txt", secretKeyFileName, initialAdminCredsFileName} {
		if entries[forbidden] {
			t.Fatalf("forbidden entry %q found in zip: %v", forbidden, entries)
		}
	}
}
