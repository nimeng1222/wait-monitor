package admin

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
)

// review-2026-07-26 P0-1：DeleteTheme 原本只挡了字面量 "default"，
// filepath.Join("./data/theme", "../..") 会被规整成 "."，于是 os.RemoveAll(".")
// 递归删掉整个工作目录（含 ./data 里的 SQLite 库）。这里锁住两道防线。

func TestIsValidThemeShortRejectsTraversal(t *testing.T) {
	rejected := []string{
		"..",
		"../..",
		"../../../../etc",
		"a/../../..",
		"foo/bar",
		`foo\bar`,
		".",
		"",
		"default",
		"theme name",
		"théme",
		"foo;rm -rf /",
	}
	for _, short := range rejected {
		if isValidThemeShort(short) {
			t.Errorf("isValidThemeShort(%q) = true, want false", short)
		}
	}

	accepted := []string{"dark", "my-theme", "my_theme", "Theme2", "a"}
	for _, short := range accepted {
		if !isValidThemeShort(short) {
			t.Errorf("isValidThemeShort(%q) = false, want true", short)
		}
	}
}

func TestResolveThemeDirRejectsEscape(t *testing.T) {
	// 即使白名单将来被放宽，resolveThemeDir 也必须挡住越界路径。
	for _, short := range []string{"..", "../..", "../../tmp", "a/../../..", "."} {
		if dir, err := resolveThemeDir(short); err == nil {
			t.Errorf("resolveThemeDir(%q) = %q, want error", short, dir)
		}
	}
}

func TestResolveThemeDirStaysUnderRoot(t *testing.T) {
	root, err := filepath.Abs(themeRootDir)
	if err != nil {
		t.Fatalf("abs(themeRootDir): %v", err)
	}

	for _, short := range []string{"dark", "my-theme", "Theme2"} {
		dir, err := resolveThemeDir(short)
		if err != nil {
			t.Fatalf("resolveThemeDir(%q) unexpected error: %v", short, err)
		}
		if !strings.HasPrefix(dir, root+string(filepath.Separator)) {
			t.Errorf("resolveThemeDir(%q) = %q, want a path under %q", short, dir, root)
		}
		if filepath.Base(dir) != short {
			t.Errorf("resolveThemeDir(%q) resolved to base %q", short, filepath.Base(dir))
		}
	}
}

// 直接固定住那条最危险的等价关系：修复前 "../.." 会解析成当前工作目录。
func TestTraversalWouldHaveResolvedToWorkingDir(t *testing.T) {
	naive := filepath.Join(themeRootDir, "../..")
	if naive != "." {
		t.Skipf("filepath.Join semantics differ on this platform: %q", naive)
	}
	if _, err := resolveThemeDir("../.."); err == nil {
		t.Fatal("resolveThemeDir must reject the input that naively resolves to the working directory")
	}
}

// --- 处理器级测试 ---
//
// 上面那些只覆盖了两个辅助函数。真正的 P0-1 修复是"把辅助函数接进处理器"，
// 而那一步靠辅助函数的单测是锁不住的：把 DeleteTheme 里的校验删掉，
// isValidThemeShort 和 resolveThemeDir 的测试依然全绿。
// 这里直接打处理器，并在真实文件系统上验证目标目录没有被删。

func postJSON(t *testing.T, handler gin.HandlerFunc, path, url string, payload any) *httptest.ResponseRecorder {
	t.Helper()
	gin.SetMode(gin.TestMode)
	router := gin.New()
	router.POST(path, func(c *gin.Context) {
		c.Set("uuid", "admin-1")
		handler(c)
	})
	body, _ := json.Marshal(payload)
	req, _ := http.NewRequest(http.MethodPost, url, bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	router.ServeHTTP(w, req)
	return w
}

func TestDeleteThemeHandlerRejectsTraversalAndDeletesNothing(t *testing.T) {
	// 在一个临时工作目录里跑，这样"万一真的删了"也只会毁掉 canary 而不是仓库。
	tmp := t.TempDir()
	origWd, err := os.Getwd()
	if err != nil {
		t.Fatalf("getwd: %v", err)
	}
	if err := os.Chdir(tmp); err != nil {
		t.Fatalf("chdir: %v", err)
	}
	t.Cleanup(func() { _ = os.Chdir(origWd) })

	// canary：位于工作目录下，一旦 os.RemoveAll(".") 之类被执行就会消失。
	canary := filepath.Join(tmp, "canary.txt")
	if err := os.WriteFile(canary, []byte("do not delete"), 0o600); err != nil {
		t.Fatalf("write canary: %v", err)
	}
	if err := os.MkdirAll(filepath.Join(tmp, "data", "theme", "dark"), 0o755); err != nil {
		t.Fatalf("mkdir theme: %v", err)
	}

	for _, short := range []string{"..", "../..", "../../../../etc", "a/../../..", "."} {
		w := postJSON(t, DeleteTheme, "/theme/delete", "/theme/delete", map[string]any{"short": short})
		if w.Code != http.StatusBadRequest {
			t.Errorf("DeleteTheme(short=%q) = %d, want 400", short, w.Code)
		}
		if _, err := os.Stat(canary); err != nil {
			t.Fatalf("DeleteTheme(short=%q) destroyed the working directory: canary gone (%v)", short, err)
		}
		if _, err := os.Stat(filepath.Join(tmp, "data", "theme", "dark")); err != nil {
			t.Fatalf("DeleteTheme(short=%q) removed an unrelated theme directory: %v", short, err)
		}
	}
}

func TestSetThemeHandlerRejectsTraversal(t *testing.T) {
	for _, theme := range []string{"..", "../..", "a/../..", "foo/bar"} {
		w := postJSON(t, SetTheme, "/theme/set", "/theme/set", map[string]any{"theme": theme})
		if w.Code != http.StatusBadRequest {
			t.Errorf("SetTheme(theme=%q) = %d, want 400", theme, w.Code)
		}
	}
}

func TestUpdateThemeHandlerRejectsTraversal(t *testing.T) {
	for _, short := range []string{"..", "../..", "a/../.."} {
		w := postJSON(t, UpdateTheme, "/theme/update", "/theme/update", map[string]any{"short": short})
		if w.Code != http.StatusBadRequest {
			t.Errorf("UpdateTheme(short=%q) = %d, want 400", short, w.Code)
		}
	}
}
