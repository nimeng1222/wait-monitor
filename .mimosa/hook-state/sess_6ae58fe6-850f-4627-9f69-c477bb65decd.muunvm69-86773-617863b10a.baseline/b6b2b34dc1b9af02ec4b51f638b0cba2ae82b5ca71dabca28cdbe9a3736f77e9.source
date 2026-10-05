package messageSender

import (
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/wait/wait/config"
	"github.com/wait/wait/database"
	"github.com/wait/wait/database/dbcore"
	"github.com/wait/wait/database/models"
	dmonitoring "github.com/wait/wait/database/monitoring"
	"gorm.io/gorm"
)

// The tests in this file drive the real call chain: RouteEvent -> provider
// registry -> mock provider, and escalation -> dmonitoring incident state
// machine on a real SQLite database. Only the transport is mocked; the state
// transitions under test (confirm-after-send, suppression, policy re-checks)
// are the production ones.

const (
	r1Source   = models.NotificationRouteSourceOffline
	r1Primary  = "r1-primary"
	r1Fallback = "r1-fallback"
	r1Second   = "r1-second"
)

func setupAcceptanceDB(t *testing.T) {
	t.Helper()
	setupRouterDB(t)
	if err := dbcoreExec(t, `CREATE TABLE IF NOT EXISTS incident_events (
		id INTEGER PRIMARY KEY AUTOINCREMENT,
		incident_id INTEGER NOT NULL,
		type TEXT NOT NULL,
		actor_uuid TEXT NOT NULL DEFAULT '',
		message TEXT NOT NULL DEFAULT '',
		created_at DATETIME NOT NULL
	)`); err != nil {
		t.Fatalf("prepare incident_events table: %v", err)
	}
	// offline incident 的来源对象：OfflineNotification.Enable 是离线告警的
	// 逐客户端开关，升级前会重新读取（R2）。
	if err := dbcoreExec(t, `INSERT INTO offline_notifications (client, enable, grace_period)
		VALUES ('node-1', 1, 180)`); err != nil {
		t.Fatalf("seed offline notification config: %v", err)
	}
	t.Cleanup(func() {
		dbcoreExec(t, "DELETE FROM incidents")
		dbcoreExec(t, "DELETE FROM incident_events")
		dbcoreExec(t, "DELETE FROM offline_notifications")
	})
}

func dbcoreExec(t *testing.T, statement string, args ...any) error {
	t.Helper()
	return dbcoreHandle(t).Exec(statement, args...).Error
}

func dbcoreHandle(t *testing.T) *gorm.DB {
	t.Helper()
	db := dbcore.GetDBInstance()
	if db == nil {
		t.Fatal("database not initialized")
	}
	return db
}

// useEscalationRoute installs a route resolver stub with an escalation route.
func useEscalationRoute(t *testing.T, route models.NotificationRoute) {
	t.Helper()
	previous := routeResolver
	routeResolver = func(source, ruleID string) (models.NotificationRoute, bool) {
		if source == route.Source {
			return route, true
		}
		return models.NotificationRoute{}, false
	}
	t.Cleanup(func() { routeResolver = previous })
}

// seedIncident creates a real open incident that already delivered one alert,
// opened long enough for the escalation window.
func seedIncident(t *testing.T, openedBefore time.Duration) models.Incident {
	t.Helper()
	now := time.Now().UTC()
	incident := models.Incident{
		Fingerprint:      "acceptance:1",
		SourceType:       r1Source,
		SourceID:         "node-1",
		RuleID:           "node-1",
		Title:            "node-1 is offline",
		Message:          "offline",
		Severity:         "critical",
		Status:           "open",
		FirstSeenAt:      models.FromTime(now.Add(-openedBefore)),
		LastSeenAt:       models.FromTime(now),
		NotificationSent: true,
	}
	if err := dbcoreExec(t, `INSERT INTO incidents
		(fingerprint, source_type, source_id, rule_id, node_uuid, title, message, severity, status,
		 first_seen_at, last_seen_at, occurrence_count, notification_count, notification_sent)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, 1, 1, ?)`,
		incident.Fingerprint, incident.SourceType, incident.SourceID, incident.RuleID, "node-1",
		incident.Title, incident.Message, incident.Severity, incident.Status,
		incident.FirstSeenAt, incident.LastSeenAt, true); err != nil {
		t.Fatalf("seed incident: %v", err)
	}
	var stored models.Incident
	if err := dbcoreHandle(t).Raw(`SELECT * FROM incidents WHERE fingerprint = ?`, incident.Fingerprint).Scan(&stored).Error; err != nil {
		t.Fatalf("read seeded incident: %v", err)
	}
	return stored
}

