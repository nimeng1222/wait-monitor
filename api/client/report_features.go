package client

import (
	"net/http"

	"github.com/gin-gonic/gin"
	"github.com/wait/wait/api"
)

// ReportFeatures advertises optional report fields this controller accepts.
//
// Agents use it to negotiate before sending fields that older controllers
// reject under DisallowUnknownFields. Keep the payload tiny and additive:
// unknown future keys must be ignorable by older agents (json.Unmarshal).
// review-2026-09-23 T3A
func ReportFeatures(c *gin.Context) {
	if api.ClientUUIDFromContext(c) == "" {
		api.RespondError(c, http.StatusUnauthorized, "Unauthorized")
		return
	}
	c.JSON(http.StatusOK, gin.H{
		"protocol":  2,
		"host_temp": true,
	})
}
