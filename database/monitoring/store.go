package monitoring

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/wait/wait/database/dbcore"
	"github.com/wait/wait/database/models"
	"gorm.io/gorm"
)

const (
	resultRetentionPerCheck       = 2500
	openAIResultRetentionPerCheck = 10080
	// review-2026-11-30 N14: retain resolved incidents and their events for 90 days.
	resolvedIncidentRetention = 90 * 24 * time.Hour
	incidentPruneBatchSize    = 500
)

var getDB = dbcore.GetDBInstance

var (
	hookMu                sync.RWMutex
	incidentChangedHook   func()
	incidentResolvedHooks []func(uint)
)

// SetIncidentChangedHook wires incident mutations to the existing dashboard
// push channel without making the database package depend on the API layer.
func SetIncidentChangedHook(hook func()) {
	hookMu.Lock()
	incidentChangedHook = hook
	hookMu.Unlock()
}

func notifyIncidentChanged() {
	hookMu.RLock()
	hook := incidentChangedHook
	hookMu.RUnlock()
	if hook != nil {
		hook()
	}
}

// RegisterIncidentResolvedHook registers a callback invoked after an incident
// transitions to resolved or is deleted, so downstream layers (such as the
// notification escalation cache) can release per-incident state. review-2026-11-30
func RegisterIncidentResolvedHook(hook func(uint)) {
	if hook == nil {
		return
	}
	hookMu.Lock()
	incidentResolvedHooks = append(incidentResolvedHooks, hook)
	hookMu.Unlock()
}

func notifyIncidentResolved(incidentID uint) {
	if incidentID == 0 {
		return
	}
	hookMu.RLock()
	hooks := make([]func(uint), len(incidentResolvedHooks))
	copy(hooks, incidentResolvedHooks)
	hookMu.RUnlock()
	for _, hook := range hooks {
		hook(incidentID)
	}
}

type Notification struct {
	IncidentID uint
	CheckID    uint
	Kind       string
	Sequence   int
	DedupeKey  string
	Title      string
	Message    string
}

const (
	NotificationKindAlert    = "alert"
	NotificationKindRecovery = "recovery"
)

type ExternalTransition struct {
	IncidentID uint
	Changed    bool
	Suppressed bool
}

type IncidentSummary struct {
	Open           int64            `json:"open"`
	Critical       int64            `json:"critical"`
	Warning        int64            `json:"warning"`
	Info           int64            `json:"info"`
	BySource       map[string]int64 `json:"by_source,omitempty"`
	LastResolvedAt models.LocalTime `json:"last_resolved_at"`
}

func ListChecks() ([]models.SyntheticCheck, error) {
	var checks []models.SyntheticCheck
	err := getDB().Order("name ASC").Order("id ASC").Find(&checks).Error
	return checks, err
}

func GetCheck(id uint) (models.SyntheticCheck, error) {
	var check models.SyntheticCheck
	err := getDB().First(&check, id).Error
	return check, err
}

func CreateCheck(check *models.SyntheticCheck) error {
	notificationEnabled := check.NotificationEnabled
	recoveryNotificationEnabled := check.RecoveryNotificationEnabled
	return getDB().Transaction(func(tx *gorm.DB) error {
		if err := tx.Create(check).Error; err != nil {
			return err
		}
		// review-2026-08-09 monitoring-notification: preserve an explicit false
		// because GORM applies default:true to zero values during Create.
		if !notificationEnabled {
			if err := tx.Model(&models.SyntheticCheck{}).Where("id = ?", check.Id).
				Update("notification_enabled", false).Error; err != nil {
				return err
			}
			check.NotificationEnabled = false
		}
		if !recoveryNotificationEnabled {
			if err := tx.Model(&models.SyntheticCheck{}).Where("id = ?", check.Id).
				Update("recovery_notification_enabled", false).Error; err != nil {
				return err
			}
			check.RecoveryNotificationEnabled = false
		}
		return nil
	})
}

