package monitoring

import (
	"errors"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/wait/wait/api"
	"github.com/wait/wait/database/auditlog"
	"github.com/wait/wait/database/models"
	dmonitoring "github.com/wait/wait/database/monitoring"
	"github.com/wait/wait/utils/synthetic"
	"gorm.io/gorm"
)

// syntheticCheckInput is an explicit admin input DTO so callers cannot inject
// server-managed runtime fields (LastStatus, LastCheckedAt, ConsecutiveFailures,
// OpenAIRelayID, etc.). review-2026-12-10 M-M1
type syntheticCheckInput struct {
	Name                        string `json:"name"`
	Type                        string `json:"type"`
	Target                      string `json:"target"`
	Method                      string `json:"method"`
	ExpectedStatus              int    `json:"expected_status"`
	ExpectedValue               string `json:"expected_value"`
	DNSRecordType               string `json:"dns_record_type"`
	TLSWarnDays                 int    `json:"tls_warn_days"`
	IntervalSeconds             int    `json:"interval_seconds"`
	TimeoutSeconds              int    `json:"timeout_seconds"`
	FailureThreshold            int    `json:"failure_threshold"`
	RecoveryThreshold           int    `json:"recovery_threshold"`
	CooldownSeconds             int    `json:"cooldown_seconds"`
	Enabled                     *bool  `json:"enabled"`
	NotificationEnabled         *bool  `json:"notification_enabled"`
	RecoveryNotificationEnabled *bool  `json:"recovery_notification_enabled"`
}

func ListChecks(c *gin.Context) {
	checks, err := dmonitoring.ListChecks()
	if err != nil {
		api.RespondErrorInternal(c, http.StatusInternalServerError, "Failed to list checks", err)
		return
	}
	visible := make([]models.SyntheticCheck, 0, len(checks))
	for _, check := range checks {
		if check.Type != "openai" {
			visible = append(visible, check)
		}
	}
	api.RespondSuccess(c, visible)
}

func CreateCheck(c *gin.Context) {
	check, ok := bindSyntheticCheck(c, true, true)
	if !ok {
		return
	}
	check.Id = 0
	if strings.EqualFold(strings.TrimSpace(check.Type), "openai") {
		api.RespondError(c, http.StatusBadRequest, "OpenAI checks must be managed through relay settings")
		return
	}
	check.OpenAIRelayID = 0
	check.Model = ""
	check.LatencyThresholdMS = 0
	if err := synthetic.NormalizeAndValidate(&check); err != nil {
		api.RespondError(c, http.StatusBadRequest, err.Error())
		return
	}
	if err := dmonitoring.CreateCheck(&check); err != nil {
		api.RespondErrorInternal(c, http.StatusInternalServerError, "Failed to create check", err)
		return
	}
	api.RespondSuccess(c, check)
}

func bindSyntheticCheck(c *gin.Context, notificationEnabledDefault, recoveryNotificationEnabledDefault bool, enabledDefaults ...bool) (models.SyntheticCheck, bool) {
	enabledDefault := true
	if len(enabledDefaults) > 0 {
		enabledDefault = enabledDefaults[0]
	}
	var input syntheticCheckInput
	if err := c.ShouldBindJSON(&input); err != nil {
		api.RespondErrorInternal(c, http.StatusBadRequest, "Invalid request body", err)
		return models.SyntheticCheck{}, false
	}
	check := models.SyntheticCheck{
		Name:                        input.Name,
		Type:                        input.Type,
		Target:                      input.Target,
		Method:                      input.Method,
		ExpectedStatus:              input.ExpectedStatus,
		ExpectedValue:               input.ExpectedValue,
		DNSRecordType:               input.DNSRecordType,
		TLSWarnDays:                 input.TLSWarnDays,
		IntervalSeconds:             input.IntervalSeconds,
		TimeoutSeconds:              input.TimeoutSeconds,
		FailureThreshold:            input.FailureThreshold,
		RecoveryThreshold:           input.RecoveryThreshold,
		CooldownSeconds:             input.CooldownSeconds,
		Enabled:                     enabledDefault,
		NotificationEnabled:         notificationEnabledDefault,
		RecoveryNotificationEnabled: recoveryNotificationEnabledDefault,
	}
	// review-2026-09-20 R07: preserve explicit false, default only omitted input.
	if input.Enabled != nil {
		check.Enabled = *input.Enabled
	}
	if input.NotificationEnabled != nil {
		check.NotificationEnabled = *input.NotificationEnabled
	}
	if input.RecoveryNotificationEnabled != nil {
		check.RecoveryNotificationEnabled = *input.RecoveryNotificationEnabled
	}
	return check, true
}

