package notification

import (
	"strconv"
	"testing"
	"time"

	"github.com/wait/wait/database/dbcore"
	"github.com/wait/wait/database/models"
	"gorm.io/gorm"
)

// review-2026-11-30: DeleteLoadNotification removes orphan rule-specific
// notification_routes and handles empty input / not-found cleanly;
// EditLoadNotification persists zero values inside a transaction while
// preserving LastNotified.
func TestLoadNotificationEditZeroValuesAndDeleteRouteCleanup(t *testing.T) {
	db := dbcore.GetDBInstance()
	if err := db.AutoMigrate(&models.LoadNotification{}, &models.NotificationRoute{}); err != nil {
		t.Fatal(err)
	}

	lastNotified := models.FromTime(time.Now().Truncate(time.Second).Add(-10 * time.Minute))
	rule := models.LoadNotification{
		Name:         "high-cpu",
		Clients:      models.StringArray{"node-1"},
		Metric:       "cpu",
		Threshold:    85,
		Ratio:        0.8,
		Interval:     5,
		LastNotified: lastNotified,
	}
	if err := db.Create(&rule).Error; err != nil {
		t.Fatal(err)
	}
	ruleIDStr := strconv.FormatUint(uint64(rule.Id), 10)
	t.Cleanup(func() {
		_ = db.Where("id = ?", rule.Id).Delete(&models.LoadNotification{}).Error
		_ = db.Where("source = ? AND rule_id = ?", "load", ruleIDStr).Delete(&models.NotificationRoute{}).Error
	})

	// Attach a rule-specific notification_route that must be cleaned on delete.
	if err := db.Create(&models.NotificationRoute{Source: "load", RuleID: ruleIDStr, Enabled: true}).Error; err != nil {
		t.Fatal(err)
	}

	// EditLoadNotification with explicit zero values (Name="" and Threshold=0).
	updated := &models.LoadNotification{
		Id:        rule.Id,
		Name:      "",
		Clients:   models.StringArray{"node-2"},
		Metric:    "ram",
		Threshold: 0,
		Ratio:     0.5,
		Interval:  10,
	}
	if err := EditLoadNotification([]*models.LoadNotification{updated}); err != nil {
		t.Fatalf("EditLoadNotification: %v", err)
	}

	var stored models.LoadNotification
	if err := db.First(&stored, rule.Id).Error; err != nil {
		t.Fatal(err)
	}
	if stored.Name != "" || stored.Threshold != 0 || stored.Metric != "ram" {
		t.Fatalf("EditLoadNotification failed to persist zero values: %+v", stored)
	}
	if !stored.LastNotified.ToTime().Equal(lastNotified.ToTime()) {
		t.Fatalf("EditLoadNotification clobbered LastNotified: got %v, want %v", stored.LastNotified, lastNotified)
	}

	// Empty delete returns ErrRecordNotFound cleanly without executing empty IN ().
	if err := DeleteLoadNotification(nil); err != gorm.ErrRecordNotFound {
		t.Fatalf("expected gorm.ErrRecordNotFound on empty DeleteLoadNotification, got %v", err)
	}

	// Delete non-existent ID returns gorm.ErrRecordNotFound.
	if err := DeleteLoadNotification([]uint{99999999}); err != gorm.ErrRecordNotFound {
		t.Fatalf("expected ErrRecordNotFound, got %v", err)
	}

	// Delete the real rule -> removes both rule and orphan notification_route.
	if err := DeleteLoadNotification([]uint{rule.Id}); err != nil {
		t.Fatalf("DeleteLoadNotification: %v", err)
	}
	var routeCount int64
	db.Model(&models.NotificationRoute{}).Where("source = ? AND rule_id = ?", "load", ruleIDStr).Count(&routeCount)
	if routeCount != 0 {
		t.Fatalf("expected orphan load notification_route to be deleted, got %d", routeCount)
	}
}
