package admin

import (
	"archive/zip"
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/wait/wait/utils/httpguard"
)

func TestCreateUploadedThemeTempZipUsesUnique0600Files(t *testing.T) {
	path1, err := createUploadedThemeTempZip([]byte("first"))
	if err != nil {
		t.Fatalf("failed to create first temp zip: %v", err)
	}
	defer os.Remove(path1)

	path2, err := createUploadedThemeTempZip([]byte("second"))
	if err != nil {
		t.Fatalf("failed to create second temp zip: %v", err)
	}
	defer os.Remove(path2)

	if path1 == path2 {
		t.Fatalf("expected unique temp files, got %q", path1)
	}
	if !strings.HasSuffix(path1, ".zip") || !strings.HasSuffix(path2, ".zip") {
		t.Fatalf("expected temp files to keep .zip suffix, got %q and %q", path1, path2)
	}

	info, err := os.Stat(path1)
	if err != nil {
		t.Fatalf("failed to stat temp zip: %v", err)
	}
	if perms := info.Mode().Perm(); perms != 0o600 {
		t.Fatalf("expected 0600 temp file permissions, got %#o", perms)
	}

	content, err := os.ReadFile(path2)
	if err != nil {
		t.Fatalf("failed to read temp zip: %v", err)
	}
	if string(content) != "second" {
		t.Fatalf("expected written temp data to round-trip, got %q", string(content))
	}
}

func writeThemeZipFixture(t *testing.T, entries map[string]string, symlinkName string) string {
	t.Helper()

	zipPath := filepath.Join(t.TempDir(), "theme.zip")
	file, err := os.Create(zipPath)
	if err != nil {
		t.Fatalf("failed to create zip fixture: %v", err)
	}
	defer file.Close()

	zw := zip.NewWriter(file)
	for name, content := range entries {
		w, err := zw.Create(name)
		if err != nil {
			t.Fatalf("failed to create zip entry %q: %v", name, err)
		}
		if _, err := io.WriteString(w, content); err != nil {
			t.Fatalf("failed to write zip entry %q: %v", name, err)
		}
	}

	if symlinkName != "" {
		header := &zip.FileHeader{
			Name:   symlinkName,
			Method: zip.Store,
		}
		header.SetMode(os.ModeSymlink | 0o777)
		w, err := zw.CreateHeader(header)
		if err != nil {
			t.Fatalf("failed to create symlink zip entry %q: %v", symlinkName, err)
		}
		if _, err := io.WriteString(w, "../outside"); err != nil {
			t.Fatalf("failed to write symlink payload: %v", err)
		}
	}

	if err := zw.Close(); err != nil {
		t.Fatalf("failed to finalize zip fixture: %v", err)
	}
	return zipPath
}

func openThemeZipEntries(t *testing.T, zipPath string) []*zip.File {
	t.Helper()

	reader, err := zip.OpenReader(zipPath)
	if err != nil {
		t.Fatalf("failed to open zip fixture: %v", err)
	}
	t.Cleanup(func() {
		reader.Close()
	})
	return reader.File
}

func TestExtractThemeArchiveEntriesRejectsExistingSymlinkPath(t *testing.T) {
	rootDir := t.TempDir()
	outsideDir := t.TempDir()
	linkTarget := filepath.Join(rootDir, "assets")
	if err := os.Symlink(outsideDir, linkTarget); err != nil {
		t.Fatalf("failed to create symlink target: %v", err)
	}

	zipPath := writeThemeZipFixture(t, map[string]string{
		"wait-theme.json":      `{"name":"Test","short":"test"}`,
		"assets/preview.png":   "preview",
		"templates/index.html": "<html></html>",
	}, "")

	err := extractThemeArchiveEntries(openThemeZipEntries(t, zipPath), rootDir)
	if err == nil {
		t.Fatal("expected symlink path extraction to fail")
	}
	if !strings.Contains(err.Error(), "符号链接") {
		t.Fatalf("expected symlink-related error, got %v", err)
	}
}

func TestExtractThemeArchiveEntriesRejectsSymlinkEntries(t *testing.T) {
	rootDir := t.TempDir()
	zipPath := writeThemeZipFixture(t, map[string]string{
		"wait-theme.json": `{"name":"Test","short":"test"}`,
	}, "assets/link")

	err := extractThemeArchiveEntries(openThemeZipEntries(t, zipPath), rootDir)
	if err == nil {
		t.Fatal("expected symlink archive entry to fail")
	}
	if !strings.Contains(err.Error(), "符号链接") {
		t.Fatalf("expected symlink entry error, got %v", err)
	}
}

