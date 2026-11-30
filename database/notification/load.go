package notification

import (
	"strconv"

	"github.com/wait/wait/database/dbcore"
	"github.com/wait/wait/database/models"
	"github.com/wait/wait/utils/notifier"
	"gorm.io/gorm"
)

func AddLoadNotification(clients []string, name string, metric string, threshold float32, ratio float32, interval int) (uint, error) {
	db := dbcore.GetDBInstance()
	notification := models.LoadNotification{
		Clients:   clients,
		Name:      name,
		Metric:    metric,
		Threshold: threshold,
		Ratio:     ratio,
		Interval:  interval,
	}
	if err := db.Create(&notification).Error; err != nil {
		return 0, err
	}

	return notification.Id, ReloadLoadNotificationSchedule()
}
func DeleteLoadNotification(id []uint) error {
	if len(id) == 0 {
		return gorm.ErrRecordNotFound
	}
	db := dbcore.GetDBInstance()
	// review-2026-11-30: check result.Error before RowsAffected, wrap in a
	// transaction, and remove orphan rule-specific notification_routes.
	err := db.Transaction(func(tx *gorm.DB) error {
		result := tx.Where("id IN ?", id).Delete(&models.LoadNotification{})
		if result.Error != nil {
			return result.Error
		}
		if result.RowsAffected == 0 {
			return gorm.ErrRecordNotFound
		}
		if tx.Migrator().HasTable(&models.NotificationRoute{}) {
			ruleIDs := make([]string, 0, len(id))
			for _, item := range id {
				ruleIDs = append(ruleIDs, strconv.FormatUint(uint64(item), 10))
			}
			if err := tx.Where("source = ? AND rule_id IN ?", models.NotificationRouteSourceLoad, ruleIDs).
				Delete(&models.NotificationRoute{}).Error; err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return err
	}
	return ReloadLoadNotificationSchedule()
}

func EditLoadNotification(notifications []*models.LoadNotification) error {
	if len(notifications) == 0 {
		return gorm.ErrRecordNotFound
	}
	db := dbcore.GetDBInstance()
	// review-2026-11-30: wrap batch edit in a transaction, check result.Error before
	// RowsAffected, and update explicit columns via Select so zero values (e.g.
	// empty name or threshold=0) are persisted while keeping last_notified intact.
	err := db.Transaction(func(tx *gorm.DB) error {
		for _, notification := range notifications {
			result := tx.Model(&models.LoadNotification{}).
				Where("id = ?", notification.Id).
				Select("name", "clients", "metric", "threshold", "ratio", "interval").
				Updates(notification)
			if result.Error != nil {
				return result.Error
			}
			if result.RowsAffected == 0 {
				return gorm.ErrRecordNotFound
			}
		}
		return nil
	})
	if err != nil {
		return err
	}

	return ReloadLoadNotificationSchedule()
}

func GetAllLoadNotifications() ([]models.LoadNotification, error) {
	db := dbcore.GetDBInstance()
	var notifications []models.LoadNotification
	if err := db.Find(&notifications).Error; err != nil {
		return nil, err
	}
	return notifications, nil
}

func SaveLoadNotification(record models.LoadNotification) error {
	db := dbcore.GetDBInstance()
	return db.Create(&record).Error
}

func ReloadLoadNotificationSchedule() error {
	db := dbcore.GetDBInstance()
	var loadNotifications []models.LoadNotification
	if err := db.Find(&loadNotifications).Error; err != nil {
		return err
	}
	return notifier.ReloadLoadNotificationSchedule(loadNotifications)
}
