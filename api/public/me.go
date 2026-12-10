package public

import (
	"log/slog"

	"github.com/wait/wait/api"
	"github.com/wait/wait/database/accounts"
	logutil "github.com/wait/wait/utils/log"

	"github.com/gin-gonic/gin"
)

var (
	getMeSessionUUID = accounts.GetSession
	getMeUserByUUID  = accounts.GetUserByUUID
)

func GetMe(c *gin.Context) {
	// review-2026-12-10: reuse IdentityMiddleware context to avoid re-querying
	// the sessions table on every GET /api/me request.
	var uuid string
	if roleVal, hasRole := c.Get("role"); hasRole {
		role, _ := roleVal.(string)
		if role == api.RoleAdmin && !api.IsAPIKeyRequest(c) {
			uuid = api.RequesterUUIDFromContext(c)
		}
		if uuid == "" {
			c.JSON(200, gin.H{"username": "Guest", "logged_in": false})
			return
		}
	} else {
		// Fallback when handler is mounted directly in unit tests without IdentityMiddleware.
		session, err := c.Cookie("session_token")
		if err != nil || session == "" {
			c.JSON(200, gin.H{"username": "Guest", "logged_in": false})
			return
		}
		resolvedUUID, err := getMeSessionUUID(session)
		if err != nil || resolvedUUID == "" {
			c.JSON(200, gin.H{"username": "Guest", "logged_in": false})
			return
		}
		uuid = resolvedUUID
	}
	user, err := getMeUserByUUID(uuid)
	if err != nil {
		c.JSON(200, gin.H{"username": "Guest", "logged_in": false})
		return
	}
	if err := api.EnsureCSRFCookie(c); err != nil {
		logutil.Warn("AUTH", "failed to ensure csrf cookie",
			slog.String("uuid", uuid),
			slog.String("error", err.Error()),
		)
	}
	c.JSON(200, gin.H{"username": user.Username, "logged_in": true, "uuid": user.UUID, "sso_type": user.SSOType, "sso_id": user.SSOID, "2fa_enabled": user.TwoFactor != ""})
}
