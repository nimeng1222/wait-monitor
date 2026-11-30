package messageSender

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"log"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/wait/wait/config"
	"github.com/wait/wait/database"
	"github.com/wait/wait/database/auditlog"
	"github.com/wait/wait/database/models"
	"github.com/wait/wait/utils/messageSender/factory"
)

// defaultSendAttempts matches the historical retry policy of every channel.
const defaultSendAttempts = 3

// shortResponseError is returned by some providers (QQ relays) for a response
// body that actually means "delivered". It has been treated as success since
// the single-channel implementation and stays that way.
const shortResponseError = "short response: \x00\x00\x00\x1a\x00\x00\x00"

// maxCooldownEntries bounds the in-memory cooldown table; expired entries are
// pruned once the bound is exceeded.
const maxCooldownEntries = 4096

// RoutedEvent is one logical notification travelling through the router.
type RoutedEvent struct {
	Source     string
	Event      string
	Clients    []models.Client
	Time       time.Time
	Message    string
	Emoji      string
	IncidentID uint
	DedupeKey  string
	// RuleID selects a rule-specific channel chain (load task id, synthetic
	// check id). Empty means the source default chain applies.
	RuleID string
	// EscalationOnly delivers just the escalation tier. The periodic sweep uses
	// it so an ongoing alert is not re-sent on the primary chain every minute.
	EscalationOnly bool
	// ApplyTemplate renders the configured notification template for plain-text
	// channels. Set by SendEvent (historical template semantics); clear for
	// plain-text deliveries, which pass the message through verbatim (R6).
	ApplyTemplate bool
}

var (
	providerMu       sync.RWMutex
	providerRegistry = map[string]factory.IMessageSender{}

	inFlightMu sync.Mutex
	inFlight   = map[string]struct{}{}

	// escalationUnconfirmed remembers incidents whose escalation was sent but
	// whose confirmation write failed. The next attempt confirms without
	// re-sending. It is in-memory on purpose: a restart loses it and the sweep
	// re-sends, the documented duplicate boundary for non-idempotent channels.
	escalationUnconfirmed sync.Map

	cooldownMu sync.Mutex
	cooldowns  = map[string]time.Time{}
)

// Test seams. Production code never reassigns them; tests replace them and
// restore the previous value with t.Cleanup.
var (
	routeResolver     routeResolverFunc = defaultRouteResolver
	escalationDueFn                     = defaultEscalationDue
	escalationClaimFn                   = defaultEscalationClaim
	nowFn                               = time.Now
	sendAttempts                        = defaultSendAttempts
)

// routeResolverFunc resolves the channel route for a source, preferring a
// rule-specific override over the source default.
type routeResolverFunc func(source, ruleID string) (models.NotificationRoute, bool)

// RegisterProviderInstance adds or replaces the live instance for one provider
// name. It returns an error when the provider cannot be constructed, its stored
// credentials cannot be decrypted (R7: never send ciphertext as a credential),
// or initialization fails; callers treat that as "this channel is unavailable"
// so the fallback chain moves on to the next provider.
func RegisterProviderInstance(name, addition string) error {
	constructor, exists := factory.GetConstructor(name)
	if !exists {
		return fmt.Errorf("message sender provider not found: %s", name)
	}
	decoded, err := DecryptSensitiveFields(name, addition)
	if err != nil {
		return fmt.Errorf("provider %s credentials are unusable: %w", name, err)
	}
	provider := constructor()
	if err := providerFromJSON(provider, decoded); err != nil {
		return err
	}
	if err := provider.Init(); err != nil {
		return fmt.Errorf("failed to initialize provider %s: %w", name, err)
	}
	providerMu.Lock()
	old, existed := providerRegistry[name]
	providerRegistry[name] = provider
	providerMu.Unlock()
	// review-2026-11-30: destroy replaced provider outside providerMu to release
	// any resources (timers, pools, handles) owned by the previous instance.
	if existed && old != nil && old != provider {
		_ = old.Destroy()
	}
	return nil
}

func providerFromJSON(provider factory.IMessageSender, addition string) error {
	if strings.TrimSpace(addition) == "" {
		return nil
	}
	if err := jsonUnmarshalProvider(provider, addition); err != nil {
		return fmt.Errorf("failed to load config for provider %s: %w", provider.GetName(), err)
	}
	return nil
}

