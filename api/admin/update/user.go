package update

import (
	"net/http"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/wait/wait/api"
	"github.com/wait/wait/database/accounts"
	"github.com/wait/wait/database/auditlog"
	"github.com/wait/wait/utils/ratelimit"
)

const initialAdminCredentialsPath = "./data/initial-admin-credentials.json"

// review-2026-11-30 P3: rate-limit current_password verification attempts per IP+user
// to prevent online brute-forcing of an administrator's password via a stolen session.
var passwordChangeLimiter = ratelimit.New(
	ratelimit.WithMaxBurst(5),
	ratelimit.WithWindow(time.Minute),
)

func UpdateUser(c *gin.Context) {
	var req struct {
		Uuid            string  `json:"uuid" binding:"required"`
		Name            *string `json:"username"`
		Password        *string `json:"password"`
		CurrentPassword *string `json:"current_password"`
		SsoType         *string `json:"sso_type"`
	}
	if err := c.ShouldBindJSON(&req); err != nil {
		api.RespondErrorInternal(c, 400, "Invalid or missing request body", err)
		return
	}
	if req.Password == nil && req.Name == nil {
		api.RespondError(c, 400, "At least one field (username or password) must be provided")
		return
	}
	if req.Name != nil && len(*req.Name) < 3 {
		api.RespondError(c, 400, "Username must be at least 3 characters long")
		return
	}
	if req.Password != nil && len(*req.Password) < accounts.MinPasswordLength {
		api.RespondError(c, 400, "Password must be at least 8 characters long")
		return
	}
	if req.Password != nil {
		actor := api.RequesterUUIDFromContext(c)
		if actor == "" {
			api.RespondError(c, http.StatusUnauthorized, "Unauthorized")
			return
		}
		// API Key 不能改密码。
		//
		// 原实现把 current_password 二次验证包在 `actor == req.Uuid` 里，而 API Key
		// 的 actor 是 SHA-256 派生出来的稳定 UUID，永远不等于任何真实用户 UUID ——
		// 于是整段二次验证被跳过。后果：任何拿到面板 API Key 的东西（CI、监控集成、
		// 日志里泄露的 Bearer 头）都能把管理员密码改掉，UpdateUser 随后还会
		// DeleteSessionsByUUID 把本人踢下线。API Key 本身没有"当前密码"可以出示，
		// 所以正确的做法不是补验证，而是禁止这条路径改密码。
		// review-2026-07-26 P1-2
		if api.IsAPIKeyRequest(c) {
			api.RespondError(c, http.StatusForbidden,
				"Password changes are not allowed with an API key; sign in as the account owner")
			return
		}

		if actor == req.Uuid {
			user, err := accounts.GetUserByUUID(req.Uuid)
			if err != nil {
				api.RespondError(c, http.StatusNotFound, "User not found")
				return
			}
			if req.CurrentPassword == nil || strings.TrimSpace(*req.CurrentPassword) == "" {
				api.RespondError(c, http.StatusBadRequest, "Current password is required")
				return
			}
			// review-2026-11-30 P3: enforce rate limiting before bcrypt check.
			limitKey := c.ClientIP() + ":" + actor
			if allowed, retryAfter := passwordChangeLimiter.Allow(limitKey); !allowed {
				seconds := int((retryAfter + time.Second - 1) / time.Second)
				if seconds < 1 {
					seconds = 1
				}
				c.Header("Retry-After", strconv.Itoa(seconds))
				auditlog.Log(c.ClientIP(), actor, "password change verification rate limited", "auth")
				api.RespondError(c, http.StatusTooManyRequests, "Too many password verification attempts, please retry later")
				return
			}
			if _, ok := accounts.CheckPassword(user.Username, *req.CurrentPassword); !ok {
				api.RespondError(c, http.StatusForbidden, "Current password is invalid")
				return
			}
			passwordChangeLimiter.Reset(limitKey)
		}
	}
	if err := accounts.UpdateUser(req.Uuid, req.Name, req.Password, req.SsoType); err != nil {
		api.RespondErrorInternal(c, 500, "Failed to update user", err)
		return
	}
	// review-2026-11-30 P2-7/P3: remove plaintext bootstrap credentials once password is changed.
	if req.Password != nil {
		_ = os.Remove(initialAdminCredentialsPath)
	}
	requesterUUID := api.RequesterUUIDFromContext(c)
	if requesterUUID == "" {
		api.RespondError(c, http.StatusUnauthorized, "Unauthorized")
		return
	}
	auditlog.Log(c.ClientIP(), requesterUUID, "User updated", "warn")
	api.RespondSuccess(c, gin.H{"uuid": req.Uuid})
}
