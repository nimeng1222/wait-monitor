package messageSender

import (
	"context"
	"log"
	"time"

	"github.com/wait/wait/database"
	"github.com/wait/wait/database/models"
	dmonitoring "github.com/wait/wait/database/monitoring"
)

func init() {
	// review-2026-11-30: release sent-unconfirmed escalation markers when incidents
	// resolve or are deleted so escalationUnconfirmed does not leak over time.
	dmonitoring.RegisterIncidentResolvedHook(ClearEscalationUnconfirmed)
}

// defaultRouteResolver reads one route from the database. Resolution order is
// enabled rule-specific override -> source default; a disabled or missing rule
// override falls through to the source default chain, and a missing row lets
// the caller fall back to the legacy single-channel configuration.
// review-2026-11-30
func defaultRouteResolver(source, ruleID string) (models.NotificationRoute, bool) {
	if ruleID != "" {
		if route, err := database.GetNotificationRouteByRule(source, ruleID); err == nil && route != nil && route.Enabled {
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
const (
	escalateMinInterval   = time.Minute
	escalationPassTimeout = 45 * time.Second // review-2026-11-30: bound each pass < tick interval
)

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
			passCtx, cancel := context.WithTimeout(ctx, escalationPassTimeout)
			runEscalationPassContext(passCtx)
			cancel()
		}
	}
}

func runEscalationPass() {
	passCtx, cancel := context.WithTimeout(context.Background(), escalationPassTimeout)
	defer cancel()
	runEscalationPassContext(passCtx)
}

func runEscalationPassContext(ctx context.Context) {
	if ctx != nil && ctx.Err() != nil {
		return
	}
	const sweepBatchLimit = 500
	incidents, err := dmonitoring.ListIncidents("open", sweepBatchLimit)
	if err != nil {
		log.Printf("[messageSender] escalation sweep failed to list incidents: %v", err)
		return
	}
	// review-2026-11-30: when the open incident list is complete (< limit), prune
	// any stale entries left in escalationUnconfirmed for no-longer-open incidents.
	if len(incidents) < sweepBatchLimit {
		openSet := make(map[uint]struct{}, len(incidents))
		for _, inc := range incidents {
			openSet[inc.Id] = struct{}{}
		}
		escalationUnconfirmed.Range(func(key, _ any) bool {
			if id, ok := key.(uint); ok {
				if _, stillOpen := openSet[id]; !stillOpen {
					escalationUnconfirmed.Delete(id)
				}
			}
			return true
		})
	}
	if len(incidents) == 0 {
		return
	}
	now := nowFn()
	for _, incident := range incidents {
		if ctx != nil && ctx.Err() != nil {
			log.Printf("[messageSender] escalation sweep stopped early: %v", ctx.Err())
			return
		}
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
