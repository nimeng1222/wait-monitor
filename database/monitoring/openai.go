package monitoring

import (
	"fmt"
	"strconv"
	"time"

	"github.com/wait/wait/database/models"
	"gorm.io/gorm"
)

type OpenAIRelayBundle struct {
	Relay  models.OpenAIRelay
	Checks []models.SyntheticCheck
}

type OpenAIResultWindow struct {
	Samples24H             int
	Successes24H           int
	Samples7D              int
	Successes7D            int
	SuccessfulLatencies24H []int64
	Recent                 []models.SyntheticResult
}

func ListOpenAIRelayBundles() ([]OpenAIRelayBundle, error) {
	return listOpenAIRelayBundles(false)
}

// ListOpenAIRelayStatusBundles intentionally omits encrypted credentials for
// the read-only status path, so that handler never loads secrets it cannot use.
func ListOpenAIRelayStatusBundles() ([]OpenAIRelayBundle, error) {
	return listOpenAIRelayBundles(true)
}

func listOpenAIRelayBundles(omitCiphertext bool) ([]OpenAIRelayBundle, error) {
	db := getDB()
	var relays []models.OpenAIRelay
	query := db.Order("name ASC").Order("id ASC")
	if omitCiphertext {
		query = query.Omit("api_key_ciphertext")
	}
	if err := query.Find(&relays).Error; err != nil {
		return nil, err
	}
	if len(relays) == 0 {
		return []OpenAIRelayBundle{}, nil
	}

	// review-2026-12-10: batch-load all checks for all relays in a single IN query
	// instead of 1 query per relay.
	relayIDs := make([]uint, 0, len(relays))
	for _, relay := range relays {
		relayIDs = append(relayIDs, relay.Id)
	}
	var allChecks []models.SyntheticCheck
	if err := db.Where("open_ai_relay_id IN ? AND type = ?", relayIDs, "openai").
		Order("open_ai_relay_id ASC").Order("model ASC").Find(&allChecks).Error; err != nil {
		return nil, err
	}
	checksByRelay := make(map[uint][]models.SyntheticCheck, len(relays))
	for _, check := range allChecks {
		checksByRelay[check.OpenAIRelayID] = append(checksByRelay[check.OpenAIRelayID], check)
	}

	bundles := make([]OpenAIRelayBundle, 0, len(relays))
	for _, relay := range relays {
		bundles = append(bundles, OpenAIRelayBundle{Relay: relay, Checks: checksByRelay[relay.Id]})
	}
	return bundles, nil
}

func GetOpenAIRelay(id uint) (models.OpenAIRelay, error) {
	var relay models.OpenAIRelay
	err := getDB().First(&relay, id).Error
	return relay, err
}

func CreateOpenAIRelay(relay *models.OpenAIRelay, checks []models.SyntheticCheck) error {
	return getDB().Transaction(func(tx *gorm.DB) error {
		notificationEnabled := relay.NotificationEnabled
		recoveryNotificationEnabled := relay.RecoveryNotificationEnabled
		if err := tx.Create(relay).Error; err != nil {
			return err
		}
		if !notificationEnabled {
			if err := tx.Model(&models.OpenAIRelay{}).Where("id = ?", relay.Id).
				Update("notification_enabled", false).Error; err != nil {
				return err
			}
			relay.NotificationEnabled = false
		}
		if !recoveryNotificationEnabled {
			if err := tx.Model(&models.OpenAIRelay{}).Where("id = ?", relay.Id).
				Update("recovery_notification_enabled", false).Error; err != nil {
				return err
			}
			relay.RecoveryNotificationEnabled = false
		}
		for index := range checks {
			checks[index].OpenAIRelayID = relay.Id
			checkNotificationEnabled := checks[index].NotificationEnabled
			checkRecoveryNotificationEnabled := checks[index].RecoveryNotificationEnabled
			if err := tx.Create(&checks[index]).Error; err != nil {
				return err
			}
			if !checkNotificationEnabled {
				if err := tx.Model(&models.SyntheticCheck{}).Where("id = ?", checks[index].Id).
					Update("notification_enabled", false).Error; err != nil {
					return err
				}
				checks[index].NotificationEnabled = false
			}
			if !checkRecoveryNotificationEnabled {
				if err := tx.Model(&models.SyntheticCheck{}).Where("id = ?", checks[index].Id).
					Update("recovery_notification_enabled", false).Error; err != nil {
					return err
				}
				checks[index].RecoveryNotificationEnabled = false
			}
		}
		return nil
	})
}

