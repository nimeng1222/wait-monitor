package messageSender

import (
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/wait/wait/config"
	"github.com/wait/wait/database/models"
	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
)

// enableNotifications installs an in-memory config database with the global
// notification switch on, mirroring a deployment that has notifications enabled.
func enableNotifications(t *testing.T) {
	t.Helper()
	db, err := gorm.Open(sqlite.Open("file:"+t.Name()+"?mode=memory&cache=shared"), &gorm.Config{})
	if err != nil {
		t.Fatalf("open config database: %v", err)
	}
	if err := config.SetDb(db); err != nil {
		t.Fatalf("initialize config database: %v", err)
	}
	t.Cleanup(func() { config.Set("notification_enabled", false) })
	if err := config.Set("notification_enabled", true); err != nil {
		t.Fatalf("enable notifications: %v", err)
	}
}

func routedEvent(source string) RoutedEvent {
	return RoutedEvent{
		Source:  source,
		Event:   "Offline",
		Message: "node is offline",
		Emoji:   "🔴",
		Time:    time.Now(),
	}
}

func TestRouteEventMultiProviderRoute(t *testing.T) {
	enableNotifications(t)
	disableLegacyChain(t)
	useRoute(t, models.NotificationRoute{
		Source:    models.NotificationRouteSourceOffline,
		Enabled:   true,
		Providers: models.StringArray{models.NotificationRouteSourceOffline + "-a", models.NotificationRouteSourceOffline + "-b"},
	})
	first := newMockSender("offline-a")
	second := newMockSender("offline-b")
	installMock(t, "offline-a", first)
	installMock(t, "offline-b", second)

	if err := RouteEvent(routedEvent(models.NotificationRouteSourceOffline)); err != nil {
		t.Fatalf("RouteEvent: %v", err)
	}
	if got := first.attemptCount(); got != 1 {
		t.Fatalf("primary provider attempts = %d, want 1", got)
	}
	if got := second.attemptCount(); got != 0 {
		t.Fatalf("fallback provider was used although primary succeeded: %d", got)
	}
}

func TestRouteEventFallsBackAfterProviderFailure(t *testing.T) {
	enableNotifications(t)
	disableLegacyChain(t)
	useRoute(t, models.NotificationRoute{
		Source:    models.NotificationRouteSourceLoad,
		Enabled:   true,
		Providers: models.StringArray{"chain-a", "chain-b", "chain-c"},
	})
	failing := newMockSender("chain-a")
	failing.failUntil = 100 // always fail within one delivery
	fallback := newMockSender("chain-b")
	unused := newMockSender("chain-c")
	installMock(t, "chain-a", failing)
	installMock(t, "chain-b", fallback)
	installMock(t, "chain-c", unused)

	if err := RouteEvent(routedEvent(models.NotificationRouteSourceLoad)); err != nil {
		t.Fatalf("RouteEvent: %v", err)
	}
	if got := failing.attemptCount(); got != 3 {
		t.Fatalf("failing provider attempts = %d, want the 3-attempt retry policy", got)
	}
	if got := fallback.attemptCount(); got != 1 {
		t.Fatalf("fallback provider attempts = %d, want 1", got)
	}
	if got := unused.attemptCount(); got != 0 {
		t.Fatalf("third provider was used after fallback succeeded: %d", got)
	}
}

func TestRouteEventAllProvidersFailReturnsFinalError(t *testing.T) {
	enableNotifications(t)
	disableLegacyChain(t)
	useRoute(t, models.NotificationRoute{
		Source:    models.NotificationRouteSourceTraffic,
		Enabled:   true,
		Providers: models.StringArray{"allfail-a", "allfail-b"},
	})
	first := newMockSender("allfail-a")
	first.failUntil = 100
	first.failWith = errors.New("channel a is down")
	second := newMockSender("allfail-b")
	second.failUntil = 100
	second.failWith = errors.New("channel b is down")
	installMock(t, "allfail-a", first)
	installMock(t, "allfail-b", second)

	err := RouteEvent(routedEvent(models.NotificationRouteSourceTraffic))
	if err == nil {
		t.Fatal("expected an error when every channel fails")
	}
	if !strings.Contains(err.Error(), "allfail-a -> allfail-b") {
		t.Fatalf("error does not record the tried chain in order: %v", err)
	}
	if !strings.Contains(err.Error(), "channel b is down") {
		t.Fatalf("error does not record the final provider reason: %v", err)
	}
}

