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

func TestUpdateUserBlocksAPIKeyForUsernameAndRequiresActorPasswordForOtherUser(t *testing.T) {
	gin.SetMode(gin.TestMode)
	_ = dbcore.GetDBInstance()
	passwordChangeLimiter.ResetForTests()
	t.Cleanup(passwordChangeLimiter.ResetForTests)

	actorUser, err := accounts.CreateAccount("actor-admin-u1", "actor-pass-123")
	if err != nil {
		t.Fatalf("create actor: %v", err)
	}
	targetUser, err := accounts.CreateAccount("target-admin-u2", "target-pass-123")
	if err != nil {
		t.Fatalf("create target: %v", err)
	}
	t.Cleanup(func() {
		_ = accounts.DeleteAccountByUsername("actor-admin-u1")
		_ = accounts.DeleteAccountByUsername("target-admin-u2")
		_ = accounts.DeleteAccountByUsername("renamed-target")
	})

	// 1. API key cannot even change username (not just password).
	apiRouter := gin.New()
	apiRouter.POST("/api/admin/update/user", func(c *gin.Context) {
		c.Set("api_key", "some-key")
		c.Set("uuid", actorUser.UUID)
		UpdateUser(c)
	})
	body, _ := json.Marshal(map[string]any{"uuid": targetUser.UUID, "username": "hijacked-name"})
	req := httptest.NewRequest(http.MethodPost, "/api/admin/update/user", bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	apiRouter.ServeHTTP(w, req)
	if w.Code != http.StatusForbidden {
		t.Fatalf("expected API key username update to return 403, got %d: %s", w.Code, w.Body.String())
	}

	// 2. Empty actor UUID is rejected BEFORE mutating DB.
	anonRouter := gin.New()
	anonRouter.POST("/api/admin/update/user", UpdateUser)
	req2 := httptest.NewRequest(http.MethodPost, "/api/admin/update/user", bytes.NewReader(body))
	req2.Header.Set("Content-Type", "application/json")
	w2 := httptest.NewRecorder()
	anonRouter.ServeHTTP(w2, req2)
	if w2.Code != http.StatusUnauthorized {
		t.Fatalf("expected missing actor to return 401, got %d", w2.Code)
	}
	reloaded, err := accounts.GetUserByUUID(targetUser.UUID)
	if err != nil || reloaded.Username != "target-admin-u2" {
		t.Fatalf("target user was mutated despite missing actor: %+v err=%v", reloaded, err)
	}

	// 3. Modifying another admin requires actor's own current_password.
	multiRouter := gin.New()
	multiRouter.POST("/api/admin/update/user", func(c *gin.Context) {
		c.Set("uuid", actorUser.UUID)
		UpdateUser(c)
	})
	doMulti := func(payload map[string]any) *httptest.ResponseRecorder {
		b, _ := json.Marshal(payload)
		r := httptest.NewRequest(http.MethodPost, "/api/admin/update/user", bytes.NewReader(b))
		r.Header.Set("Content-Type", "application/json")
		r.RemoteAddr = "198.51.100.88:1234"
		rec := httptest.NewRecorder()
		multiRouter.ServeHTTP(rec, r)
		return rec
	}
	if rec := doMulti(map[string]any{"uuid": targetUser.UUID, "password": "new-target-pass"}); rec.Code != http.StatusBadRequest {
		t.Fatalf("expected missing actor current_password to return 400, got %d", rec.Code)
	}
	if rec := doMulti(map[string]any{"uuid": targetUser.UUID, "password": "new-target-pass", "current_password": "target-pass-123"}); rec.Code != http.StatusForbidden {
		t.Fatalf("expected wrong actor current_password to return 403, got %d", rec.Code)
	}
	if rec := doMulti(map[string]any{"uuid": targetUser.UUID, "password": "new-target-pass", "current_password": "actor-pass-123"}); rec.Code != http.StatusOK {
		t.Fatalf("expected valid actor current_password to succeed, got %d: %s", rec.Code, rec.Body.String())
	}
}
