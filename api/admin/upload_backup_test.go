package admin

import (
	"archive/zip"
	"bytes"
	"database/sql"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	"github.com/gin-gonic/gin"
)

func isolateUploadBackupTest(t *testing.T) {
	t.Helper()

	prevDir, err := os.Getwd()
	if err != nil {
		t.Fatalf("failed to read working directory: %v", err)
	}

	tempDir := t.TempDir()
	if err := os.Chdir(tempDir); err != nil {
		t.Fatalf("failed to chdir to temp dir: %v", err)
	}

	originalRestart := scheduleBackupRestoreRestart
	scheduleBackupRestoreRestart = func() {}

	t.Cleanup(func() {
		scheduleBackupRestoreRestart = originalRestart
		if chdirErr := os.Chdir(prevDir); chdirErr != nil {
			t.Fatalf("failed to restore working directory: %v", chdirErr)
		}
	})
}

// createBackupZip creates a zip with the specified files.
func createBackupZip(t *testing.T, files map[string][]byte) *bytes.Buffer {
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	for name, data := range files {
		w, err := zw.Create(name)
		if err != nil {
			t.Fatalf("failed to create zip entry %q: %v", name, err)
		}
		if _, err := w.Write(data); err != nil {
			t.Fatalf("failed to write zip entry %q: %v", name, err)
		}
	}
	if err := zw.Close(); err != nil {
		t.Fatalf("failed to close zip: %v", err)
	}
	return &buf
}

// makeUploadRequest creates a multipart form request with a backup.zip field.
func makeUploadRequest(t *testing.T, zipBuf *bytes.Buffer) *http.Request {
	body := &bytes.Buffer{}
	writer := multipart.NewWriter(body)
	part, err := writer.CreateFormFile("backup", "backup.zip")
	if err != nil {
		t.Fatalf("failed to create form file: %v", err)
	}
	if _, err := io.Copy(part, bytes.NewReader(zipBuf.Bytes())); err != nil {
		t.Fatalf("failed to write zip to form: %v", err)
	}
	if err := writer.Close(); err != nil {
		t.Fatalf("failed to close multipart writer: %v", err)
	}
	req, err := http.NewRequest(http.MethodPost, "/api/admin/backup/upload", body)
	if err != nil {
		t.Fatalf("failed to create request: %v", err)
	}
	req.Header.Set("Content-Type", writer.FormDataContentType())
	return req
}

func TestUploadBackupRejectsMarkupOnly(t *testing.T) {
	gin.SetMode(gin.TestMode)
	isolateUploadBackupTest(t)

	zipBuf := createBackupZip(t, map[string][]byte{
		"wait-backup-markup": []byte("2026-04-20"),
	})

	router := gin.New()
	router.POST("/api/admin/backup/upload", UploadBackup)

	req := makeUploadRequest(t, zipBuf)
	w := httptest.NewRecorder()
	router.ServeHTTP(w, req)

	if w.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for markup-only zip, got %d: %s", w.Code, w.Body.String())
	}
	if !bytes.Contains(w.Body.Bytes(), []byte("missing wait.db")) {
		t.Fatalf("expected error about missing wait.db, got %s", w.Body.String())
	}
}

func TestUploadBackupRejectsDBOnly(t *testing.T) {
	gin.SetMode(gin.TestMode)
	isolateUploadBackupTest(t)

	zipBuf := createBackupZip(t, map[string][]byte{
		"wait.db": []byte("sqlite db content"),
	})

	router := gin.New()
	router.POST("/api/admin/backup/upload", UploadBackup)

	req := makeUploadRequest(t, zipBuf)
	w := httptest.NewRecorder()
	router.ServeHTTP(w, req)

	if w.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for db-only zip (no markup), got %d: %s", w.Code, w.Body.String())
	}
	if !bytes.Contains(w.Body.Bytes(), []byte("missing wait-backup-markup")) {
		t.Fatalf("expected error about missing wait-backup-markup, got %s", w.Body.String())
	}
}

func TestUploadBackupRejectsNeitherMarkupNorDB(t *testing.T) {
	gin.SetMode(gin.TestMode)
	isolateUploadBackupTest(t)

	zipBuf := createBackupZip(t, map[string][]byte{
		"README.txt": []byte("no valid backup files"),
	})

	router := gin.New()
	router.POST("/api/admin/backup/upload", UploadBackup)

	req := makeUploadRequest(t, zipBuf)
	w := httptest.NewRecorder()
	router.ServeHTTP(w, req)

	if w.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for invalid zip (no markup, no db), got %d: %s", w.Code, w.Body.String())
	}
}