func UpdateCheck(c *gin.Context) {
	id, ok := parseID(c)
	if !ok {
		return
	}
	existing, err := dmonitoring.GetCheck(id)
	if err != nil {
		respondStoreError(c, "Failed to load check", err)
		return
	}
	if existing.Type == "openai" {
		api.RespondError(c, http.StatusBadRequest, "OpenAI checks must be managed through relay settings")
		return
	}
	check, ok := bindSyntheticCheck(c, existing.NotificationEnabled, existing.RecoveryNotificationEnabled, existing.Enabled)
	if !ok {
		return
	}
	check.Id = id
	if strings.EqualFold(strings.TrimSpace(check.Type), "openai") {
		api.RespondError(c, http.StatusBadRequest, "OpenAI checks must be managed through relay settings")
		return
	}
	check.OpenAIRelayID = 0
	check.Model = ""
	check.LatencyThresholdMS = 0
	if err := synthetic.NormalizeAndValidate(&check); err != nil {
		api.RespondError(c, http.StatusBadRequest, err.Error())
		return
	}
	if err := dmonitoring.UpdateCheck(&check); err != nil {
		api.RespondErrorInternal(c, http.StatusInternalServerError, "Failed to update check", err)
		return
	}
	api.RespondSuccess(c, nil)
}

func DeleteCheck(c *gin.Context) {
	id, ok := parseID(c)
	if !ok {
		return
	}
	check, err := dmonitoring.GetCheck(id)
	if err != nil {
		respondStoreError(c, "Failed to load check", err)
		return
	}
	if check.Type == "openai" {
		api.RespondError(c, http.StatusBadRequest, "OpenAI checks must be managed through relay settings")
		return
	}
	if err := dmonitoring.DeleteCheck(id); err != nil {
		api.RespondErrorInternal(c, http.StatusInternalServerError, "Failed to delete check", err)
		return
	}
	api.RespondSuccess(c, nil)
}

func respondStoreError(c *gin.Context, message string, err error) {
	if errors.Is(err, gorm.ErrRecordNotFound) {
		api.RespondError(c, http.StatusNotFound, "Resource not found")
		return
	}
	api.RespondErrorInternal(c, http.StatusInternalServerError, message, err)
}

func RunCheck(c *gin.Context) {
	id, ok := parseID(c)
	if !ok {
		return
	}
	result, err := synthetic.ExecuteByID(c.Request.Context(), id)
	if errors.Is(err, synthetic.ErrProbeBusy) {
		api.RespondError(c, 429, err.Error())
		return
	}
	if err != nil {
		api.RespondErrorInternal(c, http.StatusInternalServerError, "Failed to run check", err)
		return
	}
	api.RespondSuccess(c, result)
}

func ListResults(c *gin.Context) {
	id, ok := parseID(c)
	if !ok {
		return
	}
	limit, _ := strconv.Atoi(c.DefaultQuery("limit", "100"))
	results, err := dmonitoring.ListResults(id, limit)
	if err != nil {
		api.RespondErrorInternal(c, http.StatusInternalServerError, "Failed to list results", err)
		return
	}
	api.RespondSuccess(c, results)
}

func ListIncidents(c *gin.Context) {
	status := strings.ToLower(strings.TrimSpace(c.DefaultQuery("status", "all")))
	if status != "all" && status != "open" && status != "resolved" {
		api.RespondError(c, http.StatusBadRequest, "Invalid incident status")
		return
	}
	limit, _ := strconv.Atoi(c.DefaultQuery("limit", "100"))
	incidents, err := dmonitoring.ListIncidents(status, limit)
	if err != nil {
		api.RespondErrorInternal(c, http.StatusInternalServerError, "Failed to list incidents", err)
		return
	}
	api.RespondSuccess(c, incidents)
}

func GetIncident(c *gin.Context) {
	id, ok := parseID(c)
	if !ok {
		return
	}
	incident, err := dmonitoring.GetIncident(id)
	if err != nil {
		respondStoreError(c, "Failed to load incident", err)
		return
	}
	events, err := dmonitoring.ListIncidentEvents(id)
	if err != nil {
		api.RespondErrorInternal(c, http.StatusInternalServerError, "Failed to load incident timeline", err)
		return
	}
	api.RespondSuccess(c, gin.H{"incident": incident, "events": events})
}

func GetIncidentSummary(c *gin.Context) {
	summary, err := dmonitoring.GetIncidentSummary(true)
	if err != nil {
		api.RespondErrorInternal(c, http.StatusInternalServerError, "Failed to load incident summary", err)
		return
	}
	api.RespondSuccess(c, summary)
}

func AcknowledgeIncident(c *gin.Context) {
	id, ok := parseID(c)
	if !ok {
		return
	}
	actor := api.RequesterUUIDFromContext(c)
	if err := dmonitoring.AcknowledgeIncident(id, actor, models.Now().ToTime()); err != nil {
		respondStoreError(c, "Failed to acknowledge incident", err)
		return
	}
	auditlog.Log(c.ClientIP(), actor, "acknowledge incident:"+strconv.FormatUint(uint64(id), 10), "info")
	api.RespondSuccess(c, nil)
}