// ProviderInstance returns the live instance for a provider name.
func ProviderInstance(name string) (factory.IMessageSender, bool) {
	providerMu.RLock()
	defer providerMu.RUnlock()
	provider, ok := providerRegistry[name]
	return provider, ok
}

// DropProviderInstance removes a provider instance, for example after its
// stored configuration was deleted.
func DropProviderInstance(name string) {
	providerMu.Lock()
	defer providerMu.Unlock()
	if provider, ok := providerRegistry[name]; ok {
		_ = provider.Destroy()
		delete(providerRegistry, name)
	}
}

// CurrentProvider keeps the historical accessor: it returns the instance behind
// the legacy notification_method configuration.
func CurrentProvider() factory.IMessageSender {
	if !config.Initialized() {
		return nil
	}
	name, _ := config.GetAs[string](config.NotificationMethodKey, "none")
	if name == "" || name == "none" {
		return nil
	}
	provider, ok := ProviderInstance(name)
	if !ok {
		return nil
	}
	return provider
}

// legacyProviderName resolves the single-channel configuration. It returns an
// empty name when notifications are disabled or unset.
func legacyProviderName() string {
	if !config.Initialized() {
		return ""
	}
	name, _ := config.GetAs[string](config.NotificationMethodKey, "none")
	if name == "" || name == "none" {
		return ""
	}
	if _, exists := factory.GetConstructor(name); !exists {
		return ""
	}
	if _, err := database.GetMessageSenderConfigByName(name); err != nil {
		return ""
	}
	return name
}

// ResolveChain returns the ordered base provider chain for one notification
// rule. Resolution order is rule-specific override -> source default -> legacy
// single-channel provider. ruleID may be empty for sources without per-rule
// chains (offline, traffic, ...); load and synthetic pass their rule id.
func ResolveChain(source, ruleID string) []string {
	route, ok := routeResolver(source, ruleID)
	return baseChainFromRoute(route, ok)
}

func baseChainFromRoute(route models.NotificationRoute, ok bool) []string {
	if ok && route.Enabled && len(route.Providers) > 0 {
		return append([]string{}, route.Providers...)
	}
	return legacyChainFunc()
}

// ResolveEscalationChain returns the escalation channels of the matched route
// that are not already part of the base chain.
func ResolveEscalationChain(source, ruleID string, baseChain []string) []string {
	route, ok := routeResolver(source, ruleID)
	return escalationChainFromRoute(route, ok, baseChain)
}

func escalationChainFromRoute(route models.NotificationRoute, ok bool, baseChain []string) []string {
	if !ok || !route.Enabled || len(route.EscalationProviders) == 0 {
		return nil
	}
	chain := make([]string, 0, len(route.EscalationProviders))
	for _, name := range route.EscalationProviders {
		if !containsString(baseChain, name) {
			chain = append(chain, name)
		}
	}
	return chain
}

// legacyChainFunc resolves the single-channel fallback chain from the legacy
// notification_method configuration. It is a variable so tests can isolate the
// routing engine from the database.
var legacyChainFunc = func() []string {
	if name := legacyProviderName(); name != "" {
		return []string{name}
	}
	return nil
}

// auditLogFn is the audit-trail sink for delivery outcomes. It is a variable
// so tests can capture the exact text that would be persisted.
var auditLogFn = auditlog.Log

// DeliveryStatus distinguishes the three outcomes of a routed delivery.
// Callers must only confirm notification state (incident counters, cooldown
// bookkeeping) after DeliveryDelivered — a suppressed duplicate was sent by
// whichever call already holds the in-flight guard.
type DeliveryStatus int

const (
	// DeliverySuppressed means nothing was sent: notifications are globally
	// disabled, a concurrent delivery of the same event holds the in-flight
	// guard, or the route cooldown is still active.
	DeliverySuppressed DeliveryStatus = iota
	// DeliveryDelivered means at least one channel accepted the message.
	DeliveryDelivered
)

