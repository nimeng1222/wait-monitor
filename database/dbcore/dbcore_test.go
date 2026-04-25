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
		"1.txt": "a",
		"2.txt": "b",
		"3.txt": "c",
	})

	err := unzipToDirWithLimits(zipPath, t.TempDir(), 2, 1024, 4096)
	if err == nil || !strings.Contains(err.Error(), "too many entries") {
		t.Fatalf("expected too many entries error, got %v", err)
	}
}

func TestUnzipToDirWithLimitsRejectsOversizedFile(t *testing.T) {
	zipPath := writeZipFixture(t, map[string]string{
		"big.txt": strings.Repeat("a", 16),
	})

	err := unzipToDirWithLimits(zipPath, t.TempDir(), 10, 8, 64)
	if err == nil || !strings.Contains(err.Error(), "exceeds max size") {
		t.Fatalf("expected oversized file error, got %v", err)
	}
}

func TestUnzipToDirWithLimitsRejectsOversizedTotal(t *testing.T) {
	zipPath := writeZipFixture(t, map[string]string{
		"1.txt": "12345678",
		"2.txt": "ABCDEFGH",
	})

	err := unzipToDirWithLimits(zipPath, t.TempDir(), 10, 16, 12)
	if err == nil || !strings.Contains(err.Error(), "total decompressed size") {
		t.Fatalf("expected total size error, got %v", err)
	}
}

func TestUnzipToDirWithLimitsCreatesOwnerOnlyPermissions(t *testing.T) {
	zipPath := writeZipFixture(t, map[string]string{
		"nested/file.txt": "payload",
	})
	dstDir := filepath.Join(t.TempDir(), "restore")

	if err := unzipToDirWithLimits(zipPath, dstDir, 10, 1024, 4096); err != nil {
		t.Fatalf("expected unzip success, got %v", err)
	}

	dirInfo, err := os.Stat(filepath.Join(dstDir, "nested"))
	if err != nil {
		t.Fatalf("expected extracted directory to exist, got %v", err)
	}
	if perms := dirInfo.Mode().Perm(); perms != 0o700 {
		t.Fatalf("expected extracted directory permissions 0700, got %#o", perms)
	}

	fileInfo, err := os.Stat(filepath.Join(dstDir, "nested", "file.txt"))
	if err != nil {
		t.Fatalf("expected extracted file to exist, got %v", err)
	}
	if perms := fileInfo.Mode().Perm(); perms != 0o600 {
		t.Fatalf("expected extracted file permissions 0600, got %#o", perms)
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