func UpdateOpenAIRelay(relay models.OpenAIRelay, desired []models.SyntheticCheck) error {
	var deletedIncidentIDs []uint
	err := getDB().Transaction(func(tx *gorm.DB) error {
		var existingRelay models.OpenAIRelay
		if err := tx.First(&existingRelay, relay.Id).Error; err != nil {
			return err
		}
		updates := map[string]any{
			"name": relay.Name, "base_url": relay.BaseURL, "interval_seconds": relay.IntervalSeconds,
			"timeout_seconds": relay.TimeoutSeconds, "latency_threshold_ms": relay.LatencyThresholdMS,
			"failure_threshold": relay.FailureThreshold, "recovery_threshold": relay.RecoveryThreshold,
			"cooldown_seconds": relay.CooldownSeconds, "notification_enabled": relay.NotificationEnabled,
			"recovery_notification_enabled": relay.RecoveryNotificationEnabled,
			"enabled":                       relay.Enabled,
		}
		if relay.APIKeyCiphertext != "" {
			updates["api_key_ciphertext"] = relay.APIKeyCiphertext
		}
		if err := tx.Model(&models.OpenAIRelay{}).Where("id = ?", relay.Id).Updates(updates).Error; err != nil {
			return err
		}

		var existingChecks []models.SyntheticCheck
		if err := tx.Where("open_ai_relay_id = ? AND type = ?", relay.Id, "openai").Find(&existingChecks).Error; err != nil {
			return err
		}
		byModel := make(map[string]models.SyntheticCheck, len(existingChecks))
		for _, check := range existingChecks {
			byModel[check.Model] = check
		}
		kept := make(map[uint]struct{}, len(desired))
		for _, check := range desired {
			if existing, ok := byModel[check.Model]; ok {
				kept[existing.Id] = struct{}{}
				if err := tx.Model(&models.SyntheticCheck{}).Where("id = ?", existing.Id).Updates(map[string]any{
					"name": check.Name, "target": check.Target, "method": check.Method,
					"interval_seconds": check.IntervalSeconds, "timeout_seconds": check.TimeoutSeconds,
					"failure_threshold": check.FailureThreshold, "recovery_threshold": check.RecoveryThreshold,
					"cooldown_seconds": check.CooldownSeconds, "notification_enabled": check.NotificationEnabled,
					"recovery_notification_enabled": check.RecoveryNotificationEnabled,
					"enabled":                       check.Enabled,
					"latency_threshold_ms":          check.LatencyThresholdMS,
				}).Error; err != nil {
					return err
				}
				continue
			}
			check.OpenAIRelayID = relay.Id
			checkNotificationEnabled := check.NotificationEnabled
			checkRecoveryNotificationEnabled := check.RecoveryNotificationEnabled
			if err := tx.Create(&check).Error; err != nil {
				return err
			}
			if !checkNotificationEnabled {
				if err := tx.Model(&models.SyntheticCheck{}).Where("id = ?", check.Id).
					Update("notification_enabled", false).Error; err != nil {
					return err
				}
				check.NotificationEnabled = false
			}
			if !checkRecoveryNotificationEnabled {
				if err := tx.Model(&models.SyntheticCheck{}).Where("id = ?", check.Id).
					Update("recovery_notification_enabled", false).Error; err != nil {
					return err
				}
				check.RecoveryNotificationEnabled = false
			}
			kept[check.Id] = struct{}{}
		}
		for _, check := range existingChecks {
			if _, ok := kept[check.Id]; ok {
				continue
			}
			ids, err := deleteSyntheticCheckTx(tx, check.Id)
			if err != nil {
				return err
			}
			deletedIncidentIDs = append(deletedIncidentIDs, ids...)
		}
		return nil
	})
	// review-2026-11-30: notify dashboard & listeners when removed model checks deleted incidents.
	if err == nil && len(deletedIncidentIDs) > 0 {
		notifyIncidentChanged()
		for _, incidentID := range deletedIncidentIDs {
			notifyIncidentResolved(incidentID)
		}
	}
	return err
}