// RouteEvent delivers one event through the resolved channel chain with
// ordered fallback. The base chain stops at the first success; escalation
// channels, when due, form a second delivery tier so an ongoing alert always
// reaches the second channel even though the primary succeeded.
func RouteEvent(event RoutedEvent) error {
	_, err := RouteEventDetailed(event)
	return err
}

// RouteEventDetailed delivers one event and reports whether a channel actually
// accepted it (R5). Concurrent duplicates return DeliverySuppressed instead of
// a premature success.
func RouteEventDetailed(event RoutedEvent) (DeliveryStatus, error) {
	if event.Time.IsZero() {
		event.Time = nowFn()
	}
	if !notificationsEnabled() {
		return DeliverySuppressed, nil
	}
	key := eventDedupeKey(event)
	if !beginInFlight(key) {
		log.Printf("[messageSender] duplicate event suppressed: %s", key)
		return DeliverySuppressed, nil
	}
	defer endInFlight(key)

	source := event.Source
	if source == "" {
		source = models.NotificationRouteSourceGeneric
	}
	// review-2026-11-30: resolve route once per delivery using normalized source
	// instead of querying routeResolver up to 7 times across base/cooldown/escalation.
	route, hasRoute := routeResolver(source, event.RuleID)
	baseChain := baseChainFromRoute(route, hasRoute)
	// review-2026-09-25 P3-2: an EscalationOnly sweep event does not need a
	// base chain — the escalation tier delivers through the route's escalation
	// providers alone. The historical "no channel configured" error still
	// applies when neither tier has anything to send through.
	if len(baseChain) == 0 && !escalationTierConfiguredForRoute(event, route, hasRoute) {
		return DeliverySuppressed, fmt.Errorf("no notification channel configured for source %q", source)
	}
	// review-2026-09-25 P3-3: a confirm-only retry (escalation sent but its
	// marker write failed) sends nothing, so the route cooldown must not
	// postpone it; fresh sends stay subject to the cooldown.
	confirmOnlyRetry := event.EscalationOnly && event.IncidentID != 0 && escalationSentUnconfirmed(event.IncidentID)
	if cooldownActiveForRoute(route, hasRoute, source, key) && !confirmOnlyRetry {
		return DeliverySuppressed, nil
	}

	eventMessage := models.EventMessage{
		Event:      event.Event,
		Clients:    event.Clients,
		Time:       event.Time,
		Message:    event.Message,
		Emoji:      event.Emoji,
		Source:     source,
		RuleID:     event.RuleID,
		IncidentID: event.IncidentID,
		DedupeKey:  event.DedupeKey,
	}
	status := DeliverySuppressed
	var baseErr error
	if !event.EscalationOnly {
		delivered, err := deliverThroughChain(baseChain, route, hasRoute, source, key, eventMessage, event.ApplyTemplate)
		if err != nil {
			baseErr = err
		}
		if delivered {
			status = DeliveryDelivered
		}
	}
	escalated, escalationErr := deliverEscalationTier(event, route, hasRoute, baseChain, source, key, eventMessage)
	if escalationErr != nil {
		// review-2026-09-25 P3-1: once the alert itself was delivered, a failed
		// escalation marker write is bookkeeping only — log it and keep the
		// sent-unconfirmed marker for the sweep, but do not surface it as a
		// delivery error: callers would otherwise skip their own delivery
		// confirmation and re-send the main alert. EscalationOnly sweep events
		// keep the error so the failure stays visible to the scheduler.
		if event.EscalationOnly && baseErr == nil {
			baseErr = escalationErr
		} else {
			log.Printf("[messageSender] escalation bookkeeping failed for incident %d: %v", event.IncidentID, escalationErr)
		}
	}
	if escalated {
		status = DeliveryDelivered
	}
	return status, baseErr
}

// escalationTierConfigured reports whether the event's route has a usable
// escalation tier. It mirrors the gate at the top of deliverEscalationTier so
// RouteEventDetailed can tell "no base chain but escalation configured" apart
// from "nothing configured at all".
func escalationTierConfigured(event RoutedEvent) bool {
	if !event.EscalationOnly || event.IncidentID == 0 {
		return false
	}
	source := event.Source
	if source == "" {
		source = models.NotificationRouteSourceGeneric
	}
	route, ok := routeResolver(source, event.RuleID)
	return escalationTierConfiguredForRoute(event, route, ok)
}

