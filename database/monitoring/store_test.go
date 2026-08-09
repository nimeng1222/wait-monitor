package monitoring

import (
	"testing"
	"time"

	"github.com/wait/wait/database/models"
	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
)

func setupMonitoringTestDB(t *testing.T) *gorm.DB {
	t.Helper()
	db, err := gorm.Open(sqlite.Open("file:"+t.Name()+"?mode=memory&cache=shared"), &gorm.Config{})
	if err != nil {
		t.Fatal(err)
	}
	if err := db.AutoMigrate(&models.OpenAIRelay{}, &models.SyntheticCheck{}, &models.SyntheticResult{}, &models.Incident{}, &models.MaintenanceWindow{}); err != nil {
		t.Fatal(err)
	}
	original := getDB
	getDB = func() *gorm.DB { return db }
	t.Cleanup(func() { getDB = original })
	return db
}

func testCheck() models.SyntheticCheck {
	return models.SyntheticCheck{Name: "checkout", Type: "http", Target: "https://example.com/health", Method: "GET",
		ExpectedStatus: 200, IntervalSeconds: 60, TimeoutSeconds: 10, FailureThreshold: 2,
		RecoveryThreshold: 2, CooldownSeconds: 1800, NotificationEnabled: true, Enabled: true}
}

func TestRecordResultNotificationDisabledStillTracksImmediateStatusAndIncident(t *testing.T) {
	db := setupMonitoringTestDB(t)
	check := testCheck()
	check.FailureThreshold = 1
	check.RecoveryThreshold = 1
	check.NotificationEnabled = false
	if err := CreateCheck(&check); err != nil {
		t.Fatal(err)
	}
	var stored models.SyntheticCheck
	if err := db.First(&stored, check.Id).Error; err != nil {
		t.Fatal(err)
	}
	if stored.NotificationEnabled {
		t.Fatal("explicitly disabled notifications were not persisted")
	}

	now := time.Now().UTC().Truncate(time.Second)
	if notification, err := RecordResult(check.Id, models.SyntheticResult{Success: false, Message: "timeout"}, now); err != nil || notification != nil {
		t.Fatalf("failure notification=%v err=%v", notification, err)
	}
	if err := db.First(&stored, check.Id).Error; err != nil {
		t.Fatal(err)
	}
	if stored.LastSuccess || stored.ConsecutiveFailures != 1 || stored.LastStatus != "service_error" {
		t.Fatalf("failure status was not immediate: %#v", stored)
	}
	var incident models.Incident
	if err := db.Where("fingerprint = ?", "synthetic:"+uintString(check.Id)).First(&incident).Error; err != nil {
		t.Fatal(err)
	}
	if incident.Status != "open" {
		t.Fatalf("incident status=%q", incident.Status)
	}

	if notification, err := RecordResult(check.Id, models.SyntheticResult{Success: true, Message: "ok"}, now.Add(time.Second)); err != nil || notification != nil {
		t.Fatalf("recovery notification=%v err=%v", notification, err)
	}
	if err := db.First(&stored, check.Id).Error; err != nil {
		t.Fatal(err)
	}
	if !stored.LastSuccess || stored.ConsecutiveFailures != 0 || stored.LastStatus != "healthy" {
		t.Fatalf("recovery status was not immediate: %#v", stored)
	}
	if err := db.First(&incident, incident.Id).Error; err != nil {
		t.Fatal(err)
	}
	if incident.Status != "resolved" {
		t.Fatalf("incident was not resolved while notifications were disabled: %#v", incident)
	}
}