func UpdateCheck(check *models.SyntheticCheck) error {
	result := getDB().Model(&models.SyntheticCheck{}).Where("id = ?", check.Id).Updates(map[string]any{
		"name": check.Name, "type": check.Type, "target": check.Target, "method": check.Method,
		"expected_status": check.ExpectedStatus, "expected_value": check.ExpectedValue,
		"dns_record_type": check.DNSRecordType, "tls_warn_days": check.TLSWarnDays,
		"interval_seconds": check.IntervalSeconds, "timeout_seconds": check.TimeoutSeconds,
		"failure_threshold": check.FailureThreshold, "recovery_threshold": check.RecoveryThreshold,
		"cooldown_seconds": check.CooldownSeconds, "notification_enabled": check.NotificationEnabled,
		"recovery_notification_enabled": check.RecoveryNotificationEnabled,
		"enabled":                       check.Enabled,
	})
	if result.Error != nil {
		return result.Error
	}
	if result.RowsAffected == 0 {
		return gorm.ErrRecordNotFound
	}
	return nil
}

func DeleteCheck(id uint) error {
	db := getDB()
	var deletedIncidentIDs []uint
	err := db.Transaction(func(tx *gorm.DB) error {
		var check models.SyntheticCheck
		if err := tx.First(&check, id).Error; err != nil {
			return err
		}
		var txErr error
		deletedIncidentIDs, txErr = deleteSyntheticCheckTx(tx, id)
		if txErr != nil {
			return txErr
		}
		if check.Id == 0 {
			return gorm.ErrRecordNotFound
		}
		return nil
	})
	// review-2026-11-30: notify dashboard & escalation listeners when check deletion removes incidents.
	if err == nil && len(deletedIncidentIDs) > 0 {
		notifyIncidentChanged()
		for _, incidentID := range deletedIncidentIDs {
			notifyIncidentResolved(incidentID)
		}
	}
	return err
}

func ListResults(checkID uint, limit int) ([]models.SyntheticResult, error) {
	if limit < 1 || limit > resultRetentionPerCheck {
		limit = 100
	}
	var results []models.SyntheticResult
	err := getDB().Where("check_id = ?", checkID).
		Order("checked_at DESC").Limit(limit).Find(&results).Error
	return results, err
}

func ListIncidents(status string, limit int) ([]models.Incident, error) {
	if limit < 1 || limit > 500 {
		limit = 100
	}
	query := getDB().Order("last_seen_at DESC").Limit(limit)
	if status != "" && status != "all" {
		query = query.Where("status = ?", status)
	}
	var incidents []models.Incident
	err := query.Find(&incidents).Error
	return incidents, err
}

func GetIncident(id uint) (models.Incident, error) {
	var incident models.Incident
	err := getDB().First(&incident, id).Error
	return incident, err
}

func ListIncidentEvents(id uint) ([]models.IncidentEvent, error) {
	var events []models.IncidentEvent
	err := getDB().Where("incident_id = ?", id).Order("created_at ASC").Order("id ASC").Find(&events).Error
	return events, err
}

// applyPublicIncidentFilter restricts incident queries to non-suppressed
// incidents belonging to visible (non-hidden) nodes, excluding hidden-node and
// admin-only synthetic/OpenAI monitor incidents from public summary responses.
// review-2026-11-30
func applyPublicIncidentFilter(db *gorm.DB, query *gorm.DB) *gorm.DB {
	query = query.Where("suppressed = ?", false).
		Where("source_type IN ?", []string{"offline", "load", "network"})
	if db.Migrator().HasTable(&models.Client{}) {
		query = query.Where("node_uuid = '' OR node_uuid NOT IN (SELECT uuid FROM clients WHERE hidden = ?)", true)
	}
	return query
}

func GetIncidentSummary(includeSuppressed bool) (IncidentSummary, error) {
	summary := IncidentSummary{BySource: map[string]int64{}}
	db := getDB()
	query := db.Model(&models.Incident{}).Where("status = ?", "open")
	if !includeSuppressed {
		query = applyPublicIncidentFilter(db, query)
	}
	var rows []struct {
		Severity   string
		SourceType string
		Count      int64
	}
	if err := query.Select("severity, source_type, COUNT(*) AS count").Group("severity, source_type").Scan(&rows).Error; err != nil {
		return summary, err
	}
	for _, row := range rows {
		summary.Open += row.Count
		summary.BySource[row.SourceType] += row.Count
		switch row.Severity {
		case "critical":
			summary.Critical += row.Count
		case "info":
			summary.Info += row.Count
		default:
			summary.Warning += row.Count
		}
	}
	var last models.Incident
	resolvedQuery := db.Where("status = ?", "resolved")
	if !includeSuppressed {
		resolvedQuery = applyPublicIncidentFilter(db, resolvedQuery)
	}
	if err := resolvedQuery.Order("resolved_at DESC").First(&last).Error; err == nil {
		summary.LastResolvedAt = last.ResolvedAt
	} else if !errors.Is(err, gorm.ErrRecordNotFound) {
		return summary, err
	}
	return summary, nil
}

