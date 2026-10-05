package database

import (
	"errors"
	"path/filepath"
	"testing"

	"github.com/wait/wait/cmd/flags"
	"github.com/wait/wait/database/dbcore"
	"github.com/wait/wait/database/models"
	"gorm.io/gorm"
)

func setupNotificationRouteDB(t *testing.T) {
	t.Helper()
	if flags.DatabaseFile == "" {
		flags.DatabaseFile = filepath.Join(t.TempDir(), "wait.db")
	}
	db := dbcore.GetDBInstance()
	if db == nil {
		t.Fatal("database not initialized")
	}
	if err := db.AutoMigrate(&models.NotificationRoute{}); err != nil {
		t.Fatalf("automigrate notification_routes: %v", err)
	}
	t.Cleanup(func() {
		db.Exec("DELETE FROM notification_routes")
	})
}

func TestUpsertAndGetNotificationRoute(t *testing.T) {
	setupNotificationRouteDB(t)

	route := models.NotificationRoute{
		Source:              models.NotificationRouteSourceOffline,
		Enabled:             true,
		Providers:           models.StringArray{"telegram", "email"},
		EscalationProviders: models.StringArray{"webhook"},
		EscalationMinutes:   15,
		CooldownSeconds:     300,
	}
	if err := UpsertNotificationRoute(&route); err != nil {
		t.Fatalf("UpsertNotificationRoute: %v", err)
	}
	if route.Id == 0 {
		t.Fatal("upsert did not assign an id")
	}

	stored, err := GetNotificationRouteBySource(models.NotificationRouteSourceOffline)
	if err != nil {
		t.Fatalf("GetNotificationRouteBySource: %v", err)
	}
	if len(stored.Providers) != 2 || stored.Providers[0] != "telegram" || stored.Providers[1] != "email" {
		t.Fatalf("provider order was not preserved: %v", stored.Providers)
	}
	if stored.EscalationMinutes != 15 || stored.CooldownSeconds != 300 {
		t.Fatalf("escalation/cooldown not persisted: %#v", stored)
	}

	// 同 source 再次 upsert 必须更新而不是插入新行。
	updated := *stored
	updated.Providers = models.StringArray{"email"}
	updated.EscalationMinutes = 30
	if err := UpsertNotificationRoute(&updated); err != nil {
		t.Fatalf("UpsertNotificationRoute update: %v", err)
	}
	all := ListNotificationRoutes()
	if len(all) != 1 {
		t.Fatalf("routes count = %d, want 1 (upsert must not duplicate)", len(all))
	}
	reloaded, err := GetNotificationRouteBySource(models.NotificationRouteSourceOffline)
	if err != nil {
		t.Fatalf("reload route: %v", err)
	}
	if len(reloaded.Providers) != 1 || reloaded.Providers[0] != "email" || reloaded.EscalationMinutes != 30 {
		t.Fatalf("route was not updated in place: %#v", reloaded)
	}
}

func TestGetNotificationRouteBySourceMissing(t *testing.T) {
	setupNotificationRouteDB(t)
	_, err := GetNotificationRouteBySource(models.NotificationRouteSourceTraffic)
	if !errors.Is(err, gorm.ErrRecordNotFound) {
		t.Fatalf("missing route error = %v, want gorm.ErrRecordNotFound", err)
	}
}

func TestDeleteNotificationRoute(t *testing.T) {
	setupNotificationRouteDB(t)
	route := models.NotificationRoute{Source: models.NotificationRouteSourceLoad, Enabled: true,
		Providers: models.StringArray{"telegram"}}
	if err := UpsertNotificationRoute(&route); err != nil {
		t.Fatalf("upsert: %v", err)
	}
	if err := DeleteNotificationRoute(models.NotificationRouteSourceLoad, ""); err != nil {
		t.Fatalf("delete: %v", err)
	}
	if _, err := GetNotificationRouteBySource(models.NotificationRouteSourceLoad); !errors.Is(err, gorm.ErrRecordNotFound) {
		t.Fatalf("route still present after delete: %v", err)
	}
	if err := DeleteNotificationRoute(models.NotificationRouteSourceLoad, ""); !errors.Is(err, gorm.ErrRecordNotFound) {
		t.Fatalf("second delete error = %v, want gorm.ErrRecordNotFound", err)
	}
}