func TestRouteEventContainsProviderPanic(t *testing.T) {
	enableNotifications(t)
	disableLegacyChain(t)
	useRoute(t, models.NotificationRoute{
		Source:    models.NotificationRouteSourceExpire,
		Enabled:   true,
		Providers: models.StringArray{"panic-a", "panic-b"},
	})
	panicking := newMockSender("panic-a")
	panicking.panics = true
	healthy := newMockSender("panic-b")
	installMock(t, "panic-a", panicking)
	installMock(t, "panic-b", healthy)

	if err := RouteEvent(routedEvent(models.NotificationRouteSourceExpire)); err != nil {
		t.Fatalf("RouteEvent: %v", err)
	}
	if got := healthy.attemptCount(); got != 1 {
		t.Fatalf("healthy provider attempts = %d, want 1 after the panic", got)
	}
}

func TestRouteEventSuppressesConcurrentDuplicate(t *testing.T) {
	enableNotifications(t)
	disableLegacyChain(t)
	useRoute(t, models.NotificationRoute{
		Source:    models.NotificationRouteSourceRenewal,
		Enabled:   true,
		Providers: models.StringArray{"dup-a"},
	})
	blocking := newMockSender("dup-a")
	blocking.block = make(chan struct{})
	installMock(t, "dup-a", blocking)
	var closeOnce sync.Once
	closeBlock := func() { closeOnce.Do(func() { close(blocking.block) }) }
	t.Cleanup(closeBlock)

	event := routedEvent(models.NotificationRouteSourceRenewal)
	event.DedupeKey = "dup-key"

	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		if err := RouteEvent(event); err != nil {
			t.Errorf("first RouteEvent: %v", err)
		}
	}()
	// Wait until the first delivery is inside the provider send.
	deadline := time.Now().Add(2 * time.Second)
	for blocking.attemptCount() == 0 {
		if time.Now().After(deadline) {
			t.Fatal("first delivery never started")
		}
		time.Sleep(time.Millisecond)
	}
	if err := RouteEvent(event); err != nil {
		t.Fatalf("duplicate RouteEvent: %v", err)
	}
	closeBlock()
	wg.Wait()
	if got := blocking.attemptCount(); got != 1 {
		t.Fatalf("provider attempts = %d, want 1 (duplicate suppressed)", got)
	}
}

func TestRouteEventHonoursRouteCooldown(t *testing.T) {
	enableNotifications(t)
	disableLegacyChain(t)
	useRoute(t, models.NotificationRoute{
		Source:          models.NotificationRouteSourceSession,
		Enabled:         true,
		Providers:       models.StringArray{"cool-a"},
		CooldownSeconds: 600,
	})
	sender := newMockSender("cool-a")
	installMock(t, "cool-a", sender)

	event := routedEvent(models.NotificationRouteSourceSession)
	event.DedupeKey = "cool-key"
	if err := RouteEvent(event); err != nil {
		t.Fatalf("first RouteEvent: %v", err)
	}
	if err := RouteEvent(event); err != nil {
		t.Fatalf("second RouteEvent: %v", err)
	}
	if got := sender.attemptCount(); got != 1 {
		t.Fatalf("provider attempts = %d, want 1 during the cooldown window", got)
	}
}

func TestRouteEventWithoutCooldownAllowsRepeat(t *testing.T) {
	enableNotifications(t)
	disableLegacyChain(t)
	useRoute(t, models.NotificationRoute{
		Source:    models.NotificationRouteSourceSession,
		Enabled:   true,
		Providers: models.StringArray{"repeat-a"},
	})
	sender := newMockSender("repeat-a")
	installMock(t, "repeat-a", sender)

	event := routedEvent(models.NotificationRouteSourceSession)
	event.DedupeKey = "repeat-key"
	for i := 0; i < 2; i++ {
		if err := RouteEvent(event); err != nil {
			t.Fatalf("RouteEvent[%d]: %v", i, err)
		}
	}
	if got := sender.attemptCount(); got != 2 {
		t.Fatalf("provider attempts = %d, want 2 with cooldown disabled (legacy behaviour)", got)
	}
}

