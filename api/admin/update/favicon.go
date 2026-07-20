package update

import (
	"io"
	"net/http"
	"os"
	"strings"

	"github.com/gin-gonic/gin"
	"github.com/wait/wait/api"
	"github.com/wait/wait/database/auditlog"
)

func UploadFavicon(c *gin.Context) {
	c.Request.Body = http.MaxBytesReader(c.Writer, c.Request.Body, 5<<20) // 5MB
	data, err := io.ReadAll(c.Request.Body)
	if err != nil {
		if strings.Contains(err.Error(), "request body too large") {
			api.RespondError(c, http.StatusRequestEntityTooLarge, "File too large. Maximum size is 5MB")
		} else {
			api.RespondErrorInternal(c, http.StatusBadRequest, "Request failed", err)
		}
		return
	}
	if err := os.MkdirAll("./data", 0o700); err != nil {
		api.RespondErrorInternal(c, http.StatusInternalServerError, "Failed to prepare favicon directory", err)
		return
	}
	if err := os.WriteFile("./data/favicon.ico", data, 0o600); err != nil {
		api.RespondErrorInternal(c, http.StatusInternalServerError, "Failed to save favicon", err)
		return
	}
	requesterUUID := api.RequesterUUIDFromContext(c)
	if requesterUUID == "" {
		api.RespondError(c, http.StatusUnauthorized, "Unauthorized")
		return
	}
	auditlog.Log(c.ClientIP(), requesterUUID, "Favicon uploaded", "info")
	api.RespondSuccess(c, nil)
}

func DeleteFavicon(c *gin.Context) {
	if err := os.Remove("./data/favicon.ico"); err != nil {
		if os.IsNotExist(err) {
			api.RespondError(c, http.StatusNotFound, "Favicon not found")
		} else {
			api.RespondErrorInternal(c, http.StatusInternalServerError, "Failed to delete favicon", err)
		}
		return
	}
	requesterUUID := api.RequesterUUIDFromContext(c)
	if requesterUUID == "" {
		api.RespondError(c, http.StatusUnauthorized, "Unauthorized")
		return
	}
	auditlog.Log(c.ClientIP(), requesterUUID, "Favicon deleted", "info")
	api.RespondSuccess(c, nil)
}
