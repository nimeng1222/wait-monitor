package dbcore

import (
	"archive/zip"
	"database/sql"
	"io"
	"os"
	"path/filepath"
	"testing"
)

func TestReviewLargeValidBackupRestorable(t *testing.T) {
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "wait.db")
	db, err := sql.Open("sqlite3", dbPath)
	if err != nil {
		t.Fatal(err)
	}
	for _, stmt := range []string{`CREATE TABLE users (uuid TEXT PRIMARY KEY)`, `CREATE TABLE configs (key TEXT PRIMARY KEY,value TEXT)`, `CREATE TABLE clients (uuid TEXT PRIMARY KEY)`, `CREATE TABLE fixture_padding (data BLOB)`, `INSERT INTO fixture_padding VALUES (zeroblob(105906176))`} {
		if _, err := db.Exec(stmt); err != nil {
			t.Fatal(err)
		}
	}
	db.Close()
	if err := validateBackupSQLite(dbPath); err != nil {
		t.Fatalf("fixture must be valid SQLite: %v", err)
	}
	archive := filepath.Join(dir, "backup.zip")
	out, err := os.Create(archive)
	if err != nil {
		t.Fatal(err)
	}
	z := zip.NewWriter(out)
	marker, _ := z.Create("wait-backup-markup")
	marker.Write([]byte("wait"))
	entry, _ := z.Create("wait.db")
	src, _ := os.Open(dbPath)
	_, err = io.Copy(entry, src)
	src.Close()
	if err != nil {
		t.Fatal(err)
	}
	z.Close()
	out.Close()
	info, _ := os.Stat(archive)
	dbInfo, _ := os.Stat(dbPath)
	t.Logf("valid database bytes=%d compressed backup bytes=%d", dbInfo.Size(), info.Size())
	if err := ValidateBackupArchive(archive); err != nil {
		t.Fatal(err)
	}
	if err := unzipToDir(archive, filepath.Join(dir, "restored")); err != nil {
		t.Errorf("accepted backup cannot be restored: %v", err)
	}
}
