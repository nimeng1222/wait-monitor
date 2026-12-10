package messageSender

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/wait/wait/database/dbcore"
	"github.com/wait/wait/database/models"
	dmonitoring "github.com/wait/wait/database/monitoring"
	"github.com/wait/wait/utils/messageSender/factory"
)

// review-2026-11-30 P1-6 companion: scrubSendError handles *url.Error via
// errors.As, errors.Join multi-errors, and %v-formatted embedded URLs.
func TestScrubSendErrorRedactsWrappedAndEmbeddedURLs(t *testing.T) {
	urlErr := &url.Error{
		Op:  "Post",
		URL: "https://user:supersecret@api.telegram.org/bot123456:ABCDEF_SECRET/sendMessage?token=tok999",
		Err: errors.New("connection refused"),
	}
	wrapped := fmt.Errorf("telegram send failed: %w", urlErr)
	scrubbedWrapped := scrubSendError(wrapped).Error()
	if strings.Contains(scrubbedWrapped, "supersecret") || strings.Contains(scrubbedWrapped, "ABCDEF_SECRET") || strings.Contains(scrubbedWrapped, "tok999") {
		t.Fatalf("wrapped *url.Error leaked credentials: %q", scrubbedWrapped)
	}

	// %v-formatted error (loses *url.Error type) -> regex fallback must redact URL.
	plainFmt := fmt.Errorf("request to https://admin:hunter2@hooks.example.com/secret/path?key=xyz123 failed: timeout")
	scrubbedPlain := scrubSendError(plainFmt).Error()
	if strings.Contains(scrubbedPlain, "hunter2") || strings.Contains(scrubbedPlain, "secret/path") || strings.Contains(scrubbedPlain, "xyz123") {
		t.Fatalf("formatted URL error leaked credentials: %q", scrubbedPlain)
	}
	if !strings.Contains(scrubbedPlain, "https://hooks.example.com/[redacted]") {
		t.Fatalf("expected redacted host preservation, got %q", scrubbedPlain)
	}

	// errors.Join multi-error containing a *url.Error and a plain URL error.
	joined := errors.Join(urlErr, plainFmt)
	scrubbedJoined := scrubSendError(joined).Error()
	if strings.Contains(scrubbedJoined, "supersecret") || strings.Contains(scrubbedJoined, "hunter2") || strings.Contains(scrubbedJoined, "ABCDEF_SECRET") {
		t.Fatalf("joined error leaked credentials: %q", scrubbedJoined)
	}
}

type destroyTrackingSender struct {
	*mockSender
	destroyed *atomic.Int32
}

func (d *destroyTrackingSender) Destroy() error {
	d.destroyed.Add(1)
	return nil
}

// review-2026-11-30 P3: RegisterProviderInstance calls old.Destroy() when
// overwriting an existing provider instance.
func TestRegisterProviderInstanceDestroysReplacedProvider(t *testing.T) {
	const name = "review-replace-destroy-provider"
	var firstDestroyed, secondDestroyed atomic.Int32
	var registering atomic.Bool

	factory.RegisterMessageSender(func() factory.IMessageSender {
		// factory.RegisterMessageSender invokes constructor once immediately to read GetName().
		if !registering.Load() {
			return &destroyTrackingSender{mockSender: newMockSender(name), destroyed: new(atomic.Int32)}
		}
		if firstDestroyed.Load() == 0 && secondDestroyed.Load() == 0 && providerInstanceCount(name) == 0 {
			return &destroyTrackingSender{mockSender: newMockSender(name), destroyed: &firstDestroyed}
		}
		return &destroyTrackingSender{mockSender: newMockSender(name), destroyed: &secondDestroyed}
	})
	t.Cleanup(func() {
		providerMu.Lock()
		delete(providerRegistry, name)
		providerMu.Unlock()
	})
	registering.Store(true)

	if err := RegisterProviderInstance(name, `{}`); err != nil {
		t.Fatalf("first RegisterProviderInstance: %v", err)
	}
	if got := firstDestroyed.Load(); got != 0 {
		t.Fatalf("expected 0 destroys on first register, got %d", got)
	}

	if err := RegisterProviderInstance(name, `{}`); err != nil {
		t.Fatalf("second RegisterProviderInstance: %v", err)
	}
	if got := firstDestroyed.Load(); got != 1 {
		t.Fatalf("expected old provider Destroy() to be called once on overwrite, got %d", got)
	}
	if got := secondDestroyed.Load(); got != 0 {
		t.Fatalf("expected new provider not destroyed, got %d", got)
	}
}