func escalationTierConfiguredForRoute(event RoutedEvent, route models.NotificationRoute, ok bool) bool {
	if !event.EscalationOnly || event.IncidentID == 0 {
		return false
	}
	return ok && route.Enabled && route.EscalationMinutes > 0 && len(route.EscalationProviders) > 0
}

// deliverEscalationTier runs the second-channel delivery for one incident and
// reports whether this call delivered an escalation message.
//
// R1: the escalation is confirmed (incident_events marker) only after a channel
// accepts the message. A failed delivery leaves no marker, so the next sweep
// retries it. Concurrent sweep and inline deliveries share the in-flight guard,
// and a delivery that succeeded but whose confirmation failed (database error)
// keeps an in-memory "sent, unconfirmed" marker so the retry confirms without
// sending again. The one duplicate window that cannot be closed without
// channel-side idempotency keys is a crash/restart between a successful send
// and its confirmation; it is documented in the design note.
func deliverEscalationTier(event RoutedEvent, route models.NotificationRoute, hasRoute bool, baseChain []string, source, key string, eventMessage models.EventMessage) (bool, error) {
	if event.IncidentID == 0 {
		return false, nil
	}
	if !hasRoute || !route.Enabled || route.EscalationMinutes <= 0 || len(route.EscalationProviders) == 0 {
		return false, nil
	}
	guardKey := escalationGuardKey(event.IncidentID)
	if !beginInFlight(guardKey) {
		log.Printf("[messageSender] escalation for incident %d already in progress", event.IncidentID)
		return false, nil
	}
	defer endInFlight(guardKey)

	if !escalationSentUnconfirmed(event.IncidentID) {
		// R2: re-validate immediately before sending. The incident may have
		// recovered, been muted, or fallen inside a maintenance window since the
		// sweep selected it.
		if !escalationDueFn(event.IncidentID, route.EscalationMinutes, nowFn()) {
			return false, nil
		}
		chain := escalationChainFromRoute(route, hasRoute, baseChain)
		if len(chain) == 0 {
			return false, nil
		}
		escalated := eventMessage
		escalated.Emoji = escalateEmoji(escalated.Emoji)
		escalated.Message = "[ESCALATED] " + escalated.Message
		if _, err := deliverThroughChain(chain, route, hasRoute, source, key, escalated, event.ApplyTemplate); err != nil {
			// No marker on failure: the next sweep retries the escalation.
			return false, fmt.Errorf("escalation delivery failed for %s: %w", source, err)
		}
		escalationMarkSentUnconfirmed(event.IncidentID)
	}

	// R1: confirm only after the send succeeded.
	claimed, err := escalationClaimFn(event.IncidentID, event.Message, nowFn())
	if err != nil {
		return true, err
	}
	escalationClearSentUnconfirmed(event.IncidentID)
	return claimed, nil
}

// ClearEscalationUnconfirmed removes any cached sent-unconfirmed escalation
// state for a resolved or deleted incident. review-2026-11-30
func ClearEscalationUnconfirmed(incidentID uint) {
	escalationClearSentUnconfirmed(incidentID)
}

func escalationGuardKey(incidentID uint) string {
	return "escalate:" + strconv.FormatUint(uint64(incidentID), 10)
}

func escalationSentUnconfirmed(incidentID uint) bool {
	_, ok := escalationUnconfirmed.Load(incidentID)
	return ok
}

func escalationMarkSentUnconfirmed(incidentID uint) {
	escalationUnconfirmed.Store(incidentID, struct{}{})
}

func escalationClearSentUnconfirmed(incidentID uint) {
	escalationUnconfirmed.Delete(incidentID)
}

