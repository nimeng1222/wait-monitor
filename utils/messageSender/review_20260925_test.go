package messageSender

import (
	"bytes"
	"errors"
	"fmt"
	"log"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/wait/wait/database/models"
)

// The tests in this file are the regression net for the 2026-09-25 review
// fixes: transport URL redaction before logging/audit, and the three
// escalation bookkeeping semantics (P3-1/2/3).

// auditRecorder replaces the auditLogFn seam so a test can assert the exact
// strings handed to the audit log.
type auditRecorder struct {
	mu       sync.Mutex
	messages []string
}

func (a *auditRecorder) record(ip, uuid, message, msgType string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.messages = append(a.messages, message)
}

func (a *auditRecorder) all() []string {
	a.mu.Lock()
	defer a.mu.Unlock()
	return append([]string(nil), a.messages...)
}

func captureAudit(t *testing.T) *auditRecorder {
	t.Helper()
	recorder := &auditRecorder{}
	previous := auditLogFn
	auditLogFn = recorder.record
	t.Cleanup(func() { auditLogFn = previous })
	return recorder
}

func captureLog(t *testing.T) *bytes.Buffer {
	t.Helper()
	buf := &bytes.Buffer{}
	log.SetOutput(buf)
	t.Cleanup(func() { log.SetOutput(log.Writer()) })
	return buf
}

func failWithURLError(querySecret bool) error {
	rawURL := "https://127.0.0.1:1/send?key=TOPSECRET123"
	if !querySecret {
		rawURL = "https://example.invalid/v1/TOKEN456"
	}
	return fmt.Errorf("failed to send webhook request: %w", &url.Error{
		Op:  "Get",
		URL: rawURL,
		Err: errors.New("connection refused"),
	})
}

// TestRouteEventScrubsTransportCredentialsFromLogAndAudit drives a real
// failing delivery whose transport error embeds a credential-bearing URL and
// asserts that neither the process log nor the audit text (the exact string
// passed to auditlog) leaks the credential. The returned error is the same
// string deliverThroughChain hands to the audit log.
func TestRouteEventScrubsTransportCredentialsFromLogAndAudit(t *testing.T) {
	enableNotifications(t)
	disableLegacyChain(t)
	useRoute(t, models.NotificationRoute{
		Source:    models.NotificationRouteSourceTraffic,
		Enabled:   true,
		Providers: models.StringArray{"scrub-a"},
	})
	failing := newMockSender("scrub-a")
	failing.failUntil = 100
	failing.failWith = failWithURLError(true)
	installMock(t, "scrub-a", failing)

	buf := captureLog(t)
	recorder := captureAudit(t)

	status, err := RouteEventDetailed(routedEvent(models.NotificationRouteSourceTraffic))
	if err == nil {
		t.Fatal("expected the failed delivery to surface an error")
	}
	if status != DeliverySuppressed {
		t.Fatalf("status = %v, want DeliverySuppressed", status)
	}

	for _, text := range append([]string{err.Error(), buf.String()}, recorder.all()...) {
		if strings.Contains(text, "TOPSECRET123") {
			t.Fatalf("credential leaked into log/audit text: %q", text)
		}
		if strings.Contains(text, "?") {
			t.Fatalf("URL query survived into log/audit text: %q", text)
		}
	}
	if !strings.Contains(err.Error(), "connection refused") {
		t.Fatalf("diagnostics lost, error no longer names the transport cause: %q", err.Error())
	}
	if !strings.Contains(err.Error(), "Get") {
		t.Fatalf("diagnostics lost, error no longer names the operation: %q", err.Error())
	}
}

// TestRouteEventConfirmRetryPathScrubsPathCredentials covers the path-shaped
// credential (token in the URL path rather than the query string).
func TestRouteEventConfirmRetryPathScrubsPathCredentials(t *testing.T) {
	enableNotifications(t)
	disableLegacyChain(t)
	useRoute(t, models.NotificationRoute{
		Source:    models.NotificationRouteSourceExpire,
		Enabled:   true,
		Providers: models.StringArray{"scrub-b"},
	})
	failing := newMockSender("scrub-b")
	failing.failUntil = 100
	failing.failWith = failWithURLError(false)
	installMock(t, "scrub-b", failing)

	buf := captureLog(t)
	recorder := captureAudit(t)

	_, err := RouteEventDetailed(routedEvent(models.NotificationRouteSourceExpire))
	if err == nil {
		t.Fatal("expected the failed delivery to surface an error")
	}
	for _, text := range append([]string{err.Error(), buf.String()}, recorder.all()...) {
		if strings.Contains(text, "TOKEN456") {
			t.Fatalf("path credential leaked into log/audit text: %q", text)
		}
	}
}

// --- P3-1: escalation claim failure must not fail a delivered alert ---