func countEscalatedEvents(t *testing.T, incidentID uint) int {
	t.Helper()
	var count int64
	if err := dbcoreHandle(t).Raw(`SELECT COUNT(*) FROM incident_events WHERE incident_id = ? AND type = ?`,
		incidentID, dmonitoring.IncidentEscalatedEventType).Scan(&count).Error; err != nil {
		t.Fatalf("count escalated events: %v", err)
	}
	return int(count)
}

// --- R1: escalation is confirmed only after a successful send ---

func TestEscalationConfirmsOnlyAfterSuccessfulSend(t *testing.T) {
	setupAcceptanceDB(t)
	enableNotifications(t)
	useEscalationRoute(t, models.NotificationRoute{
		Source:              r1Source,
		Enabled:             true,
		Providers:           models.StringArray{r1Primary},
		EscalationProviders: models.StringArray{r1Second},
		EscalationMinutes:   10,
	})
	incident := seedIncident(t, 30*time.Minute)

	primary := newMockSender(r1Primary)
	second := newMockSender(r1Second)
	second.failUntil = 3 // every attempt of the first delivery fails (retry policy), then it works
	installMock(t, r1Primary, primary)
	installMock(t, r1Second, second)

	event := RoutedEvent{
		Source:         r1Source,
		Event:          "Escalated",
		Message:        incident.Title + " is still unresolved",
		Emoji:          "🚨",
		IncidentID:     incident.Id,
		DedupeKey:      "escalate:" + incident.Fingerprint,
		EscalationOnly: true,
	}

	// First attempt: the escalation channel fails, so no marker may be written.
	if _, err := RouteEventDetailed(event); err == nil {
		t.Fatal("expected the failed escalation to surface an error")
	}
	if got := countEscalatedEvents(t, incident.Id); got != 0 {
		t.Fatalf("escalated marker written after a failed send: %d", got)
	}

	// Retry (as the next sweep would): succeeds now, marker written afterwards.
	status, err := RouteEventDetailed(event)
	if err != nil {
		t.Fatalf("retry RouteEvent: %v", err)
	}
	if status != DeliveryDelivered {
		t.Fatal("retry did not report a delivery")
	}
	if got := countEscalatedEvents(t, incident.Id); got != 1 {
		t.Fatalf("escalated marker count = %d after a successful send, want 1", got)
	}

	// A third pass sees the marker and stays quiet.
	if _, err := RouteEventDetailed(event); err != nil {
		t.Fatalf("third RouteEvent: %v", err)
	}
	if got := second.attemptCount(); got != 4 {
		t.Fatalf("escalation channel attempts = %d, want 4 (3 failed attempts + 1 successful)", got)
	}
}

func TestEscalationSendSuccessConfirmFailureKeepsUnconfirmed(t *testing.T) {
	setupAcceptanceDB(t)
	enableNotifications(t)
	useEscalationRoute(t, models.NotificationRoute{
		Source:              r1Source,
		Enabled:             true,
		Providers:           models.StringArray{r1Primary},
		EscalationProviders: models.StringArray{r1Second},
		EscalationMinutes:   10,
	})
	incident := seedIncident(t, 30*time.Minute)
	primary := newMockSender(r1Primary)
	second := newMockSender(r1Second)
	installMock(t, r1Primary, primary)
	installMock(t, r1Second, second)

	event := RoutedEvent{
		Source: r1Source, Event: "Escalated", Message: "still unresolved", Emoji: "🚨",
		IncidentID: incident.Id, DedupeKey: "escalate:" + incident.Fingerprint, EscalationOnly: true,
	}

	// Confirmation write fails once (database error) after a successful send.
	previousClaim := escalationClaimFn
	claimCalls := 0
	escalationClaimFn = func(incidentID uint, message string, now time.Time) (bool, error) {
		claimCalls++
		if claimCalls == 1 {
			return false, errors.New("database temporarily unavailable")
		}
		return previousClaim(incidentID, message, now)
	}
	t.Cleanup(func() { escalationClaimFn = previousClaim })

	if _, err := RouteEventDetailed(event); err == nil {
		t.Fatal("expected the failed confirmation to surface an error")
	}
	if got := countEscalatedEvents(t, incident.Id); got != 0 {
		t.Fatalf("marker written even though the confirmation failed: %d", got)
	}
	if got := second.attemptCount(); got != 1 {
		t.Fatalf("escalation sends = %d, want 1", got)
	}

	// Retry: the send already happened, so the retry confirms without re-sending.
	if _, err := RouteEventDetailed(event); err != nil {
		t.Fatalf("retry RouteEvent: %v", err)
	}
	if got := second.attemptCount(); got != 1 {
		t.Fatalf("escalation re-sent during the confirmation retry: %d", got)
	}
	if got := countEscalatedEvents(t, incident.Id); got != 1 {
		t.Fatalf("marker count after retry = %d, want 1", got)
	}
}

