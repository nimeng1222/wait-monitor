package database

import (
	"errors"
	"time"

	"github.com/wait/wait/database/dbcore"
	"github.com/wait/wait/database/models"
	"gorm.io/gorm"
)

// ListNotificationRoutes returns every route ordered by source.
func ListNotificationRoutes() []models.NotificationRoute {
	db := dbcore.GetDBInstance()
	var routes []models.NotificationRoute
	if err := db.Order("source ASC").Find(&routes).Error; err != nil {
		return nil
	}
	return routes
}

// GetNotificationRouteBySource returns the source default route (rule_id = ”).
// A missing row is reported as gorm.ErrRecordNotFound so callers can fall back
// to the legacy single-channel configuration.
func GetNotificationRouteBySource(source string) (*models.NotificationRoute, error) {
	db := dbcore.GetDBInstance()
	var route models.NotificationRoute
	if err := db.Where("source = ? AND rule_id = ?", source, "").First(&route).Error; err != nil {
		return nil, err
	}
	return &route, nil
}

// GetNotificationRouteByRule returns the rule-specific override for one source.
// A missing row is reported as gorm.ErrRecordNotFound so resolution falls
// through to the source default chain and then to the legacy single channel.
func GetNotificationRouteByRule(source, ruleID string) (*models.NotificationRoute, error) {
	db := dbcore.GetDBInstance()
	var route models.NotificationRoute
	if err := db.Where("source = ? AND rule_id = ?", source, ruleID).First(&route).Error; err != nil {
		return nil, err
	}
	return &route, nil
}

// UpsertNotificationRoute inserts or replaces the route for its (source, rule)
// pair.
func UpsertNotificationRoute(route *models.NotificationRoute) error {
	db := dbcore.GetDBInstance()
	now := models.FromTime(time.Now())
	return db.Transaction(func(tx *gorm.DB) error {
		var existing models.NotificationRoute
		err := tx.Where("source = ? AND rule_id = ?", route.Source, route.RuleID).First(&existing).Error
		switch {
		case err == nil:
			route.Id = existing.Id
			route.CreatedAt = existing.CreatedAt
			route.UpdatedAt = now
			return tx.Save(route).Error
		case errors.Is(err, gorm.ErrRecordNotFound):
			// fall through to insert below
		case err != nil:
			return err
		}
		route.CreatedAt = now
		route.UpdatedAt = now
		// GORM substitutes default:true for a false bool during Create. Restore
		// the caller's explicit value inside this transaction; API omission still
		// defaults to true before reaching this layer. review-2026-10-23 R06
		enabled := route.Enabled
		if err := tx.Create(route).Error; err != nil {
			return err
		}
		if route.Enabled != enabled {
			route.Enabled = enabled
			return tx.Model(route).Update("enabled", enabled).Error
		}
		return nil
	})
}

// DeleteNotificationRoute removes one route by (source, rule) pair. An empty
// ruleID deletes the source default; rule-specific overrides are deleted with
// their own rule id.
func DeleteNotificationRoute(source, ruleID string) error {
	db := dbcore.GetDBInstance()
	result := db.Where("source = ? AND rule_id = ?", source, ruleID).Delete(&models.NotificationRoute{})
	if result.Error != nil {
		return result.Error
	}
	if result.RowsAffected == 0 {
		return gorm.ErrRecordNotFound
	}
	return nil
}
