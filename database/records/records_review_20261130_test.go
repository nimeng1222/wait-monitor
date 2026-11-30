package records

import (
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/wait/wait/database/dbcore"
	"github.com/wait/wait/database/models"
	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
)

func alternateTimezone() *time.Location {
	_, appOff := time.Now().In(models.GetAppLocation()).Zone()
	altOff := appOff + 5*3600
	if altOff > 12*3600 {
		altOff = appOff - 5*3600
	}
	return time.FixedZone("AltReviewTZ", altOff)
}

// review-2026-11-30 P1-8: verify SQLite queries against LocalTime columns
// return exact matches when callers pass timestamps in a different timezone.
func TestLocalTimeQueryAccuracyNonUTC(t *testing.T) {
	db := dbcore.GetDBInstance()
	clientID := "review-p18-tz-" + uuid.NewString()
	t.Cleanup(func() {
		_ = db.Where("client = ?", clientID).Delete(&models.Record{}).Error
		_ = db.Table("records_long_term").Where("client = ?", clientID).Delete(&models.Record{}).Error
		_ = db.Where("client = ?", clientID).Delete(&models.GPURecord{}).Error
		_ = db.Table("gpu_records_long_term").Where("client = ?", clientID).Delete(&models.GPURecord{}).Error
	})

	altLoc := alternateTimezone()
	base := time.Now().Truncate(time.Second).Add(-30 * time.Minute)
	tBefore := base.Add(-10 * time.Minute)
	tInside := base
	tAfter := base.Add(10 * time.Minute)

	for _, ts := range []time.Time{tBefore, tInside, tAfter} {
		if err := db.Create(&models.Record{Client: clientID, Time: models.FromTime(ts), Cpu: 42}).Error; err != nil {
			t.Fatalf("insert record: %v", err)
		}
		if err := db.Create(&models.GPURecord{Client: clientID, DeviceID: "gpu0", DeviceIndex: 0, DeviceName: "GPU", Time: models.FromTime(ts), Utilization: 55}).Error; err != nil {
			t.Fatalf("insert gpu record: %v", err)
		}
	}

	startAlt := base.Add(-1 * time.Minute).In(altLoc)
	endAlt := base.Add(1 * time.Minute).In(altLoc)

	recs, err := GetRecordsByClientAndTime(clientID, startAlt, endAlt)
	if err != nil {
		t.Fatalf("GetRecordsByClientAndTime: %v", err)
	}
	if len(recs) != 1 || !recs[0].Time.ToTime().Equal(tInside) {
		t.Fatalf("GetRecordsByClientAndTime non-UTC mismatch: got %d records (%v), want 1 at %v", len(recs), recs, tInside)
	}

	gpuRecs, err := GetGPURecordsByClientAndTime(clientID, startAlt, endAlt)
	if err != nil {
		t.Fatalf("GetGPURecordsByClientAndTime: %v", err)
	}
	if len(gpuRecs) != 1 || !gpuRecs[0].Time.ToTime().Equal(tInside) {
		t.Fatalf("GetGPURecordsByClientAndTime non-UTC mismatch: got %d records, want 1 at %v", len(gpuRecs), tInside)
	}

	first, found, err := getFirstRecordAtOrAfterDB(db, clientID, startAlt, endAlt)
	if err != nil || !found || !first.Time.ToTime().Equal(tInside) {
		t.Fatalf("getFirstRecordAtOrAfterDB non-UTC mismatch: found=%v rec=%v err=%v", found, first.Time, err)
	}

	var streamed []models.Record
	if err := GetLoadRecordsCombinedStream(db, clientID, startAlt, endAlt, 100, func(batch []models.Record) error {
		streamed = append(streamed, batch...)
		return nil
	}); err != nil {
		t.Fatalf("GetLoadRecordsCombinedStream: %v", err)
	}
	if len(streamed) != 1 || !streamed[0].Time.ToTime().Equal(tInside) {
		t.Fatalf("GetLoadRecordsCombinedStream non-UTC mismatch: got %d records", len(streamed))
	}

	// deleteByTimeInBatches using an isolated in-memory DB with altLoc cutoff
	memDB, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{})
	if err != nil {
		t.Fatal(err)
	}
	if err := memDB.AutoMigrate(&models.Record{}); err != nil {
		t.Fatal(err)
	}
	for _, ts := range []time.Time{tBefore, tInside, tAfter} {
		if err := memDB.Create(&models.Record{Client: clientID, Time: models.FromTime(ts)}).Error; err != nil {
			t.Fatal(err)
		}
	}
	if err := deleteByTimeInBatches(memDB, "records", "", &models.Record{}, startAlt); err != nil {
		t.Fatalf("deleteByTimeInBatches: %v", err)
	}
	var remaining []models.Record
	if err := memDB.Order("time ASC").Find(&remaining).Error; err != nil {
		t.Fatal(err)
	}
	if len(remaining) != 2 || !remaining[0].Time.ToTime().Equal(tInside) {
		t.Fatalf("deleteByTimeInBatches non-UTC mismatch: expected 2 remaining starting at %v, got %d", tInside, len(remaining))
	}
}

