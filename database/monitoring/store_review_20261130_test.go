package monitoring

import (
	"context"
	"sync/atomic"
	"testing"
	"time"

	"github.com/wait/wait/database/models"
)

// review-2026-11-30: GetIncidentSummary(false) must exclude hidden-node incidents
// AND non-public monitor (synthetic/openai) incidents from both open counts and
// last_resolved_at, while GetIncidentSummary(true) includes them.
func TestGetIncidentSummaryPublicExcludesHiddenNodesAndNonPublicMonitors(t *testing.T) {
	db := setupMonitoringTestDB(t)
	if err := db.AutoMigrate(&models.Client{}); err != nil {
		t.Fatal(err)
	}

	if err := db.Create(&models.Client{UUID: "pub-node", Token: "tok-pub-node", Name: "Public Node", Hidden: false}).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Create(&models.Client{UUID: "hid-node", Token: "tok-hid-node", Name: "Hidden Node", Hidden: true}).Error; err != nil {
		t.Fatal(err)
	}

	now := time.Now().Truncate(time.Second)
	resPub := models.FromTime(now.Add(-2 * time.Hour))
	resHid := models.FromTime(now.Add(-1 * time.Hour))
	resSyn := models.FromTime(now.Add(-10 * time.Minute))

	incidents := []models.Incident{
		// Visible open warning incident on public node
		{Fingerprint: "load:1:pub-node", SourceType: "load", SourceID: "1", NodeUUID: "pub-node", Severity: "warning", Status: "open", FirstSeenAt: models.FromTime(now), LastSeenAt: models.FromTime(now)},
		// Hidden node open critical incident (must be excluded from public)
		{Fingerprint: "offline:hid-node", SourceType: "offline", SourceID: "hid-node", NodeUUID: "hid-node", Severity: "critical", Status: "open", FirstSeenAt: models.FromTime(now), LastSeenAt: models.FromTime(now)},
		// Synthetic open critical incident (must be excluded from public)
		{Fingerprint: "synthetic:1", SourceType: "synthetic", SourceID: "1", Severity: "critical", Status: "open", FirstSeenAt: models.FromTime(now), LastSeenAt: models.FromTime(now)},
		// OpenAI open critical incident (must be excluded from public)
		{Fingerprint: "openai:1", SourceType: "openai", SourceID: "1", Severity: "critical", Status: "open", FirstSeenAt: models.FromTime(now), LastSeenAt: models.FromTime(now)},
		// Resolved public incident (older)
		{Fingerprint: "offline:pub-node:old", SourceType: "offline", SourceID: "pub-node", NodeUUID: "pub-node", Severity: "critical", Status: "resolved", FirstSeenAt: models.FromTime(now.Add(-3 * time.Hour)), LastSeenAt: resPub, ResolvedAt: resPub},
		// Resolved hidden-node incident (newer, must NOT leak into public last_resolved_at)
		{Fingerprint: "offline:hid-node:old", SourceType: "offline", SourceID: "hid-node", NodeUUID: "hid-node", Severity: "critical", Status: "resolved", FirstSeenAt: models.FromTime(now.Add(-2 * time.Hour)), LastSeenAt: resHid, ResolvedAt: resHid},
		// Resolved synthetic incident (newest, must NOT leak into public last_resolved_at)
		{Fingerprint: "synthetic:2:old", SourceType: "synthetic", SourceID: "2", Severity: "critical", Status: "resolved", FirstSeenAt: models.FromTime(now.Add(-30 * time.Minute)), LastSeenAt: resSyn, ResolvedAt: resSyn},
	}
	if err := db.Create(&incidents).Error; err != nil {
		t.Fatal(err)
	}

	pubSummary, err := GetIncidentSummary(false)
	if err != nil {
		t.Fatalf("GetIncidentSummary(false): %v", err)
	}
	if pubSummary.Open != 1 || pubSummary.Warning != 1 || pubSummary.Critical != 0 {
		t.Fatalf("public summary leaked non-public/hidden incidents: %+v", pubSummary)
	}
	if pubSummary.LastResolvedAt.ToTime().IsZero() || !pubSummary.LastResolvedAt.ToTime().Equal(resPub.ToTime()) {
		t.Fatalf("public last_resolved_at leaked non-public/hidden timestamp: got %v, want %v", pubSummary.LastResolvedAt, resPub)
	}

	adminSummary, err := GetIncidentSummary(true)
	if err != nil {
		t.Fatalf("GetIncidentSummary(true): %v", err)
	}
	if adminSummary.Open != 4 || adminSummary.Critical != 3 || adminSummary.Warning != 1 {
		t.Fatalf("admin summary mismatch: %+v", adminSummary)
	}
	if adminSummary.LastResolvedAt.ToTime().IsZero() || !adminSummary.LastResolvedAt.ToTime().Equal(resSyn.ToTime()) {
		t.Fatalf("admin last_resolved_at mismatch: got %v, want %v", adminSummary.LastResolvedAt, resSyn)
	}
}