func AcknowledgeIncident(id uint, actorUUID string, now time.Time) error {
	err := getDB().Transaction(func(tx *gorm.DB) error {
		var incident models.Incident
		if err := tx.Where("id = ? AND status = ?", id, "open").First(&incident).Error; err != nil {
			return err
		}
		if !incident.AcknowledgedAt.ToTime().IsZero() {
			return nil
		}
		incident.AcknowledgedAt = models.FromTime(now)
		incident.AcknowledgedBy = actorUUID
		if err := tx.Save(&incident).Error; err != nil {
			return err
		}
		return addIncidentEvent(tx, incident.Id, "acknowledged", actorUUID, "Incident acknowledged", now)
	})
	if err == nil {
		notifyIncidentChanged()
	}
	return err
}

func MuteIncident(id uint, actorUUID, mode string, until time.Time, now time.Time) error {
	if mode != "until_recovery" && mode != "until_time" {
		return fmt.Errorf("invalid mute mode")
	}
	if mode == "until_time" && !until.After(now) {
		return fmt.Errorf("mute end must be in the future")
	}
	err := getDB().Transaction(func(tx *gorm.DB) error {
		var incident models.Incident
		if err := tx.Where("id = ? AND status = ?", id, "open").First(&incident).Error; err != nil {
			return err
		}
		incident.MutedAt = models.FromTime(now)
		incident.MutedBy = actorUUID
		incident.MuteMode = mode
		if mode == "until_time" {
			incident.MutedUntil = models.FromTime(until)
		} else {
			incident.MutedUntil = models.LocalTime{}
		}
		if err := tx.Save(&incident).Error; err != nil {
			return err
		}
		message := "Notifications muted until recovery"
		if mode == "until_time" {
			message = "Notifications muted until " + until.Format(time.RFC3339)
		}
		return addIncidentEvent(tx, incident.Id, "muted", actorUUID, message, now)
	})
	if err == nil {
		notifyIncidentChanged()
	}
	return err
}

func UnmuteIncident(id uint, actorUUID string, now time.Time) error {
	err := getDB().Transaction(func(tx *gorm.DB) error {
		var incident models.Incident
		if err := tx.Where("id = ? AND status = ?", id, "open").First(&incident).Error; err != nil {
			return err
		}
		incident.MutedAt = models.LocalTime{}
		incident.MutedUntil = models.LocalTime{}
		incident.MutedBy = ""
		incident.MuteMode = ""
		if err := tx.Save(&incident).Error; err != nil {
			return err
		}
		return addIncidentEvent(tx, incident.Id, "unmuted", actorUUID, "Notifications resumed", now)
	})
	if err == nil {
		notifyIncidentChanged()
	}
	return err
}