func TestEscalationConcurrentDeliveriesSendOnce(t *testing.T) {
	setupAcceptanceDB(t)
	enableNotifications(t)
	useEscalationRoute(t, models.NotificationRoute{
		Source:              r1Source,
		Enabled:             true,
		Providers:           models.StringArray{r1Primary},
		EscalationProviders: models.StringArray{r1Second},
		EscalationMinutes:   10,
	})
	incident := seedIncident(t, 30*time.Minute)
	primary := newMockSender(r1Primary)
	second := newMockSender(r1Second)
	second.block = make(chan struct{})
	installMock(t, r1Primary, primary)
	installMock(t, r1Second, second)
	var closeOnce sync.Once
	release := func() { closeOnce.Do(func() { close(second.block) }) }
	t.Cleanup(release)

	event := RoutedEvent{
		Source: r1Source, Event: "Escalated", Message: "still unresolved", Emoji: "🚨",
		IncidentID: incident.Id, DedupeKey: "escalate:" + incident.Fingerprint, EscalationOnly: true,
	}
	var wg sync.WaitGroup
	for i := 0; i < 4; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if _, err := RouteEventDetailed(event); err != nil {
				t.Errorf("concurrent RouteEvent: %v", err)
			}
		}()
	}
	deadline := time.Now().Add(2 * time.Second)
	for second.attemptCount() == 0 {
		if time.Now().After(deadline) {
			t.Fatal("no escalation delivery started")
		}
		time.Sleep(time.Millisecond)
	}
	time.Sleep(50 * time.Millisecond) // let siblings observe the in-flight guard
	release()
	wg.Wait()
	if got := second.attemptCount(); got != 1 {
		t.Fatalf("escalation sends = %d, want exactly 1 under concurrency", got)
	}
	if got := countEscalatedEvents(t, incident.Id); got != 1 {
		t.Fatalf("escalated markers = %d, want 1", got)
	}
}

// --- R2: escalation honours switch/disable/maintenance/mute policy ---