// review-2026-11-30: RecordResult should only invoke incidentChangedHook when an
// incident actually changes; DeleteCheck must fire incidentChangedHook +
// incidentResolvedHook and delete orphan rule-specific notification_routes.
func TestRecordResultAndDeleteCheckHookAndRouteCleanup(t *testing.T) {
	db := setupMonitoringTestDB(t)
	if err := db.AutoMigrate(&models.NotificationRoute{}); err != nil {
		t.Fatal(err)
	}

	var changedCount atomic.Int32
	SetIncidentChangedHook(func() { changedCount.Add(1) })
	t.Cleanup(func() { SetIncidentChangedHook(nil) })

	var resolvedIDs []uint
	hookMu.Lock()
	prevResolved := incidentResolvedHooks
	incidentResolvedHooks = []func(uint){func(id uint) { resolvedIDs = append(resolvedIDs, id) }}
	hookMu.Unlock()
	t.Cleanup(func() {
		hookMu.Lock()
		incidentResolvedHooks = prevResolved
		hookMu.Unlock()
	})

	check := testCheck()
	check.FailureThreshold = 1
	check.RecoveryThreshold = 1
	if err := CreateCheck(&check); err != nil {
		t.Fatal(err)
	}

	// Steady-state healthy probe: no incident change -> hook must NOT fire.
	now := time.Now().Truncate(time.Second)
	if _, err := RecordResult(check.Id, models.SyntheticResult{Success: true, Message: "ok"}, now); err != nil {
		t.Fatal(err)
	}
	if got := changedCount.Load(); got != 0 {
		t.Fatalf("expected 0 hook calls on steady healthy probe, got %d", got)
	}

	// Failure opens incident -> hook fires once.
	if _, err := RecordResult(check.Id, models.SyntheticResult{Success: false, Message: "down"}, now.Add(time.Minute)); err != nil {
		t.Fatal(err)
	}
	if got := changedCount.Load(); got != 1 {
		t.Fatalf("expected 1 hook call on incident open, got %d", got)
	}

	// Recovery resolves incident -> hook fires again + resolved hook receives ID.
	if _, err := RecordResult(check.Id, models.SyntheticResult{Success: true, Message: "ok"}, now.Add(2*time.Minute)); err != nil {
		t.Fatal(err)
	}
	if got := changedCount.Load(); got != 2 {
		t.Fatalf("expected 2 hook calls after resolve, got %d", got)
	}
	if len(resolvedIDs) != 1 || resolvedIDs[0] == 0 {
		t.Fatalf("expected resolved hook to receive incident ID, got %v", resolvedIDs)
	}

	// Another steady healthy probe -> hook must NOT fire.
	if _, err := RecordResult(check.Id, models.SyntheticResult{Success: true, Message: "ok"}, now.Add(3*time.Minute)); err != nil {
		t.Fatal(err)
	}
	if got := changedCount.Load(); got != 2 {
		t.Fatalf("expected no hook call on subsequent healthy probe, got %d", got)
	}

	// Attach a rule-specific notification_route and another unrelated route.
	if err := db.Create(&models.NotificationRoute{Source: "synthetic", RuleID: uintString(check.Id), Enabled: true}).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Create(&models.NotificationRoute{Source: "synthetic", RuleID: "", Enabled: true}).Error; err != nil {
		t.Fatal(err)
	}

	if err := DeleteCheck(check.Id); err != nil {
		t.Fatalf("DeleteCheck: %v", err)
	}
	if got := changedCount.Load(); got != 3 {
		t.Fatalf("expected DeleteCheck with existing incident to fire incidentChangedHook, got %d", got)
	}
	var ruleRouteCount int64
	db.Model(&models.NotificationRoute{}).Where("source = ? AND rule_id = ?", "synthetic", uintString(check.Id)).Count(&ruleRouteCount)
	if ruleRouteCount != 0 {
		t.Fatalf("expected orphan synthetic notification_route to be deleted, got %d", ruleRouteCount)
	}
	var defaultRouteCount int64
	db.Model(&models.NotificationRoute{}).Where("source = ? AND rule_id = ?", "synthetic", "").Count(&defaultRouteCount)
	if defaultRouteCount != 1 {
		t.Fatalf("expected default synthetic route to remain, got %d", defaultRouteCount)
	}
}