func DeleteOpenAIRelay(id uint) error {
	var deletedIncidentIDs []uint
	err := getDB().Transaction(func(tx *gorm.DB) error {
		var checks []models.SyntheticCheck
		if err := tx.Where("open_ai_relay_id = ? AND type = ?", id, "openai").Find(&checks).Error; err != nil {
			return err
		}
		for _, check := range checks {
			ids, err := deleteSyntheticCheckTx(tx, check.Id)
			if err != nil {
				return err
			}
			deletedIncidentIDs = append(deletedIncidentIDs, ids...)
		}
		result := tx.Delete(&models.OpenAIRelay{}, id)
		if result.Error != nil {
			return result.Error
		}
		if result.RowsAffected == 0 {
			return gorm.ErrRecordNotFound
		}
		return nil
	})
	// review-2026-11-30: notify dashboard & listeners when relay deletion removes incidents.
	if err == nil && len(deletedIncidentIDs) > 0 {
		notifyIncidentChanged()
		for _, incidentID := range deletedIncidentIDs {
			notifyIncidentResolved(incidentID)
		}
	}
	return err
}

func ListResultsSince(checkID uint, since time.Time, limit int) ([]models.SyntheticResult, error) {
	if limit < 1 || limit > openAIResultRetentionPerCheck {
		limit = openAIResultRetentionPerCheck
	}
	var results []models.SyntheticResult
	err := getDB().Where("check_id = ? AND checked_at >= ?", checkID, models.FromTime(since)).
		Order("checked_at DESC").Order("id DESC").Limit(limit).Find(&results).Error
	return results, err
}

const openAIBatchCheckChunkSize = 500

// GetOpenAIResultWindowsBatch fetches 24h/7d aggregates, sorted 24h successful
// latencies, and up to 30 recent results for all checkIDs in O(1) SQL queries
// (3 queries per chunk of 500 checks instead of 3*M sequential queries).
// review-2026-12-10
func GetOpenAIResultWindowsBatch(checkIDs []uint, since24H, since7D time.Time) (map[uint]OpenAIResultWindow, error) {
	windows := make(map[uint]OpenAIResultWindow, len(checkIDs))
	if len(checkIDs) == 0 {
		return windows, nil
	}

	uniqueIDs := make([]uint, 0, len(checkIDs))
	seen := make(map[uint]struct{}, len(checkIDs))
	for _, id := range checkIDs {
		if id == 0 {
			continue
		}
		if _, dup := seen[id]; dup {
			continue
		}
		seen[id] = struct{}{}
		uniqueIDs = append(uniqueIDs, id)
		windows[id] = OpenAIResultWindow{}
	}
	if len(uniqueIDs) == 0 {
		return windows, nil
	}

	db := getDB()
	since24HParam := models.FromTime(since24H)
	since7DParam := models.FromTime(since7D)

	for start := 0; start < len(uniqueIDs); start += openAIBatchCheckChunkSize {
		end := start + openAIBatchCheckChunkSize
		if end > len(uniqueIDs) {
			end = len(uniqueIDs)
		}
		chunk := uniqueIDs[start:end]

		// 1. Grouped 24h & 7d aggregate counts per check_id.
		var aggregates []struct {
			CheckID      uint `gorm:"column:check_id"`
			Samples24H   int  `gorm:"column:samples_24h"`
			Successes24H int  `gorm:"column:successes_24h"`
			Samples7D    int  `gorm:"column:samples_7d"`
			Successes7D  int  `gorm:"column:successes_7d"`
		}
		if err := db.Model(&models.SyntheticResult{}).
			Where("check_id IN ? AND checked_at >= ?", chunk, since7DParam).
			Select(`check_id,
				COUNT(*) AS samples_7d,
				COALESCE(SUM(CASE WHEN success = ? THEN 1 ELSE 0 END), 0) AS successes_7d,
				COALESCE(SUM(CASE WHEN checked_at >= ? THEN 1 ELSE 0 END), 0) AS samples_24h,
				COALESCE(SUM(CASE WHEN checked_at >= ? AND success = ? THEN 1 ELSE 0 END), 0) AS successes_24h`,
				true, since24HParam, since24HParam, true).
			Group("check_id").
			Scan(&aggregates).Error; err != nil {
			return nil, err
		}
		for _, agg := range aggregates {
			w := windows[agg.CheckID]
			w.Samples24H = agg.Samples24H
			w.Successes24H = agg.Successes24H
			w.Samples7D = agg.Samples7D
			w.Successes7D = agg.Successes7D
			windows[agg.CheckID] = w
		}

		// 2. Sorted 24h successful latencies per check_id.
		var latencyRows []struct {
			CheckID   uint  `gorm:"column:check_id"`
			LatencyMS int64 `gorm:"column:latency_ms"`
		}
		if err := db.Model(&models.SyntheticResult{}).
			Where("check_id IN ? AND checked_at >= ? AND success = ?", chunk, since24HParam, true).
			Select("check_id, latency_ms").
			Order("check_id ASC").Order("latency_ms ASC").
			Scan(&latencyRows).Error; err != nil {
			return nil, err
		}
		for _, row := range latencyRows {
			w := windows[row.CheckID]
			w.SuccessfulLatencies24H = append(w.SuccessfulLatencies24H, row.LatencyMS)
			windows[row.CheckID] = w
		}

		// 3. Top 30 recent results per check_id via window function.
		var recentRows []models.SyntheticResult
		if err := db.Raw(`
			SELECT id, check_id, checked_at, success, latency_ms, status, http_status, message, certificate_ends
			FROM (
				SELECT id, check_id, checked_at, success, latency_ms, status, http_status, message, certificate_ends,
					ROW_NUMBER() OVER (PARTITION BY check_id ORDER BY checked_at DESC, id DESC) AS rn
				FROM synthetic_results
				WHERE check_id IN ? AND checked_at >= ?
			) ranked
			WHERE rn <= 30
			ORDER BY check_id ASC, checked_at DESC, id DESC
		`, chunk, since7DParam).Scan(&recentRows).Error; err != nil {
			return nil, err
		}
		for _, row := range recentRows {
			w := windows[row.CheckID]
			w.Recent = append(w.Recent, row)
			windows[row.CheckID] = w
		}
	}

	return windows, nil
}

