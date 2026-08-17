package public

import (
	"time"

	"github.com/gin-gonic/gin"
	"github.com/wait/wait/api"
	"github.com/wait/wait/config"
	"github.com/wait/wait/database"
	"github.com/wait/wait/utils/sharetoken"
)

func GetPublicSettings(c *gin.Context) {
	p, e := database.GetPublicInfo()
	if e != nil {
		api.RespondError(c, 500, e.Error())
		return
	}
	// 临时访问许可
	if func() bool {
		tempKey, err := c.Cookie("temp_key")
		if err != nil {
			return false
		}

		tempKeyExpireTime, err := config.GetAs[int64]("tempory_share_token_expire_at", 0)
		if err != nil {
			return false
		}
		allowTempKey, err := config.GetAs[string]("tempory_share_token", "")
		if err != nil {
			return false
		}

		if !sharetoken.Matches(tempKey, allowTempKey) {
			return false
		}
		now := time.Now().Unix()
		return tempKeyExpireTime > now
	}() {
		p["private_site"] = false
	}
	api.RespondSuccess(c, p)
}
