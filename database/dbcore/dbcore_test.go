package dbcore

import (
	"archive/zip"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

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
