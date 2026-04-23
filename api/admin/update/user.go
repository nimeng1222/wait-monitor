package update

import (
	"net/http"
	"strings"

	"github.com/gin-gonic/gin"
	"github.com/wait/wait/api"
	"github.com/wait/wait/database/accounts"
	"github.com/wait/wait/database/auditlog"
)

func UpdateUser(c *gin.Context) {
	var req struct {
		Uuid            string  `json:"uuid" binding:"required"`
		Name            *string `json:"username"`
		Password        *string `json:"password"`
		CurrentPassword *string `json:"current_password"`
		SsoType         *string `json:"sso_type"`
	}
	if err := c.ShouldBindJSON(&req); err != nil {
		api.RespondError(c, 400, "Invalid or missing request body: "+err.Error())
		return
	}
	if req.Password == nil && req.Name == nil {
		api.RespondError(c, 400, "At least one field (username or password) must be provided")
		return
	}
	if req.Name != nil && len(*req.Name) < 3 {
		api.RespondError(c, 400, "Username must be at least 3 characters long")
		return
	}
	if req.Password != nil && len(*req.Password) < accounts.MinPasswordLength {
		api.RespondError(c, 400, "Password must be at least 8 characters long")
		return
	}
	if req.Password != nil {
		actor := api.RequesterUUIDFromContext(c)
		if actor == "" {
			api.RespondError(c, http.StatusUnauthorized, "Unauthorized")
			return
		}
		if actor == req.Uuid {
			user, err := accounts.GetUserByUUID(req.Uuid)
			if err != nil {
				api.RespondError(c, http.StatusNotFound, "User not found")
				return
			}
			if req.CurrentPassword == nil || strings.TrimSpace(*req.CurrentPassword) == "" {
				api.RespondError(c, http.StatusBadRequest, "Current password is required")
				return
			}
			if _, ok := accounts.CheckPassword(user.Username, *req.CurrentPassword); !ok {
				api.RespondError(c, http.StatusForbidden, "Current password is invalid")
				return
			}
		}
	}
	if err := accounts.UpdateUser(req.Uuid, req.Name, req.Password, req.SsoType); err != nil {
		api.RespondError(c, 500, "Failed to update user: "+err.Error())
		return
	}
	requesterUUID := api.RequesterUUIDFromContext(c)
	if requesterUUID == "" {
		api.RespondError(c, http.StatusUnauthorized, "Unauthorized")
		return
	}
	auditlog.Log(c.ClientIP(), requesterUUID, "User updated", "warn")
	api.RespondSuccess(c, gin.H{"uuid": req.Uuid})
}
