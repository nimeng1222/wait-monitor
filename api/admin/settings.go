package admin

import (
	"fmt"
	"strings"

	"github.com/wait/wait/api"
	"github.com/wait/wait/config"
	"github.com/wait/wait/database/auditlog"
	"github.com/wait/wait/database/records"
	"github.com/wait/wait/database/tasks"

	"github.com/gin-gonic/gin"
)

const maxCustomInjectionLength = 16 * 1024

func validateSettingsUpdate(cfg map[string]interface{}) error {
	for _, key := range []string{config.CustomHeadKey, config.CustomBodyKey} {
		raw, exists := cfg[key]
		if !exists {
			continue
		}
		value, ok := raw.(string)
		if !ok {
			return fmt.Errorf("%s must be a string", key)
		}
		if len(value) > maxCustomInjectionLength {
			return fmt.Errorf("%s exceeds %d bytes", key, maxCustomInjectionLength)
		}
	}
	return nil
}

// GetSettings 获取自定义配置
func GetSettings(c *gin.Context) {
	cst, err := config.GetAll()
	if err != nil {
		api.RespondError(c, 500, "Failed to get settings: "+err.Error())
		return
	}
	delete(cst, config.ApiKeyHashKey)
	cst[config.ApiKeyKey] = ""
	api.RespondSuccess(c, cst)
}

// EditSettings 更新自定义配置
func EditSettings(c *gin.Context) {
	cfg := make(map[string]interface{})
	if err := c.ShouldBindJSON(&cfg); err != nil {
		api.RespondError(c, 400, "Invalid or missing request body: "+err.Error())
		return
	}

	if rawAPIKey, exists := cfg[config.ApiKeyKey]; exists {
		apiKey, ok := rawAPIKey.(string)
		if !ok {
			api.RespondError(c, 400, fmt.Sprintf("Invalid request body: %s must be a string", config.ApiKeyKey))
			return
		}
		if err := config.StoreAPIKey(strings.TrimSpace(apiKey)); err != nil {
			api.RespondError(c, 500, "Failed to update settings: "+err.Error())
			return
		}
		delete(cfg, config.ApiKeyKey)
	}
	if err := validateSettingsUpdate(cfg); err != nil {
		api.RespondError(c, 400, "Invalid settings payload: "+err.Error())
		return
	}

	if err := config.SetMany(cfg); err != nil {
		api.RespondError(c, 500, "Failed to update settings: "+err.Error())
		return
	}

	uuid, _ := c.Get("uuid")
	message := "update settings: "
	for key := range cfg {
		message += key + ", "
	}
	if len(message) > 2 {
		message = message[:len(message)-2]
	}
	auditlog.Log(c.ClientIP(), uuid.(string), message, "info")
	api.RespondSuccess(c, nil)
}

func ClearAllRecords(c *gin.Context) {
	records.DeleteAll()
	tasks.DeleteAllPingRecords()
	uuid, _ := c.Get("uuid")
	auditlog.Log(c.ClientIP(), uuid.(string), "clear all records", "info")
	api.RespondSuccess(c, nil)
}