// review-2026-11-30 P1-8: verify migrateOldRecords and migrateGPURecords keyset
// pagination do NOT double-count boundary rows whose stored LocalTime has trailing
// fractional zeros (e.g. ".0000000").
func TestMigrateRecordsKeysetPaginationDoesNotDoubleCountBoundaryRow(t *testing.T) {
	prevPageSize := recordCompactionReadPageSize
	recordCompactionReadPageSize = 2
	t.Cleanup(func() { recordCompactionReadPageSize = prevPageSize })

	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{})
	if err != nil {
		t.Fatal(err)
	}
	if err := db.AutoMigrate(&models.Record{}, &models.GPURecord{}); err != nil {
		t.Fatal(err)
	}
	if err := db.Table("records_long_term").AutoMigrate(&models.Record{}); err != nil {
		t.Fatal(err)
	}
	if err := db.Table("gpu_records_long_term").AutoMigrate(&models.GPURecord{}); err != nil {
		t.Fatal(err)
	}
	if err := db.Exec("CREATE UNIQUE INDEX IF NOT EXISTS idx_records_lt_ct ON records_long_term (client, time)").Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Exec("CREATE UNIQUE INDEX IF NOT EXISTS idx_gpu_lt_ct ON gpu_records_long_term (client, device_id, device_index, device_name, time)").Error; err != nil {
		t.Fatal(err)
	}

	// Place all 4 samples inside one 15-minute slot 6 hours ago with exact
	// whole-second timestamps so LocalTime serializes trailing ".0000000".
	slot := time.Now().Add(-6 * time.Hour).Truncate(15 * time.Minute)
	values := []float32{10, 10, 100, 100}
	for i, v := range values {
		ts := slot.Add(time.Duration(i) * time.Second)
		if err := db.Create(&models.Record{
			Client: "node-boundary",
			Time:   models.FromTime(ts),
			Cpu:    v,
		}).Error; err != nil {
			t.Fatal(err)
		}
		if err := db.Create(&models.GPURecord{
			Client:      "node-boundary",
			DeviceID:    "gpu-0",
			DeviceIndex: 0,
			DeviceName:  "RTX",
			Time:        models.FromTime(ts),
			Utilization: v,
		}).Error; err != nil {
			t.Fatal(err)
		}
	}

	if err := migrateOldRecords(db); err != nil {
		t.Fatalf("migrateOldRecords: %v", err)
	}
	if err := migrateGPURecords(db); err != nil {
		t.Fatalf("migrateGPURecords: %v", err)
	}

	// For [10, 10, 100, 100], P70 index = 3*0.7 = 2.1 -> 100.
	// If page boundary row (index 1, value 10) were double-counted -> [10,10,10,100,100],
	// P70 index = 4*0.7 = 2.8 -> 82.
	var ltRec models.Record
	if err := db.Table("records_long_term").Where("client = ?", "node-boundary").First(&ltRec).Error; err != nil {
		t.Fatalf("query records_long_term: %v", err)
	}
	if ltRec.Cpu != 100 {
		t.Fatalf("migrateOldRecords double-counted boundary row: P70 Cpu=%v, want 100", ltRec.Cpu)
	}

	var ltGPU models.GPURecord
	if err := db.Table("gpu_records_long_term").Where("client = ?", "node-boundary").First(&ltGPU).Error; err != nil {
		t.Fatalf("query gpu_records_long_term: %v", err)
	}
	if ltGPU.Utilization != 100 {
		t.Fatalf("migrateGPURecords double-counted boundary row: P70 Utilization=%v, want 100", ltGPU.Utilization)
	}
}

// review-2026-11-30: verify GetRecordsByClientAndTime and GetGPURecordsByClientAndTime
// enforce maxClientHistoryRowsPerTier and return the latest rows in ascending order.
func TestClientHistoryQueriesEnforceRowBound(t *testing.T) {
	prevLimit := maxClientHistoryRowsPerTier
	maxClientHistoryRowsPerTier = 5
	t.Cleanup(func() { maxClientHistoryRowsPerTier = prevLimit })

	db := dbcore.GetDBInstance()
	clientID := "review-bound-" + uuid.NewString()
	t.Cleanup(func() {
		_ = db.Where("client = ?", clientID).Delete(&models.Record{}).Error
		_ = db.Where("client = ?", clientID).Delete(&models.GPURecord{}).Error
	})

	base := time.Now().Truncate(time.Second).Add(-20 * time.Minute)
	for i := 0; i < 12; i++ {
		ts := base.Add(time.Duration(i) * time.Minute)
		if err := db.Create(&models.Record{Client: clientID, Time: models.FromTime(ts), Cpu: float32(i)}).Error; err != nil {
			t.Fatal(err)
		}
		if err := db.Create(&models.GPURecord{Client: clientID, DeviceID: "gpu0", DeviceIndex: 0, DeviceName: "GPU", Time: models.FromTime(ts), Utilization: float32(i)}).Error; err != nil {
			t.Fatal(err)
		}
	}

	recs, err := GetRecordsByClientAndTime(clientID, base.Add(-time.Minute), base.Add(15*time.Minute))
	if err != nil {
		t.Fatalf("GetRecordsByClientAndTime: %v", err)
	}
	if len(recs) != 5 {
		t.Fatalf("expected bounded 5 records, got %d", len(recs))
	}
	if recs[0].Cpu != 7 || recs[4].Cpu != 11 {
		t.Fatalf("expected latest 5 records in ascending order (7..11), got %v..%v", recs[0].Cpu, recs[4].Cpu)
	}

	gpuRecs, err := GetGPURecordsByClientAndTime(clientID, base.Add(-time.Minute), base.Add(15*time.Minute))
	if err != nil {
		t.Fatalf("GetGPURecordsByClientAndTime: %v", err)
	}
	if len(gpuRecs) != 5 {
		t.Fatalf("expected bounded 5 GPU records, got %d", len(gpuRecs))
	}
	if gpuRecs[0].Utilization != 7 || gpuRecs[4].Utilization != 11 {
		t.Fatalf("expected latest 5 GPU records in ascending order (7..11), got %v..%v", gpuRecs[0].Utilization, gpuRecs[4].Utilization)
	}
}