// RecordExternalIncident lets existing offline/load alert sources participate
// in the same event center without taking over their established notification policy.
func RecordExternalIncident(fingerprint, sourceType, sourceID, nodeUUID, title, message, severity string, active bool, now time.Time) (ExternalTransition, error) {
	transition := ExternalTransition{}
	if !active {
		// review-2026-11-30 N15: avoid opening a write transaction on healthy
		// samples when no open incident exists for this fingerprint.
		var probe models.Incident
		res := getDB().Select("id").Where("fingerprint = ? AND status = ?", fingerprint, "open").Limit(1).Find(&probe)
		if res.Error != nil {
			return transition, res.Error
		}
		if res.RowsAffected == 0 {
			return transition, nil
		}
	}
	err := getDB().Transaction(func(tx *gorm.DB) error {
		maintenance, err := maintenanceActive(tx, 0, nodeUUID, now)
		if err != nil {
			return err
		}
		var incident models.Incident
		err = tx.Where("fingerprint = ? AND status = ?", fingerprint, "open").First(&incident).Error
		missing := errors.Is(err, gorm.ErrRecordNotFound)
		if err != nil && !missing {
			return err
		}
		if !active {
			if missing {
				return nil
			}
			transition.IncidentID = incident.Id
			transition.Suppressed = maintenance || incidentMuted(incident, now)
			incident.Status = "resolved"
			incident.ResolvedAt = models.FromTime(now)
			incident.LastSeenAt = models.FromTime(now)
			incident.Message = message
			incident.MutedAt = models.LocalTime{}
			incident.MutedUntil = models.LocalTime{}
			incident.MutedBy = ""
			incident.MuteMode = ""
			transition.Changed = true
			if err := tx.Save(&incident).Error; err != nil {
				return err
			}
			return addIncidentEvent(tx, incident.Id, "resolved", "", message, now)
		}
		if missing {
			incident = models.Incident{Fingerprint: fingerprint, SourceType: sourceType, SourceID: sourceID,
				RuleID: sourceID, ResourceType: "node", ResourceID: nodeUUID, NodeUUID: nodeUUID,
				Title: title, Message: message, Severity: severity, Status: "open", Suppressed: maintenance,
				FirstSeenAt: models.FromTime(now), LastSeenAt: models.FromTime(now), OccurrenceCount: 1}
			transition.Changed = true
			if err := tx.Create(&incident).Error; err != nil {
				return err
			}
			transition.IncidentID = incident.Id
			transition.Suppressed = maintenance
			return addIncidentEvent(tx, incident.Id, "opened", "", message, now)
		}
		transition.IncidentID = incident.Id
		transition.Suppressed = maintenance || incidentMuted(incident, now)
		incident.Title = title
		incident.Message = message
		incident.LastSeenAt = models.FromTime(now)
		incident.OccurrenceCount++
		incident.Suppressed = maintenance
		transition.Changed = true
		return tx.Save(&incident).Error
	})
	if err == nil && transition.Changed {
		notifyIncidentChanged()
		if !active && transition.IncidentID != 0 {
			notifyIncidentResolved(transition.IncidentID)
		}
	}
	return transition, err
}

// RecordIncidentNotification records delivery only after the external message
// sender has confirmed success. This keeps counts and timelines honest when a
// provider is unavailable.
func RecordIncidentNotification(id uint, message string, now time.Time) error {
	err := getDB().Transaction(func(tx *gorm.DB) error {
		var incident models.Incident
		if err := tx.First(&incident, id).Error; err != nil {
			return err
		}
		incident.NotificationCount++
		incident.NotificationSent = true
		incident.LastNotifiedAt = models.FromTime(now)
		if err := tx.Save(&incident).Error; err != nil {
			return err
		}
		return addIncidentEvent(tx, incident.Id, "notification_sent", "", message, now)
	})
	if err == nil {
		notifyIncidentChanged()
	}
	return err
}

// ConfirmSyntheticNotification records cooldown and timeline state only after
// the message sender reports success. Sequence makes repeated confirmations
// idempotent while still allowing later cooldown notifications for one incident.
func ConfirmSyntheticNotification(notification Notification, now time.Time) error {
	if notification.IncidentID == 0 || notification.CheckID == 0 || notification.Sequence < 1 {
		return fmt.Errorf("invalid synthetic notification identity")
	}
	if notification.Kind != NotificationKindAlert && notification.Kind != NotificationKindRecovery {
		return fmt.Errorf("invalid synthetic notification kind %q", notification.Kind)
	}

	changed := false
	err := getDB().Transaction(func(tx *gorm.DB) error {
		updates := map[string]any{
			"notification_count": notification.Sequence,
			"notification_sent":  true,
			"last_notified_at":   models.FromTime(now),
		}
		eventMessage := notification.Message
		if notification.Kind == NotificationKindRecovery {
			updates["recovery_notification_pending"] = false
			updates["recovery_notification_sent"] = true
			eventMessage = "Recovery notification sent"
		}

		incidentQuery := tx.Model(&models.Incident{}).
			Where("id = ? AND source_type = ? AND source_id = ? AND notification_count = ?",
				notification.IncidentID, "synthetic", strconv.FormatUint(uint64(notification.CheckID), 10), notification.Sequence-1)
		if notification.Kind == NotificationKindRecovery {
			incidentQuery = incidentQuery.Where("recovery_notification_pending = ?", true)
		}
		result := incidentQuery.Updates(updates)
		if result.Error != nil {
			return result.Error
		}
		if result.RowsAffected == 0 {
			var incident models.Incident
			if err := tx.Select("notification_count").First(&incident, notification.IncidentID).Error; err != nil {
				return err
			}
			if incident.NotificationCount >= notification.Sequence {
				return nil
			}
			return fmt.Errorf("synthetic notification %q is out of order", notification.DedupeKey)
		}

		if notification.Kind == NotificationKindAlert {
			var check models.SyntheticCheck
			if err := tx.Select("id", "notification_enabled", "recovery_notification_enabled").First(&check, notification.CheckID).Error; err != nil {
				return err
			}
			checkUpdate := tx.Model(&models.SyntheticCheck{}).Where("id = ?", check.Id).
				Update("last_notified_at", models.FromTime(now))
			if checkUpdate.Error != nil {
				return checkUpdate.Error
			}
			if checkUpdate.RowsAffected == 0 {
				return gorm.ErrRecordNotFound
			}
			// An async alert can finish after the probe has already recovered. In
			// that case queue the matching recovery so users are not left with a
			// stale outage message. review-2026-08-16 P2-23
			if check.NotificationEnabled && check.RecoveryNotificationEnabled {
				if err := tx.Model(&models.Incident{}).
					Where("id = ? AND status = ? AND recovery_notification_sent = ?", notification.IncidentID, "resolved", false).
					Update("recovery_notification_pending", true).Error; err != nil {
					return err
				}
			}
		}
		if err := addIncidentEvent(tx, notification.IncidentID, "notification_sent", "", eventMessage, now); err != nil {
			return err
		}
		changed = true
		return nil
	})
	if err == nil && changed {
		notifyIncidentChanged()
	}
	return err
}

