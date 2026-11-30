package auditlog

import (
	"fmt"
	"testing"
	"time"

	"github.com/wait/wait/database/models"
	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
)

// review-2026-11-30 N13 + P1-8: verify logs.time index creation, batched delete
// across multiple 500-row chunks (without silent GORM .Limit() drop), and
// non-app timezone cutoff accuracy.
func TestRemoveOldLogsBatchedWithIndexAndNonUTCTimezone(t *testing.T) {
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{})
	if err != nil {
		t.Fatal(err)
	}
	if err := db.AutoMigrate(&models.Log{}); err != nil {
		t.Fatal(err)
	}

	_, appOff := time.Now().In(models.GetAppLocation()).Zone()
	altOff := appOff + 5*3600
	if altOff > 12*3600 {
		altOff = appOff - 5*3600
	}
	altLoc := time.FixedZone("AltAuditTZ", altOff)

	cutoff := time.Now().Truncate(time.Second).Add(-30 * 24 * time.Hour)
	oldBatch := make([]models.Log, 0, 620)
	for i := 0; i < 620; i++ {
		oldBatch = append(oldBatch, models.Log{
			IP:      "127.0.0.1",
			UUID:    "u1",
			Message: fmt.Sprintf("old-%d", i),
			MsgType: "info",
			Time:    models.FromTime(cutoff.Add(-time.Duration(i+1) * time.Minute)),
		})
	}
	if err := db.CreateInBatches(&oldBatch, 100).Error; err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 5; i++ {
		if err := db.Create(&models.Log{
			IP:      "127.0.0.1",
			UUID:    "u1",
			Message: fmt.Sprintf("keep-%d", i),
			MsgType: "info",
			Time:    models.FromTime(cutoff.Add(time.Duration(i+1) * time.Minute)),
		}).Error; err != nil {
			t.Fatal(err)
		}
	}

	removeOldLogsInDB(db, cutoff.In(altLoc))

	// Verify idx_logs_time exists in SQLite metadata.
	var indexCount int64
	if err := db.Raw(`SELECT COUNT(*) FROM sqlite_master WHERE type = 'index' AND tbl_name = 'logs' AND name = 'idx_logs_time'`).Scan(&indexCount).Error; err != nil {
		t.Fatal(err)
	}
	if indexCount != 1 {
		t.Fatalf("expected idx_logs_time index to exist, got count=%d", indexCount)
	}

	var remaining int64
	if err := db.Model(&models.Log{}).Count(&remaining).Error; err != nil {
		t.Fatal(err)
	}
	if remaining != 5 {
		t.Fatalf("expected 5 recent logs to remain after batched delete, got %d", remaining)
	}
}
