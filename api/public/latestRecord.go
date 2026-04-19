package public

import (
	"github.com/gin-gonic/gin"
	"github.com/wait/wait/api"
)

func GetClientRecentRecords(c *gin.Context) {
	uuid := c.Param("uuid")

	if uuid == "" {
		api.RespondError(c, 400, "UUID is required")
		return
	}

	hiddenMap, err := loadHiddenClientMapForRequest(c)
	if err != nil {
		api.RespondError(c, 500, "Failed to retrieve hidden client information: "+err.Error())
		return
	}
	if hiddenMap[uuid] {
		api.RespondError(c, 400, "UUID is required") // 防止未登录用户获取隐藏客户端数据
		return
	}

	records, _ := api.Records.Get(uuid)
	api.RespondSuccess(c, records)
}