// 规则覆盖：同一 source 可以同时存在来源默认链与具体规则链，互不干扰。
func TestRuleOverrideRouteCoexistsWithSourceDefault(t *testing.T) {
	setupNotificationRouteDB(t)

	sourceRoute := models.NotificationRoute{Source: models.NotificationRouteSourceLoad, Enabled: true,
		Providers: models.StringArray{"telegram"}}
	if err := UpsertNotificationRoute(&sourceRoute); err != nil {
		t.Fatalf("upsert source default: %v", err)
	}
	ruleRoute := models.NotificationRoute{Source: models.NotificationRouteSourceLoad, RuleID: "7", Enabled: true,
		Providers: models.StringArray{"email", "webhook"}, EscalationProviders: models.StringArray{"email"},
		EscalationMinutes: 15}
	if err := UpsertNotificationRoute(&ruleRoute); err != nil {
		t.Fatalf("upsert rule override: %v", err)
	}

	storedSource, err := GetNotificationRouteBySource(models.NotificationRouteSourceLoad)
	if err != nil {
		t.Fatalf("read source default: %v", err)
	}
	if len(storedSource.Providers) != 1 || storedSource.Providers[0] != "telegram" {
		t.Fatalf("source default changed by the rule override: %v", storedSource.Providers)
	}

	storedRule, err := GetNotificationRouteByRule(models.NotificationRouteSourceLoad, "7")
	if err != nil {
		t.Fatalf("read rule override: %v", err)
	}
	if len(storedRule.Providers) != 2 || storedRule.Providers[0] != "email" || storedRule.Providers[1] != "webhook" {
		t.Fatalf("rule override order not preserved: %v", storedRule.Providers)
	}
	if _, err := GetNotificationRouteByRule(models.NotificationRouteSourceLoad, "8"); !errors.Is(err, gorm.ErrRecordNotFound) {
		t.Fatalf("missing rule override error = %v, want gorm.ErrRecordNotFound", err)
	}

	// 删除规则覆盖后，来源默认链仍在。
	if err := DeleteNotificationRoute(models.NotificationRouteSourceLoad, "7"); err != nil {
		t.Fatalf("delete rule override: %v", err)
	}
	if _, err := GetNotificationRouteByRule(models.NotificationRouteSourceLoad, "7"); !errors.Is(err, gorm.ErrRecordNotFound) {
		t.Fatalf("rule override still present: %v", err)
	}
	if _, err := GetNotificationRouteBySource(models.NotificationRouteSourceLoad); err != nil {
		t.Fatalf("source default removed with the rule override: %v", err)
	}

	// 重新创建后再 upsert 同一 (source, rule)：必须是更新而不是新行。
	recreated := models.NotificationRoute{Source: models.NotificationRouteSourceLoad, RuleID: "7", Enabled: true,
		Providers: models.StringArray{"email", "webhook"}, EscalationProviders: models.StringArray{"email"},
		EscalationMinutes: 15}
	if err := UpsertNotificationRoute(&recreated); err != nil {
		t.Fatalf("recreate rule override: %v", err)
	}
	again := recreated
	again.Providers = models.StringArray{"webhook"}
	if err := UpsertNotificationRoute(&again); err != nil {
		t.Fatalf("re-upsert rule override: %v", err)
	}
	routes := ListNotificationRoutes()
	if len(routes) != 2 {
		t.Fatalf("routes = %d after re-upsert, want 2 (source default + rule override)", len(routes))
	}
	updated, err := GetNotificationRouteByRule(models.NotificationRouteSourceLoad, "7")
	if err != nil {
		t.Fatalf("read updated rule: %v", err)
	}
	if len(updated.Providers) != 1 || updated.Providers[0] != "webhook" {
		t.Fatalf("re-upsert did not update in place: %v", updated.Providers)
	}
}

func TestNotificationRouteSourcesEnumeration(t *testing.T) {
	for _, source := range []string{"offline", "load", "traffic", "expire", "renewal", "subscription", "session", "synthetic", "generic"} {
		if !models.IsValidNotificationRouteSource(source) {
			t.Errorf("source %q rejected", source)
		}
	}
	if models.IsValidNotificationRouteSource("nope") {
		t.Error("unknown source accepted")
	}
}
