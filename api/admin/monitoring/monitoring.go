package monitoring

import (
	"errors"
	"net/http"
	"strconv"
	"strings"

	"github.com/gin-gonic/gin"
	"github.com/wait/wait/api"
	"github.com/wait/wait/database/models"
	dmonitoring "github.com/wait/wait/database/monitoring"
	"github.com/wait/wait/utils/synthetic"
	"gorm.io/gorm"
)

type syntheticCheckInput struct {
	models.SyntheticCheck
	NotificationEnabled *bool `json:"notification_enabled"`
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
	check, ok := bindSyntheticCheck(c, true)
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

func bindSyntheticCheck(c *gin.Context, notificationEnabledDefault bool) (models.SyntheticCheck, bool) {
	var input syntheticCheckInput
	if err := c.ShouldBindJSON(&input); err != nil {
		api.RespondErrorInternal(c, http.StatusBadRequest, "Invalid request body", err)
		return models.SyntheticCheck{}, false
	}
	check := input.SyntheticCheck
	check.NotificationEnabled = notificationEnabledDefault
	if input.NotificationEnabled != nil {
		check.NotificationEnabled = *input.NotificationEnabled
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
	check, ok := bindSyntheticCheck(c, existing.NotificationEnabled)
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
	if status != "all" && status != "open" && status != "acknowledged" && status != "resolved" {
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

func AcknowledgeIncident(c *gin.Context) {
	setIncidentStatus(c, "acknowledged")
}

func ResolveIncident(c *gin.Context) {
	setIncidentStatus(c, "resolved")
}

func setIncidentStatus(c *gin.Context, status string) {
	id, ok := parseID(c)
	if !ok {
		return
	}
	if err := dmonitoring.SetIncidentStatus(id, status, models.Now().ToTime()); err != nil {
		api.RespondErrorInternal(c, http.StatusInternalServerError, "Failed to update incident", err)
		return
	}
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
	var window models.MaintenanceWindow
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
	var window models.MaintenanceWindow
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