type muteIncidentInput struct {
	Mode  string           `json:"mode"`
	Until models.LocalTime `json:"until"`
}

func MuteIncident(c *gin.Context) {
	id, ok := parseID(c)
	if !ok {
		return
	}
	var input muteIncidentInput
	if err := c.ShouldBindJSON(&input); err != nil {
		api.RespondErrorInternal(c, http.StatusBadRequest, "Invalid request body", err)
		return
	}
	input.Mode = strings.ToLower(strings.TrimSpace(input.Mode))
	now := models.Now().ToTime()
	until := input.Until.ToTime()
	if input.Mode != "until_recovery" && input.Mode != "until_time" {
		api.RespondError(c, http.StatusBadRequest, "mode must be until_recovery or until_time")
		return
	}
	if input.Mode == "until_time" && (until.IsZero() || !until.After(now) || until.After(now.Add(365*24*time.Hour))) {
		api.RespondError(c, http.StatusBadRequest, "until must be in the future and within 365 days")
		return
	}
	actor := api.RequesterUUIDFromContext(c)
	if err := dmonitoring.MuteIncident(id, actor, input.Mode, until, now); err != nil {
		respondStoreError(c, "Failed to mute incident", err)
		return
	}
	auditlog.Log(c.ClientIP(), actor, "mute incident:"+strconv.FormatUint(uint64(id), 10), "info")
	api.RespondSuccess(c, nil)
}

func UnmuteIncident(c *gin.Context) {
	id, ok := parseID(c)
	if !ok {
		return
	}
	actor := api.RequesterUUIDFromContext(c)
	if err := dmonitoring.UnmuteIncident(id, actor, models.Now().ToTime()); err != nil {
		respondStoreError(c, "Failed to unmute incident", err)
		return
	}
	auditlog.Log(c.ClientIP(), actor, "unmute incident:"+strconv.FormatUint(uint64(id), 10), "info")
	api.RespondSuccess(c, nil)
}

func ListMaintenanceWindows(c *gin.Context) {
	windows, err := dmonitoring.ListMaintenanceWindows()
	if err != nil {
		api.RespondErrorInternal(c, http.StatusInternalServerError, "Failed to list maintenance windows", err)
		return
	}
	api.RespondSuccess(c, windows)
}

func CreateMaintenanceWindow(c *gin.Context) {
	window := models.MaintenanceWindow{Enabled: true}
	if !bindMaintenanceWindow(c, &window) {
		return
	}
	window.Id = 0
	if err := dmonitoring.CreateMaintenanceWindow(&window); err != nil {
		api.RespondErrorInternal(c, http.StatusInternalServerError, "Failed to create maintenance window", err)
		return
	}
	api.RespondSuccess(c, window)
}

func UpdateMaintenanceWindow(c *gin.Context) {
	id, ok := parseID(c)
	if !ok {
		return
	}
	window := models.MaintenanceWindow{Enabled: true}
	if !bindMaintenanceWindow(c, &window) {
		return
	}
	window.Id = id
	if err := dmonitoring.UpdateMaintenanceWindow(&window); err != nil {
		api.RespondErrorInternal(c, http.StatusInternalServerError, "Failed to update maintenance window", err)
		return
	}
	api.RespondSuccess(c, nil)
}

func DeleteMaintenanceWindow(c *gin.Context) {
	id, ok := parseID(c)
	if !ok {
		return
	}
	if err := dmonitoring.DeleteMaintenanceWindow(id); err != nil {
		api.RespondErrorInternal(c, http.StatusInternalServerError, "Failed to delete maintenance window", err)
		return
	}
	api.RespondSuccess(c, nil)
}

func bindMaintenanceWindow(c *gin.Context, window *models.MaintenanceWindow) bool {
	if err := c.ShouldBindJSON(window); err != nil {
		api.RespondErrorInternal(c, http.StatusBadRequest, "Invalid request body", err)
		return false
	}
	window.Name = strings.TrimSpace(window.Name)
	if window.Name == "" || len(window.Name) > 255 {
		api.RespondError(c, http.StatusBadRequest, "Name must be between 1 and 255 characters")
		return false
	}
	if window.StartsAt.ToTime().IsZero() || !window.EndsAt.ToTime().After(window.StartsAt.ToTime()) {
		api.RespondError(c, http.StatusBadRequest, "ends_at must be later than starts_at")
		return false
	}
	for _, id := range window.CheckIDs {
		if _, err := strconv.ParseUint(id, 10, 64); err != nil {
			api.RespondError(c, http.StatusBadRequest, "check_ids must contain numeric IDs")
			return false
		}
	}
	return true
}

func parseID(c *gin.Context) (uint, bool) {
	id, err := strconv.ParseUint(c.Param("id"), 10, 64)
	if err != nil || id == 0 {
		api.RespondError(c, http.StatusBadRequest, "Invalid ID")
		return 0, false
	}
	return uint(id), true
}
