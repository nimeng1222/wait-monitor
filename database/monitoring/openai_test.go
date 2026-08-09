package monitoring

import (
	"fmt"
	"testing"
	"time"

	"github.com/wait/wait/database/models"
)

func openAITestCheck(model string) models.SyntheticCheck {
	return models.SyntheticCheck{
		Name: "relay / " + model, Type: "openai", Target: "https://relay.example/v1/chat/completions",
		Method: "POST", Model: model, IntervalSeconds: 300, TimeoutSeconds: 30,
		LatencyThresholdMS: 2000, FailureThreshold: 3, RecoveryThreshold: 2,
		CooldownSeconds: 1800, NotificationEnabled: true, Enabled: true,
	}
}

func TestOpenAIRelayUpdatePreservesKeptModelHistoryAndDeletesRemovedModel(t *testing.T) {
	db := setupMonitoringTestDB(t)
	relay := models.OpenAIRelay{
		Name: "relay", BaseURL: "https://relay.example/v1", APIKeyCiphertext: "v1:ciphertext",
		IntervalSeconds: 300, TimeoutSeconds: 30, LatencyThresholdMS: 2000,
		FailureThreshold: 3, RecoveryThreshold: 2, CooldownSeconds: 1800,
		NotificationEnabled: true, Enabled: true,
	}
	checks := []models.SyntheticCheck{openAITestCheck("gpt-a"), openAITestCheck("gpt-b")}
	if err := CreateOpenAIRelay(&relay, checks); err != nil {
		t.Fatal(err)
	}
	bundles, err := ListOpenAIRelayBundles()
	if err != nil || len(bundles) != 1 || len(bundles[0].Checks) != 2 {
		t.Fatalf("created bundles=%#v err=%v", bundles, err)
	}
	byModel := map[string]models.SyntheticCheck{}
	for _, check := range bundles[0].Checks {
		byModel[check.Model] = check
	}
	now := time.Now().UTC().Truncate(time.Second)
	if err := db.Create(&models.SyntheticResult{CheckID: byModel["gpt-a"].Id, CheckedAt: models.FromTime(now), Success: true, Status: "healthy"}).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Create(&models.SyntheticResult{CheckID: byModel["gpt-b"].Id, CheckedAt: models.FromTime(now), Success: false, Status: "service_error"}).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Create(&models.Incident{Fingerprint: "synthetic:" + uintString(byModel["gpt-b"].Id), SourceType: "synthetic", SourceID: uintString(byModel["gpt-b"].Id), Title: "down", Message: "down", Status: "open", FirstSeenAt: models.FromTime(now), LastSeenAt: models.FromTime(now)}).Error; err != nil {
		t.Fatal(err)
	}

	updated := relay
	updated.Name = "renamed relay"
	updated.APIKeyCiphertext = ""
	updated.NotificationEnabled = false
	desired := []models.SyntheticCheck{openAITestCheck("gpt-a"), openAITestCheck("gpt-c")}
	for index := range desired {
		desired[index].Name = updated.Name + " / " + desired[index].Model
		desired[index].NotificationEnabled = false
	}
	if err := UpdateOpenAIRelay(updated, desired); err != nil {
		t.Fatal(err)
	}
	bundles, err = ListOpenAIRelayBundles()
	if err != nil || len(bundles) != 1 || len(bundles[0].Checks) != 2 {
		t.Fatalf("updated bundles=%#v err=%v", bundles, err)
	}
	if bundles[0].Relay.APIKeyCiphertext != "v1:ciphertext" {
		t.Fatalf("blank update replaced API key: %q", bundles[0].Relay.APIKeyCiphertext)
	}
	if bundles[0].Relay.NotificationEnabled {
		t.Fatal("relay notification setting was not updated")
	}
	updatedByModel := map[string]models.SyntheticCheck{}
	for _, check := range bundles[0].Checks {
		updatedByModel[check.Model] = check
		if check.NotificationEnabled {
			t.Fatalf("notification setting was not propagated to model %q", check.Model)
		}
	}
	if updatedByModel["gpt-a"].Id != byModel["gpt-a"].Id || updatedByModel["gpt-c"].Id == 0 {
		t.Fatalf("model IDs were not preserved/created: %#v", updatedByModel)
	}
	var keptResults, removedResults, removedIncidents int64
	db.Model(&models.SyntheticResult{}).Where("check_id = ?", byModel["gpt-a"].Id).Count(&keptResults)
	db.Model(&models.SyntheticResult{}).Where("check_id = ?", byModel["gpt-b"].Id).Count(&removedResults)
	db.Model(&models.Incident{}).Where("fingerprint = ?", "synthetic:"+uintString(byModel["gpt-b"].Id)).Count(&removedIncidents)
	if keptResults != 1 || removedResults != 0 || removedIncidents != 0 {
		t.Fatalf("cascade counts kept=%d removed_results=%d removed_incidents=%d", keptResults, removedResults, removedIncidents)
	}
}

