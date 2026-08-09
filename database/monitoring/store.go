package monitoring

import (
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/wait/wait/database/dbcore"
	"github.com/wait/wait/database/models"
	"gorm.io/gorm"
)

const (
	resultRetentionPerCheck       = 2500
	openAIResultRetentionPerCheck = 10080
)

var getDB = dbcore.GetDBInstance

type Notification struct {
	Title   string
	Message string
}

type ExternalTransition struct {
	Changed    bool
	Suppressed bool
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
		"enabled": check.Enabled,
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
	return db.Transaction(func(tx *gorm.DB) error {
		var check models.SyntheticCheck
		if err := tx.First(&check, id).Error; err != nil {
			return err
		}
		if err := deleteSyntheticCheckTx(tx, id); err != nil {
			return err
		}
		if check.Id == 0 {
			return gorm.ErrRecordNotFound
		}
		return nil
	})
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

func SetIncidentStatus(id uint, status string, now time.Time) error {
	updates := map[string]any{"status": status}
	if status == "acknowledged" {
		updates["acknowledged_at"] = models.FromTime(now)
	}
	if status == "resolved" {
		updates["resolved_at"] = models.FromTime(now)
	}
	result := getDB().Model(&models.Incident{}).
		Where("id = ? AND status != ?", id, "resolved").Updates(updates)
	if result.Error != nil {
		return result.Error
	}
	if result.RowsAffected == 0 {
		return gorm.ErrRecordNotFound
	}
	return nil
}

// RecordExternalIncident lets existing offline/load alert sources participate
// in the same event center without taking over their established notification policy.
func RecordExternalIncident(fingerprint, sourceType, sourceID, nodeUUID, title, message, severity string, active bool, now time.Time) (ExternalTransition, error) {
	transition := ExternalTransition{}
	err := getDB().Transaction(func(tx *gorm.DB) error {
		maintenance, err := maintenanceActive(tx, 0, nodeUUID, now)
		if err != nil {
			return err
		}
		transition.Suppressed = maintenance
		var incident models.Incident
		err = tx.Where("fingerprint = ?", fingerprint).First(&incident).Error
		missing := errors.Is(err, gorm.ErrRecordNotFound)
		if err != nil && !missing {
			return err
		}
		if !active {
			if missing || incident.Status == "resolved" {
				return nil
			}
			incident.Status = "resolved"
			incident.ResolvedAt = models.FromTime(now)
			incident.LastSeenAt = models.FromTime(now)
			incident.Message = message
			transition.Changed = true
			return tx.Save(&incident).Error
		}
		if maintenance {
			return nil
		}
		if missing {
			incident = models.Incident{Fingerprint: fingerprint, SourceType: sourceType, SourceID: sourceID,
				NodeUUID: nodeUUID, Title: title, Message: message, Severity: severity, Status: "open",
				FirstSeenAt: models.FromTime(now), LastSeenAt: models.FromTime(now), OccurrenceCount: 1}
			transition.Changed = true
			return tx.Create(&incident).Error
		}
		incident.Title = title
		incident.Message = message
		incident.LastSeenAt = models.FromTime(now)
		if incident.Status == "resolved" {
			incident.Status = "open"
			incident.FirstSeenAt = models.FromTime(now)
			incident.ResolvedAt = models.LocalTime{}
			incident.AcknowledgedAt = models.LocalTime{}
			incident.OccurrenceCount = 1
		} else {
			incident.OccurrenceCount++
		}
		transition.Changed = true
		return tx.Save(&incident).Error
	})
	return transition, err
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
		retention := resultRetentionPerCheck
		if check.Type == "openai" {
			retention = openAIResultRetentionPerCheck
		}
		// SQLite ignores LIMIT on DELETE. Retain the newest rows through a subquery.
		if err := tx.Exec(`DELETE FROM synthetic_results WHERE check_id = ? AND id NOT IN (
			SELECT id FROM synthetic_results WHERE check_id = ? ORDER BY checked_at DESC, id DESC LIMIT ?
		)`, checkID, checkID, retention).Error; err != nil {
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
			if check.ConsecutiveSuccesses >= check.RecoveryThreshold {
				n, err := resolveIncident(tx, check, maintenance, now)
				if err != nil {
					return err
				}
				notification = n
			}
		} else {
			check.ConsecutiveFailures++
			check.ConsecutiveSuccesses = 0
			if check.ConsecutiveFailures >= check.FailureThreshold && !maintenance {
				n, err := openIncident(tx, &check, result.Message, now)
				if err != nil {
					return err
				}
				notification = n
			}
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
	return notification, err
}

func maintenanceActive(tx *gorm.DB, checkID uint, nodeUUID string, now time.Time) (bool, error) {
	var windows []models.MaintenanceWindow
	if err := tx.Where("enabled = ? AND starts_at <= ? AND ends_at >= ?", true, now, now).Find(&windows).Error; err != nil {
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

func openIncident(tx *gorm.DB, check *models.SyntheticCheck, message string, now time.Time) (*Notification, error) {
	fingerprint := fmt.Sprintf("synthetic:%d", check.Id)
	var incident models.Incident
	err := tx.Where("fingerprint = ?", fingerprint).First(&incident).Error
	isNew := errors.Is(err, gorm.ErrRecordNotFound)
	if err != nil && !isNew {
		return nil, err
	}
	if isNew {
		incident = models.Incident{Fingerprint: fingerprint, SourceType: "synthetic", SourceID: strconv.FormatUint(uint64(check.Id), 10),
			Title: check.Name + " unavailable", Message: message, Severity: "critical", Status: "open",
			FirstSeenAt: models.FromTime(now), LastSeenAt: models.FromTime(now), OccurrenceCount: 1}
		if err := tx.Create(&incident).Error; err != nil {
			return nil, err
		}
	} else {
		reopened := incident.Status == "resolved"
		incident.Title = check.Name + " unavailable"
		incident.Message = message
		incident.LastSeenAt = models.FromTime(now)
		if reopened {
			incident.Status = "open"
			incident.FirstSeenAt = models.FromTime(now)
			incident.ResolvedAt = models.LocalTime{}
			incident.AcknowledgedAt = models.LocalTime{}
			incident.OccurrenceCount = 1
		} else {
			incident.OccurrenceCount++
		}
		if err := tx.Save(&incident).Error; err != nil {
			return nil, err
		}
		isNew = reopened
	}

	cooldownElapsed := check.LastNotifiedAt.ToTime().IsZero() || now.Sub(check.LastNotifiedAt.ToTime()) >= time.Duration(check.CooldownSeconds)*time.Second
	if !check.NotificationEnabled {
		return nil, nil
	}
	if !isNew && !cooldownElapsed {
		return nil, nil
	}
	check.LastNotifiedAt = models.FromTime(now)
	return &Notification{Title: incident.Title, Message: message}, nil
}

func resolveIncident(tx *gorm.DB, check models.SyntheticCheck, maintenance bool, now time.Time) (*Notification, error) {
	fingerprint := fmt.Sprintf("synthetic:%d", check.Id)
	var incident models.Incident
	if err := tx.Where("fingerprint = ? AND status IN ?", fingerprint, []string{"open", "acknowledged"}).First(&incident).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, nil
		}
		return nil, err
	}
	incident.Status = "resolved"
	incident.ResolvedAt = models.FromTime(now)
	incident.LastSeenAt = models.FromTime(now)
	incident.Message = "Probe recovered"
	if err := tx.Save(&incident).Error; err != nil {
		return nil, err
	}
	if maintenance || !check.NotificationEnabled {
		return nil, nil
	}
	return &Notification{Title: check.Name + " recovered", Message: "The probe has met its recovery threshold."}, nil
}

func contains(values []string, wanted string) bool {
	for _, value := range values {
		if strings.TrimSpace(value) == wanted {
			return true
		}
	}
	return false
}