// TestEscalationConfirmFailureKeepsDeliveredAlert asserts that once the base
// chain delivered, a failed escalation marker write is bookkeeping only: the
// call still reports DeliveryDelivered with no error (so callers confirm the
// main alert instead of re-sending it), the failure is logged, and the
// "sent, unconfirmed" marker stays for the sweep to confirm later.
func TestEscalationConfirmFailureKeepsDeliveredAlert(t *testing.T) {
	enableNotifications(t)
	disableLegacyChain(t)
	useRoute(t, models.NotificationRoute{
		Source:              models.NotificationRouteSourceOffline,
		Enabled:             true,
		Providers:           models.StringArray{"claim-primary"},
		EscalationProviders: models.StringArray{"claim-second"},
		EscalationMinutes:   10,
	})
	primary := newMockSender("claim-primary")
	second := newMockSender("claim-second")
	installMock(t, "claim-primary", primary)
	installMock(t, "claim-second", second)

	previousDue := escalationDueFn
	escalationDueFn = func(incidentID uint, minutes int, now time.Time) bool { return true }
	previousClaim := escalationClaimFn
	claimCalls := 0
	escalationClaimFn = func(incidentID uint, message string, now time.Time) (bool, error) {
		claimCalls++
		return false, errors.New("database temporarily unavailable")
	}
	t.Cleanup(func() {
		escalationDueFn = previousDue
		escalationClaimFn = previousClaim
	})

	buf := captureLog(t)
	event := routedEvent(models.NotificationRouteSourceOffline)
	event.IncidentID = 9001
	status, err := RouteEventDetailed(event)
	if err != nil {
		t.Fatalf("claim bookkeeping error surfaced as a delivery error: %v", err)
	}
	if status != DeliveryDelivered {
		t.Fatalf("status = %v, want DeliveryDelivered (the alert is out)", status)
	}
	if got := primary.attemptCount(); got != 1 {
		t.Fatalf("primary attempts = %d, want 1", got)
	}
	if got := second.attemptCount(); got != 1 {
		t.Fatalf("escalation attempts = %d, want 1", got)
	}
	if claimCalls != 1 {
		t.Fatalf("claim calls = %d, want 1", claimCalls)
	}
	if !escalationSentUnconfirmed(9001) {
		t.Fatal("claim failure must keep the sent-unconfirmed marker for the sweep")
	}
	if !strings.Contains(buf.String(), "database temporarily unavailable") {
		t.Fatalf("claim failure was not logged: %q", buf.String())
	}
}

// --- P3-2: EscalationOnly must not require a base chain ---

// TestEscalationOnlyWithEmptyBaseChainStillEscalates asserts that a sweep
// event (EscalationOnly) delivers the escalation tier even when the source has
// no base provider chain configured at all.
func TestEscalationOnlyWithEmptyBaseChainStillEscalates(t *testing.T) {
	enableNotifications(t)
	disableLegacyChain(t)
	useRoute(t, models.NotificationRoute{
		Source:              models.NotificationRouteSourceLoad,
		Enabled:             true,
		Providers:           models.StringArray{},
		EscalationProviders: models.StringArray{"empty-base-second"},
		EscalationMinutes:   10,
	})
	second := newMockSender("empty-base-second")
	installMock(t, "empty-base-second", second)

	previousDue := escalationDueFn
	escalationDueFn = func(incidentID uint, minutes int, now time.Time) bool { return true }
	previousClaim := escalationClaimFn
	escalationClaimFn = func(incidentID uint, message string, now time.Time) (bool, error) { return true, nil }
	t.Cleanup(func() {
		escalationDueFn = previousDue
		escalationClaimFn = previousClaim
	})

	event := routedEvent(models.NotificationRouteSourceLoad)
	event.Event = "Escalated"
	event.IncidentID = 42
	event.DedupeKey = "escalate:empty-base"
	event.EscalationOnly = true
	status, err := RouteEventDetailed(event)
	if err != nil {
		t.Fatalf("RouteEvent: %v", err)
	}
	if status != DeliveryDelivered {
		t.Fatalf("status = %v, want DeliveryDelivered", status)
	}
	if got := second.attemptCount(); got != 1 {
		t.Fatalf("escalation attempts = %d, want 1 (base chain must not be required)", got)
	}
}

// TestEscalationOnlyWithoutAnyConfiguredChannelStaysUnconfigured keeps the
// historical empty-channel semantics: nothing configured on either tier is
// still "no notification channel configured".
func TestEscalationOnlyWithoutAnyConfiguredChannelStaysUnconfigured(t *testing.T) {
	enableNotifications(t)
	disableLegacyChain(t)
	useRoute(t, models.NotificationRoute{
		Source:              models.NotificationRouteSourceSynthetic,
		Enabled:             true,
		Providers:           models.StringArray{},
		EscalationProviders: models.StringArray{},
		EscalationMinutes:   10,
	})
	second := newMockSender("all-empty-second")
	installMock(t, "all-empty-second", second)

	event := routedEvent(models.NotificationRouteSourceSynthetic)
	event.Event = "Escalated"
	event.IncidentID = 43
	event.DedupeKey = "escalate:all-empty"
	event.EscalationOnly = true
	status, err := RouteEventDetailed(event)
	if err == nil {
		t.Fatal("expected the empty-channel error to keep surfacing")
	}
	if !strings.Contains(err.Error(), "no notification channel configured") {
		t.Fatalf("unexpected error for the all-empty case: %v", err)
	}
	if status != DeliverySuppressed {
		t.Fatalf("status = %v, want DeliverySuppressed", status)
	}
	if got := second.attemptCount(); got != 0 {
		t.Fatalf("attempts = %d, want 0", got)
	}
}

