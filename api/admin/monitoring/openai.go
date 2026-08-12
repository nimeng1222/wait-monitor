package monitoring

import (
	"errors"
	"math"
	"net"
	"net/http"
	"net/url"
	"sort"
	"strings"
	"time"
	"unicode"

	"github.com/gin-gonic/gin"
	"github.com/wait/wait/api"
	"github.com/wait/wait/database/models"
	dmonitoring "github.com/wait/wait/database/monitoring"
	"github.com/wait/wait/utils/httpguard"
	"github.com/wait/wait/utils/secretstore"
	"github.com/wait/wait/utils/synthetic"
)

const (
	defaultOpenAIIntervalSeconds    = 300
	defaultOpenAITimeoutSeconds     = 30
	defaultOpenAILatencyThresholdMS = 2000
	defaultOpenAIFailureThreshold   = 3
	defaultOpenAIRecoveryThreshold  = 2
	defaultOpenAICooldownSeconds    = 1800
)

type openAIRelayInput struct {
	Name                        string   `json:"name"`
	BaseURL                     string   `json:"base_url"`
	APIKey                      string   `json:"api_key"`
	Models                      []string `json:"models"`
	IntervalSeconds             int      `json:"interval_seconds"`
	TimeoutSeconds              int      `json:"timeout_seconds"`
	LatencyThresholdMS          int64    `json:"latency_threshold_ms"`
	FailureThreshold            int      `json:"failure_threshold"`
	RecoveryThreshold           int      `json:"recovery_threshold"`
	CooldownSeconds             *int     `json:"cooldown_seconds"`
	NotificationEnabled         *bool    `json:"notification_enabled"`
	RecoveryNotificationEnabled *bool    `json:"recovery_notification_enabled"`
	Enabled                     *bool    `json:"enabled"`
}

type openAICheckView struct {
	ID             uint             `json:"id"`
	Model          string           `json:"model"`
	Enabled        bool             `json:"enabled"`
	Status         string           `json:"status"`
	Success        bool             `json:"success"`
	LatencyMS      int64            `json:"latency_ms"`
	Message        string           `json:"message"`
	LastCheckedAt  models.LocalTime `json:"last_checked_at"`
	LastHTTPStatus int              `json:"last_http_status,omitempty"`
}

type openAIRelayView struct {
	ID                          uint              `json:"id"`
	Name                        string            `json:"name"`
	BaseURL                     string            `json:"base_url"`
	APIKeyConfigured            bool              `json:"api_key_configured"`
	IntervalSeconds             int               `json:"interval_seconds"`
	TimeoutSeconds              int               `json:"timeout_seconds"`
	LatencyThresholdMS          int64             `json:"latency_threshold_ms"`
	FailureThreshold            int               `json:"failure_threshold"`
	RecoveryThreshold           int               `json:"recovery_threshold"`
	CooldownSeconds             int               `json:"cooldown_seconds"`
	NotificationEnabled         bool              `json:"notification_enabled"`
	RecoveryNotificationEnabled bool              `json:"recovery_notification_enabled"`
	Enabled                     bool              `json:"enabled"`
	Checks                      []openAICheckView `json:"checks"`
}

type openAIResultView struct {
	CheckedAt  models.LocalTime `json:"checked_at"`
	Status     string           `json:"status"`
	Success    bool             `json:"success"`
	LatencyMS  int64            `json:"latency_ms"`
	HTTPStatus int              `json:"http_status,omitempty"`
}

type openAIModelStatusView struct {
	openAICheckView
	Availability24H *float64           `json:"availability_24h"`
	Availability7D  *float64           `json:"availability_7d"`
	P95Latency24H   *int64             `json:"p95_latency_24h"`
	Samples24H      int                `json:"samples_24h"`
	Samples7D       int                `json:"samples_7d"`
	RecentResults   []openAIResultView `json:"recent_results"`
}

type openAIRelayStatusView struct {
	ID      uint                    `json:"id"`
	Name    string                  `json:"name"`
	Enabled bool                    `json:"enabled"`
	Models  []openAIModelStatusView `json:"models"`
}

