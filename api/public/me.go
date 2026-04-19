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
	session, err := c.Cookie("session_token")
	if err != nil {
		c.JSON(200, gin.H{"username": "Guest", "logged_in": false})
		return
	}
	uuid, err := getMeSessionUUID(session)
	if err != nil {
		c.JSON(200, gin.H{"username": "Guest", "logged_in": false})
		return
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