func TestUploadBackupAcceptsBothMarkupAndDB(t *testing.T) {
	gin.SetMode(gin.TestMode)
	isolateUploadBackupTest(t)

	dbPath := filepath.Join(t.TempDir(), "wait.db")
	db, err := sql.Open("sqlite3", dbPath)
	if err != nil {
		t.Fatal(err)
	}
	for _, stmt := range []string{"CREATE TABLE users (id INTEGER)", "CREATE TABLE clients (id INTEGER)", "CREATE TABLE configs (id INTEGER)"} {
		if _, err := db.Exec(stmt); err != nil {
			t.Fatal(err)
		}
	}
	db.Close()
	dbBytes, err := os.ReadFile(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	zipBuf := createBackupZip(t, map[string][]byte{
		"wait-backup-markup": []byte("2026-04-20"),
		"wait.db":            dbBytes,
	})

	router := gin.New()
	router.POST("/api/admin/backup/upload", UploadBackup)

	req := makeUploadRequest(t, zipBuf)
	w := httptest.NewRecorder()
	router.ServeHTTP(w, req)

	if w.Code != http.StatusOK {
		t.Fatalf("expected 200 for valid zip with markup+db, got %d: %s", w.Code, w.Body.String())
	}

	dataInfo, err := os.Stat("./data")
	if err != nil {
		t.Fatalf("expected data directory to exist, got %v", err)
	}
	if perms := dataInfo.Mode().Perm(); perms != 0o700 {
		t.Fatalf("expected data directory permissions 0700, got %#o", perms)
	}

	backupInfo, err := os.Stat("./data/backup.zip")
	if err != nil {
		t.Fatalf("expected backup.zip to exist, got %v", err)
	}
	if perms := backupInfo.Mode().Perm(); perms != 0o600 {
		t.Fatalf("expected backup.zip permissions 0600, got %#o", perms)
	}
}

func TestUploadBackupRejectsNonZipFile(t *testing.T) {
	gin.SetMode(gin.TestMode)
	isolateUploadBackupTest(t)

	router := gin.New()
	router.POST("/api/admin/backup/upload", UploadBackup)

	body := &bytes.Buffer{}
	writer := multipart.NewWriter(body)
	part, err := writer.CreateFormFile("backup", "backup.txt")
	if err != nil {
		t.Fatalf("failed to create form file: %v", err)
	}
	part.Write([]byte("not a zip"))
	writer.Close()

	req, _ := http.NewRequest(http.MethodPost, "/api/admin/backup/upload", body)
	req.Header.Set("Content-Type", writer.FormDataContentType())
	w := httptest.NewRecorder()
	router.ServeHTTP(w, req)

	if w.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for non-zip file, got %d: %s", w.Code, w.Body.String())
	}
	if !bytes.Contains(w.Body.Bytes(), []byte("ZIP archive")) {
		t.Fatalf("expected error about ZIP format, got %s", w.Body.String())
	}
}

func TestUploadBackupRejectsCorruptDatabaseWithoutRestart(t *testing.T) {
	isolateUploadBackupTest(t)
	restarted := false
	scheduleBackupRestoreRestart = func() { restarted = true }
	archive := createBackupZip(t, map[string][]byte{"wait-backup-markup": []byte("fixture"), "wait.db": []byte("not SQLite")})
	router := gin.New()
	router.POST("/api/admin/backup/upload", UploadBackup)
	response := httptest.NewRecorder()
	router.ServeHTTP(response, makeUploadRequest(t, archive))
	if response.Code != http.StatusBadRequest || restarted {
		t.Fatalf("code=%d restarted=%v", response.Code, restarted)
	}
	if _, err := os.Stat("./data/backup.zip"); !os.IsNotExist(err) {
		t.Fatal("invalid backup was staged")
	}
}

func TestUploadBackupRejectsOversizedBody(t *testing.T) {
	gin.SetMode(gin.TestMode)
	isolateUploadBackupTest(t)

	router := gin.New()
	router.POST("/api/admin/backup/upload", UploadBackup)

	body := &bytes.Buffer{}
	writer := multipart.NewWriter(body)
	part, err := writer.CreateFormFile("backup", "backup.zip")
	if err != nil {
		t.Fatalf("failed to create form file: %v", err)
	}
	oversized := make([]byte, maxBackupUploadSize+1024)
	part.Write(oversized)
	writer.Close()

	req, _ := http.NewRequest(http.MethodPost, "/api/admin/backup/upload", body)
	req.Header.Set("Content-Type", writer.FormDataContentType())
	w := httptest.NewRecorder()
	router.ServeHTTP(w, req)

	if w.Code == http.StatusOK {
		t.Fatalf("expected non-200 for oversized upload, got %d", w.Code)
	}
}

func TestUploadBackupRejectsDeepPathMarkupOnly(t *testing.T) {
	// Files nested inside subdirectories should not be recognized as root-level backup files.
	gin.SetMode(gin.TestMode)
	isolateUploadBackupTest(t)

	zipBuf := createBackupZip(t, map[string][]byte{
		"subdir/wait-backup-markup": []byte("2026-04-20"),
		"subdir/wait.db":            []byte("sqlite db"),
	})

	router := gin.New()
	router.POST("/api/admin/backup/upload", UploadBackup)

	req := makeUploadRequest(t, zipBuf)
	w := httptest.NewRecorder()
	router.ServeHTTP(w, req)

	// Files under subdir are not root-level, so validation should fail on missing root markup.
	if w.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for deep-path files (not root-level), got %d: %s", w.Code, w.Body.String())
	}
}
