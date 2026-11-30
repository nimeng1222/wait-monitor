package api

import (
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/wait/wait/config"
	"github.com/wait/wait/database/accounts"
	"github.com/wait/wait/database/clients"
	"github.com/wait/wait/database/dbcore"
	"github.com/wait/wait/database/models"
	"github.com/wait/wait/utils/connectionregistry"
	"github.com/wait/wait/utils/sharetoken"
)

func TestStreamSessionExpiresWithoutNewRequests(t *testing.T) {
	db := dbcore.GetDBInstance()
	token := "review-stream-session-token"
	session := models.Session{Session: accounts.SessionPublicID(token), UUID: "review-stream-user", Expires: models.FromTime(time.Now().Add(150 * time.Millisecond))}
	if err := db.Create(&session).Error; err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Where("session = ?", session.Session).Delete(&models.Session{}) })
	c, _ := gin.CreateTestContext(httptest.NewRecorder())
	c.Request = httptest.NewRequest("GET", "/api/clients", nil)
	c.Set("role", RoleAdmin)
	c.Set("session", token)
	c.Set("uuid", session.UUID)
	closed := make(chan struct{})
	var once sync.Once
	_, release := NewStreamAuthorization(c, func() { once.Do(func() { close(closed) }) })
	defer release()
	select {
	case <-closed:
	case <-time.After(2 * time.Second):
		t.Fatal("expired session kept stream open")
	}
}

func TestStreamRevocationInvalidatesAuthorizationImmediately(t *testing.T) {
	_ = dbcore.GetDBInstance()
	private, _ := config.GetAs[bool](config.PrivateSiteKey, false)
	oldKey, _ := config.GetAs[string](config.ApiKeyKey, "")
	oldHash, _ := config.GetAs[string](config.ApiKeyHashKey, "")
	t.Cleanup(func() {
		config.SetMany(map[string]any{config.PrivateSiteKey: private, config.ApiKeyKey: oldKey, config.ApiKeyHashKey: oldHash})
	})
	config.Set(config.PrivateSiteKey, false)
	for _, role := range []string{RoleClient, RoleAdmin} {
		t.Run(role, func(t *testing.T) {
			c, _ := gin.CreateTestContext(httptest.NewRecorder())
			c.Request = httptest.NewRequest("GET", "/api/clients", nil)
			c.Set("role", role)
			var invalidate func()
			if role == RoleClient {
				uuid, token, err := clients.CreateClient()
				if err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { clients.DeleteClient(uuid) })
				c.Set("client_uuid", uuid)
				c.Request.Header.Set("Authorization", "Token "+token)
				invalidate = func() { connectionregistry.RevokeAgent(uuid) }
			} else {
				const key = "synthetic-stream-test-api-key"
				if err := config.StoreAPIKey(key); err != nil {
					t.Fatal(err)
				}
				c.Set("api_key", key)
				invalidate = connectionregistry.RevokeAPIKeyAdmins
			}
			closed := 0
			allowed, release := NewStreamAuthorization(c, func() { closed++ })
			defer release()
			if !allowed() {
				t.Fatal("valid credential rejected")
			}
			invalidate()
			if allowed() {
				t.Fatal("revoked connection still authorized")
			}
			invalidate()
			if closed != 1 {
				t.Fatalf("close callback ran %d times", closed)
			}
		})
	}
}

func TestStreamShareRevocationAndExpiration(t *testing.T) {
	_ = dbcore.GetDBInstance()
	private, _ := config.GetAs[bool](config.PrivateSiteKey, false)
	oldToken, _ := config.GetAs[string]("tempory_share_token", "")
	oldExpiry, _ := config.GetAs[int64]("tempory_share_token_expire_at", 0)
	t.Cleanup(func() {
		config.Set(config.PrivateSiteKey, private)
		config.Set("tempory_share_token", oldToken)
		config.Set("tempory_share_token_expire_at", oldExpiry)
	})
	for _, mode := range []string{"revoked", "expired"} {
		t.Run(mode, func(t *testing.T) {
			token, err := sharetoken.Generate()
			if err != nil {
				t.Fatal(err)
			}
			config.Set(config.PrivateSiteKey, true)
			config.Set("tempory_share_token", token)
			config.Set("tempory_share_token_expire_at", time.Now().Add(time.Minute).Unix())
			c, _ := gin.CreateTestContext(httptest.NewRecorder())
			c.Request = httptest.NewRequest("GET", "/api/clients", nil)
			c.Request.AddCookie(&http.Cookie{Name: "temp_key", Value: token})
			closed := make(chan struct{})
			var once sync.Once
			allowed, release := NewStreamAuthorization(c, func() { once.Do(func() { close(closed) }) })
			defer release()
			if !allowed() {
				t.Fatal("valid share rejected")
			}
			if mode == "revoked" {
				config.Set("tempory_share_token", "")
			} else {
				config.Set("tempory_share_token_expire_at", time.Now().Add(-time.Second).Unix())
			}
			if allowed() {
				t.Fatal("invalid share remains authorized")
			}
			select {
			case <-closed:
			case <-time.After(2 * time.Second):
				t.Fatal("idle stream not revoked")
			}
		})
	}
}
