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

// isAllowedFaviconContent 按魔数校验上传内容是否为受支持的光栅图像（review-fix S-M6）。
// 只允许 ICO/PNG/JPEG/GIF/WEBP；刻意不接受 SVG，避免内联 SVG 被当作图像提供时的 XSS 面。
func isAllowedFaviconContent(data []byte) bool {
	if len(data) < 4 {
		return false
	}
	switch {
	case data[0] == 0x00 && data[1] == 0x00 && data[2] == 0x01 && data[3] == 0x00: // ICO
		return true
	case data[0] == 0x89 && data[1] == 0x50 && data[2] == 0x4E && data[3] == 0x47: // PNG
		return true
	case data[0] == 0xFF && data[1] == 0xD8 && data[2] == 0xFF: // JPEG
		return true
	case data[0] == 0x47 && data[1] == 0x49 && data[2] == 0x46: // GIF
		return true
	case len(data) >= 12 && string(data[0:4]) == "RIFF" && string(data[8:12]) == "WEBP": // WEBP
		return true
	}
	return false
}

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
	if !isAllowedFaviconContent(data) {
		api.RespondError(c, http.StatusBadRequest, "Unsupported favicon format (allowed: ICO/PNG/JPEG/GIF/WEBP)")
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
