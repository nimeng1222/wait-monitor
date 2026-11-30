package update

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/wait/wait/database/accounts"
	"github.com/wait/wait/database/dbcore"
)

func TestUpdateUserRequiresCurrentPasswordForSelfPasswordChange(t *testing.T) {
	gin.SetMode(gin.TestMode)
	_ = dbcore.GetDBInstance()

	user, err := accounts.CreateAccount("batchd-self-user", "current-pass")
	if err != nil {
		t.Fatalf("failed to create account: %v", err)
	}
	defer func() {
		_ = accounts.DeleteAccountByUsername("batchd-self-user")
	}()

	router := gin.New()
	router.POST("/api/admin/update/user", func(c *gin.Context) {
		c.Set("uuid", user.UUID)
		UpdateUser(c)
	})

	request := func(payload map[string]any) *httptest.ResponseRecorder {
		body, _ := json.Marshal(payload)
		req, _ := http.NewRequest(http.MethodPost, "/api/admin/update/user", bytes.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		router.ServeHTTP(w, req)
		return w
	}

	if w := request(map[string]any{
		"uuid":     user.UUID,
		"password": "new-secret",
	}); w.Code != http.StatusBadRequest {
		t.Fatalf("expected missing current password to be rejected, got %d: %s", w.Code, w.Body.String())
	}

	if w := request(map[string]any{
		"uuid":             user.UUID,
		"password":         "new-secret",
		"current_password": "wrong-pass",
	}); w.Code != http.StatusForbidden {
		t.Fatalf("expected invalid current password to be rejected, got %d: %s", w.Code, w.Body.String())
	}

	if w := request(map[string]any{
		"uuid":             user.UUID,
		"password":         "new-secret",
		"current_password": "current-pass",
	}); w.Code != http.StatusOK {
		t.Fatalf("expected valid current password to succeed, got %d: %s", w.Code, w.Body.String())
	}
}

// TestUpdateUserRateLimitsCurrentPasswordAndRemovesInitialCredentials verifies review-2026-11-30 P2-7/P3.
func TestUpdateUserRateLimitsCurrentPasswordAndRemovesInitialCredentials(t *testing.T) {
	gin.SetMode(gin.TestMode)
	_ = dbcore.GetDBInstance()
	passwordChangeLimiter.ResetForTests()
	t.Cleanup(passwordChangeLimiter.ResetForTests)

	origWD, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	tmpDir := t.TempDir()
	if err := os.Chdir(tmpDir); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chdir(origWD) })
	if err := os.MkdirAll(filepath.Dir(initialAdminCredentialsPath), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(initialAdminCredentialsPath, []byte(`{"username":"admin","password":"init"}`), 0o600); err != nil {
		t.Fatal(err)
	}

	user, err := accounts.CreateAccount("ratelimit-pw-user", "current-pass")
	if err != nil {
		t.Fatalf("CreateAccount: %v", err)
	}
	t.Cleanup(func() { _ = accounts.DeleteAccountByUsername("ratelimit-pw-user") })

	router := gin.New()
	router.POST("/api/admin/update/user", func(c *gin.Context) {
		c.Set("uuid", user.UUID)
		UpdateUser(c)
	})

	doReq := func(ip, cur, next string) *httptest.ResponseRecorder {
		body, _ := json.Marshal(map[string]any{
			"uuid":             user.UUID,
			"password":         next,
			"current_password": cur,
		})
		req := httptest.NewRequest(http.MethodPost, "/api/admin/update/user", bytes.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		req.RemoteAddr = ip + ":1234"
		w := httptest.NewRecorder()
		router.ServeHTTP(w, req)
		return w
	}

	for i := 0; i < 5; i++ {
		if w := doReq("198.51.100.99", "wrong-pass", "new-secret"); w.Code != http.StatusForbidden {
			t.Fatalf("attempt %d: expected 403, got %d", i+1, w.Code)
		}
	}
	if w := doReq("198.51.100.99", "wrong-pass", "new-secret"); w.Code != http.StatusTooManyRequests {
		t.Fatalf("expected 429 on 6th attempt, got %d", w.Code)
	}

	// Valid change from a fresh IP succeeds and deletes initial-admin-credentials.json.
	if w := doReq("198.51.100.100", "current-pass", "new-secret-2"); w.Code != http.StatusOK {
		t.Fatalf("expected valid password update to succeed, got %d: %s", w.Code, w.Body.String())
	}
	if _, err := os.Stat(initialAdminCredentialsPath); !os.IsNotExist(err) {
		t.Fatalf("expected initial-admin-credentials.json to be deleted after password change, stat err=%v", err)
	}
}