// RecordPingResult turns a server-side ping sample into a network-quality
// incident. A value below zero is the agent's loss/failure sentinel; any
// non-negative value immediately resolves the active cycle.
func RecordPingResult(taskID uint, nodeUUID string, value int, now time.Time) error {
	fingerprint := fmt.Sprintf("network:%d:%s", taskID, nodeUUID)
	active := value < 0
	message := "Ping recovered"
	if active {
		message = "Ping failed or packet was lost"
	} else {
		message = fmt.Sprintf("Ping recovered at %d ms", value)
	}
	_, err := RecordExternalIncident(fingerprint, "network", strconv.FormatUint(uint64(taskID), 10), nodeUUID,
		"Network quality degraded", message, "warning", active, now)
	return err
}

func ListMaintenanceWindows() ([]models.MaintenanceWindow, error) {
	var windows []models.MaintenanceWindow
	err := getDB().Order("starts_at DESC").Order("id DESC").Find(&windows).Error
	return windows, err
}

func CreateMaintenanceWindow(window *models.MaintenanceWindow) error {
	return getDB().Create(window).Error
}

func UpdateMaintenanceWindow(window *models.MaintenanceWindow) error {
	result := getDB().Model(&models.MaintenanceWindow{}).Where("id = ?", window.Id).
		Updates(map[string]any{"name": window.Name, "starts_at": window.StartsAt, "ends_at": window.EndsAt,
			"check_ids": window.CheckIDs, "node_uuids": window.NodeUUIDs, "enabled": window.Enabled})
	if result.Error != nil {
		return result.Error
	}
	if result.RowsAffected == 0 {
		return gorm.ErrRecordNotFound
	}
	return nil
}

func DeleteMaintenanceWindow(id uint) error {
	result := getDB().Delete(&models.MaintenanceWindow{}, id)
	if result.Error != nil {
		return result.Error
	}
	if result.RowsAffected == 0 {
		return gorm.ErrRecordNotFound
	}
	return nil
}

