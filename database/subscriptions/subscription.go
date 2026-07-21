package subscriptions

import (
	"fmt"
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

// SubscriptionUpdateInput 定义允许通过 EditSubscription 接口更新的字段白名单。
// 防止 mass assignment 风险（review-2026-07-21 N5）：未来给 Subscription 加列时
// 不会自动暴露给此接口。
type SubscriptionUpdateInput struct {
	SubscriptionName *string    `json:"subscription_name,omitempty"`
	PlanName         *string    `json:"plan_name,omitempty"`
	Price            *float64   `json:"price,omitempty"`
	BillingCycle     *int       `json:"billing_cycle,omitempty"`
	Currency         *string    `json:"currency,omitempty"`
	AutoRenewal      *bool      `json:"auto_renewal,omitempty"`
	NextRenewalAt    *time.Time `json:"next_renewal_at,omitempty"`
}

// ToMap 转为 GORM Updates 可用的 map，仅包含显式设置的字段。
func (u *SubscriptionUpdateInput) ToMap() map[string]interface{} {
	updates := map[string]interface{}{}
	if u.SubscriptionName != nil {
		updates["subscription_name"] = *u.SubscriptionName
	}
	if u.PlanName != nil {
		updates["plan_name"] = *u.PlanName
	}
	if u.Price != nil {
		updates["price"] = *u.Price
	}
	if u.BillingCycle != nil {
		updates["billing_cycle"] = *u.BillingCycle
	}
	if u.Currency != nil {
		updates["currency"] = *u.Currency
	}
	if u.AutoRenewal != nil {
		updates["auto_renewal"] = *u.AutoRenewal
	}
	if u.NextRenewalAt != nil {
		updates["next_renewal_at"] = models.FromTime(*u.NextRenewalAt)
	}
	return updates
}

// UpdateSubscriptionFields 使用字段白名单更新订阅（推荐用法，替代 UpdateSubscription）。
func UpdateSubscriptionFields(id uint, input SubscriptionUpdateInput) error {
	db := dbcore.GetDBInstance()
	// 验证 id 存在
	if _, err := GetSubscriptionByID(id); err != nil {
		return err
	}

	updates := input.ToMap()
	if len(updates) == 0 {
		return nil // 无字段需要更新
	}

	updates["updated_at"] = models.FromTime(time.Now())

	// 旧库兼容：若 auto_renewal 列不存在则移除
	if _, exists := updates["auto_renewal"]; exists && !db.Migrator().HasColumn(&models.Subscription{}, "auto_renewal") {
		delete(updates, "auto_renewal")
	}

	if len(updates) == 1 { // 只剩 updated_at
		return nil
	}

	return db.Model(&models.Subscription{}).Where("id = ?", id).Updates(updates).Error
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
