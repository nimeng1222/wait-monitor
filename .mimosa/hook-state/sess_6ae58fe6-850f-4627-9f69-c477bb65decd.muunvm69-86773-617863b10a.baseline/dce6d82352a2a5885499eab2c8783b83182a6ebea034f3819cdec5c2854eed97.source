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
	if err := db.AutoMigrate(&models.OpenAIRelay{}, &models.SyntheticCheck{}, &models.SyntheticResult{},
		&models.Incident{}, &models.IncidentEvent{}, &models.MaintenanceWindow{},
		&models.LoadNotification{}, &models.OfflineNotification{}, &models.PingTask{}); err != nil {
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
	check.RecoveryNotificationEnabled = false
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

func TestCreateCheckPersistsRecoveryNotificationDisabled(t *testing.T) {
	db := setupMonitoringTestDB(t)
	check := testCheck()
	check.RecoveryNotificationEnabled = false
	if err := CreateCheck(&check); err != nil {
		t.Fatal(err)
	}
	var stored models.SyntheticCheck
	if err := db.First(&stored, check.Id).Error; err != nil {
		t.Fatal(err)
	}
	if stored.RecoveryNotificationEnabled {
		t.Fatal("explicitly disabled recovery notifications were not persisted")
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
	alert, err := RecordResult(check.Id, failure, now.Add(time.Second))
	if err != nil || alert == nil {
		t.Fatalf("threshold failure notification=%v err=%v", alert, err)
	}
	var beforeDelivery models.Incident
	if err := db.Where("fingerprint = ?", "synthetic:1").First(&beforeDelivery).Error; err != nil {
		t.Fatal(err)
	}
	if beforeDelivery.NotificationSent || beforeDelivery.NotificationCount != 0 || !beforeDelivery.LastNotifiedAt.ToTime().IsZero() {
		t.Fatalf("delivery was recorded before sender success: %#v", beforeDelivery)
	}
	var beforeDeliveryCheck models.SyntheticCheck
	if err := db.First(&beforeDeliveryCheck, check.Id).Error; err != nil {
		t.Fatal(err)
	}
	if !beforeDeliveryCheck.LastNotifiedAt.ToTime().IsZero() {
		t.Fatalf("check cooldown started before sender success: %#v", beforeDeliveryCheck)
	}
	if err := ConfirmSyntheticNotification(*alert, now.Add(time.Second)); err != nil {
		t.Fatal(err)
	}
	if err := ConfirmSyntheticNotification(*alert, now.Add(time.Second)); err != nil {
		t.Fatalf("idempotent alert confirmation failed: %v", err)
	}
	if notification, err := RecordResult(check.Id, failure, now.Add(2*time.Second)); err != nil || notification != nil {
		t.Fatalf("cooldown failure notification=%v err=%v", notification, err)
	}

	var incident models.Incident
	if err := db.Where("fingerprint = ?", "synthetic:"+"1").First(&incident).Error; err != nil {
		t.Fatal(err)
	}
	if incident.Status != "open" || incident.OccurrenceCount != 3 || incident.NotificationCount != 1 {
		t.Fatalf("incident status=%q occurrences=%d", incident.Status, incident.OccurrenceCount)
	}

	success := models.SyntheticResult{Success: true, Message: "ok", LatencyMS: 12}
	if notification, err := RecordResult(check.Id, success, now.Add(3*time.Second)); err != nil || notification != nil {
		t.Fatalf("first-success recovery notification=%v err=%v", notification, err)
	}
	if err := db.First(&incident, incident.Id).Error; err != nil {
		t.Fatal(err)
	}
	if incident.Status != "resolved" || incident.ResolvedAt.ToTime().IsZero() || !incident.RecoveryNotificationPending {
		t.Fatalf("incident was not resolved: %#v", incident)
	}
	recovery, err := RecordResult(check.Id, success, now.Add(4*time.Second))
	if err != nil || recovery == nil {
		t.Fatalf("threshold recovery notification=%v err=%v", recovery, err)
	}
	if err := db.First(&incident, incident.Id).Error; err != nil {
		t.Fatal(err)
	}
	if !incident.RecoveryNotificationPending || incident.RecoveryNotificationSent || incident.NotificationCount != 1 {
		t.Fatalf("recovery was recorded before sender success: %#v", incident)
	}
	if err := ConfirmSyntheticNotification(*recovery, now.Add(4*time.Second)); err != nil {
		t.Fatal(err)
	}
	if err := ConfirmSyntheticNotification(*recovery, now.Add(4*time.Second)); err != nil {
		t.Fatalf("idempotent recovery confirmation failed: %v", err)
	}
	if err := db.First(&incident, incident.Id).Error; err != nil {
		t.Fatal(err)
	}
	if incident.RecoveryNotificationPending || !incident.RecoveryNotificationSent || incident.NotificationCount != 2 {
		t.Fatalf("recovery notification state=%#v", incident)
	}
	var notificationEvents int64
	if err := db.Model(&models.IncidentEvent{}).
		Where("incident_id = ? AND type = ?", incident.Id, "notification_sent").Count(&notificationEvents).Error; err != nil {
		t.Fatal(err)
	}
	if notificationEvents != 2 {
		t.Fatalf("notification event count=%d, want 2", notificationEvents)
	}
}

func TestConfirmSyntheticAlertAfterRecoveryQueuesRecoveryNotification(t *testing.T) {
	db := setupMonitoringTestDB(t)
	check := testCheck()
	check.FailureThreshold = 1
	check.RecoveryThreshold = 1
	check.RecoveryNotificationEnabled = true
	if err := db.Create(&check).Error; err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC().Truncate(time.Second)
	alert, err := RecordResult(check.Id, models.SyntheticResult{Success: false, Message: "timeout"}, now)
	if err != nil || alert == nil {
		t.Fatalf("alert=%v err=%v", alert, err)
	}
	if notification, err := RecordResult(check.Id, models.SyntheticResult{Success: true, Message: "ok"}, now.Add(time.Second)); err != nil || notification != nil {
		t.Fatalf("recovery before alert delivery=%v err=%v", notification, err)
	}

	var incident models.Incident
	if err := db.First(&incident, alert.IncidentID).Error; err != nil {
		t.Fatal(err)
	}
	if incident.Status != "resolved" || incident.RecoveryNotificationPending {
		t.Fatalf("pre-confirm recovery state=%#v", incident)
	}
	if err := ConfirmSyntheticNotification(*alert, now.Add(2*time.Second)); err != nil {
		t.Fatal(err)
	}
	if err := db.First(&incident, alert.IncidentID).Error; err != nil {
		t.Fatal(err)
	}
	if !incident.RecoveryNotificationPending || !incident.NotificationSent {
		t.Fatalf("late alert did not queue recovery: %#v", incident)
	}
	recovery, err := RecordResult(check.Id, models.SyntheticResult{Success: true, Message: "ok"}, now.Add(3*time.Second))
	if err != nil || recovery == nil || recovery.Kind != NotificationKindRecovery {
		t.Fatalf("recovery=%#v err=%v", recovery, err)
	}
}

func TestRecordResultMuteUntilRecoverySuppressesRecoveryNotification(t *testing.T) {
	db := setupMonitoringTestDB(t)
	check := testCheck()
	check.FailureThreshold = 1
	check.RecoveryThreshold = 2
	if err := db.Create(&check).Error; err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC().Truncate(time.Second)
	alert, err := RecordResult(check.Id, models.SyntheticResult{Success: false, Message: "timeout"}, now)
	if err != nil || alert == nil {
		t.Fatalf("failure notification=%v err=%v", alert, err)
	}
	if err := ConfirmSyntheticNotification(*alert, now); err != nil {
		t.Fatal(err)
	}
	var incident models.Incident
	if err := db.Where("fingerprint = ? AND status = ?", "synthetic:1", "open").First(&incident).Error; err != nil {
		t.Fatal(err)
	}
	if err := MuteIncident(incident.Id, "user-a", "until_recovery", time.Time{}, now.Add(time.Second)); err != nil {
		t.Fatal(err)
	}
	success := models.SyntheticResult{Success: true, Message: "ok"}
	if notification, err := RecordResult(check.Id, success, now.Add(2*time.Second)); err != nil || notification != nil {
		t.Fatalf("first recovery notification=%v err=%v", notification, err)
	}
	if notification, err := RecordResult(check.Id, success, now.Add(3*time.Second)); err != nil || notification != nil {
		t.Fatalf("muted threshold recovery notification=%v err=%v", notification, err)
	}
	if err := db.First(&incident, incident.Id).Error; err != nil {
		t.Fatal(err)
	}
	if incident.Status != "resolved" || incident.RecoveryNotificationPending || incident.RecoveryNotificationSent {
		t.Fatalf("muted recovery state=%#v", incident)
	}
}

func TestRecordResultCreatesNewIncidentCycleAfterRecovery(t *testing.T) {
	db := setupMonitoringTestDB(t)
	check := testCheck()
	check.FailureThreshold = 3
	if err := db.Create(&check).Error; err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC().Truncate(time.Second)
	failure := models.SyntheticResult{Success: false, Message: "timeout"}
	if notification, err := RecordResult(check.Id, failure, now); err != nil || notification != nil {
		t.Fatalf("first failure notification=%v err=%v", notification, err)
	}
	var first models.Incident
	if err := db.Where("fingerprint = ? AND status = ?", "synthetic:1", "open").First(&first).Error; err != nil {
		t.Fatal(err)
	}
	if notification, err := RecordResult(check.Id, models.SyntheticResult{Success: true, Message: "ok"}, now.Add(time.Second)); err != nil || notification != nil {
		t.Fatalf("recovery without prior alert notification=%v err=%v", notification, err)
	}
	if notification, err := RecordResult(check.Id, failure, now.Add(2*time.Second)); err != nil || notification != nil {
		t.Fatalf("second-cycle first failure notification=%v err=%v", notification, err)
	}
	var incidents []models.Incident
	if err := db.Where("fingerprint = ?", "synthetic:1").Order("id ASC").Find(&incidents).Error; err != nil {
		t.Fatal(err)
	}
	if len(incidents) != 2 || incidents[0].Id != first.Id || incidents[0].Status != "resolved" || incidents[1].Status != "open" {
		t.Fatalf("incident cycles=%#v", incidents)
	}
}

func TestRecordResultMaintenanceRecordsSuppressedIncident(t *testing.T) {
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
	if count != 1 {
		t.Fatalf("maintenance created %d incidents", count)
	}
	var incident models.Incident
	if err := db.First(&incident).Error; err != nil {
		t.Fatal(err)
	}
	if !incident.Suppressed || incident.Status != "open" {
		t.Fatalf("maintenance incident=%#v", incident)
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
	transition, err = RecordExternalIncident("offline:node-a", "offline", "node-a", "node-a", "node-a offline", "offline again", "critical", true, now.Add(2*time.Minute))
	if err != nil || !transition.Changed {
		t.Fatalf("second cycle transition=%#v err=%v", transition, err)
	}
	var count int64
	if err := db.Model(&models.Incident{}).Where("fingerprint = ?", "offline:node-a").Count(&count).Error; err != nil {
		t.Fatal(err)
	}
	if count != 2 {
		t.Fatalf("incident cycles=%d, want 2", count)
	}
}

func TestRecordExternalIncidentMuteSuppressesRecoveryAndTracksDelivery(t *testing.T) {
	db := setupMonitoringTestDB(t)
	now := time.Now().UTC().Truncate(time.Second)
	transition, err := RecordExternalIncident("offline:node-a", "offline", "node-a", "node-a", "offline", "offline", "critical", true, now)
	if err != nil || transition.IncidentID == 0 || transition.Suppressed {
		t.Fatalf("open transition=%#v err=%v", transition, err)
	}
	if err := RecordIncidentNotification(transition.IncidentID, "offline delivered", now.Add(time.Second)); err != nil {
		t.Fatal(err)
	}
	if err := MuteIncident(transition.IncidentID, "user-a", "until_recovery", time.Time{}, now.Add(2*time.Second)); err != nil {
		t.Fatal(err)
	}
	transition, err = RecordExternalIncident("offline:node-a", "offline", "node-a", "node-a", "offline", "online", "critical", false, now.Add(3*time.Second))
	if err != nil || !transition.Changed || !transition.Suppressed {
		t.Fatalf("muted recovery transition=%#v err=%v", transition, err)
	}
	var incident models.Incident
	if err := db.First(&incident, transition.IncidentID).Error; err != nil {
		t.Fatal(err)
	}
	if incident.Status != "resolved" || incident.MuteMode != "" || incident.NotificationCount != 1 || !incident.NotificationSent {
		t.Fatalf("resolved external incident=%#v", incident)
	}
	events, err := ListIncidentEvents(incident.Id)
	if err != nil {
		t.Fatal(err)
	}
	if len(events) != 4 || events[1].Type != "notification_sent" || events[2].Type != "muted" || events[3].Type != "resolved" {
		t.Fatalf("external incident events=%#v", events)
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
	if err != nil || !transition.Suppressed || !transition.Changed {
		t.Fatalf("maintained node transition=%#v err=%v", transition, err)
	}
	transition, err = RecordExternalIncident("offline:node-b", "offline", "node-b", "node-b", "offline", "offline", "critical", true, now)
	if err != nil || transition.Suppressed || !transition.Changed {
		t.Fatalf("unscoped node transition=%#v err=%v", transition, err)
	}
}

func TestRecordPingResultCreatesResolvesAndReopensNetworkIncident(t *testing.T) {
	db := setupMonitoringTestDB(t)
	now := time.Now().UTC().Truncate(time.Second)
	if err := RecordPingResult(7, "node-a", -1, now); err != nil {
		t.Fatal(err)
	}
	var first models.Incident
	if err := db.Where("fingerprint = ? AND status = ?", "network:7:node-a", "open").First(&first).Error; err != nil {
		t.Fatal(err)
	}
	if first.SourceType != "network" || first.ResourceID != "node-a" {
		t.Fatalf("unexpected network incident: %#v", first)
	}
	if err := RecordPingResult(7, "node-a", 42, now.Add(time.Second)); err != nil {
		t.Fatal(err)
	}
	var resolved models.Incident
	if err := db.First(&resolved, first.Id).Error; err != nil {
		t.Fatal(err)
	}
	if resolved.Status != "resolved" {
		t.Fatalf("network incident was not resolved: %#v", resolved)
	}
	if err := RecordPingResult(7, "node-a", -1, now.Add(2*time.Second)); err != nil {
		t.Fatal(err)
	}
	var count int64
	if err := db.Model(&models.Incident{}).Where("fingerprint = ?", "network:7:node-a").Count(&count).Error; err != nil {
		t.Fatal(err)
	}
	if count != 2 {
		t.Fatalf("network incident cycles=%d, want 2", count)
	}
}

func TestIncidentAcknowledgeMuteAndTimeline(t *testing.T) {
	db := setupMonitoringTestDB(t)
	now := time.Now().UTC().Truncate(time.Second)
	if _, err := RecordExternalIncident("offline:node-a", "offline", "node-a", "node-a", "node-a offline", "offline", "critical", true, now); err != nil {
		t.Fatal(err)
	}
	var incident models.Incident
	if err := db.Where("fingerprint = ?", "offline:node-a").First(&incident).Error; err != nil {
		t.Fatal(err)
	}
	if err := AcknowledgeIncident(incident.Id, "user-a", now.Add(time.Minute)); err != nil {
		t.Fatal(err)
	}
	if err := MuteIncident(incident.Id, "user-a", "until_time", now.Add(2*time.Hour), now.Add(2*time.Minute)); err != nil {
		t.Fatal(err)
	}
	if err := db.First(&incident, incident.Id).Error; err != nil {
		t.Fatal(err)
	}
	if incident.Status != "open" || incident.AcknowledgedBy != "user-a" || incident.MuteMode != "until_time" {
		t.Fatalf("incident=%#v", incident)
	}
	if err := UnmuteIncident(incident.Id, "user-a", now.Add(3*time.Minute)); err != nil {
		t.Fatal(err)
	}
	events, err := ListIncidentEvents(incident.Id)
	if err != nil {
		t.Fatal(err)
	}
	if len(events) != 4 || events[0].Type != "opened" || events[1].Type != "acknowledged" || events[2].Type != "muted" || events[3].Type != "unmuted" {
		t.Fatalf("events=%#v", events)
	}
}

func TestIncidentSummaryExcludesSuppressed(t *testing.T) {
	setupMonitoringTestDB(t)
	now := time.Now().UTC().Truncate(time.Second)
	if _, err := RecordExternalIncident("offline:a", "offline", "a", "a", "a", "offline", "critical", true, now); err != nil {
		t.Fatal(err)
	}
	db := getDB()
	if err := db.Create(&models.MaintenanceWindow{Name: "maint", StartsAt: models.FromTime(now.Add(-time.Minute)), EndsAt: models.FromTime(now.Add(time.Minute)), NodeUUIDs: models.StringArray{"b"}, Enabled: true}).Error; err != nil {
		t.Fatal(err)
	}
	if _, err := RecordExternalIncident("offline:b", "offline", "b", "b", "b", "offline", "warning", true, now); err != nil {
		t.Fatal(err)
	}
	summary, err := GetIncidentSummary(false)
	if err != nil {
		t.Fatal(err)
	}
	if summary.Open != 1 || summary.Critical != 1 || summary.Warning != 0 {
		t.Fatalf("summary=%#v", summary)
	}
}

// review-2026-09-21 B2: an expiring certificate is a distinct status but must keep
// failure semantics, so incidents and notifications behave exactly as before.
func TestRecordResultKeepsCertExpiringAsFailureAndStoresExpiry(t *testing.T) {
	db := setupMonitoringTestDB(t)
	check := testCheck()
	check.Type = "tls"
	check.Target = "example.com:443"
	check.FailureThreshold = 1
	check.RecoveryThreshold = 1
	if err := CreateCheck(&check); err != nil {
		t.Fatal(err)
	}

	now := time.Now().UTC().Truncate(time.Second)
	expires := now.Add(5 * 24 * time.Hour)
	notification, err := RecordResult(check.Id, models.SyntheticResult{
		Success:         false,
		Status:          "cert_expiring",
		Message:         "certificate expires at " + expires.Format(time.RFC3339),
		CertificateEnds: models.FromTime(expires),
	}, now)
	if err != nil {
		t.Fatalf("RecordResult error = %v", err)
	}

	var stored models.SyntheticCheck
	if err := db.First(&stored, check.Id).Error; err != nil {
		t.Fatal(err)
	}
	if stored.LastStatus != "cert_expiring" {
		t.Fatalf("last_status = %q, want cert_expiring", stored.LastStatus)
	}
	if stored.LastSuccess {
		t.Fatalf("an expiring certificate must stay a failure: %#v", stored)
	}

	var result models.SyntheticResult
	if err := db.Where("check_id = ?", check.Id).First(&result).Error; err != nil {
		t.Fatal(err)
	}
	if !result.CertificateEnds.ToTime().Equal(expires) {
		t.Fatalf("stored certificate expiry = %v, want %v", result.CertificateEnds.ToTime(), expires)
	}

	var incident models.Incident
	if err := db.Where("fingerprint = ?", "synthetic:"+uintString(check.Id)).First(&incident).Error; err != nil {
		t.Fatalf("an expiring certificate must still open an incident: %v", err)
	}
	if incident.Status != "open" {
		t.Fatalf("incident status = %q, want open", incident.Status)
	}
	if notification == nil {
		t.Fatal("the failure threshold must still produce a notification")
	}
}

// A result row written before this feature has no certificate; reading it back must
// stay explicitly absent rather than defaulting to a fabricated date.
func TestRecordResultWithoutCertificateLeavesExpiryAbsent(t *testing.T) {
	db := setupMonitoringTestDB(t)
	check := testCheck()
	if err := CreateCheck(&check); err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC().Truncate(time.Second)
	if _, err := RecordResult(check.Id, models.SyntheticResult{Success: true, Status: "healthy", Message: "Probe succeeded"}, now); err != nil {
		t.Fatal(err)
	}
	var result models.SyntheticResult
	if err := db.Where("check_id = ?", check.Id).First(&result).Error; err != nil {
		t.Fatal(err)
	}
	if !result.CertificateEnds.ToTime().IsZero() {
		t.Fatalf("expected no certificate, got %v", result.CertificateEnds.ToTime())
	}
}