// RecordResult atomically advances alert counters and the incident state machine.
// It returns a notification only when the threshold/cooldown policy allows one.
func RecordResult(checkID uint, result models.SyntheticResult, now time.Time) (*Notification, error) {
	if result.Status == "" {
		if result.Success {
			result.Status = "healthy"
		} else {
			result.Status = "service_error"
		}
	}
	var notification *Notification
	incidentChanged := false
	var resolvedIncidentID uint
	err := getDB().Transaction(func(tx *gorm.DB) error {
		var check models.SyntheticCheck
		if err := tx.First(&check, checkID).Error; err != nil {
			return err
		}
		result.CheckID = checkID
		result.CheckedAt = models.FromTime(now)
		if err := tx.Create(&result).Error; err != nil {
			return err
		}

		maintenance, err := maintenanceActive(tx, checkID, "", now)
		if err != nil {
			return err
		}
		check.LastCheckedAt = models.FromTime(now)
		check.LastSuccess = result.Success
		check.LastLatencyMS = result.LatencyMS
		check.LastMessage = result.Message
		if result.Success {
			check.ConsecutiveSuccesses++
			check.ConsecutiveFailures = 0
			// Health follows the latest probe. RecoveryThreshold is retained for
			// configuration compatibility but no longer delays the visible recovery.
			n, changed, resolvedID, err := resolveIncident(tx, check, maintenance, now)
			if err != nil {
				return err
			}
			notification = n
			incidentChanged = changed
			resolvedIncidentID = resolvedID
		} else {
			check.ConsecutiveFailures++
			check.ConsecutiveSuccesses = 0
			// The first failed probe opens an incident immediately. FailureThreshold
			// controls notification delivery only.
			n, changed, err := openIncident(tx, &check, result.Status, result.Message, maintenance, now)
			if err != nil {
				return err
			}
			notification = n
			incidentChanged = changed
		}
		return tx.Model(&models.SyntheticCheck{}).Where("id = ?", checkID).Updates(map[string]any{
			"last_checked_at": check.LastCheckedAt, "last_success": check.LastSuccess,
			"last_latency_ms": check.LastLatencyMS, "last_message": check.LastMessage,
			"consecutive_failures":  check.ConsecutiveFailures,
			"consecutive_successes": check.ConsecutiveSuccesses,
			"last_notified_at":      check.LastNotifiedAt,
			"last_status":           result.Status,
		}).Error
	})
	// review-2026-11-30: only broadcast incident:changed when an incident actually changed.
	if err == nil && incidentChanged {
		notifyIncidentChanged()
	}
	if err == nil && resolvedIncidentID != 0 {
		notifyIncidentResolved(resolvedIncidentID)
	}
	return notification, err
}

func maintenanceActive(tx *gorm.DB, checkID uint, nodeUUID string, now time.Time) (bool, error) {
	var windows []models.MaintenanceWindow
	// review-2026-11-30 P1-8: bind LocalTime values so SQLite compares matching format/TZ.
	nowParam := models.FromTime(now)
	if err := tx.Where("enabled = ? AND starts_at <= ? AND ends_at >= ?", true, nowParam, nowParam).Find(&windows).Error; err != nil {
		return false, err
	}
	checkIDText := strconv.FormatUint(uint64(checkID), 10)
	for _, window := range windows {
		if len(window.CheckIDs) == 0 && len(window.NodeUUIDs) == 0 {
			return true, nil
		}
		if contains(window.CheckIDs, checkIDText) || (nodeUUID != "" && contains(window.NodeUUIDs, nodeUUID)) {
			return true, nil
		}
	}
	return false, nil
}

func openIncident(tx *gorm.DB, check *models.SyntheticCheck, status, message string, maintenance bool, now time.Time) (*Notification, bool, error) {
	fingerprint := fmt.Sprintf("synthetic:%d", check.Id)
	title := syntheticIncidentTitle(check.Name, status)
	var incident models.Incident
	err := tx.Where("fingerprint = ? AND status = ?", fingerprint, "open").First(&incident).Error
	isNew := errors.Is(err, gorm.ErrRecordNotFound)
	if err != nil && !isNew {
		return nil, false, err
	}
	if isNew {
		// A new failure cycle supersedes any recovery notification that was
		// waiting for additional successful probes from the previous cycle.
		if err := tx.Model(&models.Incident{}).
			Where("fingerprint = ? AND status = ? AND recovery_notification_pending = ?", fingerprint, "resolved", true).
			Update("recovery_notification_pending", false).Error; err != nil {
			return nil, false, err
		}
		incident = models.Incident{Fingerprint: fingerprint, SourceType: "synthetic", SourceID: strconv.FormatUint(uint64(check.Id), 10),
			RuleID: strconv.FormatUint(uint64(check.Id), 10), ResourceType: syntheticResourceType(check), ResourceID: syntheticResourceID(check),
			Title: title, Message: message, Severity: syntheticSeverity(check), Status: "open", Suppressed: maintenance,
			FirstSeenAt: models.FromTime(now), LastSeenAt: models.FromTime(now), OccurrenceCount: 1}
		if err := tx.Create(&incident).Error; err != nil {
			return nil, false, err
		}
		if err := addIncidentEvent(tx, incident.Id, "opened", "", message, now); err != nil {
			return nil, false, err
		}
	} else {
		incident.Title = title
		incident.Message = message
		incident.LastSeenAt = models.FromTime(now)
		incident.OccurrenceCount++
		incident.Suppressed = maintenance
		if err := tx.Save(&incident).Error; err != nil {
			return nil, false, err
		}
	}

	if maintenance || incidentMuted(incident, now) || check.ConsecutiveFailures < check.FailureThreshold {
		return nil, true, nil
	}
	cooldownElapsed := check.LastNotifiedAt.ToTime().IsZero() || now.Sub(check.LastNotifiedAt.ToTime()) >= time.Duration(check.CooldownSeconds)*time.Second
	if !check.NotificationEnabled {
		return nil, true, nil
	}
	if incident.NotificationSent && !cooldownElapsed {
		return nil, true, nil
	}
	sequence := incident.NotificationCount + 1
	return &Notification{
		IncidentID: incident.Id,
		CheckID:    check.Id,
		Kind:       NotificationKindAlert,
		Sequence:   sequence,
		DedupeKey:  fmt.Sprintf("synthetic:%d:alert:%d", incident.Id, sequence),
		Title:      incident.Title,
		Message:    message,
	}, true, nil
}

