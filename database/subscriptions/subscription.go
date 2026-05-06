package subscriptions

import (
	"fmt"
	"strings"
	"time"

	"github.com/wait/wait/database/dbcore"
	"github.com/wait/wait/database/models"
)

// CreateSubscription 创建新订阅
func CreateSubscription(sub models.Subscription) (uint, error) {
	db := dbcore.GetDBInstance()
	if sub.Currency == "" {
		sub.Currency = "$"
	}
	sub.CreatedAt = models.FromTime(time.Now())
	sub.UpdatedAt = models.FromTime(time.Now())
	err := db.Create(&sub).Error
	if err != nil {
		return 0, err
	}
	return sub.ID, nil
}

// GetSubscriptionByID 根据 ID 获取订阅
func GetSubscriptionByID(id uint) (models.Subscription, error) {
	db := dbcore.GetDBInstance()
	var sub models.Subscription
	err := db.Where("id = ?", id).First(&sub).Error
	if err != nil {
		if err.Error() == "record not found" {
			return models.Subscription{}, fmt.Errorf("subscription not found: %d", id)
		}
		return models.Subscription{}, err
	}
	return sub, nil
}

// GetAllSubscriptions 获取所有订阅列表
func GetAllSubscriptions() ([]models.Subscription, error) {
	db := dbcore.GetDBInstance()
	var subs []models.Subscription
	err := db.Order("id ASC").Find(&subs).Error
	if err != nil {
		return nil, err
	}
	return subs, nil
}

// UpdateSubscription 更新订阅信息
func UpdateSubscription(id uint, updates map[string]interface{}) error {
	db := dbcore.GetDBInstance()
	// 验证 id 存在
	if _, err := GetSubscriptionByID(id); err != nil {
		return err
	}

	if _, exists := updates["auto_renewal"]; exists && !db.Migrator().HasColumn(&models.Subscription{}, "auto_renewal") {
		updates = sanitizeLegacyUpdates(updates)
	}

	updates["updated_at"] = models.FromTime(time.Now())
	err := db.Model(&models.Subscription{}).Where("id = ?", id).Updates(updates).Error
	if err != nil {
		if strings.Contains(err.Error(), "no such column: auto_renewal") {
			updates = sanitizeLegacyUpdates(updates)
			if len(updates) == 1 {
				return nil
			}
			return db.Model(&models.Subscription{}).Where("id = ?", id).Updates(updates).Error
		}
		return err
	}
	return nil
}

func sanitizeLegacyUpdates(updates map[string]interface{}) map[string]interface{} {
	next := make(map[string]interface{}, len(updates))
	for k, v := range updates {
		if k == "auto_renewal" {
			continue
		}
		next[k] = v
	}
	return next
}

// DeleteSubscription 删除订阅
func DeleteSubscription(id uint) error {
	db := dbcore.GetDBInstance()
	err := db.Delete(&models.Subscription{}, "id = ?", id).Error
	if err != nil {
		return err
	}
	return nil
}