func ListOpenAIRelays(c *gin.Context) {
	bundles, err := dmonitoring.ListOpenAIRelayBundles()
	if err != nil {
		api.RespondErrorInternal(c, http.StatusInternalServerError, "Failed to list API relays", err)
		return
	}
	views := make([]openAIRelayView, 0, len(bundles))
	for _, bundle := range bundles {
		view := openAIRelayView{
			ID: bundle.Relay.Id, Name: bundle.Relay.Name, BaseURL: bundle.Relay.BaseURL,
			APIKeyConfigured: bundle.Relay.APIKeyCiphertext != "", IntervalSeconds: bundle.Relay.IntervalSeconds,
			TimeoutSeconds: bundle.Relay.TimeoutSeconds, LatencyThresholdMS: bundle.Relay.LatencyThresholdMS,
			FailureThreshold: bundle.Relay.FailureThreshold, RecoveryThreshold: bundle.Relay.RecoveryThreshold,
			CooldownSeconds: bundle.Relay.CooldownSeconds, NotificationEnabled: bundle.Relay.NotificationEnabled,
			RecoveryNotificationEnabled: bundle.Relay.RecoveryNotificationEnabled,
			Enabled:                     bundle.Relay.Enabled,
			Checks:                      make([]openAICheckView, 0, len(bundle.Checks)),
		}
		for _, check := range bundle.Checks {
			view.Checks = append(view.Checks, checkView(check, bundle.Relay.Enabled, 0))
		}
		views = append(views, view)
	}
	api.RespondSuccess(c, views)
}

func CreateOpenAIRelay(c *gin.Context) {
	input, relay, checks, ok := bindOpenAIRelay(c, true, true, true)
	if !ok {
		return
	}
	ciphertext, err := secretstore.Encrypt(strings.TrimSpace(input.APIKey))
	if err != nil {
		api.RespondErrorInternal(c, http.StatusInternalServerError, "Failed to protect API key", err)
		return
	}
	relay.APIKeyCiphertext = ciphertext
	if err := dmonitoring.CreateOpenAIRelay(&relay, checks); err != nil {
		api.RespondErrorInternal(c, http.StatusInternalServerError, "Failed to create API relay", err)
		return
	}
	api.RespondSuccess(c, map[string]any{"id": relay.Id})
}

func UpdateOpenAIRelay(c *gin.Context) {
	id, ok := parseID(c)
	if !ok {
		return
	}
	existing, err := dmonitoring.GetOpenAIRelay(id)
	if err != nil {
		respondStoreError(c, "Failed to load API relay", err)
		return
	}
	input, relay, checks, ok := bindOpenAIRelay(c, false, existing.NotificationEnabled, existing.RecoveryNotificationEnabled)
	if !ok {
		return
	}
	relay.Id = id
	if key := strings.TrimSpace(input.APIKey); key != "" {
		ciphertext, err := secretstore.Encrypt(key)
		if err != nil {
			api.RespondErrorInternal(c, http.StatusInternalServerError, "Failed to protect API key", err)
			return
		}
		relay.APIKeyCiphertext = ciphertext
	}
	if err := dmonitoring.UpdateOpenAIRelay(relay, checks); err != nil {
		respondStoreError(c, "Failed to update API relay", err)
		return
	}
	api.RespondSuccess(c, nil)
}

func DeleteOpenAIRelay(c *gin.Context) {
	id, ok := parseID(c)
	if !ok {
		return
	}
	if err := dmonitoring.DeleteOpenAIRelay(id); err != nil {
		respondStoreError(c, "Failed to delete API relay", err)
		return
	}
	api.RespondSuccess(c, nil)
}

func GetOpenAIStatus(c *gin.Context) {
	bundles, err := dmonitoring.ListOpenAIRelayStatusBundles()
	if err != nil {
		api.RespondErrorInternal(c, http.StatusInternalServerError, "Failed to load API status", err)
		return
	}
	now := time.Now()
	sevenDaysAgo := now.Add(-7 * 24 * time.Hour)
	twentyFourHoursAgo := now.Add(-24 * time.Hour)
	views := make([]openAIRelayStatusView, 0, len(bundles))
	for _, bundle := range bundles {
		view := openAIRelayStatusView{ID: bundle.Relay.Id, Name: bundle.Relay.Name, Enabled: bundle.Relay.Enabled, Models: make([]openAIModelStatusView, 0, len(bundle.Checks))}
		for _, check := range bundle.Checks {
			window, err := dmonitoring.GetOpenAIResultWindow(check.Id, twentyFourHoursAgo, sevenDaysAgo)
			if err != nil {
				api.RespondErrorInternal(c, http.StatusInternalServerError, "Failed to load API status history", err)
				return
			}
			modelView := buildModelStatus(check, bundle.Relay.Enabled, window)
			view.Models = append(view.Models, modelView)
		}
		views = append(views, view)
	}
	api.RespondSuccess(c, map[string]any{"generated_at": models.FromTime(now), "relays": views})
}