type zeroReader struct {
	remaining int64
}

func (reader *zeroReader) Read(p []byte) (int, error) {
	if reader.remaining == 0 {
		return 0, io.EOF
	}
	if int64(len(p)) > reader.remaining {
		p = p[:int(reader.remaining)]
	}
	for index := range p {
		p[index] = 0
	}
	reader.remaining -= int64(len(p))
	return len(p), nil
}

func TestReadThemeDataLimitedRejectsOversizedArchive(t *testing.T) {
	_, err := readThemeDataLimited(&zeroReader{remaining: maxThemeZipBytes + 1})
	if err == nil {
		t.Fatal("expected oversized theme archive to be rejected")
	}
	if !strings.Contains(err.Error(), "不能超过") {
		t.Fatalf("expected size limit error, got %v", err)
	}
}

func TestValidateThemeArchiveMetadataRejectsEntryCountAndCompressionRatio(t *testing.T) {
	countZip := filepath.Join(t.TempDir(), "too-many.zip")
	countFile, err := os.Create(countZip)
	if err != nil {
		t.Fatalf("create count fixture: %v", err)
	}
	countWriter := zip.NewWriter(countFile)
	for i := 0; i < maxThemeArchiveEntries+1; i++ {
		if _, err := countWriter.Create(fmt.Sprintf("entry-%04d", i)); err != nil {
			t.Fatalf("create count entry: %v", err)
		}
	}
	if err := countWriter.Close(); err != nil {
		t.Fatalf("close count fixture: %v", err)
	}
	if err := countFile.Close(); err != nil {
		t.Fatalf("close count file: %v", err)
	}
	if err := validateThemeArchiveMetadata(openThemeZipEntries(t, countZip)); err == nil {
		t.Fatal("expected excessive entry count to be rejected")
	}

	ratioZip := writeThemeZipFixture(t, map[string]string{
		"assets/zeros.bin": strings.Repeat("0", 1<<20),
	}, "")
	if err := validateThemeArchiveMetadata(openThemeZipEntries(t, ratioZip)); err == nil {
		t.Fatal("expected excessive compression ratio to be rejected")
	} else if !strings.Contains(err.Error(), "压缩比") {
		t.Fatalf("expected compression-ratio error, got %v", err)
	}
}

func TestReadThemeConfigFileRejectsOversizedPayload(t *testing.T) {
	zipPath := writeThemeZipFixture(t, map[string]string{
		"wait-theme.json": strings.Repeat("x", maxThemeConfigBytes+1),
	}, "")
	files := openThemeZipEntries(t, zipPath)
	if _, err := readThemeConfigFile(files[0]); err == nil {
		t.Fatal("expected oversized theme config to be rejected")
	} else if !strings.Contains(err.Error(), "过大") && !strings.Contains(err.Error(), "超过") {
		t.Fatalf("expected config-size error, got %v", err)
	}
}

func TestResolvePublicHostRejectsLoopback(t *testing.T) {
	_, err := httpguard.PublicOnlyDialContext(context.Background(), "tcp", "127.0.0.1:443")
	if err == nil {
		t.Fatal("expected loopback address to be rejected")
	}
	if !strings.Contains(err.Error(), "private/internal") {
		t.Fatalf("expected private/internal address error, got %v", err)
	}
}

func TestGetGitHubReleaseDownloadURLRejectsInvalidOwnerOrRepo(t *testing.T) {
	cases := [][2]string{
		{"../evil", "repo"},
		{"owner", "../../etc"},
		{"owner/sub", "repo"},
		{"owner?x=1", "repo"},
		{"", "repo"},
		{"owner", ""},
	}
	for _, tc := range cases {
		if _, err := getGitHubReleaseDownloadURL(tc[0], tc[1]); err == nil {
			t.Fatalf("expected invalid GitHub owner/repo (%q, %q) to be rejected", tc[0], tc[1])
		}
	}
}

func TestValidateThemeRemoteURLRejectsHTTPByDefault(t *testing.T) {
	prev := allowInsecureThemeImport
	allowInsecureThemeImport = func() bool { return false }
	t.Cleanup(func() {
		allowInsecureThemeImport = prev
	})

	_, err := validateThemeRemoteURL("http://example.com/theme.zip")
	if err == nil {
		t.Fatal("expected http theme URL to be rejected by default")
	}
	if !strings.Contains(err.Error(), "only https theme URLs are allowed") {
		t.Fatalf("expected https-only error, got %v", err)
	}
}

