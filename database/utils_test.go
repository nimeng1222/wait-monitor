package database

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/wait/wait/config"
	"github.com/wait/wait/database/dbcore"
	"github.com/wait/wait/database/models"
	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
)

// review-2026-12-10: verify GetPublicInfo validates cst.Theme before reading
// ./data/theme/<theme>/wait-theme.json and sanitizes custom_head / custom_body.
func TestGetPublicInfoValidatesThemeAndCustomHTML(t *testing.T) {
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{})
	if err != nil {
		t.Fatalf("open memory db: %v", err)
	}
	if err := db.AutoMigrate(&models.ThemeConfiguration{}); err != nil {
		t.Fatalf("automigrate: %v", err)
	}
	restoreDB := dbcore.OverrideDBForTest(db)
	defer restoreDB()
	if err := config.SetDb(db); err != nil {
		t.Fatalf("config.SetDb: %v", err)
	}

	// Place a fake wait-theme.json outside ./data/theme in a temp working directory
	// so path traversal would read it if theme validation were missing.
	tmpDir := t.TempDir()
	origWD, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chdir(tmpDir); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chdir(origWD) })

	if err := os.MkdirAll(filepath.Join(tmpDir, "data", "theme"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(tmpDir, "wait-theme.json"), []byte(`{
		"configuration": {
			"type": "managed",
			"data": [{"key": "leaked_key", "type": "string", "default": "escaped"}]
		}
	}`), 0o600); err != nil {
		t.Fatal(err)
	}

	if err := config.SetMany(map[string]any{
		config.ThemeKey:      "../..",
		config.CustomHeadKey: `<svg onload="alert(1)"></svg>`,
		config.CustomBodyKey: `<iframe srcdoc="<script>alert(1)</script>"></iframe>`,
	}); err != nil {
		t.Fatalf("seed unsafe settings: %v", err)
	}

	info, err := GetPublicInfo()
	if err != nil {
		t.Fatalf("GetPublicInfo: %v", err)
	}
	if info["theme"] != "default" {
		t.Fatalf("expected invalid traversal theme to fall back to default, got %v", info["theme"])
	}
	if settings, ok := info["theme_settings"].(map[string]any); ok {
		if _, leaked := settings["leaked_key"]; leaked {
			t.Fatal("path traversal read wait-theme.json outside ./data/theme")
		}
	}
	if info["custom_head"] != "" {
		t.Fatalf("expected unsafe custom_head to be dropped, got %q", info["custom_head"])
	}
	if info["custom_body"] != "" {
		t.Fatalf("expected unsafe custom_body to be dropped, got %q", info["custom_body"])
	}

	// Safe custom HTML must pass through intact.
	const safeHead = `<meta name="author" content="Wait">`
	const safeBody = `<footer><p>All Systems Operational</p></footer>`
	if err := config.SetMany(map[string]any{
		config.ThemeKey:      "default",
		config.CustomHeadKey: safeHead,
		config.CustomBodyKey: safeBody,
	}); err != nil {
		t.Fatal(err)
	}
	info, err = GetPublicInfo()
	if err != nil {
		t.Fatalf("GetPublicInfo safe: %v", err)
	}
	if info["custom_head"] != safeHead {
		t.Fatalf("expected safe custom_head %q, got %q", safeHead, info["custom_head"])
	}
	if info["custom_body"] != safeBody {
		t.Fatalf("expected safe custom_body %q, got %q", safeBody, info["custom_body"])
	}
}