func resolveIncident(tx *gorm.DB, check models.SyntheticCheck, maintenance bool, now time.Time) (*Notification, bool, uint, error) {
	fingerprint := fmt.Sprintf("synthetic:%d", check.Id)
	changed := false
	var resolvedID uint
	var incident models.Incident
	if err := tx.Where("fingerprint = ? AND status = ?", fingerprint, "open").First(&incident).Error; err != nil {
		if !errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, false, 0, err
		}
	} else {
		recoveryEligible := !maintenance && !incidentMuted(incident, now) && check.NotificationEnabled &&
			check.RecoveryNotificationEnabled && incident.NotificationSent
		incident.Status = "resolved"
		incident.ResolvedAt = models.FromTime(now)
		incident.LastSeenAt = models.FromTime(now)
		incident.Message = "Probe recovered"
		incident.RecoveryNotificationPending = recoveryEligible
		incident.MutedAt = models.LocalTime{}
		incident.MutedUntil = models.LocalTime{}
		incident.MutedBy = ""
		incident.MuteMode = ""
		if err := tx.Save(&incident).Error; err != nil {
			return nil, false, 0, err
		}
		if err := addIncidentEvent(tx, incident.Id, "resolved", "", "Probe recovered", now); err != nil {
			return nil, false, 0, err
		}
		changed = true
		resolvedID = incident.Id
	}

	// Visible health recovers on the first successful probe. The independently
	// configured success threshold only delays the recovery notification.
	if check.ConsecutiveSuccesses < check.RecoveryThreshold {
		return nil, changed, resolvedID, nil
	}
	if maintenance || !check.NotificationEnabled || !check.RecoveryNotificationEnabled {
		res := tx.Model(&models.Incident{}).
			Where("fingerprint = ? AND status = ? AND recovery_notification_pending = ?", fingerprint, "resolved", true).
			Update("recovery_notification_pending", false)
		if res.Error != nil {
			return nil, changed, resolvedID, res.Error
		}
		if res.RowsAffected > 0 {
			changed = true
		}
		return nil, changed, resolvedID, nil
	}
	if err := tx.Where("fingerprint = ? AND status = ? AND recovery_notification_pending = ?", fingerprint, "resolved", true).
		Order("resolved_at DESC").First(&incident).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, changed, resolvedID, nil
		}
		return nil, changed, resolvedID, err
	}
	sequence := incident.NotificationCount + 1
	return &Notification{
		IncidentID: incident.Id,
		CheckID:    check.Id,
		Kind:       NotificationKindRecovery,
		Sequence:   sequence,
		DedupeKey:  fmt.Sprintf("synthetic:%d:recovery:%d", incident.Id, sequence),
		Title:      check.Name + " recovered",
		Message:    "The probe succeeded and the incident recovered.",
	}, changed, resolvedID, nil
}

func syntheticResourceType(check *models.SyntheticCheck) string {
	if check.Type == "openai" {
		return "model"
	}
	return "check"
}

func syntheticResourceID(check *models.SyntheticCheck) string {
	if check.Type == "openai" {
		return fmt.Sprintf("%d:%s", check.OpenAIRelayID, check.Model)
	}
	return strconv.FormatUint(uint64(check.Id), 10)
}