func TestEscalationRespectsPolicyBeforeSending(t *testing.T) {
	cases := []struct {
		name     string
		mutate   func(t *testing.T, incident models.Incident) models.Incident
		routeOff bool
	}{
		{"route disabled", func(t *testing.T, i models.Incident) models.Incident { return i }, true},
		{"incident resolved", func(t *testing.T, i models.Incident) models.Incident {
			if err := dbcoreExec(t, "UPDATE incidents SET status = 'resolved' WHERE id = ?", i.Id); err != nil {
				t.Fatalf("resolve incident: %v", err)
			}
			return i
		}, false},
		{"incident muted", func(t *testing.T, i models.Incident) models.Incident {
			if err := dbcoreExec(t, "UPDATE incidents SET mute_mode = 'until_recovery', muted_at = ? WHERE id = ?",
				models.FromTime(time.Now()), i.Id); err != nil {
				t.Fatalf("mute incident: %v", err)
			}
			return i
		}, false},
		{"maintenance window active", func(t *testing.T, i models.Incident) models.Incident {
			// 走 GORM 播种：维护窗口的 StringArray 列必须经 driver.Valuer 写入，
			// 否则读回时 Scan 报错，EscalationDue 会以「查询失败」假装抑制。
			now := time.Now().UTC()
			window := models.MaintenanceWindow{
				Name: "acceptance-window", StartsAt: models.FromTime(now.Add(-time.Hour)),
				EndsAt:    models.FromTime(now.Add(time.Hour)),
				NodeUUIDs: models.StringArray{"node-1"}, Enabled: true,
			}
			if err := dbcoreHandle(t).Create(&window).Error; err != nil {
				t.Fatalf("seed maintenance window: %v", err)
			}
			t.Cleanup(func() {
				dbcoreHandle(t).Where("name = ?", "acceptance-window").Delete(&models.MaintenanceWindow{})
			})
			return i
		}, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			enableNotifications(t)
			setupAcceptanceDB(t)
			route := models.NotificationRoute{
				Source: r1Source, Enabled: !tc.routeOff,
				Providers:           models.StringArray{r1Primary},
				EscalationProviders: models.StringArray{r1Second},
				EscalationMinutes:   10,
			}
			useEscalationRoute(t, route)
			incident := seedIncident(t, 30*time.Minute)
			incident = tc.mutate(t, incident)
			primary := newMockSender(r1Primary)
			second := newMockSender(r1Second)
			installMock(t, r1Primary, primary)
			installMock(t, r1Second, second)

			status, err := RouteEventDetailed(RoutedEvent{
				Source: r1Source, Event: "Escalated", Message: "still unresolved", Emoji: "🚨",
				IncidentID: incident.Id, DedupeKey: "escalate:" + incident.Fingerprint, EscalationOnly: true,
			})
			if err != nil && !tc.routeOff {
				// A disabled route leaves no chain at all, which surfaces as a
				// configuration error; every other case must stay silent.
				t.Fatalf("RouteEvent: %v", err)
			}
			if err == nil && status != DeliverySuppressed {
				t.Fatal("suppressed escalation was reported as delivered")
			}
			if second.attemptCount() != 0 {
				t.Fatalf("escalation sent despite policy: %d attempts", second.attemptCount())
			}
			if got := countEscalatedEvents(t, incident.Id); got != 0 {
				t.Fatalf("escalated marker written despite policy: %d", got)
			}
		})
	}
}

// --- R5: delivered / suppressed / failed, and confirm-after-delivery ---

func TestRouteEventDetailedDistinguishesSuppressedDeliveredFailed(t *testing.T) {
	enableNotifications(t)
	disableLegacyChain(t)
	useRoute(t, models.NotificationRoute{
		Source: models.NotificationRouteSourceGeneric, Enabled: true,
		Providers: models.StringArray{"status-a"},
	})
	delivering := newMockSender("status-a")
	delivering.block = make(chan struct{})
	installMock(t, "status-a", delivering)
	var closeOnce sync.Once
	release := func() { closeOnce.Do(func() { close(delivering.block) }) }
	t.Cleanup(release)

	event := RoutedEvent{Source: models.NotificationRouteSourceGeneric, Event: "Probe", Message: "down", DedupeKey: "status-key"}
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		if _, err := RouteEventDetailed(event); err != nil {
			t.Errorf("first RouteEvent: %v", err)
		}
	}()
	deadline := time.Now().Add(2 * time.Second)
	for delivering.attemptCount() == 0 {
		if time.Now().After(deadline) {
			t.Fatal("first delivery never started")
		}
		time.Sleep(time.Millisecond)
	}
	// The concurrent duplicate must be suppressed, never a premature success.
	status, err := RouteEventDetailed(event)
	if err != nil {
		t.Fatalf("duplicate RouteEvent: %v", err)
	}
	if status != DeliverySuppressed {
		t.Fatal("concurrent duplicate reported a delivery")
	}
	release()
	wg.Wait()

	// Failure is reported as an error.
	failing := newMockSender("status-a")
	failing.failUntil = 100
	installMock(t, "status-a", failing)
	if _, err := RouteEventDetailed(event); err == nil {
		t.Fatal("expected an error when the channel fails")
	}
}

// --- R6: template semantics ---

