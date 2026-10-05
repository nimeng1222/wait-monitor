package monitoring

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/wait/wait/database/models"
	dmonitoring "github.com/wait/wait/database/monitoring"
)

func TestNormalizeOpenAIRelayInputDefaultsAndDeduplicatesModels(t *testing.T) {
	enabled := true
	relay, modelNames, err := normalizeOpenAIRelayInput(openAIRelayInput{
		Name: " Relay ", BaseURL: "https://relay.example/v1/", Models: []string{" gpt-b ", "gpt-a", "gpt-a"}, Enabled: &enabled,
	})
	if err != nil {
		t.Fatal(err)
	}
	if relay.Name != "Relay" || relay.BaseURL != "https://relay.example/v1" || relay.IntervalSeconds != 300 || relay.TimeoutSeconds != 30 || relay.CooldownSeconds != 1800 {
		t.Fatalf("relay defaults=%#v", relay)
	}
	if !relay.NotificationEnabled {
		t.Fatal("notifications should default to enabled")
	}
	if len(modelNames) != 2 || modelNames[0] != "gpt-a" || modelNames[1] != "gpt-b" {
		t.Fatalf("models=%#v", modelNames)
	}
	check := buildOpenAICheck(relay, modelNames[0])
	if check.Target != "https://relay.example/v1/chat/completions" || check.Type != "openai" || check.Method != "POST" {
		t.Fatalf("check=%#v", check)
	}
}

func TestNormalizeOpenAIRelayInputPreservesDisabledNotifications(t *testing.T) {
	disabled := false
	relay, modelNames, err := normalizeOpenAIRelayInput(openAIRelayInput{
		Name: "Relay", BaseURL: "https://relay.example/v1", Models: []string{"gpt-a"}, NotificationEnabled: &disabled,
	})
	if err != nil {
		t.Fatal(err)
	}
	if relay.NotificationEnabled {
		t.Fatal("explicit false notification setting was replaced by the default")
	}
	check := buildOpenAICheck(relay, modelNames[0])
	if check.NotificationEnabled {
		t.Fatal("relay notification setting was not propagated to its model check")
	}
}

func TestNormalizeOpenAIRelayInputPreservesDisabledRecoveryNotifications(t *testing.T) {
	disabled := false
	relay, modelNames, err := normalizeOpenAIRelayInput(openAIRelayInput{
		Name: "Relay", BaseURL: "https://relay.example/v1", Models: []string{"gpt-a"}, RecoveryNotificationEnabled: &disabled,
	})
	if err != nil {
		t.Fatal(err)
	}
	if relay.RecoveryNotificationEnabled {
		t.Fatal("explicit false recovery notification setting was replaced by the default")
	}
	check := buildOpenAICheck(relay, modelNames[0])
	if check.RecoveryNotificationEnabled {
		t.Fatal("relay recovery notification setting was not propagated to its model check")
	}
}

func TestNormalizeOpenAIRelayInputRejectsPrivateAndCredentialURLs(t *testing.T) {
	for _, target := range []string{"http://127.0.0.1/v1", "http://relay.example/v1", "https://user:pass@relay.example/v1", "file:///tmp/api"} {
		_, _, err := normalizeOpenAIRelayInput(openAIRelayInput{Name: "relay", BaseURL: target, Models: []string{"gpt-a"}})
		if err == nil {
			t.Fatalf("target %q was accepted", target)
		}
	}
}

func TestBuildModelStatusCalculatesAvailabilityAndP95(t *testing.T) {
	now := time.Now().UTC().Truncate(time.Second)
	check := models.SyntheticCheck{Id: 7, Model: "gpt-a", Enabled: true, LastStatus: "healthy", LastSuccess: true, LastCheckedAt: models.FromTime(now), LastLatencyMS: 300}
	results := []models.SyntheticResult{
		{CheckedAt: models.FromTime(now), Success: true, Status: "healthy", LatencyMS: 300},
		{CheckedAt: models.FromTime(now.Add(-time.Hour)), Success: false, Status: "timeout", LatencyMS: 1000},
		{CheckedAt: models.FromTime(now.Add(-2 * time.Hour)), Success: true, Status: "slow", LatencyMS: 100},
		{CheckedAt: models.FromTime(now.Add(-48 * time.Hour)), Success: true, Status: "healthy", LatencyMS: 80},
	}
	window := dmonitoring.OpenAIResultWindow{
		Samples24H: 3, Successes24H: 2, Samples7D: 4, Successes7D: 3,
		SuccessfulLatencies24H: []int64{100, 300}, Recent: results,
	}
	view := buildModelStatus(check, true, window)
	if view.Availability24H == nil || *view.Availability24H != 66.67 {
		t.Fatalf("24h availability=%v", view.Availability24H)
	}
	if view.Availability7D == nil || *view.Availability7D != 75 {
		t.Fatalf("7d availability=%v", view.Availability7D)
	}
	if view.P95Latency24H == nil || *view.P95Latency24H != 300 || view.Samples24H != 3 || view.Samples7D != 4 {
		t.Fatalf("status stats=%#v", view)
	}
}

func TestOpenAIStatusViewDoesNotSerializeRelayConfigurationOrSecrets(t *testing.T) {
	view := openAIRelayStatusView{ID: 1, Name: "relay", Enabled: true, Models: []openAIModelStatusView{}}
	encoded, err := json.Marshal(view)
	if err != nil {
		t.Fatal(err)
	}
	text := string(encoded)
	for _, forbidden := range []string{"base_url", "api_key", "ciphertext", "relay.example", "sk-secret"} {
		if strings.Contains(text, forbidden) {
			t.Fatalf("status response contains %q: %s", forbidden, text)
		}
	}
}
