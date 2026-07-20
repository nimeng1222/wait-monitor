package update

import (
	"github.com/gin-gonic/gin"
	"github.com/wait/wait/api"
	"github.com/wait/wait/database/auditlog"
	"github.com/wait/wait/utils/geoip"
)

func UpdateMmdbGeoIP(c *gin.Context) {
	if err := geoip.UpdateDatabase(); err != nil {
		api.RespondErrorInternal(c, 500, "Failed to update GeoIP database", err)
		return
	}
	requesterUUID := api.RequesterUUIDFromContext(c)
	if requesterUUID == "" {
		api.RespondError(c, 401, "Unauthorized")
		return
	}
	auditlog.Log(c.ClientIP(), requesterUUID, "GeoIP database updated", "info")
	api.RespondSuccess(c, nil)
}
