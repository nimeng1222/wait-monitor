package admin

import (
	"os"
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
