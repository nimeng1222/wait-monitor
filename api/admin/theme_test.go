package admin

import (
	"archive/zip"
	"context"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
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

func TestResolvePublicHostRejectsLoopback(t *testing.T) {
	_, err := resolvePublicHost(context.Background(), "127.0.0.1")
	if err == nil {
		t.Fatal("expected loopback address to be rejected")
	}
	if !strings.Contains(err.Error(), "private/internal") {
		t.Fatalf("expected private/internal address error, got %v", err)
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
