package admin

import (
	"github.com/wait/wait/api"
	"github.com/wait/wait/database/accounts"
	"github.com/wait/wait/database/auditlog"

	"github.com/gin-gonic/gin"
)

func GetSessions(c *gin.Context) {

	ss, err := accounts.GetAllSessions()
	if err != nil {
		api.RespondErrorInternal(c, 500, "Failed to retrieve sessions", err)
		return
	}
	current, _ := c.Cookie("session_token")
	c.JSON(200, gin.H{"status": "success", "current": accounts.SessionManagementID(current), "data": ss})
}

func DeleteSession(c *gin.Context) {
	var req struct {
		Session string `json:"session" binding:"required"`
	}
	if err := c.ShouldBindJSON(&req); err != nil {
		api.RespondErrorInternal(c, 400, "Invalid request", err)
		return
	}
	err := accounts.DeleteSessionByManagementID(req.Session)
	if err != nil {
		api.RespondErrorInternal(c, 500, "Failed to delete session", err)
		return
	}
	requesterUUID := api.RequesterUUIDFromContext(c)
	if requesterUUID == "" {
		api.RespondError(c, 401, "Unauthorized")
		return
	}
	auditlog.Log(c.ClientIP(), requesterUUID, "delete session", "info")
	api.RespondSuccess(c, nil)
}

func DeleteAllSession(c *gin.Context) {

	err := accounts.DeleteAllSessions()
	if err != nil {
		api.RespondErrorInternal(c, 500, "Failed to delete all sessions", err)
		return
	}
	requesterUUID := api.RequesterUUIDFromContext(c)
	if requesterUUID == "" {
		api.RespondError(c, 401, "Unauthorized")
		return
	}
	auditlog.Log(c.ClientIP(), requesterUUID, "delete all sessions", "warn")
	api.RespondSuccess(c, nil)
}
