package public

import (
	"github.com/gin-gonic/gin"
	"github.com/wait/wait/api"
	"github.com/wait/wait/utils"
)

func GetVersion(c *gin.Context) {
	api.RespondSuccess(c, gin.H{
		"version": utils.CurrentVersion,
		"hash":    utils.VersionHash,
	})
}