func TestValidateThemeRemoteURLAllowsHTTPWhenCompatEnabled(t *testing.T) {
	prev := allowInsecureThemeImport
	allowInsecureThemeImport = func() bool { return true }
	t.Cleanup(func() {
		allowInsecureThemeImport = prev
	})

	parsedURL, err := validateThemeRemoteURL("http://example.com/theme.zip")
	if err != nil {
		t.Fatalf("expected http theme URL to be allowed when compat is enabled, got %v", err)
	}
	if parsedURL.Scheme != "http" {
		t.Fatalf("expected http scheme, got %q", parsedURL.Scheme)
	}
}

// TestSanitizeThemeArchivePathRejectsDirectoryTraversal ensures that entries
// containing "../" are rejected to prevent path traversal attacks.
func TestSanitizeThemeArchivePathRejectsDirectoryTraversal(t *testing.T) {
	cases := []string{
		"../etc/passwd",
		"../../secret",
		"assets/../../outside.txt",
		"..",
	}
	for _, name := range cases {
		result, err := sanitizeThemeArchivePath(name)
		if err == nil && result != "" {
			t.Fatalf("expected path traversal %q to be rejected, got result %q", name, result)
		}
	}
}

// TestSanitizeThemeArchivePathRejectsAbsolutePaths ensures that entries
// containing absolute paths are rejected.
func TestSanitizeThemeArchivePathRejectsAbsolutePaths(t *testing.T) {
	cases := []string{
		"/etc/passwd",
		"/tmp/malicious",
	}
	for _, name := range cases {
		_, err := sanitizeThemeArchivePath(name)
		if err == nil {
			t.Fatalf("expected absolute path %q to be rejected", name)
		}
		if !strings.Contains(err.Error(), "绝对路径") {
			t.Fatalf("expected absolute path error for %q, got %v", name, err)
		}
	}
}

// TestSanitizeThemeArchivePathAcceptsValidEntries ensures that normal
// relative paths are accepted.
func TestSanitizeThemeArchivePathAcceptsValidEntries(t *testing.T) {
	cases := []struct {
		input    string
		expected string
	}{
		{"templates/index.html", "templates/index.html"},
		{"assets/preview.png", "assets/preview.png"},
		{"wait-theme.json", "wait-theme.json"},
	}
	for _, tc := range cases {
		result, err := sanitizeThemeArchivePath(tc.input)
		if err != nil {
			t.Fatalf("unexpected error for %q: %v", tc.input, err)
		}
		if result != tc.expected {
			t.Fatalf("expected %q, got %q", tc.expected, result)
		}
	}
}

// TestExtractThemeArchiveEntriesRejectsPathTraversal verifies that a zip
// containing "../" directory traversal entries is rejected at extraction time.
func TestExtractThemeArchiveEntriesRejectsPathTraversal(t *testing.T) {
	rootDir := t.TempDir()

	// Create a zip with a path traversal entry
	zipPath := filepath.Join(t.TempDir(), "evil.zip")
	file, err := os.Create(zipPath)
	if err != nil {
		t.Fatalf("failed to create zip: %v", err)
	}
	zw := zip.NewWriter(file)
	// Write a normal entry first
	w, _ := zw.Create("wait-theme.json")
	io.WriteString(w, `{"name":"Evil"}`)
	// Write a traversal entry using raw header to bypass zip.Create sanitization
	header := &zip.FileHeader{
		Name:   "../../../etc/evil.txt",
		Method: zip.Store,
	}
	header.SetMode(0o644)
	w2, err := zw.CreateHeader(header)
	if err != nil {
		t.Fatalf("failed to create header: %v", err)
	}
	io.WriteString(w2, "malicious")
	zw.Close()
	file.Close()

	err = extractThemeArchiveEntries(openThemeZipEntries(t, zipPath), rootDir)
	if err == nil {
		t.Fatal("expected path traversal extraction to fail")
	}
	if !strings.Contains(err.Error(), "非法路径") {
		t.Fatalf("expected illegal path error, got %v", err)
	}
}

func TestResolveThemeDownloadURLRejectsHTTPGitHubRepoByDefault(t *testing.T) {
	prev := allowInsecureThemeImport
	allowInsecureThemeImport = func() bool { return false }
	t.Cleanup(func() {
		allowInsecureThemeImport = prev
	})

	_, err := resolveThemeDownloadURL("http://github.com/example/theme")
	if err == nil {
		t.Fatal("expected http GitHub repo URL to be rejected by default")
	}
	if !strings.Contains(err.Error(), "only https theme URLs are allowed") {
		t.Fatalf("expected https-only error, got %v", err)
	}
}