func TestSendEventRendersTemplateExactlyOnce(t *testing.T) {
	enableNotifications(t)
	disableLegacyChain(t)
	useRoute(t, models.NotificationRoute{
		Source: models.NotificationRouteSourceGeneric, Enabled: true,
		Providers: models.StringArray{"tpl-plain"},
	})
	if err := config.Set(config.NotificationTemplateKey, "Event: {{event}} | {{message}}"); err != nil {
		t.Fatalf("set template: %v", err)
	}
	// 纯文本 provider（无 IEventMessageSender）才会走模板渲染分支。
	sender := newPlainMockSender("tpl-plain")
	installMock(t, "tpl-plain", sender)

	if err := SendEvent(models.EventMessage{Source: models.NotificationRouteSourceGeneric,
		Event: "Offline", Message: "node is offline", Emoji: "🔴", Time: time.Now()}); err != nil {
		t.Fatalf("SendEvent: %v", err)
	}
	got := sender.receivedMessages()
	if len(got) != 1 {
		t.Fatalf("deliveries = %d, want 1", len(got))
	}
	// The template must be expanded exactly once and become the whole body: no
	// duplicated raw message, no leftover placeholders.
	want := "Offline\x00Event: Offline | node is offline"
	if got[0] != want {
		t.Fatalf("rendered message = %q, want %q", got[0], want)
	}
	if strings.Contains(got[0], "{{") {
		t.Fatalf("template placeholders survived: %q", got[0])
	}
}

func TestSendTextMessageDeliversMessageVerbatim(t *testing.T) {
	enableNotifications(t)
	disableLegacyChain(t)
	useRoute(t, models.NotificationRoute{
		Source: models.NotificationRouteSourceGeneric, Enabled: true,
		Providers: models.StringArray{"verbatim-a"},
	})
	if err := config.Set(config.NotificationTemplateKey, "TEMPLATED: {{message}}"); err != nil {
		t.Fatalf("set template: %v", err)
	}
	sender := newPlainMockSender("verbatim-a")
	installMock(t, "verbatim-a", sender)

	if err := SendTextMessage("raw message body {{message}}", "title"); err != nil {
		t.Fatalf("SendTextMessage: %v", err)
	}
	got := sender.receivedMessages()
	if len(got) != 1 {
		t.Fatalf("deliveries = %d, want 1", len(got))
	}
	if got[0] != "title\x00raw message body {{message}}" {
		t.Fatalf("plain-text message was rewritten: %q", got[0])
	}
}

// --- Rule override routing ---

func TestRouteResolutionRuleOverrideThenSourceThenLegacy(t *testing.T) {
	enableNotifications(t)
	setupRouterDB(t)
	useRouteDB(t)

	// Source default + one rule override for load rule 7.
	if err := upsertRoute(t, "load", "", []string{"source-a"}, nil, 0, 0); err != nil {
		t.Fatalf("upsert source route: %v", err)
	}
	if err := upsertRoute(t, "load", "7", []string{"rule-a"}, []string{"rule-esc"}, 15, 0); err != nil {
		t.Fatalf("upsert rule route: %v", err)
	}

	if chain := resolveChainViaResolver("load", "7"); len(chain) != 1 || chain[0] != "rule-a" {
		t.Fatalf("rule override chain = %v, want [rule-a]", chain)
	}
	if chain := resolveChainViaResolver("load", "8"); len(chain) != 1 || chain[0] != "source-a" {
		t.Fatalf("unconfigured rule chain = %v, want the source default [source-a]", chain)
	}

	// offline has no route at all: resolution falls back to the legacy chain.
	if chain := resolveChainViaResolver("offline", "node-1"); len(chain) != 1 || chain[0] != "legacy-resolver" {
		t.Fatalf("legacy fallback chain = %v, want [legacy-resolver]", chain)
	}

	// The escalation chain of the matched route is the rule's, not the source's.
	route, ok := defaultRouteResolver("load", "7")
	if !ok || len(route.EscalationProviders) != 1 || route.EscalationProviders[0] != "rule-esc" {
		t.Fatalf("rule escalation providers = %#v", route.EscalationProviders)
	}
}

func resolveChainViaResolver(source, ruleID string) []string {
	route, ok := defaultRouteResolver(source, ruleID)
	if ok && route.Enabled && len(route.Providers) > 0 {
		return append([]string{}, route.Providers...)
	}
	return legacyChainFunc()
}

func upsertRoute(t *testing.T, source, ruleID string, providers, escalation []string, minutes, cooldown int) error {
	t.Helper()
	return database.UpsertNotificationRoute(&models.NotificationRoute{
		Source: source, RuleID: ruleID, Enabled: true,
		Providers: models.StringArray(providers), EscalationProviders: models.StringArray(escalation),
		EscalationMinutes: minutes, CooldownSeconds: cooldown,
	})
}

func useRouteDB(t *testing.T) {
	t.Helper()
	previous := legacyChainFunc
	legacyChainFunc = func() []string { return []string{"legacy-resolver"} }
	t.Cleanup(func() { legacyChainFunc = previous })
}