func TestRouteEventLegacySingleChannelConfiguration(t *testing.T) {
	// 先初始化数据库单例：它会把 config 指向真实库，之后 enableNotifications
	// 再把 config 切到测试库，两条数据源各司其职。
	setupRouterDB(t)
	enableNotifications(t)
	registerMockProvider(t, "legacymock")

	if err := config.Set(config.NotificationMethodKey, "legacymock"); err != nil {
		t.Fatalf("set notification method: %v", err)
	}
	t.Cleanup(func() { config.Set(config.NotificationMethodKey, "none") })
	if err := saveProviderRow(t, "legacymock", `{"token":"legacy-plaintext-token"}`); err != nil {
		t.Fatalf("save provider row: %v", err)
	}
	sender := newMockSender("legacymock")
	installMock(t, "legacymock", sender)

	// No route rows exist at all: the source must resolve to the legacy chain.
	chain := ResolveChain(models.NotificationRouteSourceOffline, "")
	if len(chain) != 1 || chain[0] != "legacymock" {
		t.Fatalf("legacy chain = %v, want [legacymock]", chain)
	}
	if err := RouteEvent(routedEvent(models.NotificationRouteSourceOffline)); err != nil {
		t.Fatalf("RouteEvent: %v", err)
	}
	if got := sender.attemptCount(); got != 1 {
		t.Fatalf("legacy provider attempts = %d, want 1", got)
	}
}

func TestRouteEventDisabledRouteFallsBackToLegacy(t *testing.T) {
	enableNotifications(t)
	disableLegacyChain(t)
	useRoute(t, models.NotificationRoute{
		Source:    models.NotificationRouteSourceOffline,
		Enabled:   false,
		Providers: models.StringArray{"disabled-a"},
	})
	unused := newMockSender("disabled-a")
	installMock(t, "disabled-a", unused)

	err := RouteEvent(routedEvent(models.NotificationRouteSourceOffline))
	if err == nil {
		t.Fatal("expected an error when no channel is available")
	}
	if unused.attemptCount() != 0 {
		t.Fatal("disabled route still delivered a notification")
	}
}

func TestRouteEventEscalationAppendsSecondChannel(t *testing.T) {
	enableNotifications(t)
	disableLegacyChain(t)
	useRoute(t, models.NotificationRoute{
		Source:              models.NotificationRouteSourceSynthetic,
		Enabled:             true,
		Providers:           models.StringArray{"esc-a"},
		EscalationProviders: models.StringArray{"esc-b"},
		EscalationMinutes:   10,
	})
	primary := newMockSender("esc-a")
	secondary := newMockSender("esc-b")
	installMock(t, "esc-a", primary)
	installMock(t, "esc-b", secondary)

	previousDue := escalationDueFn
	escalationDueFn = func(incidentID uint, minutes int, now time.Time) bool {
		return incidentID == 42 && minutes == 10
	}
	previousClaim := escalationClaimFn
	escalationClaimFn = func(incidentID uint, message string, now time.Time) (bool, error) { return true, nil }
	t.Cleanup(func() {
		escalationDueFn = previousDue
		escalationClaimFn = previousClaim
	})

	event := routedEvent(models.NotificationRouteSourceSynthetic)
	event.IncidentID = 42
	if err := RouteEvent(event); err != nil {
		t.Fatalf("RouteEvent: %v", err)
	}
	if got := primary.attemptCount(); got != 1 {
		t.Fatalf("primary attempts = %d, want 1", got)
	}
	if got := secondary.attemptCount(); got != 1 {
		t.Fatalf("escalation channel attempts = %d, want 1", got)
	}
	// 基础链收到原始消息；只有升级层的消息带 [ESCALATED] 前缀。
	base := primary.received()
	if len(base) != 1 || strings.HasPrefix(base[0].Message, "[ESCALATED]") {
		t.Fatalf("base chain message was marked unexpectedly: %#v", base)
	}
	escalated := secondary.received()
	if len(escalated) != 1 || !strings.HasPrefix(escalated[0].Message, "[ESCALATED] ") {
		t.Fatalf("escalation message was not marked: %#v", escalated)
	}
}