// --- P3-3: unconfirmed confirm-retries are exempt from the route cooldown ---

// TestUnconfirmedEscalationConfirmRetryIgnoresRouteCooldown asserts that an
// EscalationOnly event carrying the sent-unconfirmed marker reaches the
// confirmation write even while the route cooldown is active (that path does
// not send anything, so the cooldown must not postpone it).
func TestUnconfirmedEscalationConfirmRetryIgnoresRouteCooldown(t *testing.T) {
	enableNotifications(t)
	disableLegacyChain(t)
	useRoute(t, models.NotificationRoute{
		Source:              models.NotificationRouteSourceOffline,
		Enabled:             true,
		Providers:           models.StringArray{"cd-primary"},
		EscalationProviders: models.StringArray{"cd-second"},
		EscalationMinutes:   10,
		CooldownSeconds:     3600,
	})
	primary := newMockSender("cd-primary")
	second := newMockSender("cd-second")
	installMock(t, "cd-primary", primary)
	installMock(t, "cd-second", second)

	previousClaim := escalationClaimFn
	claimCalls := 0
	escalationClaimFn = func(incidentID uint, message string, now time.Time) (bool, error) {
		claimCalls++
		return true, nil
	}
	t.Cleanup(func() { escalationClaimFn = previousClaim })

	const key = "escalate:cooldown-1"
	recordCooldown(models.NotificationRouteSourceOffline, "", key)
	escalationMarkSentUnconfirmed(5001)
	t.Cleanup(func() { escalationClearSentUnconfirmed(5001) })

	event := routedEvent(models.NotificationRouteSourceOffline)
	event.Event = "Escalated"
	event.IncidentID = 5001
	event.DedupeKey = key
	event.EscalationOnly = true
	status, err := RouteEventDetailed(event)
	if err != nil {
		t.Fatalf("confirm-only retry: %v", err)
	}
	if status != DeliveryDelivered {
		t.Fatalf("status = %v, want DeliveryDelivered", status)
	}
	if claimCalls != 1 {
		t.Fatalf("claim calls = %d, want 1 (cooldown must not postpone a confirm-only retry)", claimCalls)
	}
	if got := second.attemptCount(); got != 0 {
		t.Fatalf("confirm-only retry re-sent the escalation: %d", got)
	}
}

// TestEscalationOnlyFreshSendStillHonorsRouteCooldown is the guard for the
// exemption above: a real (sending) escalation inside the cooldown window is
// still suppressed.
func TestEscalationOnlyFreshSendStillHonorsRouteCooldown(t *testing.T) {
	enableNotifications(t)
	disableLegacyChain(t)
	useRoute(t, models.NotificationRoute{
		Source:              models.NotificationRouteSourceOffline,
		Enabled:             true,
		Providers:           models.StringArray{"cd2-primary"},
		EscalationProviders: models.StringArray{"cd2-second"},
		EscalationMinutes:   10,
		CooldownSeconds:     3600,
	})
	second := newMockSender("cd2-second")
	installMock(t, "cd2-second", second)

	previousDue := escalationDueFn
	escalationDueFn = func(incidentID uint, minutes int, now time.Time) bool { return true }
	previousClaim := escalationClaimFn
	claimCalls := 0
	escalationClaimFn = func(incidentID uint, message string, now time.Time) (bool, error) {
		claimCalls++
		return true, nil
	}
	t.Cleanup(func() {
		escalationDueFn = previousDue
		escalationClaimFn = previousClaim
	})

	const key = "escalate:cooldown-2"
	recordCooldown(models.NotificationRouteSourceOffline, "", key)

	event := routedEvent(models.NotificationRouteSourceOffline)
	event.Event = "Escalated"
	event.IncidentID = 5002
	event.DedupeKey = key
	event.EscalationOnly = true
	status, err := RouteEventDetailed(event)
	if err != nil {
		t.Fatalf("RouteEvent: %v", err)
	}
	if status != DeliverySuppressed {
		t.Fatalf("status = %v, want DeliverySuppressed inside the cooldown", status)
	}
	if claimCalls != 0 {
		t.Fatalf("claim calls = %d, want 0 (cooldown must still suppress fresh sends)", claimCalls)
	}
	if got := second.attemptCount(); got != 0 {
		t.Fatalf("attempts = %d, want 0", got)
	}
}