// GetOpenAIStatusBatch loads all OpenAI relay status bundles (omitting API key
// ciphertext) together with per-check result windows in O(1) SQL queries total.
// review-2026-12-10
func GetOpenAIStatusBatch(since24H, since7D time.Time) ([]OpenAIRelayBundle, map[uint]OpenAIResultWindow, error) {
	bundles, err := ListOpenAIRelayStatusBundles()
	if err != nil {
		return nil, nil, err
	}
	checkIDs := make([]uint, 0)
	for _, bundle := range bundles {
		for _, check := range bundle.Checks {
			checkIDs = append(checkIDs, check.Id)
		}
	}
	windows, err := GetOpenAIResultWindowsBatch(checkIDs, since24H, since7D)
	if err != nil {
		return nil, nil, err
	}
	return bundles, windows, nil
}

func GetOpenAIResultWindow(checkID uint, since24H, since7D time.Time) (OpenAIResultWindow, error) {
	windows, err := GetOpenAIResultWindowsBatch([]uint{checkID}, since24H, since7D)
	if err != nil {
		return OpenAIResultWindow{}, err
	}
	return windows[checkID], nil
}

func deleteSyntheticCheckTx(tx *gorm.DB, id uint) ([]uint, error) {
	if err := tx.Where("check_id = ?", id).Delete(&models.SyntheticResult{}).Error; err != nil {
		return nil, err
	}
	checkIDText := strconv.FormatUint(uint64(id), 10)
	var incidentIDs []uint
	if err := tx.Model(&models.Incident{}).
		Where("fingerprint = ?", fmt.Sprintf("synthetic:%s", checkIDText)).
		Pluck("id", &incidentIDs).Error; err != nil {
		return nil, err
	}
	if len(incidentIDs) > 0 {
		if err := tx.Where("incident_id IN ?", incidentIDs).Delete(&models.IncidentEvent{}).Error; err != nil {
			return nil, err
		}
		if err := tx.Where("id IN ?", incidentIDs).Delete(&models.Incident{}).Error; err != nil {
			return nil, err
		}
	}
	// review-2026-11-30: clean up orphan rule-specific notification routes for deleted synthetic checks.
	if tx.Migrator().HasTable(&models.NotificationRoute{}) {
		if err := tx.Where("source = ? AND rule_id = ?", models.NotificationRouteSourceSynthetic, checkIDText).
			Delete(&models.NotificationRoute{}).Error; err != nil {
			return nil, err
		}
	}
	if err := tx.Delete(&models.SyntheticCheck{}, id).Error; err != nil {
		return nil, err
	}
	return incidentIDs, nil
}
