package public

import (
	"net/http"

	"github.com/gin-gonic/gin"
	"github.com/wait/wait/api"
	"github.com/wait/wait/database"
)

func GetPublicSettings(c *gin.Context) {
	p, e := database.GetPublicInfo()
	if e != nil {
		// review-2026-11-30 P2-5: avoid leaking internal error strings in public responses.
		api.RespondErrorInternal(c, http.StatusInternalServerError, "Failed to get public settings", e)
		return
	}
	// 临时访问许可（review-2026-12-10 M-M5: share rate-limited api.ValidateTempKeyCookie）
	if api.ValidateTempKeyCookie(c) {
		p["private_site"] = false
	}
	api.RespondSuccess(c, p)
}