// deliverThroughChain sends through one ordered chain, stopping at the first
// success. It reports whether a channel accepted the message; the returned
// error names every tried provider and the final reason.
func deliverThroughChain(chain []string, route models.NotificationRoute, hasRoute bool, source, dedupeKey string, event models.EventMessage, applyTemplate bool) (bool, error) {
	var lastErr error
	tried := make([]string, 0, len(chain))
	for _, name := range chain {
		tried = append(tried, name)
		if err := sendThrough(name, event, applyTemplate); err != nil {
			// review-2026-09-25 P2: transport failures embed the full request
			// URL (query tokens, path credentials that R3 stores encrypted and
			// the API masks). Scrub before the text reaches the process log,
			// the audit trail, or the caller.
			scrubbed := scrubSendError(err)
			log.Printf("[messageSender] provider %s failed for %s: %v", name, source, scrubbed)
			lastErr = scrubbed
			continue
		}
		recordCooldownForRoute(route, hasRoute, source, dedupeKey)
		auditLogFn("", "", "Notification sent via "+name+": "+event.Event, "info")
		return true, nil
	}
	finalErr := fmt.Errorf("all notification channels failed for %s (%s): %w", source, strings.Join(tried, " -> "), lastErr)
	auditLogFn("", "", finalErr.Error(), "error")
	return false, finalErr
}

// embeddedURLPattern catches http(s) URLs embedded in plain/%v-formatted or
// third-party errors that do not wrap *url.Error. review-2026-11-30 P1-6
var embeddedURLPattern = regexp.MustCompile(`https?://[^\s"'<>` + "`" + `]+`)

// scrubSendError returns an error whose text no longer carries credentials.
// Providers build send failures from *url.Error, which always prints the full
// request URL — including query tokens (webhook keys) and path credentials
// (ServerChan sendkeys). We inspect error trees via errors.As (and multi-unwrap)
// AND apply a regex URL-redaction fallback so even %v-formatted or third-party
// errors can never leak credentials into logs or audit records.
// review-2026-09-25 P2; review-2026-11-30 P1-6
func scrubSendError(err error) error {
	if err == nil {
		return nil
	}
	text := err.Error()
	var urlErr *url.Error
	if errors.As(err, &urlErr) && urlErr != nil && urlErr.URL != "" {
		text = strings.ReplaceAll(text, urlErr.URL, redactTransportURL(urlErr.URL))
	}
	scrubURLErrorsInTree(err, &text)
	text = embeddedURLPattern.ReplaceAllStringFunc(text, func(match string) string {
		trimmed := strings.TrimRight(match, ".,;:)]}")
		suffix := match[len(trimmed):]
		return redactTransportURL(trimmed) + suffix
	})
	return errors.New(text)
}

func scrubURLErrorsInTree(err error, text *string) {
	if err == nil {
		return
	}
	if urlErr, ok := err.(*url.Error); ok && urlErr.URL != "" {
		*text = strings.ReplaceAll(*text, urlErr.URL, redactTransportURL(urlErr.URL))
	}
	switch unwrapped := err.(type) {
	case interface{ Unwrap() error }:
		scrubURLErrorsInTree(unwrapped.Unwrap(), text)
	case interface{ Unwrap() []error }:
		for _, child := range unwrapped.Unwrap() {
			scrubURLErrorsInTree(child, text)
		}
	}
}

// redactTransportURL keeps only scheme and host; the path and query of
// notification endpoints routinely carry the credential itself.
func redactTransportURL(raw string) string {
	parsed, err := url.Parse(raw)
	if err != nil || parsed.Host == "" {
		return "[redacted-url]"
	}
	return parsed.Scheme + "://" + parsed.Host + "/[redacted]"
}

// sendThrough delivers through one provider with the shared retry policy and
// panic containment so one broken channel cannot take down the fallback chain.
func sendThrough(name string, event models.EventMessage, applyTemplate bool) error {
	provider, ok := ProviderInstance(name)
	if !ok {
		return fmt.Errorf("provider %s is not loaded", name)
	}
	attempts := sendAttempts
	if attempts < 1 {
		attempts = 1
	}
	var lastErr error
	for attempt := 0; attempt < attempts; attempt++ {
		lastErr = safeSend(provider, event, applyTemplate)
		if lastErr == nil || lastErr.Error() == shortResponseError {
			return nil
		}
	}
	return lastErr
}