func bindOpenAIRelay(c *gin.Context, creating bool, notificationEnabledDefault, recoveryNotificationEnabledDefault bool) (openAIRelayInput, models.OpenAIRelay, []models.SyntheticCheck, bool) {
	var input openAIRelayInput
	if err := c.ShouldBindJSON(&input); err != nil {
		api.RespondErrorInternal(c, http.StatusBadRequest, "Invalid request body", err)
		return input, models.OpenAIRelay{}, nil, false
	}
	if creating && strings.TrimSpace(input.APIKey) == "" {
		api.RespondError(c, http.StatusBadRequest, "api_key is required")
		return input, models.OpenAIRelay{}, nil, false
	}
	if len(input.APIKey) > 8192 {
		api.RespondError(c, http.StatusBadRequest, "api_key is too long")
		return input, models.OpenAIRelay{}, nil, false
	}
	if strings.ContainsAny(input.APIKey, "\r\n") {
		api.RespondError(c, http.StatusBadRequest, "api_key must not contain line breaks")
		return input, models.OpenAIRelay{}, nil, false
	}
	if input.NotificationEnabled == nil {
		input.NotificationEnabled = &notificationEnabledDefault
	}
	if input.RecoveryNotificationEnabled == nil {
		input.RecoveryNotificationEnabled = &recoveryNotificationEnabledDefault
	}
	relay, modelsList, err := normalizeOpenAIRelayInput(input)
	if err != nil {
		api.RespondError(c, http.StatusBadRequest, err.Error())
		return input, models.OpenAIRelay{}, nil, false
	}
	checks := make([]models.SyntheticCheck, 0, len(modelsList))
	for _, modelName := range modelsList {
		check := buildOpenAICheck(relay, modelName)
		check.OpenAIRelayID = 1
		if err := synthetic.NormalizeAndValidate(&check); err != nil {
			api.RespondError(c, http.StatusBadRequest, err.Error())
			return input, models.OpenAIRelay{}, nil, false
		}
		checks = append(checks, check)
	}
	return input, relay, checks, true
}

func normalizeOpenAIRelayInput(input openAIRelayInput) (models.OpenAIRelay, []string, error) {
	input.Name = strings.TrimSpace(input.Name)
	input.BaseURL = strings.TrimRight(strings.TrimSpace(input.BaseURL), "/")
	if input.Name == "" || len(input.Name) > 255 {
		return models.OpenAIRelay{}, nil, errors.New("name must be between 1 and 255 characters")
	}
	if strings.IndexFunc(input.Name, unicode.IsControl) >= 0 {
		return models.OpenAIRelay{}, nil, errors.New("name must not contain control characters")
	}
	parsed, err := url.Parse(input.BaseURL)
	if err != nil || parsed.Hostname() == "" || (parsed.Scheme != "http" && parsed.Scheme != "https") || parsed.User != nil || parsed.RawQuery != "" || parsed.Fragment != "" {
		return models.OpenAIRelay{}, nil, errors.New("base_url must be an http(s) URL without credentials, query, or fragment")
	}
	if len(input.BaseURL)+len("/chat/completions") > 2048 {
		return models.OpenAIRelay{}, nil, errors.New("base_url is too long")
	}
	if ip := net.ParseIP(parsed.Hostname()); ip != nil && httpguard.IsForbiddenIP(ip) {
		return models.OpenAIRelay{}, nil, errors.New("base_url must not target a private/internal address")
	}
	if input.IntervalSeconds == 0 {
		input.IntervalSeconds = defaultOpenAIIntervalSeconds
	}
	if input.IntervalSeconds < 60 || input.IntervalSeconds > 86400 {
		return models.OpenAIRelay{}, nil, errors.New("interval_seconds must be between 60 and 86400 for API model monitoring")
	}
	if input.TimeoutSeconds == 0 {
		input.TimeoutSeconds = defaultOpenAITimeoutSeconds
	}
	if input.LatencyThresholdMS == 0 {
		input.LatencyThresholdMS = defaultOpenAILatencyThresholdMS
	}
	if input.FailureThreshold == 0 {
		input.FailureThreshold = defaultOpenAIFailureThreshold
	}
	if input.RecoveryThreshold == 0 {
		input.RecoveryThreshold = defaultOpenAIRecoveryThreshold
	}
	cooldownSeconds := defaultOpenAICooldownSeconds
	if input.CooldownSeconds != nil {
		cooldownSeconds = *input.CooldownSeconds
	}
	enabled := true
	if input.Enabled != nil {
		enabled = *input.Enabled
	}
	notificationEnabled := true
	if input.NotificationEnabled != nil {
		notificationEnabled = *input.NotificationEnabled
	}
	recoveryNotificationEnabled := true
	if input.RecoveryNotificationEnabled != nil {
		recoveryNotificationEnabled = *input.RecoveryNotificationEnabled
	}
	seen := make(map[string]struct{}, len(input.Models))
	modelsList := make([]string, 0, len(input.Models))
	for _, modelName := range input.Models {
		modelName = strings.TrimSpace(modelName)
		if modelName == "" || len(modelName) > 255 {
			return models.OpenAIRelay{}, nil, errors.New("each model must be between 1 and 255 characters")
		}
		if strings.ContainsAny(modelName, " \t\r\n") {
			return models.OpenAIRelay{}, nil, errors.New("model names must not contain whitespace")
		}
		if len(input.Name)+3+len(modelName) > 255 {
			return models.OpenAIRelay{}, nil, errors.New("relay name and model name must be at most 252 characters combined")
		}
		if _, exists := seen[modelName]; exists {
			continue
		}
		seen[modelName] = struct{}{}
		modelsList = append(modelsList, modelName)
	}
	if len(modelsList) < 1 || len(modelsList) > 20 {
		return models.OpenAIRelay{}, nil, errors.New("models must contain between 1 and 20 unique names")
	}
	sort.Strings(modelsList)
	relay := models.OpenAIRelay{
		Name: input.Name, BaseURL: input.BaseURL, IntervalSeconds: input.IntervalSeconds,
		TimeoutSeconds: input.TimeoutSeconds, LatencyThresholdMS: input.LatencyThresholdMS,
		FailureThreshold: input.FailureThreshold, RecoveryThreshold: input.RecoveryThreshold,
		CooldownSeconds: cooldownSeconds, NotificationEnabled: notificationEnabled,
		RecoveryNotificationEnabled: recoveryNotificationEnabled, Enabled: enabled,
	}
	return relay, modelsList, nil
}

