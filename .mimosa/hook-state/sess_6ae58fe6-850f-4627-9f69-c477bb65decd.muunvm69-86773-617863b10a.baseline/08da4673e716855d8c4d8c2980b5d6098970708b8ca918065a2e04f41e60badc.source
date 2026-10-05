package notification

import (
	"errors"
	"net/http"
	"strconv"
	"strings"

	"github.com/gin-gonic/gin"
	"github.com/wait/wait/api"
	"github.com/wait/wait/database"
	"github.com/wait/wait/database/models"
	"github.com/wait/wait/utils/messageSender"
	"github.com/wait/wait/utils/messageSender/factory"
	"gorm.io/gorm"
)

const (
	maxRouteProviders          = 8
	maxEscalationMinutesLimits = 10080
	maxRouteCooldownSeconds    = 86400
)

type notificationRouteInput struct {
	// RuleID scopes the route to one rule (load task id, synthetic check id).
	// Empty is the source default chain.
	RuleID              string   `json:"rule_id"`
	Enabled             *bool    `json:"enabled"`
	Providers           []string `json:"providers"`
	EscalationProviders []string `json:"escalation_providers"`
	EscalationMinutes   *int     `json:"escalation_minutes"`
	CooldownSeconds     *int     `json:"cooldown_seconds"`
}

type providerStatusView struct {
	Name       string `json:"name"`
	Configured bool   `json:"configured"`
	HasSecrets bool   `json:"has_secrets"`
}

// GetNotificationChannels lists every route plus the channel inventory the
// frontend needs to build one.
func GetNotificationChannels(c *gin.Context) {
	routes := database.ListNotificationRoutes()
	if routes == nil {
		routes = []models.NotificationRoute{}
	}
	providers := make([]providerStatusView, 0)
	for _, name := range factory.GetAllMessageSenderNames() {
		view := providerStatusView{Name: name}
		if stored, err := database.GetMessageSenderConfigByName(name); err == nil && strings.TrimSpace(stored.Addition) != "" && stored.Addition != "{}" {
			view.Configured = true
			if hasSecrets, err := messageSender.HasConfiguredSecrets(name, stored.Addition); err == nil {
				view.HasSecrets = hasSecrets
			}
		}
		providers = append(providers, view)
	}
	api.RespondSuccess(c, gin.H{
		"sources":   models.NotificationRouteSources,
		"routes":    routes,
		"providers": providers,
	})
}

// SetNotificationChannel creates or replaces the route for one source, or for
// one specific rule when rule_id is provided (rule override). Resolution order
// for a delivery is rule override -> source default -> legacy single channel.
func SetNotificationChannel(c *gin.Context) {
	source := normalizeRouteSource(c.Param("source"))
	if source == "" {
		source = normalizeRouteSource(c.Query("source"))
	}
	if source == "" {
		api.RespondError(c, http.StatusBadRequest, "source is required")
		return
	}
	if !models.IsValidNotificationRouteSource(source) {
		api.RespondError(c, http.StatusBadRequest, "unknown notification source: "+source)
		return
	}
	var input notificationRouteInput
	if err := c.ShouldBindJSON(&input); err != nil {
		api.RespondErrorInternal(c, http.StatusBadRequest, "Invalid request body", err)
		return
	}
	ruleID, err := normalizeRouteRuleID(input.RuleID)
	if err != nil {
		api.RespondError(c, http.StatusBadRequest, err.Error())
		return
	}
	var existing *models.NotificationRoute
	if ruleID == "" {
		existing, err = database.GetNotificationRouteBySource(source)
	} else {
		existing, err = database.GetNotificationRouteByRule(source, ruleID)
	}
	if err != nil && !errors.Is(err, gorm.ErrRecordNotFound) {
		api.RespondErrorInternal(c, http.StatusInternalServerError, "Failed to load notification route", err)
		return
	}
	route := models.NotificationRoute{Source: source, RuleID: ruleID}
	if existing != nil {
		route = *existing
	}
	if input.Enabled != nil {
		route.Enabled = *input.Enabled
	} else if existing == nil {
		route.Enabled = true
	}
	if input.Providers != nil {
		providers, err := validateRouteProviders(input.Providers)
		if err != nil {
			api.RespondError(c, http.StatusBadRequest, err.Error())
			return
		}
		route.Providers = providers
	}
	if input.EscalationProviders != nil {
		providers, err := validateRouteProviders(input.EscalationProviders)
		if err != nil {
			api.RespondError(c, http.StatusBadRequest, err.Error())
			return
		}
		route.EscalationProviders = providers
	}
	if input.EscalationMinutes != nil {
		if *input.EscalationMinutes < 0 || *input.EscalationMinutes > maxEscalationMinutesLimits {
			api.RespondError(c, http.StatusBadRequest, "escalation_minutes must be between 0 and 10080")
			return
		}
		route.EscalationMinutes = *input.EscalationMinutes
	}
	if input.CooldownSeconds != nil {
		if *input.CooldownSeconds < 0 || *input.CooldownSeconds > maxRouteCooldownSeconds {
			api.RespondError(c, http.StatusBadRequest, "cooldown_seconds must be between 0 and 86400")
			return
		}
		route.CooldownSeconds = *input.CooldownSeconds
	}
	if len(route.EscalationProviders) > 0 && route.EscalationMinutes <= 0 {
		api.RespondError(c, http.StatusBadRequest, "escalation_minutes must be greater than 0 when escalation providers are set")
		return
	}
	route.Source = source
	route.RuleID = ruleID
	if err := database.UpsertNotificationRoute(&route); err != nil {
		api.RespondErrorInternal(c, http.StatusInternalServerError, "Failed to save notification route", err)
		return
	}
	messageSender.LoadRouteProviders()
	api.RespondSuccess(c, route)
}