func providerInstanceCount(name string) int {
	providerMu.RLock()
	defer providerMu.RUnlock()
	if _, ok := providerRegistry[name]; ok {
		return 1
	}
	return 0
}

// review-2026-11-30 P3: RouteEventDetailed queries routeResolver only ONCE per
// event and normalizes empty Source to "offline" for route & escalation resolution.
func TestRouteEventDetailedResolvesRouteOnceAndNormalizesSource(t *testing.T) {
	enableNotifications(t)
	disableLegacyChain(t)

	var calls atomic.Int32
	var seenSources []string
	prev := routeResolver
	routeResolver = func(source, ruleID string) (models.NotificationRoute, bool) {
		calls.Add(1)
		seenSources = append(seenSources, source)
		return models.NotificationRoute{
			Source:              source,
			Enabled:             true,
			Providers:           models.StringArray{"single-lookup-p1"},
			EscalationMinutes:   5,
			EscalationProviders: models.StringArray{"single-lookup-p2"},
		}, true
	}
	t.Cleanup(func() { routeResolver = prev })

	p1 := newMockSender("single-lookup-p1")
	p2 := newMockSender("single-lookup-p2")
	installMock(t, "single-lookup-p1", p1)
	installMock(t, "single-lookup-p2", p2)

	ev := routedEvent("") // empty source -> normalized to "generic"
	status, err := RouteEventDetailed(ev)
	if err != nil {
		t.Fatalf("RouteEventDetailed: %v", err)
	}
	if status != DeliveryDelivered {
		t.Fatalf("expected DeliveryDelivered, got %v", status)
	}
	if got := calls.Load(); got != 1 {
		t.Fatalf("expected routeResolver to be called exactly once, got %d", got)
	}
	if len(seenSources) != 1 || seenSources[0] != models.NotificationRouteSourceGeneric {
		t.Fatalf("expected normalized source %q, got %v", models.NotificationRouteSourceGeneric, seenSources)
	}
}

// review-2026-11-30 P3: defaultRouteResolver falls through to source default
// when a rule-specific route exists with Enabled == false.
func TestDefaultRouteResolverFallsThroughDisabledRuleRoute(t *testing.T) {
	db := dbcore.GetDBInstance()
	if err := db.AutoMigrate(&models.NotificationRoute{}); err != nil {
		t.Fatal(err)
	}
	src := "load"
	ruleID := "rule-disabled-fallthrough"
	t.Cleanup(func() {
		_ = db.Where("source = ? AND rule_id IN ?", src, []string{ruleID, ""}).Delete(&models.NotificationRoute{}).Error
	})

	_ = db.Where("source = ? AND rule_id IN ?", src, []string{ruleID, ""}).Delete(&models.NotificationRoute{}).Error
	if err := db.Create(&models.NotificationRoute{
		Source:    src,
		RuleID:    "",
		Enabled:   true,
		Providers: models.StringArray{"default-p"},
	}).Error; err != nil {
		t.Fatal(err)
	}
	disabledRule := models.NotificationRoute{
		Source:    src,
		RuleID:    ruleID,
		Enabled:   false,
		Providers: models.StringArray{"disabled-p"},
	}
	if err := db.Create(&disabledRule).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Model(&disabledRule).Update("enabled", false).Error; err != nil {
		t.Fatal(err)
	}

	route, found := defaultRouteResolver(src, ruleID)
	if !found || route.RuleID != "" || len(route.Providers) != 1 || route.Providers[0] != "default-p" {
		t.Fatalf("expected fallthrough to enabled source default route, got found=%v route=%+v", found, route)
	}
}