func TestCreateOpenAIRelayPreservesDisabledNotifications(t *testing.T) {
	setupMonitoringTestDB(t)
	relay := models.OpenAIRelay{
		Name: "silent relay", BaseURL: "https://relay.example/v1", APIKeyCiphertext: "cipher",
		IntervalSeconds: 300, TimeoutSeconds: 30, LatencyThresholdMS: 2000,
		FailureThreshold: 3, RecoveryThreshold: 2, CooldownSeconds: 1800,
		NotificationEnabled: false, Enabled: true,
	}
	check := openAITestCheck("gpt-a")
	check.NotificationEnabled = false
	if err := CreateOpenAIRelay(&relay, []models.SyntheticCheck{check}); err != nil {
		t.Fatal(err)
	}
	bundles, err := ListOpenAIRelayBundles()
	if err != nil || len(bundles) != 1 || len(bundles[0].Checks) != 1 {
		t.Fatalf("bundles=%#v err=%v", bundles, err)
	}
	if bundles[0].Relay.NotificationEnabled || bundles[0].Checks[0].NotificationEnabled {
		t.Fatalf("disabled notifications were not persisted: %#v", bundles[0])
	}
}

func TestOpenAIRelayModelUniqueWithinRelay(t *testing.T) {
	db := setupMonitoringTestDB(t)
	relay := models.OpenAIRelay{Name: "relay", BaseURL: "https://relay.example/v1", APIKeyCiphertext: "cipher", Enabled: true}
	if err := db.Create(&relay).Error; err != nil {
		t.Fatal(err)
	}
	first := openAITestCheck("gpt-a")
	first.OpenAIRelayID = relay.Id
	if err := db.Create(&first).Error; err != nil {
		t.Fatal(err)
	}
	duplicate := openAITestCheck("gpt-a")
	duplicate.OpenAIRelayID = relay.Id
	if err := db.Create(&duplicate).Error; err == nil {
		t.Fatal("duplicate relay/model pair was accepted")
	}
}

func TestListOpenAIRelayStatusBundlesOmitsCiphertext(t *testing.T) {
	db := setupMonitoringTestDB(t)
	relay := models.OpenAIRelay{Name: "relay", BaseURL: "https://relay.example/v1", APIKeyCiphertext: "v1:encrypted-secret", Enabled: true}
	if err := db.Create(&relay).Error; err != nil {
		t.Fatal(err)
	}
	bundles, err := ListOpenAIRelayStatusBundles()
	if err != nil || len(bundles) != 1 {
		t.Fatalf("bundles=%#v err=%v", bundles, err)
	}
	if bundles[0].Relay.APIKeyCiphertext != "" {
		t.Fatalf("status query loaded ciphertext: %q", bundles[0].Relay.APIKeyCiphertext)
	}
}

func TestGetOpenAIResultWindowAggregatesWithoutLoadingFullHistory(t *testing.T) {
	db := setupMonitoringTestDB(t)
	check := testCheck()
	check.Type = "openai"
	check.OpenAIRelayID = 1
	check.Model = "gpt-a"
	if err := db.Create(&check).Error; err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC().Truncate(time.Second)
	results := []models.SyntheticResult{
		{CheckID: check.Id, CheckedAt: models.FromTime(now), Success: true, Status: "healthy", LatencyMS: 300},
		{CheckID: check.Id, CheckedAt: models.FromTime(now.Add(-time.Hour)), Success: false, Status: "timeout", LatencyMS: 1000},
		{CheckID: check.Id, CheckedAt: models.FromTime(now.Add(-2 * time.Hour)), Success: true, Status: "slow", LatencyMS: 100},
		{CheckID: check.Id, CheckedAt: models.FromTime(now.Add(-48 * time.Hour)), Success: true, Status: "healthy", LatencyMS: 80},
		{CheckID: check.Id, CheckedAt: models.FromTime(now.Add(-8 * 24 * time.Hour)), Success: true, Status: "healthy", LatencyMS: 70},
	}
	if err := db.Create(&results).Error; err != nil {
		t.Fatal(err)
	}
	window, err := GetOpenAIResultWindow(check.Id, now.Add(-24*time.Hour), now.Add(-7*24*time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	if window.Samples24H != 3 || window.Successes24H != 2 || window.Samples7D != 4 || window.Successes7D != 3 {
		t.Fatalf("window counts=%#v", window)
	}
	if len(window.SuccessfulLatencies24H) != 2 || window.SuccessfulLatencies24H[0] != 100 || window.SuccessfulLatencies24H[1] != 300 {
		t.Fatalf("latencies=%#v", window.SuccessfulLatencies24H)
	}
	if len(window.Recent) != 4 || window.Recent[0].LatencyMS != 300 {
		t.Fatalf("recent=%#v", window.Recent)
	}
}

func uintString(value uint) string {
	return fmt.Sprintf("%d", value)
}
