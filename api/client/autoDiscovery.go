package client

import (
	"crypto/subtle"
	"net/http"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/gin-gonic/gin"
	"github.com/wait/wait/api"
	"github.com/wait/wait/config"
	"github.com/wait/wait/database/auditlog"
	"github.com/wait/wait/database/clients"
	"github.com/wait/wait/utils"
)

const maxAutoDiscoveryNameLen = 64

func validateAutoDiscoveryName(raw string) (string, bool) {
	// review-2026-11-30 N19: reject control characters and bound length <= 64.
	for _, r := range raw {
		if unicode.IsControl(r) {
			return "", false
		}
	}
	trimmed := strings.TrimSpace(raw)
	if utf8.RuneCountInString(trimmed) > maxAutoDiscoveryNameLen || len(trimmed) > 95 {
		return "", false
	}
	return trimmed, true
}

func RegisterClient(c *gin.Context) {
	auth := c.GetHeader("Authorization")
	if auth == "" {
		api.RespondError(c, 403, "Invalid AutoDiscovery Key")
		return
	}
	AutoDiscoveryKey, err := config.GetAs[string](config.AutoDiscoveryKeyKey, "")
	if err != nil {
		api.RespondErrorInternal(c, 500, "Failed to get AutoDiscovery Key", err)
		return
	}
	expectedAuth := "Bearer " + AutoDiscoveryKey
	if AutoDiscoveryKey == "" ||
		len(AutoDiscoveryKey) < 12 ||
		subtle.ConstantTimeCompare([]byte(expectedAuth), []byte(auth)) != 1 {

		api.RespondError(c, 403, "Invalid AutoDiscovery Key")
		return
	}
	name, valid := validateAutoDiscoveryName(c.Query("name"))
	if !valid {
		api.RespondError(c, http.StatusBadRequest, "Invalid client name")
		return
	}
	if name == "" {
		name = utils.GenerateRandomString(8)
	}
	name = "Auto-" + name
	uuid, token, err := clients.CreateClientWithName(name)
	if err != nil {
		api.RespondErrorInternal(c, 500, "Failed to create client", err)
		return
	}
	// review-2026-11-30 N19: record audit entry for auto-registered clients.
	auditlog.Log(c.ClientIP(), uuid, "auto-register client:"+name, "info")
	api.RespondSuccess(c, gin.H{"uuid": uuid, "token": token})
}
