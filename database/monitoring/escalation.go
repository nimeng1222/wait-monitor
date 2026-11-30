package monitoring

import (
	"errors"
	"strconv"
	"strings"
	"time"

	"github.com/wait/wait/database/models"
	"gorm.io/gorm"
)

// IncidentEscalatedEventType marks an incident whose alert was escalated to the
// route's second channel. The event row itself is the idempotency marker, so no
// extra incident column is needed.
const IncidentEscalatedEventType = "escalated"

// IsIncidentMuted reports whether an incident currently suppresses
// notifications, so escalation follows the same policy as normal alerts.
func IsIncidentMuted(incident models.Incident, now time.Time) bool {
	return incidentMuted(incident, now)
}

// EscalationDue reports whether an incident has stayed unrecovered long enough
// for the route's escalation window and has not been escalated yet.
//
// It is the pre-send validation for both escalation paths (R2): the incident
// must still be open, must have delivered at least one alert (escalating a
// never-delivered alert would make the second channel the first contact), its
// source object must still allow notifications for that rule, and it must not
// be muted, explicitly suppressed, or covered by a maintenance window that
// started after the incident opened. Both the source object and the
// maintenance windows are re-read here rather than trusted from the incident
// row, because operators disable checks, uncheck clients and open windows while
// incidents stay open.
func EscalationDue(incidentID uint, minutes int, now time.Time) (bool, error) {
	if minutes <= 0 {
		return false, nil
	}
	var incident models.Incident
	if err := getDB().First(&incident, incidentID).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return false, nil
		}
		return false, err
	}
	if incident.Status != "open" || incident.Suppressed || incidentMuted(incident, now) {
		return false, nil
	}
	if !incident.NotificationSent {
		return false, nil
	}
	// 来源对象的通知策略：发送前重新读取，Incident.NotificationSent 只是
	// 「曾经送达过」的快照，不能代表来源规则现在的开关状态。
	allowed, err := sourceObjectAllowsEscalation(getDB(), incident)
	if err != nil {
		return false, err
	}
	if !allowed {
		return false, nil
	}
	openedAt := incident.FirstSeenAt.ToTime()
	if openedAt.IsZero() || now.Sub(openedAt) < time.Duration(minutes)*time.Minute {
		return false, nil
	}
	maintenance, err := maintenanceActiveForIncident(getDB(), incident, now)
	if err != nil {
		return false, err
	}
	if maintenance {
		return false, nil
	}
	var escalated int64
	if err := getDB().Model(&models.IncidentEvent{}).
		Where("incident_id = ? AND type = ?", incidentID, IncidentEscalatedEventType).
		Count(&escalated).Error; err != nil {
		return false, err
	}
	return escalated == 0, nil
}

// sourceObjectAllowsEscalation re-reads the object that produced the incident
// and applies its notification policy. SyntheticCheck and OfflineNotification
// carry independent switches; a disabled or notification-disabled source must
// not escalate, otherwise turning the source off would still page the second
// channel. Sources without their own switch (load, network) only need the
// incident state checks above.
func sourceObjectAllowsEscalation(db *gorm.DB, incident models.Incident) (bool, error) {
	switch incident.SourceType {
	case "synthetic":
		ruleID, err := strconv.ParseUint(strings.TrimSpace(incident.RuleID), 10, 64)
		if err != nil {
			return false, nil
		}
		var check models.SyntheticCheck
		if err := db.Select("id", "enabled", "notification_enabled").First(&check, ruleID).Error; err != nil {
			if errors.Is(err, gorm.ErrRecordNotFound) {
				return false, nil
			}
			return false, err
		}
		return check.Enabled && check.NotificationEnabled, nil
	case "offline":
		var offline models.OfflineNotification
		if err := db.Where("client = ?", incident.SourceID).First(&offline).Error; err != nil {
			if errors.Is(err, gorm.ErrRecordNotFound) {
				return false, nil
			}
			return false, err
		}
		return offline.Enable, nil
	default:
		return true, nil
	}
}

// maintenanceActiveForIncident re-evaluates maintenance windows at send time.
// A window opened after the incident was created still suppresses escalation,
// which the incident's persisted Suppressed flag cannot express on its own.
func maintenanceActiveForIncident(db *gorm.DB, incident models.Incident, now time.Time) (bool, error) {
	var windows []models.MaintenanceWindow
	// review-2026-11-30 P1-8: bind LocalTime values so SQLite compares matching format/TZ.
	nowParam := models.FromTime(now)
	if err := db.Where("enabled = ? AND starts_at <= ? AND ends_at >= ?", true, nowParam, nowParam).Find(&windows).Error; err != nil {
		return false, err
	}
	for _, window := range windows {
		// 不限规则也不限节点的窗口是全局窗口，对所有来源生效。
		if len(window.CheckIDs) == 0 && len(window.NodeUUIDs) == 0 {
			return true, nil
		}
		if ruleScopedMaintenanceMatch(incident, window.CheckIDs) {
			return true, nil
		}
		// node_uuids 按节点范围匹配，与来源类型无关。
		if incident.NodeUUID != "" && contains(window.NodeUUIDs, incident.NodeUUID) {
			return true, nil
		}
	}
	return false, nil
}

// ruleScopedMaintenanceMatch reports whether a window's check_ids entry targets
// this incident's check. check_ids is the SyntheticCheck id space — the
// maintenance window UI only writes synthetic check ids — so it matches
// synthetic incidents only, by the incident's check id. load, offline and
// network incidents have no rule-scoped maintenance field, so their maintenance
// scope stays node_uuids or a global window, exactly matching the normal
// notification path in maintenanceActive. No database lookup is involved: a
// same-numbered load rule can never claim, or lose, a window written for a
// synthetic check.
func ruleScopedMaintenanceMatch(incident models.Incident, checkIDs []string) bool {
	if incident.SourceType != "synthetic" {
		return false
	}
	ruleID := strings.TrimSpace(incident.RuleID)
	return ruleID != "" && contains(checkIDs, ruleID)
}

// RecordEscalation marks an incident as escalated exactly once and appends the
// timeline entry. It reports whether this call performed the escalation, so
// concurrent sweep and inline delivery paths cannot escalate twice. A missing
// incident is not an error: there is nothing left to escalate.
func RecordEscalation(incidentID uint, message string, now time.Time) (bool, error) {
	performed := false
	err := getDB().Transaction(func(tx *gorm.DB) error {
		var incident models.Incident
		if err := tx.First(&incident, incidentID).Error; err != nil {
			if errors.Is(err, gorm.ErrRecordNotFound) {
				return nil
			}
			return err
		}
		var escalated int64
		if err := tx.Model(&models.IncidentEvent{}).
			Where("incident_id = ? AND type = ?", incidentID, IncidentEscalatedEventType).
			Count(&escalated).Error; err != nil {
			return err
		}
		if escalated > 0 {
			return nil
		}
		if incident.Status != "open" {
			return nil
		}
		if err := addIncidentEvent(tx, incidentID, IncidentEscalatedEventType, "", message, now); err != nil {
			return err
		}
		performed = true
		return nil
	})
	if err == nil && performed {
		notifyIncidentChanged()
	}
	return performed, err
}