func TestRecordResultDeduplicatesAndRecoversIncident(t *testing.T) {
	db := setupMonitoringTestDB(t)
	check := testCheck()
	if err := db.Create(&check).Error; err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC().Truncate(time.Second)
	failure := models.SyntheticResult{Success: false, Message: "status 503", LatencyMS: 25}

	if notification, err := RecordResult(check.Id, failure, now); err != nil || notification != nil {
		t.Fatalf("first failure notification=%v err=%v", notification, err)
	}
	if notification, err := RecordResult(check.Id, failure, now.Add(time.Second)); err != nil || notification == nil {
		t.Fatalf("threshold failure notification=%v err=%v", notification, err)
	}
	if notification, err := RecordResult(check.Id, failure, now.Add(2*time.Second)); err != nil || notification != nil {
		t.Fatalf("cooldown failure notification=%v err=%v", notification, err)
	}

	var incident models.Incident
	if err := db.Where("fingerprint = ?", "synthetic:"+"1").First(&incident).Error; err != nil {
		t.Fatal(err)
	}
	if incident.Status != "open" || incident.OccurrenceCount != 2 {
		t.Fatalf("incident status=%q occurrences=%d", incident.Status, incident.OccurrenceCount)
	}

	success := models.SyntheticResult{Success: true, Message: "ok", LatencyMS: 12}
	if notification, err := RecordResult(check.Id, success, now.Add(3*time.Second)); err != nil || notification != nil {
		t.Fatalf("first recovery notification=%v err=%v", notification, err)
	}
	if notification, err := RecordResult(check.Id, success, now.Add(4*time.Second)); err != nil || notification == nil {
		t.Fatalf("recovery threshold notification=%v err=%v", notification, err)
	}
	if err := db.First(&incident, incident.Id).Error; err != nil {
		t.Fatal(err)
	}
	if incident.Status != "resolved" || incident.ResolvedAt.ToTime().IsZero() {
		t.Fatalf("incident was not resolved: %#v", incident)
	}
}

func TestRecordResultMaintenanceSuppressesIncident(t *testing.T) {
	db := setupMonitoringTestDB(t)
	check := testCheck()
	check.FailureThreshold = 1
	if err := db.Create(&check).Error; err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC().Truncate(time.Second)
	window := models.MaintenanceWindow{Name: "deploy", StartsAt: models.FromTime(now.Add(-time.Minute)), EndsAt: models.FromTime(now.Add(time.Minute)), Enabled: true}
	if err := db.Create(&window).Error; err != nil {
		t.Fatal(err)
	}
	notification, err := RecordResult(check.Id, models.SyntheticResult{Success: false, Message: "timeout"}, now)
	if err != nil {
		t.Fatal(err)
	}
	if notification != nil {
		t.Fatalf("maintenance emitted notification: %#v", notification)
	}
	var count int64
	if err := db.Model(&models.Incident{}).Count(&count).Error; err != nil {
		t.Fatal(err)
	}
	if count != 0 {
		t.Fatalf("maintenance created %d incidents", count)
	}
}

func TestRecordExternalIncidentLifecycle(t *testing.T) {
	db := setupMonitoringTestDB(t)
	now := time.Now().UTC().Truncate(time.Second)
	transition, err := RecordExternalIncident("offline:node-a", "offline", "node-a", "node-a", "node-a offline", "offline", "critical", true, now)
	if err != nil || !transition.Changed || transition.Suppressed {
		t.Fatalf("open transition=%#v err=%v", transition, err)
	}
	transition, err = RecordExternalIncident("offline:node-a", "offline", "node-a", "node-a", "node-a offline", "online", "critical", false, now.Add(time.Minute))
	if err != nil || !transition.Changed {
		t.Fatalf("resolve transition=%#v err=%v", transition, err)
	}
	var incident models.Incident
	if err := db.Where("fingerprint = ?", "offline:node-a").First(&incident).Error; err != nil {
		t.Fatal(err)
	}
	if incident.Status != "resolved" {
		t.Fatalf("incident status = %q", incident.Status)
	}
}

func TestRecordExternalIncidentHonorsNodeMaintenanceScope(t *testing.T) {
	db := setupMonitoringTestDB(t)
	now := time.Now().UTC().Truncate(time.Second)
	window := models.MaintenanceWindow{Name: "node deploy", StartsAt: models.FromTime(now.Add(-time.Minute)),
		EndsAt: models.FromTime(now.Add(time.Minute)), NodeUUIDs: models.StringArray{"node-a"}, Enabled: true}
	if err := db.Create(&window).Error; err != nil {
		t.Fatal(err)
	}
	transition, err := RecordExternalIncident("offline:node-a", "offline", "node-a", "node-a", "offline", "offline", "critical", true, now)
	if err != nil || !transition.Suppressed || transition.Changed {
		t.Fatalf("maintained node transition=%#v err=%v", transition, err)
	}
	transition, err = RecordExternalIncident("offline:node-b", "offline", "node-b", "node-b", "offline", "offline", "critical", true, now)
	if err != nil || transition.Suppressed || !transition.Changed {
		t.Fatalf("unscoped node transition=%#v err=%v", transition, err)
	}
}