func TestRouteEventSkipsEscalationWhenNotDue(t *testing.T) {
	enableNotifications(t)
	disableLegacyChain(t)
	useRoute(t, models.NotificationRoute{
		Source:              models.NotificationRouteSourceSynthetic,
		Enabled:             true,
		Providers:           models.StringArray{"noesc-a"},
		EscalationProviders: models.StringArray{"noesc-b"},
		EscalationMinutes:   10,
	})
	primary := newMockSender("noesc-a")
	secondary := newMockSender("noesc-b")
	installMock(t, "noesc-a", primary)
	installMock(t, "noesc-b", secondary)

	previousDue := escalationDueFn
	escalationDueFn = func(incidentID uint, minutes int, now time.Time) bool { return false }
	t.Cleanup(func() { escalationDueFn = previousDue })

	event := routedEvent(models.NotificationRouteSourceSynthetic)
	event.IncidentID = 42
	if err := RouteEvent(event); err != nil {
		t.Fatalf("RouteEvent: %v", err)
	}
	if secondary.attemptCount() != 0 {
		t.Fatal("escalation channel was used although escalation was not due")
	}
	received := primary.received()
	if len(received) != 1 || strings.HasPrefix(received[0].Message, "[ESCALATED]") {
		t.Fatalf("message was marked as escalated unexpectedly: %#v", received)
	}
}

func TestRouteEventDisabledWhenNotificationsGloballyOff(t *testing.T) {
	db, err := gorm.Open(sqlite.Open("file:"+t.Name()+"?mode=memory&cache=shared"), &gorm.Config{})
	if err != nil {
		t.Fatalf("open config database: %v", err)
	}
	if err := config.SetDb(db); err != nil {
		t.Fatalf("initialize config database: %v", err)
	}
	if err := config.Set("notification_enabled", false); err != nil {
		t.Fatalf("disable notifications: %v", err)
	}
	disableLegacyChain(t)
	useRoute(t, models.NotificationRoute{
		Source:    models.NotificationRouteSourceGeneric,
		Enabled:   true,
		Providers: models.StringArray{"off-a"},
	})
	sender := newMockSender("off-a")
	installMock(t, "off-a", sender)

	if err := RouteEvent(routedEvent(models.NotificationRouteSourceGeneric)); err != nil {
		t.Fatalf("RouteEvent: %v", err)
	}
	if sender.attemptCount() != 0 {
		t.Fatal("notification was sent while notifications are globally disabled")
	}
}

func TestSourceForEventMapping(t *testing.T) {
	cases := map[string]string{
		"Offline":   models.NotificationRouteSourceOffline,
		"Online":    models.NotificationRouteSourceOffline,
		"Alert":     models.NotificationRouteSourceLoad,
		"Traffic":   models.NotificationRouteSourceTraffic,
		"Expire":    models.NotificationRouteSourceExpire,
		"Renew":     models.NotificationRouteSourceRenewal,
		"Login":     models.NotificationRouteSourceSession,
		"Something": models.NotificationRouteSourceGeneric,
		"":          models.NotificationRouteSourceGeneric,
	}
	for event, want := range cases {
		if got := SourceForEvent(event, ""); got != want {
			t.Errorf("SourceForEvent(%q) = %q, want %q", event, got, want)
		}
	}
	if got := SourceForEvent("Renew", models.NotificationRouteSourceSubscription); got != models.NotificationRouteSourceSubscription {
		t.Fatalf("explicit override ignored: %q", got)
	}
}

func TestSendViaDirectProvider(t *testing.T) {
	enableNotifications(t)
	sender := newMockSender("direct-a")
	installMock(t, "direct-a", sender)
	if err := SendVia("direct-a", "hello", "title"); err != nil {
		t.Fatalf("SendVia: %v", err)
	}
	if sender.attemptCount() != 1 {
		t.Fatalf("direct send attempts = %d, want 1", sender.attemptCount())
	}
	if err := SendVia("missing-provider", "hello", "title"); err == nil {
		t.Fatal("expected an error for an unloaded provider")
	}
}

func TestProviderInstanceRegistration(t *testing.T) {
	registerMockProvider(t, "registeredmock")
	if err := RegisterProviderInstance("registeredmock", `{"token":"abc"}`); err != nil {
		t.Fatalf("RegisterProviderInstance: %v", err)
	}
	if _, ok := ProviderInstance("registeredmock"); !ok {
		t.Fatal("provider was not registered")
	}
	DropProviderInstance("registeredmock")
	if _, ok := ProviderInstance("registeredmock"); ok {
		t.Fatal("provider was not dropped")
	}
	if err := RegisterProviderInstance("no-such-provider", "{}"); err == nil {
		t.Fatal("expected an error for an unknown provider")
	}
}