// DeleteNotificationChannel removes the route for one source (or one rule
// override when rule_id is given), returning that source to the next fallback:
// the source default chain, then the legacy single-channel behaviour.
func DeleteNotificationChannel(c *gin.Context) {
	source := normalizeRouteSource(c.Param("source"))
	if source == "" {
		api.RespondError(c, http.StatusBadRequest, "source is required")
		return
	}
	ruleID, err := normalizeRouteRuleID(c.Query("rule_id"))
	if err != nil {
		api.RespondError(c, http.StatusBadRequest, err.Error())
		return
	}
	if err := database.DeleteNotificationRoute(source, ruleID); err != nil {
		api.RespondErrorInternal(c, http.StatusInternalServerError, "Failed to delete notification route", err)
		return
	}
	api.RespondSuccess(c, nil)
}

func normalizeRouteSource(raw string) string {
	return strings.ToLower(strings.TrimSpace(raw))
}

// normalizeRouteRuleID validates a rule id: numeric ids only (load task id,
// synthetic check id), at most 20 digits, empty means the source default.
func normalizeRouteRuleID(raw string) (string, error) {
	ruleID := strings.TrimSpace(raw)
	if ruleID == "" {
		return "", nil
	}
	if len(ruleID) > 20 {
		return "", errors.New("rule_id is too long")
	}
	for _, r := range ruleID {
		if r < '0' || r > '9' {
			return "", errors.New("rule_id must be a numeric rule identifier")
		}
	}
	return ruleID, nil
}

// validateRouteProviders rejects unknown channels, duplicates and oversized
// chains so the fallback order stays meaningful.
func validateRouteProviders(names []string) ([]string, error) {
	seen := make(map[string]struct{}, len(names))
	validated := make([]string, 0, len(names))
	for _, name := range names {
		name = strings.TrimSpace(name)
		if name == "" {
			continue
		}
		if _, exists := factory.GetConstructor(name); !exists {
			return nil, errors.New("unknown notification provider: " + name)
		}
		if _, duplicate := seen[name]; duplicate {
			return nil, errors.New("duplicate notification provider: " + name)
		}
		if name == "empty" {
			return nil, errors.New("the empty provider cannot receive notifications")
		}
		seen[name] = struct{}{}
		validated = append(validated, name)
	}
	if len(validated) > maxRouteProviders {
		return nil, errors.New("a notification route accepts at most " + strconv.Itoa(maxRouteProviders) + " providers")
	}
	return validated, nil
}