// review-2026-11-30 N14: batched retention pruning for old resolved incidents & events.
func TestPruneResolvedIncidentsBeforeBatched(t *testing.T) {
	db := setupMonitoringTestDB(t)
	now := time.Now().Truncate(time.Second)
	cutoff := now.Add(-90 * 24 * time.Hour)
	oldTime := models.FromTime(cutoff.Add(-24 * time.Hour))
	recentTime := models.FromTime(cutoff.Add(24 * time.Hour))

	oldInc := models.Incident{
		Fingerprint: "offline:old-node", SourceType: "offline", SourceID: "old-node",
		Status: "resolved", FirstSeenAt: oldTime, LastSeenAt: oldTime, ResolvedAt: oldTime,
	}
	recentInc := models.Incident{
		Fingerprint: "offline:recent-node", SourceType: "offline", SourceID: "recent-node",
		Status: "resolved", FirstSeenAt: recentTime, LastSeenAt: recentTime, ResolvedAt: recentTime,
	}
	openInc := models.Incident{
		Fingerprint: "offline:open-node", SourceType: "offline", SourceID: "open-node",
		Status: "open", FirstSeenAt: oldTime, LastSeenAt: oldTime,
	}
	for _, inc := range []*models.Incident{&oldInc, &recentInc, &openInc} {
		if err := db.Create(inc).Error; err != nil {
			t.Fatal(err)
		}
		if err := db.Create(&models.IncidentEvent{IncidentID: inc.Id, Type: "opened", CreatedAt: inc.FirstSeenAt}).Error; err != nil {
			t.Fatal(err)
		}
	}
	// Orphan event older than cutoff
	if err := db.Create(&models.IncidentEvent{IncidentID: 999999, Type: "orphan", CreatedAt: oldTime}).Error; err != nil {
		t.Fatal(err)
	}

	if err := PruneResolvedIncidentsBefore(context.Background(), cutoff); err != nil {
		t.Fatalf("PruneResolvedIncidentsBefore: %v", err)
	}

	var remainingIncidents []models.Incident
	if err := db.Order("id ASC").Find(&remainingIncidents).Error; err != nil {
		t.Fatal(err)
	}
	if len(remainingIncidents) != 2 {
		t.Fatalf("expected 2 remaining incidents (recent resolved + open), got %d", len(remainingIncidents))
	}
	var remainingEvents int64
	if err := db.Model(&models.IncidentEvent{}).Count(&remainingEvents).Error; err != nil {
		t.Fatal(err)
	}
	if remainingEvents != 2 {
		t.Fatalf("expected 2 remaining incident events (old + orphan pruned), got %d", remainingEvents)
	}
}

// review-2026-11-30 N15: RecordExternalIncident(..., active=false) fast-path
// returns Changed=false without opening a write transaction when no open incident exists.
func TestRecordExternalIncidentInactiveFastPath(t *testing.T) {
	db := setupMonitoringTestDB(t)
	tr, err := RecordExternalIncident("load:42:node-1", "load", "42", "node-1", "cpu", "ok", "warning", false, time.Now())
	if err != nil {
		t.Fatalf("RecordExternalIncident fast-path error: %v", err)
	}
	if tr.Changed || tr.IncidentID != 0 {
		t.Fatalf("expected no-op transition, got %+v", tr)
	}
	var count int64
	db.Model(&models.Incident{}).Count(&count)
	if count != 0 {
		t.Fatalf("expected 0 incidents created, got %d", count)
	}
}

// review-2026-11-30 P1-8: maintenance window lookup matches accurately with non-UTC time.
func TestMaintenanceActiveNonUTCTimezone(t *testing.T) {
	db := setupMonitoringTestDB(t)
	now := time.Now().Truncate(time.Second)
	_, appOff := now.In(models.GetAppLocation()).Zone()
	altOff := appOff + 5*3600
	if altOff > 12*3600 {
		altOff = appOff - 5*3600
	}
	altLoc := time.FixedZone("AltMaintTZ", altOff)

	win := models.MaintenanceWindow{
		Name:     "planned",
		Enabled:  true,
		StartsAt: models.FromTime(now.Add(-5 * time.Minute)),
		EndsAt:   models.FromTime(now.Add(5 * time.Minute)),
	}
	if err := db.Create(&win).Error; err != nil {
		t.Fatal(err)
	}

	active, err := maintenanceActive(db, 0, "node-1", now.In(altLoc))
	if err != nil || !active {
		t.Fatalf("expected maintenanceActive=true for non-UTC now, got active=%v err=%v", active, err)
	}
	activeEsc, err := maintenanceActiveForIncident(db, models.Incident{SourceType: "offline", SourceID: "node-1", NodeUUID: "node-1"}, now.In(altLoc))
	if err != nil || !activeEsc {
		t.Fatalf("expected maintenanceActiveForIncident=true for non-UTC now, got active=%v err=%v", activeEsc, err)
	}
}
