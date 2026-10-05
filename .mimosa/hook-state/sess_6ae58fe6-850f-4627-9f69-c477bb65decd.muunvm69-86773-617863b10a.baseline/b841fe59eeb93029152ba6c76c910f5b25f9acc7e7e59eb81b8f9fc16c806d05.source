package monitoring

import (
	"context"
	"testing"
	"time"

	"github.com/wait/wait/database/models"
)

func TestPruneResultsKeepsNewestSamplesPerCheck(t *testing.T) {
	db := setupMonitoringTestDB(t)
	check := testCheck()
	if err := CreateCheck(&check); err != nil {
		t.Fatal(err)
	}
	records := make([]models.SyntheticResult, resultRetentionPerCheck+507)
	now := time.Now()
	for i := range records {
		records[i] = models.SyntheticResult{CheckID: check.Id, CheckedAt: models.FromTime(now.Add(time.Duration(i) * time.Second))}
	}
	if err := db.CreateInBatches(records, 100).Error; err != nil {
		t.Fatal(err)
	}
	if err := PruneResults(context.Background()); err != nil {
		t.Fatal(err)
	}
	var count int64
	db.Model(&models.SyntheticResult{}).Where("check_id = ?", check.Id).Count(&count)
	if count != int64(resultRetentionPerCheck) {
		t.Fatalf("retained %d", count)
	}
	var oldest models.SyntheticResult
	db.Where("check_id = ?", check.Id).Order("checked_at ASC").First(&oldest)
	if oldest.CheckedAt.ToTime().Before(now.Add(506 * time.Second)) {
		t.Fatal("kept old samples")
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := PruneResults(ctx); err == nil {
		t.Fatal("ignored cancellation")
	}
}
