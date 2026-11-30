package admin

import (
	"fmt"
	"net/http"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/wait/wait/api"
	"github.com/wait/wait/config"
	"github.com/wait/wait/database/auditlog"
	"github.com/wait/wait/utils/sharetoken"
)

const (
	minShareTokenLifetime = time.Minute
	maxShareTokenLifetime = 90 * 24 * time.Hour
)

var (
	generateShareToken = sharetoken.Generate
	shareTokenNow      = time.Now
	auditShareToken    = auditlog.Log
)

type createShareTokenRequest struct {
	ExpiresInSeconds int64 `json:"expires_in_seconds" binding:"required"`
}

func validateShareTokenLifetime(seconds int64) (time.Duration, error) {
	minSeconds := int64(minShareTokenLifetime / time.Second)
	maxSeconds := int64(maxShareTokenLifetime / time.Second)
	if seconds < minSeconds || seconds > maxSeconds {
		return 0, fmt.Errorf("expires_in_seconds must be between %d and %d", minSeconds, maxSeconds)
	}
	return time.Duration(seconds) * time.Second, nil
}

// CreateShareToken is the only path that may store a non-empty temporary share
// token. review-2026-08-16 P3-16
func CreateShareToken(c *gin.Context) {
	requesterUUID := api.RequesterUUIDFromContext(c)
	if requesterUUID == "" {
		api.RespondError(c, http.StatusUnauthorized, "Unauthorized")
		return
	}

	var req createShareTokenRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		api.RespondErrorInternal(c, http.StatusBadRequest, "Invalid or missing request body", err)
		return
	}
	lifetime, err := validateShareTokenLifetime(req.ExpiresInSeconds)
	if err != nil {
		api.RespondErrorInternal(c, http.StatusBadRequest, "Invalid temporary share lifetime", err)
		return
	}
	token, err := generateShareToken()
	if err != nil {
		api.RespondErrorInternal(c, http.StatusInternalServerError, "Failed to generate temporary share token", err)
		return
	}
	if !sharetoken.IsValid(token) {
		api.RespondError(c, http.StatusInternalServerError, "Failed to generate temporary share token")
		return
	}
	// 库里只保存哈希：配置表/备份被读取也换不出可用链接，明文只在本次响应出现一次。
	// review-2026-10-25 D3
	storedToken, err := sharetoken.Hash(token)
	if err != nil {
		api.RespondErrorInternal(c, http.StatusInternalServerError, "Failed to hash temporary share token", err)
		return
	}
	expiresAt := shareTokenNow().Add(lifetime).Unix()
	if err := config.SetMany(map[string]any{
		config.TemporyShareTokenKey:         storedToken,
		config.TemporyShareTokenExpireAtKey: expiresAt,
	}); err != nil {
		api.RespondErrorInternal(c, http.StatusInternalServerError, "Failed to save temporary share token", err)
		return
	}

	auditShareToken(c.ClientIP(), requesterUUID, "generated temporary share token", "auth")
	api.RespondSuccess(c, gin.H{
		config.TemporyShareTokenKey:         token,
		config.TemporyShareTokenExpireAtKey: expiresAt,
	})
}

func RevokeShareToken(c *gin.Context) {
	requesterUUID := api.RequesterUUIDFromContext(c)
	if requesterUUID == "" {
		api.RespondError(c, http.StatusUnauthorized, "Unauthorized")
		return
	}
	if err := config.SetMany(map[string]any{
		config.TemporyShareTokenKey:         "",
		config.TemporyShareTokenExpireAtKey: int64(0),
	}); err != nil {
		api.RespondErrorInternal(c, http.StatusInternalServerError, "Failed to revoke temporary share token", err)
		return
	}

	auditShareToken(c.ClientIP(), requesterUUID, "revoked temporary share token", "auth")
	api.RespondSuccess(c, nil)
}
