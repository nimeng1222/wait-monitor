package update

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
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
