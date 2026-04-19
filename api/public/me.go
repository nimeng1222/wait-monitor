package public

import (
	"github.com/wait/wait/database/accounts"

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
	c.JSON(200, gin.H{"username": user.Username, "logged_in": true, "uuid": user.UUID, "sso_type": user.SSOType, "sso_id": user.SSOID, "2fa_enabled": user.TwoFactor != ""})

}