func syntheticSeverity(check *models.SyntheticCheck) string {
	if check.Type == "openai" {
		return "critical"
	}
	return "critical"
}

// syntheticIncidentTitle names the fault cycle after the failure mode so a
// certificate inside its warning window is not reported as a plain outage.
// Every other status keeps the established "<name> unavailable" format.
// review-2026-09-24 P3
func syntheticIncidentTitle(name, status string) string {
	if status == "cert_expiring" {
		return name + " certificate expiring"
	}
	return name + " unavailable"
}

func incidentMuted(incident models.Incident, now time.Time) bool {
	switch incident.MuteMode {
	case "until_recovery":
		return true
	case "until_time":
		return incident.MutedUntil.ToTime().After(now)
	default:
		return false
	}
}

func addIncidentEvent(tx *gorm.DB, incidentID uint, eventType, actorUUID, message string, now time.Time) error {
	return tx.Create(&models.IncidentEvent{IncidentID: incidentID, Type: eventType, ActorUUID: actorUUID,
		Message: message, CreatedAt: models.FromTime(now)}).Error
}

func contains(values []string, wanted string) bool {
	for _, value := range values {
		if strings.TrimSpace(value) == wanted {
			return true
		}
	}
	return false
}

// PruneResults moves retention scans out of each sample transaction. R performance,
// review-2026-09-20: each deletion holds the single SQLite writer for at most 500 rows.
func PruneResults(ctx context.Context) error {
	db := getDB().WithContext(ctx)
	var checks []models.SyntheticCheck
	if err := db.Select("id", "type").Find(&checks).Error; err != nil {
		return err
	}
	for _, check := range checks {
		retention := resultRetentionPerCheck
		if check.Type == "openai" {
			retention = openAIResultRetentionPerCheck
		}
		for {
			result := db.Exec(`DELETE FROM synthetic_results WHERE id IN (
    SELECT id FROM synthetic_results WHERE check_id = ? ORDER BY checked_at DESC, id DESC LIMIT 500 OFFSET ?
   )`, check.Id, retention)
			if result.Error != nil {
				return result.Error
			}
			if result.RowsAffected < 500 {
				break
			}
		}
	}
	return nil
}

// PruneResolvedIncidents deletes resolved incidents (and their timeline events)
// older than resolvedIncidentRetention (90 days) in bounded batches.
// review-2026-11-30 N14
func PruneResolvedIncidents(ctx context.Context) error {
	return PruneResolvedIncidentsBefore(ctx, time.Now().Add(-resolvedIncidentRetention))
}

// PruneResolvedIncidentsBefore deletes resolved incidents older than cutoff
// along with their incident_events in bounded batches so SQLite's single writer
// is never held by an unbounded DELETE. review-2026-11-30 N14
func PruneResolvedIncidentsBefore(ctx context.Context, cutoff time.Time) error {
	if ctx == nil {
		ctx = context.Background()
	}
	db := getDB().WithContext(ctx)
	cutoffParam := models.FromTime(cutoff)

	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		var ids []uint
		if err := db.Model(&models.Incident{}).
			Where("status = ? AND ((resolved_at IS NOT NULL AND resolved_at < ?) OR (resolved_at IS NULL AND last_seen_at < ?))",
				"resolved", cutoffParam, cutoffParam).
			Order("id ASC").
			Limit(incidentPruneBatchSize).
			Pluck("id", &ids).Error; err != nil {
			return err
		}
		if len(ids) == 0 {
			break
		}
		if err := db.Transaction(func(tx *gorm.DB) error {
			if err := tx.Where("incident_id IN ?", ids).Delete(&models.IncidentEvent{}).Error; err != nil {
				return err
			}
			return tx.Where("id IN ?", ids).Delete(&models.Incident{}).Error
		}); err != nil {
			return err
		}
		if len(ids) < incidentPruneBatchSize {
			break
		}
	}

	// Also clean any orphaned historical incident_events older than cutoff in bounded batches.
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		result := db.Exec(`DELETE FROM incident_events WHERE id IN (
			SELECT id FROM incident_events
			WHERE created_at < ? AND incident_id NOT IN (SELECT id FROM incidents)
			LIMIT ?
		)`, cutoffParam, incidentPruneBatchSize)
		if result.Error != nil {
			return result.Error
		}
		if result.RowsAffected < incidentPruneBatchSize {
			return nil
		}
	}
}
