package monitoring

import (
	"fmt"
	"sync/atomic"
	"testing"
	"time"

	"github.com/wait/wait/database/models"
	"gorm.io/gorm"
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

// review-2026-12-10: verify GetOpenAIStatusBatch runs in O(1) SQL queries across
// multiple relays and models, omits ciphertexts, sorts 24h latencies, and caps recent at 30.
func TestGetOpenAIStatusBatchConstantQueryCountAndAccuracy(t *testing.T) {
	db := setupMonitoringTestDB(t)
	now := time.Now().UTC().Truncate(time.Second)

	var checkIDs []uint
	for r := 1; r <= 3; r++ {
		relay := models.OpenAIRelay{
			Name:             fmt.Sprintf("relay-%d", r),
			BaseURL:          fmt.Sprintf("https://relay%d.example/v1", r),
			APIKeyCiphertext: fmt.Sprintf("v1:secret-%d", r),
			IntervalSeconds:  300,
			TimeoutSeconds:   30,
			Enabled:          true,
		}
		checks := []models.SyntheticCheck{
			openAITestCheck(fmt.Sprintf("model-%d-a", r)),
			openAITestCheck(fmt.Sprintf("model-%d-b", r)),
		}
		if err := CreateOpenAIRelay(&relay, checks); err != nil {
			t.Fatalf("CreateOpenAIRelay %d: %v", r, err)
		}
		for _, chk := range checks {
			checkIDs = append(checkIDs, chk.Id)
		}
	}

	// Seed 35 results for check 0 (to verify top-30 cap + 24h/7d split + latency sort)
	// and 3 results for every other check.
	var seed []models.SyntheticResult
	for i := 0; i < 32; i++ {
		seed = append(seed, models.SyntheticResult{
			CheckID:   checkIDs[0],
			CheckedAt: models.FromTime(now.Add(-time.Duration(i) * time.Minute)),
			Success:   i%2 == 0,
			Status:    "healthy",
			LatencyMS: int64(500 - i*10),
		})
	}
	// 2 results in 7d window (outside 24h) + 1 result older than 7d.
	seed = append(seed,
		models.SyntheticResult{CheckID: checkIDs[0], CheckedAt: models.FromTime(now.Add(-48 * time.Hour)), Success: true, Status: "healthy", LatencyMS: 50},
		models.SyntheticResult{CheckID: checkIDs[0], CheckedAt: models.FromTime(now.Add(-72 * time.Hour)), Success: false, Status: "timeout", LatencyMS: 900},
		models.SyntheticResult{CheckID: checkIDs[0], CheckedAt: models.FromTime(now.Add(-9 * 24 * time.Hour)), Success: true, Status: "healthy", LatencyMS: 10},
	)
	for _, id := range checkIDs[1:] {
		seed = append(seed,
			models.SyntheticResult{CheckID: id, CheckedAt: models.FromTime(now.Add(-5 * time.Minute)), Success: true, Status: "healthy", LatencyMS: 250},
			models.SyntheticResult{CheckID: id, CheckedAt: models.FromTime(now.Add(-10 * time.Minute)), Success: true, Status: "healthy", LatencyMS: 120},
			models.SyntheticResult{CheckID: id, CheckedAt: models.FromTime(now.Add(-2 * 24 * time.Hour)), Success: false, Status: "service_error", LatencyMS: 999},
		)
	}
	if err := db.CreateInBatches(&seed, 100).Error; err != nil {
		t.Fatalf("seed synthetic results: %v", err)
	}

	// Count all SQL queries executed during GetOpenAIStatusBatch.
	var queryCount atomic.Int64
	cbQuery := "count_openai_status_batch_query"
	cbRaw := "count_openai_status_batch_raw"
	if err := db.Callback().Query().Before("gorm:query").Register(cbQuery, func(_ *gorm.DB) {
		queryCount.Add(1)
	}); err != nil {
		t.Fatal(err)
	}
	if err := db.Callback().Raw().Before("gorm:raw").Register(cbRaw, func(_ *gorm.DB) {
		queryCount.Add(1)
	}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = db.Callback().Query().Remove(cbQuery)
		_ = db.Callback().Raw().Remove(cbRaw)
	})

	bundles, windows, err := GetOpenAIStatusBatch(now.Add(-24*time.Hour), now.Add(-7*24*time.Hour))
	if err != nil {
		t.Fatalf("GetOpenAIStatusBatch: %v", err)
	}
	// With 3 relays and 6 models, legacy code ran 1 + 3 + 3*6 = 22 queries; batch must run <= 5.
	if got := queryCount.Load(); got > 5 {
		t.Fatalf("expected O(1) <= 5 SQL queries for 3 relays / 6 models, got %d", got)
	}
	if len(bundles) != 3 {
		t.Fatalf("expected 3 relay bundles, got %d", len(bundles))
	}
	for _, b := range bundles {
		if b.Relay.APIKeyCiphertext != "" {
			t.Fatalf("status bundle leaked API key ciphertext for relay %q", b.Relay.Name)
		}
		if len(b.Checks) != 2 {
			t.Fatalf("expected 2 checks for relay %q, got %d", b.Relay.Name, len(b.Checks))
		}
	}

	w0 := windows[checkIDs[0]]
	if w0.Samples24H != 32 || w0.Successes24H != 16 || w0.Samples7D != 34 || w0.Successes7D != 17 {
		t.Fatalf("check0 counts unexpected: %+v", w0)
	}
	if len(w0.SuccessfulLatencies24H) != 16 {
		t.Fatalf("check0 24h latencies count = %d, want 16", len(w0.SuccessfulLatencies24H))
	}
	for i := 1; i < len(w0.SuccessfulLatencies24H); i++ {
		if w0.SuccessfulLatencies24H[i] < w0.SuccessfulLatencies24H[i-1] {
			t.Fatalf("check0 latencies not sorted ascending: %v", w0.SuccessfulLatencies24H)
		}
	}
	if len(w0.Recent) != 30 {
		t.Fatalf("check0 recent results = %d, want capped 30", len(w0.Recent))
	}
	if !w0.Recent[0].CheckedAt.ToTime().Equal(now) {
		t.Fatalf("check0 newest recent timestamp = %v, want %v", w0.Recent[0].CheckedAt.ToTime(), now)
	}

	w1 := windows[checkIDs[1]]
	if w1.Samples24H != 2 || w1.Successes24H != 2 || w1.Samples7D != 3 || w1.Successes7D != 2 {
		t.Fatalf("check1 counts unexpected: %+v", w1)
	}
	if len(w1.SuccessfulLatencies24H) != 2 || w1.SuccessfulLatencies24H[0] != 120 || w1.SuccessfulLatencies24H[1] != 250 {
		t.Fatalf("check1 latencies unexpected: %v", w1.SuccessfulLatencies24H)
	}
	if len(w1.Recent) != 3 {
		t.Fatalf("check1 recent count = %d, want 3", len(w1.Recent))
	}
}