// review-2026-11-30 P3: cooldowns map stays strictly bounded at maxCooldownEntries
// by evicting the oldest-expiring entries when active entries exceed the cap.
func TestCooldownsMapEvictsOldestWhenExceedingCap(t *testing.T) {
	cooldownMu.Lock()
	prev := cooldowns
	cooldowns = make(map[string]time.Time)
	cooldownMu.Unlock()
	t.Cleanup(func() {
		cooldownMu.Lock()
		cooldowns = prev
		cooldownMu.Unlock()
	})

	route := models.NotificationRoute{Source: "load", Enabled: true, CooldownSeconds: 3600}
	baseNow := time.Now()
	step := 0
	prevNow := nowFn
	nowFn = func() time.Time {
		step++
		return baseNow.Add(time.Duration(step) * time.Millisecond)
	}
	t.Cleanup(func() { nowFn = prevNow })

	for i := 0; i < maxCooldownEntries+25; i++ {
		recordCooldownForRoute(route, true, "load", fmt.Sprintf("key-%05d", i))
	}

	cooldownMu.Lock()
	size := len(cooldowns)
	_, oldestStillPresent := cooldowns["load|key-00000"]
	_, newestPresent := cooldowns[fmt.Sprintf("load|key-%05d", maxCooldownEntries+24)]
	cooldownMu.Unlock()

	if size > maxCooldownEntries {
		t.Fatalf("cooldowns map exceeded cap: got %d, max %d", size, maxCooldownEntries)
	}
	if oldestStillPresent {
		t.Fatal("expected oldest cooldown entry to be evicted")
	}
	if !newestPresent {
		t.Fatal("expected newest cooldown entry to be retained")
	}
}

// review-2026-11-30 P3: ClearEscalationUnconfirmed cleans up per-incident tracking
// and runEscalationPassContext exits cleanly when context is already cancelled.
func TestEscalationUnconfirmedCleanupAndCancelledPass(t *testing.T) {
	escalationUnconfirmed.Store(uint(777), struct{}{})
	if _, ok := escalationUnconfirmed.Load(uint(777)); !ok {
		t.Fatal("expected incident 777 to be stored")
	}
	ClearEscalationUnconfirmed(777)
	if _, ok := escalationUnconfirmed.Load(uint(777)); ok {
		t.Fatal("expected ClearEscalationUnconfirmed to clear incident 777")
	}

	// Verify hook export works with database/monitoring.
	dmonitoring.RegisterIncidentResolvedHook(func(uint) {})

	// Cancelled ctx should return immediately without panicking or doing DB work.
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	runEscalationPassContext(ctx)
}

type failingURLSender struct {
	*mockSender
	sendErr error
}

func (f *failingURLSender) SendTextMessage(string, string) error {
	return f.sendErr
}

func (f *failingURLSender) SendEvent(models.EventMessage) error {
	return f.sendErr
}

// review-2026-12-10: SendVia scrubs credentials from provider errors, and
// parseTemplate performs single-pass substitution without re-expanding placeholders
// injected inside event fields.
func TestSendViaScrubsErrorsAndParseTemplateIsSinglePass(t *testing.T) {
	enableNotifications(t)
	const provName = "review-20261210-scrub-sendvia"
	s := &failingURLSender{
		mockSender: newMockSender(provName),
		sendErr: &url.Error{
			Op:  "Post",
			URL: "https://user:topsecret@hooks.example.com/secret-token-123?key=abc",
			Err: errors.New("connection refused"),
		},
	}
	installMock(t, provName, s)

	err := SendVia(provName, "hello", "title")
	if err == nil {
		t.Fatal("expected SendVia error")
	}
	if strings.Contains(err.Error(), "topsecret") || strings.Contains(err.Error(), "secret-token-123") {
		t.Fatalf("SendVia leaked credentials in error: %v", err)
	}

	ev := models.EventMessage{
		Event:   "Offline",
		Message: "node says {{client}} {{emoji}}",
		Emoji:   "🚨",
		Clients: []models.Client{{Name: "prod-node-1"}},
		Time:    time.Date(2026, 12, 10, 0, 0, 0, 0, time.UTC),
	}
	rendered := parseTemplate("{{message}} | {{client}}", ev)
	want := "node says {{client}} {{emoji}} | prod-node-1"
	if rendered != want {
		t.Fatalf("parseTemplate single-pass mismatch:\n got: %q\nwant: %q", rendered, want)
	}
}
