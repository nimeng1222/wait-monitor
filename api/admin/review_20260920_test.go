package admin

import (
	"bytes"
	"database/sql"
	"os"
	"strings"
	"testing"
)

func TestReviewSanitizedExportRemovesRegistrationKey(t *testing.T) {
	path := createBackupSanitizerFixture(t)
	db, err := sql.Open("sqlite3", path)
	if err != nil {
		t.Fatal(err)
	}
	_, err = db.Exec(`INSERT INTO configs (key,value) VALUES ('auto_discovery_key','"review-fixture-registration-key"')`)
	db.Close()
	if err != nil {
		t.Fatal(err)
	}
	if err := sanitizeBackupDatabase(path, true); err != nil {
		t.Fatal(err)
	}
	db, err = sql.Open("sqlite3", path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	var value string
	if err := db.QueryRow(`SELECT value FROM configs WHERE key='auto_discovery_key'`).Scan(&value); err != nil {
		t.Fatal(err)
	}
	if value != `""` && value != "" {
		t.Errorf("registration credential survived sanitized export: %q", value)
	}
}

func TestReviewSanitizedExportRemovesSecretBytes(t *testing.T) {
	path := createBackupSanitizerFixture(t)
	db, err := sql.Open("sqlite3", path)
	if err != nil {
		t.Fatal(err)
	}
	var secureDelete int
	if err := db.QueryRow("PRAGMA secure_delete").Scan(&secureDelete); err != nil {
		t.Fatal(err)
	}
	t.Logf("default secure_delete=%d", secureDelete)
	marker := "REVIEW_ONLY_FAKE_SECRET_MARKER_"
	_, err = db.Exec(`UPDATE oidc_providers SET addition=?`, `{"client_secret":"`+strings.Repeat(marker, 500)+`"}`)
	db.Close()
	if err != nil {
		t.Fatal(err)
	}
	if err := sanitizeBackupDatabase(path, true); err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(raw, []byte(marker)) {
		t.Errorf("removed OIDC secret remains recoverable in SQLite file bytes")
	}
}

func TestSanitizedExportFailsClosedOnRedactionError(t *testing.T) {
	path := createBackupSanitizerFixture(t)
	db, err := sql.Open("sqlite3", path)
	if err != nil {
		t.Fatal(err)
	}
	_, err = db.Exec(`CREATE TRIGGER deny_redaction BEFORE UPDATE ON users BEGIN SELECT RAISE(ABORT, 'fixture failure'); END`)
	db.Close()
	if err != nil {
		t.Fatal(err)
	}
	if err := sanitizeBackupDatabase(path, true); err == nil {
		t.Fatal("failed redaction must abort export")
	}
}
