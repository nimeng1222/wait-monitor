package api

import (
	"sync"
	"sync/atomic"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/wait/wait/config"
	"github.com/wait/wait/database/accounts"
	"github.com/wait/wait/database/clients"
	"github.com/wait/wait/utils/connectionregistry"
	"github.com/wait/wait/utils/sharetoken"
)

// NewStreamAuthorization rechecks guest access before reads/writes and expires
// idle/push-only connections too. Captured credentials never read a reused Gin
// context from the watcher goroutine. review-2026-09-20 R05.
func NewStreamAuthorization(c *gin.Context, revoke func()) (allowed func() bool, release func()) {
	role := GetRole(c)
	// 先登记，再绕过鉴权缓存复验；撤销回调先标记失效再关闭连接，
	// 覆盖认证、登记与首次推送之间的所有时序。review-2026-10-24 S02
	var invalidated atomic.Bool
	var revokeOnce sync.Once
	invalidate := func() {
		invalidated.Store(true)
		revokeOnce.Do(revoke)
	}
	releaseRegistry := func() {}
	credentialValid := true
	var expires time.Time
	switch role {
	case RoleAdmin:
		if IsAPIKeyRequest(c) {
			releaseRegistry = connectionregistry.RegisterAPIKeyAdmin(invalidate)
			valid, err := config.APIKeyMatchesCurrent(ContextString(c, "api_key"))
			credentialValid = err == nil && valid
		} else {
			releaseRegistry = connectionregistry.RegisterAdmin(accounts.SessionPublicID(ContextString(c, "session")), RequesterUUIDFromContext(c), invalidate)
			var err error
			expires, err = accounts.SessionExpiry(ContextString(c, "session"))
			credentialValid = err == nil && time.Now().Before(expires)
		}
	case RoleClient:
		releaseRegistry = connectionregistry.RegisterAgent(ClientUUIDFromContext(c), invalidate)
		token, _ := extractClientToken(c)
		valid, err := clients.ClientTokenMatches(ClientUUIDFromContext(c), token)
		credentialValid = err == nil && valid
	}
	tempKey, _ := c.Cookie("temp_key")
	if !credentialValid {
		invalidate()
	}
	checkAllowed := func() bool {
		if role == RoleAdmin {
			return expires.IsZero() || time.Now().Before(expires)
		}
		// Agent 与 guest 遵循相同的仪表盘访问策略；切换到私有模式时，
		// 已建立的 Agent 仪表盘流也必须失效。review-2026-10-24 S01
		private, err := config.GetAs[bool](config.PrivateSiteKey, false)
		if err != nil {
			return false
		}
		if !private {
			return true
		}
		token, err := config.GetAs[string]("tempory_share_token", "")
		// 存储值可能是哈希（新格式）或历史明文令牌（review-2026-10-25 D3）。
		if err != nil || !sharetoken.MatchesStored(tempKey, token) {
			return false
		}
		expiry, err := config.GetAs[int64]("tempory_share_token_expire_at", 0)
		return err == nil && time.Now().Unix() < expiry
	}
	var stopped atomic.Bool
	allowed = func() bool {
		return !stopped.Load() && !invalidated.Load() && checkAllowed()
	}
	done := make(chan struct{})
	var once sync.Once
	release = func() {
		once.Do(func() {
			stopped.Store(true)
			close(done)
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
				invalidate()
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
