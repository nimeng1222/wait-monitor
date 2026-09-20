package api

import (
	"sync"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/wait/wait/config"
	"github.com/wait/wait/database/accounts"
	"github.com/wait/wait/utils/connectionregistry"
	"github.com/wait/wait/utils/sharetoken"
)

// NewStreamAuthorization rechecks guest access before reads/writes and expires
// idle/push-only connections too. Captured credentials never read a reused Gin
// context from the watcher goroutine. review-2026-09-20 R05.
func NewStreamAuthorization(c *gin.Context, revoke func()) (allowed func() bool, release func()) {
	role := GetRole(c)
	releaseRegistry := func() {}
	switch role {
	case RoleAdmin:
		if IsAPIKeyRequest(c) {
			releaseRegistry = connectionregistry.RegisterAPIKeyAdmin(revoke)
		} else {
			releaseRegistry = connectionregistry.RegisterAdmin(accounts.SessionPublicID(ContextString(c, "session")), RequesterUUIDFromContext(c), revoke)
		}
	case RoleClient:
		releaseRegistry = connectionregistry.RegisterAgent(ClientUUIDFromContext(c), revoke)
	}
	tempKey, _ := c.Cookie("temp_key")
	var expires time.Time
	if role == RoleAdmin && !IsAPIKeyRequest(c) {
		var err error
		expires, err = accounts.SessionExpiry(ContextString(c, "session"))
		if err != nil {
			expires = time.Unix(1, 0)
		}
	}
	checkAllowed := func() bool {
		if role == RoleAdmin {
			return expires.IsZero() || time.Now().Before(expires)
		}
		if role == RoleClient {
			return true
		} // Agent rotation is handled by connectionregistry.
		private, err := config.GetAs[bool](config.PrivateSiteKey, false)
		if err != nil {
			return false
		}
		if !private {
			return true
		}
		token, err := config.GetAs[string]("tempory_share_token", "")
		if err != nil || !sharetoken.Matches(tempKey, token) {
			return false
		}
		expiry, err := config.GetAs[int64]("tempory_share_token_expire_at", 0)
		return err == nil && time.Now().Unix() < expiry
	}
	var authMu sync.RWMutex
	stopped := false
	allowed = func() bool {
		authMu.RLock()
		defer authMu.RUnlock()
		return !stopped && checkAllowed()
	}
	done := make(chan struct{})
	var once sync.Once
	release = func() {
		once.Do(func() {
			authMu.Lock()
			stopped = true
			close(done)
			authMu.Unlock()
			releaseRegistry()
		})
	}
	go func() {
		ticker := time.NewTicker(time.Second)
		defer ticker.Stop()
		for {
			if !allowed() {
				select {
				case <-done:
					return
				default:
				}
				revoke()
				return
			}
			select {
			case <-done:
				return
			case <-ticker.C:
			}
		}
	}()
	return allowed, release
}
