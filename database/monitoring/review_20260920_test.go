package monitoring

import (
	"testing"
	"time"

	"github.com/wait/wait/database/models"
)

func TestReviewCreateDisabledCheck(t *testing.T) {
	db := setupMonitoringTestDB(t)
	check := testCheck()
	check.Enabled = false
	if err := CreateCheck(&check); err != nil {
		t.Fatal(err)
	}
	var got models.SyntheticCheck
	if err := db.First(&got, check.Id).Error; err != nil {
		t.Fatal(err)
	}
	if got.Enabled {
		t.Error("explicit enabled=false persisted as true")
	}
}
func TestReviewCreateDisabledMaintenance(t *testing.T) {
	db := setupMonitoringTestDB(t)
	w := models.MaintenanceWindow{Name: "disabled window", StartsAt: models.FromTime(time.Now().Add(-time.Hour)), EndsAt: models.FromTime(time.Now().Add(time.Hour)), Enabled: false}
	if err := CreateMaintenanceWindow(&w); err != nil {
		t.Fatal(err)
	}
	var got models.MaintenanceWindow
	if err := db.First(&got, w.Id).Error; err != nil {
		t.Fatal(err)
	}
	if got.Enabled {
		t.Error("disabled global maintenance window was enabled and will suppress alerts")
	}
}
func TestReviewCreateDisabledRelay(t *testing.T) {
	db := setupMonitoringTestDB(t)
	relay := models.OpenAIRelay{Name: "disabled relay", BaseURL: "https://example.com", APIKeyCiphertext: "fake", Enabled: false}
	check := testCheck()
	check.Enabled = false
	check.Type = "openai"
	check.Model = "fixture-model"
	if err := CreateOpenAIRelay(&relay, []models.SyntheticCheck{check}); err != nil {
		t.Fatal(err)
	}
	var got models.OpenAIRelay
	db.First(&got, relay.Id)
	var gotCheck models.SyntheticCheck
	db.Where("open_ai_relay_id = ?", relay.Id).First(&gotCheck)
	if got.Enabled || gotCheck.Enabled {
		t.Errorf("enabled=false ignored: relay=%v check=%v", got.Enabled, gotCheck.Enabled)
	}
}
func TestReviewRetentionQueryPlan(t *testing.T) {
	db := setupMonitoringTestDB(t)
	// Match the additional production index created by dbcore.initializeDatabase.
	if err := db.Exec("CREATE INDEX IF NOT EXISTS idx_synthetic_results_check_time ON synthetic_results (check_id, checked_at)").Error; err != nil {
		t.Fatal(err)
	}
	var rows []struct{ Detail string }
	if err := db.Raw(`EXPLAIN QUERY PLAN DELETE FROM synthetic_results WHERE check_id = 1 AND id NOT IN (SELECT id FROM synthetic_results WHERE check_id = 1 ORDER BY checked_at DESC, id DESC LIMIT 10080)`).Scan(&rows).Error; err != nil {
		t.Fatal(err)
	}
	for _, row := range rows {
		t.Log(row.Detail)
	}
}
