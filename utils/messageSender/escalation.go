package messageSender

import (
	"context"
	"log"
	"time"

	"github.com/wait/wait/database"
	"github.com/wait/wait/database/models"
	dmonitoring "github.com/wait/wait/database/monitoring"
)

// defaultRouteResolver reads one route from the database. Resolution order is
// rule-specific override -> source default; a missing row is not an error, the
// caller falls back to the legacy single-channel configuration.
func defaultRouteResolver(source, ruleID string) (models.NotificationRoute, bool) {
	if ruleID != "" {
		if route, err := database.GetNotificationRouteByRule(source, ruleID); err == nil && route != nil {
			return *route, true
		}
	}
	route, err := database.GetNotificationRouteBySource(source)
	if err != nil || route == nil {
		return models.NotificationRoute{}, false
	}
	return *route, true
}

// defaultEscalationDue reports whether the incident is due for escalation.
// EscalationDue re-validates the incident state (open, an alert was delivered,
// not muted, not suppressed by a maintenance window) at the given time, so the
// sweep and the inline path both re-check right before sending (R2).
func defaultEscalationDue(incidentID uint, minutes int, now time.Time) bool {
	due, err := dmonitoring.EscalationDue(incidentID, minutes, now)
	if err != nil {
		log.Printf("[messageSender] escalation check failed for incident %d: %v", incidentID, err)
		return false
	}
	return due
}

// defaultEscalationClaim records the escalation marker. It only reports success
// when this call performed the write, so the caller knows the confirmation
// landed and can stop retrying (R1). An error is surfaced so the caller keeps
// the "sent, unconfirmed" state and retries the confirmation alone.
func defaultEscalationClaim(incidentID uint, message string, now time.Time) (bool, error) {
	performed, err := dmonitoring.RecordEscalation(incidentID, message, now)
	if err != nil {
		return false, err
	}
	return performed, nil
}

// escalateMinInterval bounds how often the escalation sweep rewrites the same
// incident. One minute keeps unconfirmed escalations retrying promptly.
const escalateMinInterval = time.Minute

// RunEscalationSweep scans open incidents periodically and escalates those that
// stayed unrecovered past their route's escalation window. ctx cancellation
// stops the loop for graceful shutdown.
func RunEscalationSweep(ctx context.Context) {
	ticker := time.NewTicker(escalateMinInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			runEscalationPass()
		}
	}
}

func runEscalationPass() {
	incidents, err := dmonitoring.ListIncidents("open", 500)
	if err != nil {
		log.Printf("[messageSender] escalation sweep failed to list incidents: %v", err)
		return
	}
	if len(incidents) == 0 {
		return
	}
	now := nowFn()
	for _, incident := range incidents {
		// 规则优先：命中具体 load/synthetic 规则覆盖，否则回落来源默认链。
		route, ok := routeResolver(incident.SourceType, incident.RuleID)
		if !ok || !route.Enabled || route.EscalationMinutes <= 0 || len(route.EscalationProviders) == 0 {
			continue
		}
		due, err := dmonitoring.EscalationDue(incident.Id, route.EscalationMinutes, now)
		if err != nil {
			log.Printf("[messageSender] escalation sweep failed for incident %d: %v", incident.Id, err)
			continue
		}
		if !due {
			continue
		}
		// RouteEvent 只投递升级层，并在发送成功后才写入 escalated 标记；
		// 发送失败不写标记，下一轮巡检自然重试。
		if err := RouteEvent(RoutedEvent{
			Source:         route.Source,
			RuleID:         incident.RuleID,
			Event:          "Escalated",
			Time:           now,
			Message:        incident.Title + " is still unresolved",
			Emoji:          "🚨",
			IncidentID:     incident.Id,
			DedupeKey:      "escalate:" + incidentFingerprint(incident),
			EscalationOnly: true,
		}); err != nil {
			log.Printf("[messageSender] escalation notification failed for incident %d: %v", incident.Id, err)
		}
	}
}

func incidentFingerprint(incident models.Incident) string {
	return incident.SourceType + ":" + incident.SourceID + ":" + incident.Fingerprint
}
