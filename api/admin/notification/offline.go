package notification

import (
	"strings"

	"github.com/gin-gonic/gin"
	"github.com/wait/wait/api"
	"github.com/wait/wait/database/dbcore"
	"github.com/wait/wait/database/models"
	"gorm.io/gorm/clause"
)

// POST body : []uuid
func EnableOfflineNotification(c *gin.Context) {
	var uuids []string
	if err := c.ShouldBindJSON(&uuids); err != nil {
		api.RespondErrorInternal(c, 400, "Invalid request body", err)
		return
	}
	// review-2026-11-30: return 400 instead of 500 on empty UUID slice.
	if len(uuids) == 0 {
		api.RespondError(c, 400, "At least one client UUID is required")
		return
	}
	var notifications []models.OfflineNotification
	for _, uuid := range uuids {
		uuid = strings.TrimSpace(uuid)
		if uuid == "" {
			api.RespondError(c, 400, "Client UUID cannot be empty")
			return
		}
		notifications = append(notifications, models.OfflineNotification{
			Client: uuid,
			Enable: true,
		})
	}
	err := dbcore.GetDBInstance().Model(&models.OfflineNotification{}).
		Clauses(clause.OnConflict{
			Columns:   []clause.Column{{Name: "client"}},
			DoUpdates: clause.AssignmentColumns([]string{"enable"}),
		}).
		Select("client", "enable").
		Create(notifications).Error
	if err != nil {
		api.RespondErrorInternal(c, 500, "Failed to enable offline notifications", err)
		return
	}
	api.RespondSuccess(c, nil)
}

// POST body : []uuid
func DisableOfflineNotification(c *gin.Context) {
	var uuids []string
	if err := c.ShouldBindJSON(&uuids); err != nil {
		api.RespondErrorInternal(c, 400, "Invalid request body", err)
		return
	}
	// review-2026-11-30: return 400 instead of 500 on empty UUID slice.
	if len(uuids) == 0 {
		api.RespondError(c, 400, "At least one client UUID is required")
		return
	}
	var notifications []models.OfflineNotification
	for _, uuid := range uuids {
		uuid = strings.TrimSpace(uuid)
		if uuid == "" {
			api.RespondError(c, 400, "Client UUID cannot be empty")
			return
		}
		notifications = append(notifications, models.OfflineNotification{
			Client: uuid,
			Enable: false,
		})
	}
	err := dbcore.GetDBInstance().Model(&models.OfflineNotification{}).
		Clauses(clause.OnConflict{
			Columns:   []clause.Column{{Name: "client"}},
			DoUpdates: clause.AssignmentColumns([]string{"enable"}),
		}).
		Select("client", "enable").
		Create(notifications).Error
	if err != nil {
		api.RespondErrorInternal(c, 500, "Failed to disable offline notifications", err)
		return
	}
	api.RespondSuccess(c, nil)
}

func EditOfflineNotification(c *gin.Context) {
	var notifications []models.OfflineNotification
	if err := c.ShouldBindJSON(&notifications); err != nil {
		api.RespondErrorInternal(c, 400, "Invalid request body", err)
		return
	}
	if len(notifications) == 0 {
		api.RespondError(c, 400, "At least one notification is required")
		return
	}
	for i := range notifications {
		notifications[i].Client = strings.TrimSpace(notifications[i].Client)
		if notifications[i].Client == "" {
			api.RespondError(c, 400, "Client UUID cannot be empty")
			return
		}
		if notifications[i].GracePeriod <= 0 {
			api.RespondError(c, 400, "GracePeriod must be a positive integer")
			return
		}
	}
	err := dbcore.GetDBInstance().Model(&models.OfflineNotification{}).
		Clauses(clause.OnConflict{
			Columns:   []clause.Column{{Name: "client"}},
			DoUpdates: clause.AssignmentColumns([]string{"enable", "grace_period"}),
		}).
		Select("*").
		Create(notifications).Error
	if err != nil {
		api.RespondErrorInternal(c, 500, "Failed to edit offline notifications", err)
		return
	}
	api.RespondSuccess(c, nil)
}

func ListOfflineNotifications(c *gin.Context) {
	var notifications []models.OfflineNotification
	err := dbcore.GetDBInstance().Model(&models.OfflineNotification{}).Find(&notifications).Error
	if err != nil {
		api.RespondErrorInternal(c, 500, "Failed to list offline notifications", err)
		return
	}
	api.RespondSuccess(c, notifications)
}