// safeSend delivers through one provider instance. Providers implementing
// IEventMessageSender receive the structured event; plain-text providers get a
// rendered message.
//
// R6: the two entry points keep their historical semantics. SendEvent renders
// the configured template exactly once and uses it as the whole body;
// SendTextMessage/SendVia deliver the caller's message verbatim. An earlier
// revision concatenated the raw message with the rendered template, which
// duplicated the body and expanded the template twice.
func safeSend(provider factory.IMessageSender, event models.EventMessage, applyTemplate bool) (err error) {
	defer func() {
		if r := recover(); r != nil {
			err = fmt.Errorf("provider %s panicked: %v", provider.GetName(), r)
		}
	}()
	if eventSender, ok := provider.(factory.IEventMessageSender); ok {
		return eventSender.SendEvent(event)
	}
	message := event.Message
	if applyTemplate {
		message = parseTemplate(notificationTemplate(), event)
	}
	return provider.SendTextMessage(message, event.Event)
}

// notificationTemplate returns the configured plain-text template, falling back
// to the historical default when unset or unreadable.
func notificationTemplate() string {
	const legacyDefault = "{{emoji}}{{emoji}}{{emoji}}\nEvent: {{event}}\nClients: {{client}}\nMessage: {{message}}\nTime: {{time}}"
	if !config.Initialized() {
		return legacyDefault
	}
	template, err := config.GetAs[string](config.NotificationTemplateKey, legacyDefault)
	if err != nil || template == "" {
		return legacyDefault
	}
	return template
}

// notificationsEnabled reports the global notification switch.
func notificationsEnabled() bool {
	if !config.Initialized() {
		return false
	}
	enabled, err := config.GetAs[bool](config.NotificationEnabledKey, false)
	return err == nil && enabled
}

// SendEvent is the historical entry point. It routes through the channel
// configuration using the source inferred from the event name and keeps the
// historical template semantics for plain-text channels.
func SendEvent(event models.EventMessage) error {
	_, err := SendEventDetailed(event)
	return err
}

// SendEventDetailed routes an event and reports whether a channel accepted it,
// so callers only confirm notification state after a real delivery (R5).
func SendEventDetailed(event models.EventMessage) (DeliveryStatus, error) {
	return RouteEventDetailed(RoutedEvent{
		Source:        SourceForEvent(event.Event, event.Source),
		Event:         event.Event,
		Clients:       event.Clients,
		Time:          event.Time,
		Message:       event.Message,
		Emoji:         event.Emoji,
		RuleID:        event.RuleID,
		IncidentID:    event.IncidentID,
		DedupeKey:     event.DedupeKey,
		ApplyTemplate: true,
	})
}

// TextDelivery carries the full identity of a plain-text notification so the
// caller can attach it to a rule and an incident (synthetic probes) and inspect
// the delivery outcome.
type TextDelivery struct {
	Source     string
	RuleID     string
	Title      string
	Message    string
	IncidentID uint
	DedupeKey  string
}

// SendTextMessage is the historical entry point for plain text notifications.
// The message is delivered verbatim (R6).
func SendTextMessage(message string, title string) error {
	_, err := SendTextMessageRouted(TextDelivery{
		Source:  models.NotificationRouteSourceGeneric,
		Title:   title,
		Message: message,
	})
	return err
}

// SendTextMessageWithSource routes a plain text notification under an explicit
// source so the synthetic monitor can own its own channel rule. The message is
// delivered verbatim (R6).
func SendTextMessageWithSource(source, message, title string) error {
	_, err := SendTextMessageRouted(TextDelivery{Source: source, Title: title, Message: message})
	return err
}

// SendTextMessageRouted delivers a plain-text notification with full identity
// and reports whether a channel accepted it (R5).
func SendTextMessageRouted(delivery TextDelivery) (DeliveryStatus, error) {
	return RouteEventDetailed(RoutedEvent{
		Source:     delivery.Source,
		Event:      delivery.Title,
		Message:    delivery.Message,
		RuleID:     delivery.RuleID,
		IncidentID: delivery.IncidentID,
		DedupeKey:  delivery.DedupeKey,
		Time:       nowFn(),
	})
}

// SendVia delivers a plain text message through one named provider directly,
// bypassing routing. Used by the admin test endpoint.
func SendVia(name, message, title string) error {
	provider, ok := ProviderInstance(name)
	if !ok {
		return fmt.Errorf("provider %s is not loaded", name)
	}
	return safeSend(provider, models.EventMessage{Event: title, Message: message, Time: nowFn()}, false)
}