func buildOpenAICheck(relay models.OpenAIRelay, modelName string) models.SyntheticCheck {
	return models.SyntheticCheck{
		Name: relay.Name + " / " + modelName, Type: "openai", Target: relay.BaseURL + "/chat/completions",
		Method: http.MethodPost, ExpectedStatus: http.StatusOK, DNSRecordType: "A", TLSWarnDays: 14,
		IntervalSeconds: relay.IntervalSeconds, TimeoutSeconds: relay.TimeoutSeconds,
		FailureThreshold: relay.FailureThreshold, RecoveryThreshold: relay.RecoveryThreshold,
		CooldownSeconds: relay.CooldownSeconds, NotificationEnabled: relay.NotificationEnabled,
		RecoveryNotificationEnabled: relay.RecoveryNotificationEnabled,
		Enabled:                     relay.Enabled, Model: modelName,
		LatencyThresholdMS: relay.LatencyThresholdMS,
	}
}

func checkView(check models.SyntheticCheck, relayEnabled bool, lastHTTPStatus int) openAICheckView {
	status := normalizeStoredStatus(check, relayEnabled)
	return openAICheckView{
		ID: check.Id, Model: check.Model, Enabled: relayEnabled && check.Enabled, Status: status,
		Success: check.LastSuccess, LatencyMS: check.LastLatencyMS, Message: check.LastMessage,
		LastCheckedAt: check.LastCheckedAt, LastHTTPStatus: lastHTTPStatus,
	}
}

func normalizeStoredStatus(check models.SyntheticCheck, relayEnabled bool) string {
	if !relayEnabled || !check.Enabled {
		return "disabled"
	}
	if check.LastCheckedAt.ToTime().IsZero() {
		return "pending"
	}
	switch check.LastStatus {
	case "healthy", "slow", "rate_limited", "auth_error", "model_unavailable", "service_error", "timeout", "invalid_response", "network_error":
		return check.LastStatus
	default:
		if check.LastSuccess {
			return "healthy"
		}
		return "service_error"
	}
}

func buildModelStatus(check models.SyntheticCheck, relayEnabled bool, window dmonitoring.OpenAIResultWindow) openAIModelStatusView {
	var lastHTTPStatus int
	if len(window.Recent) > 0 {
		lastHTTPStatus = window.Recent[0].HTTPStatus
	}
	view := openAIModelStatusView{
		openAICheckView: checkView(check, relayEnabled, lastHTTPStatus),
		Samples24H:      window.Samples24H, Samples7D: window.Samples7D,
		RecentResults: make([]openAIResultView, 0, len(window.Recent)),
	}
	for _, result := range window.Recent {
		view.RecentResults = append(view.RecentResults, openAIResultView{
			CheckedAt: result.CheckedAt, Status: result.Status, Success: result.Success,
			LatencyMS: result.LatencyMS, HTTPStatus: result.HTTPStatus,
		})
	}
	view.Availability24H = percentage(window.Successes24H, window.Samples24H)
	view.Availability7D = percentage(window.Successes7D, window.Samples7D)
	if len(window.SuccessfulLatencies24H) > 0 {
		value := window.SuccessfulLatencies24H[int(math.Ceil(float64(len(window.SuccessfulLatencies24H))*0.95))-1]
		view.P95Latency24H = &value
	}
	return view
}

func percentage(successes, total int) *float64 {
	if total == 0 {
		return nil
	}
	value := math.Round((float64(successes)/float64(total))*10000) / 100
	return &value
}