// SourceForEvent maps an event name to a route source, honouring an explicit
// override from the caller.
func SourceForEvent(event, override string) string {
	if override != "" {
		return override
	}
	switch event {
	case messageEventOffline, messageEventOnline:
		return models.NotificationRouteSourceOffline
	case messageEventAlert:
		return models.NotificationRouteSourceLoad
	case messageEventTraffic:
		return models.NotificationRouteSourceTraffic
	case messageEventExpire:
		return models.NotificationRouteSourceExpire
	case messageEventRenew:
		return models.NotificationRouteSourceRenewal
	case messageEventLogin:
		return models.NotificationRouteSourceSession
	default:
		return models.NotificationRouteSourceGeneric
	}
}

const (
	messageEventOffline = "Offline"
	messageEventOnline  = "Online"
	messageEventAlert   = "Alert"
	messageEventTraffic = "Traffic"
	messageEventExpire  = "Expire"
	messageEventRenew   = "Renew"
	messageEventLogin   = "Login"
)

func eventDedupeKey(event RoutedEvent) string {
	if event.DedupeKey != "" {
		return event.DedupeKey
	}
	if event.IncidentID != 0 {
		return fmt.Sprintf("incident:%d:%s", event.IncidentID, event.Event)
	}
	clients := make([]string, 0, len(event.Clients))
	for _, client := range event.Clients {
		name := client.Name
		if strings.TrimSpace(name) == "" {
			name = client.UUID
		}
		clients = append(clients, name)
	}
	digest := sha256.Sum256([]byte(strings.Join([]string{
		SourceForEvent(event.Event, event.Source), event.Event, strings.Join(clients, ","),
		event.Message, event.Time.Format(time.RFC3339),
	}, "\x00")))
	return hex.EncodeToString(digest[:8])
}

func beginInFlight(key string) bool {
	inFlightMu.Lock()
	defer inFlightMu.Unlock()
	if _, busy := inFlight[key]; busy {
		return false
	}
	inFlight[key] = struct{}{}
	return true
}

func endInFlight(key string) {
	inFlightMu.Lock()
	defer inFlightMu.Unlock()
	delete(inFlight, key)
}

func cooldownActive(source, ruleID, key string) bool {
	route, ok := routeResolver(source, ruleID)
	return cooldownActiveForRoute(route, ok, source, key)
}

func cooldownActiveForRoute(route models.NotificationRoute, ok bool, source, key string) bool {
	if !ok || !route.Enabled || route.CooldownSeconds <= 0 {
		return false
	}
	cooldownMu.Lock()
	defer cooldownMu.Unlock()
	until, exists := cooldowns[source+"|"+key]
	return exists && until.After(nowFn())
}

func recordCooldown(source, ruleID, key string) {
	route, ok := routeResolver(source, ruleID)
	recordCooldownForRoute(route, ok, source, key)
}

func recordCooldownForRoute(route models.NotificationRoute, ok bool, source, key string) {
	if !ok || !route.Enabled || route.CooldownSeconds <= 0 {
		return
	}
	cooldownMu.Lock()
	defer cooldownMu.Unlock()
	now := nowFn()
	cooldowns[source+"|"+key] = now.Add(time.Duration(route.CooldownSeconds) * time.Second)
	// 长时间运行的进程会累积大量冷却条目：超过阈值时先清掉已过期的，
	// 若仍超过上限则淘汰最早过期的条目，保证内存严格有界。review-2026-11-30
	if len(cooldowns) > maxCooldownEntries {
		for entry, until := range cooldowns {
			if !until.After(now) {
				delete(cooldowns, entry)
			}
		}
		for len(cooldowns) > maxCooldownEntries {
			var oldestKey string
			var oldestUntil time.Time
			first := true
			for entry, until := range cooldowns {
				if first || until.Before(oldestUntil) {
					oldestKey = entry
					oldestUntil = until
					first = false
				}
			}
			if first {
				break
			}
			delete(cooldowns, oldestKey)
		}
	}
}

func containsString(values []string, wanted string) bool {
	for _, value := range values {
		if value == wanted {
			return true
		}
	}
	return false
}

func escalateEmoji(current string) string {
	if strings.Contains(current, "🚨") {
		return current
	}
	return "🚨" + current
}
