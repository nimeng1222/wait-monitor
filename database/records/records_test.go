package records

import (
	"encoding/csv"
	"fmt"
	"os"
	"strconv"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"gorm.io/driver/sqlite"
	"gorm.io/gorm"

	"github.com/wait/wait/database/models"
)

var testClientUUID = "7901508c-304f-49aa-b84f-957c33ae6f8a"

var _ = func() bool {
	// 确保 Test 环境中使用 sqlite 内存数据库
	return true
}()

// TestCompactRecord tests the database compaction logic by inserting 4h30m of data (one record per minute),
// then running migrateOldRecords and verifying the aggregation and cleanup.
func TestCompactRecord(t *testing.T) {
	const totalMinutes = 12*60 + 30
	now := time.Now()
	compressThreshold := now.Add(-4 * time.Hour)
	deleteThreshold := now.Add(-5 * time.Hour)

	// 使用 sqlite 内存数据库并迁移表结构
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{})
	assert.NoError(t, err)
	assert.NoError(t, db.AutoMigrate(&models.Record{}))
	assert.NoError(t, db.Table("records_long_term").AutoMigrate(&models.Record{}))
	assert.NoError(t, db.Exec("CREATE UNIQUE INDEX IF NOT EXISTS idx_records_lt_client_time ON records_long_term (client, time)").Error)

	expectedGroups := make(map[time.Time]struct{})
	expectedRemain := 0

	// 插入数据
	for i := 0; i < totalMinutes; i++ {
		recTime := now.Add(-time.Duration(i) * time.Minute)
		rec := models.Record{Client: testClientUUID, Time: models.FromTime(recTime), Cpu: float32(i), Gpu: float32(i), Load: float32(i), Temp: float32(i), Ram: int64(i)}
		err := db.Create(&rec).Error
		assert.NoError(t, err)

		if recTime.Before(compressThreshold) {
			slot := recTime.Truncate(15 * time.Minute)
			expectedGroups[slot] = struct{}{}
		}
		if !recTime.Before(deleteThreshold) {
			expectedRemain++
		}
	}

	// 导出原始数据到 CSV
	os.MkdirAll("../../data", 0755)
	var origRecs []models.Record
	db.Order("time desc").Find(&origRecs)
	fOrig, err := os.Create("../../data/original.csv")
	assert.NoError(t, err)
	defer fOrig.Close()
	wOrig := csv.NewWriter(fOrig)
	defer wOrig.Flush()
	wOrig.Write([]string{"Client", "Time", "Cpu", "Gpu", "Load", "Temp", "Ram"})
	for _, r := range origRecs {
		wOrig.Write([]string{
			r.Client,
			r.Time.ToTime().Format(time.RFC3339),
			strconv.FormatFloat(float64(r.Cpu), 'f', -1, 32),
			strconv.FormatFloat(float64(r.Gpu), 'f', -1, 32),
			strconv.FormatFloat(float64(r.Load), 'f', -1, 32),
			strconv.FormatFloat(float64(r.Temp), 'f', -1, 32),
			strconv.FormatInt(r.Ram, 10),
		})
	}

	// 运行压缩（迁移）逻辑
	err = migrateOldRecords(db)
	assert.NoError(t, err)

	// 验证 long-term 表中的聚合记录数
	var longCount int64
	assert.NoError(t, db.Table("records_long_term").Count(&longCount).Error)
	assert.InDelta(t, int64(len(expectedGroups)), longCount, 1)

	// 验证原始表中剩余记录数
	var remainCount int64
	assert.NoError(t, db.Table("records").Count(&remainCount).Error)
	assert.InDelta(t, int64(expectedRemain), remainCount, 1)

	// 导出压缩后的数据到 CSV
	var compRecs []models.Record
	db.Table("records_long_term").Order("time desc").Find(&compRecs)
	fComp, err := os.Create("../../data/compressed.csv")
	assert.NoError(t, err)
	defer fComp.Close()
	wComp := csv.NewWriter(fComp)
	defer wComp.Flush()
	wComp.Write([]string{"Client", "Time", "Cpu", "Gpu", "Load", "Temp", "Ram"})
	for _, r := range compRecs {
		wComp.Write([]string{
			r.Client,
			r.Time.ToTime().Format(time.RFC3339),
			strconv.FormatFloat(float64(r.Cpu), 'f', -1, 32),
			strconv.FormatFloat(float64(r.Gpu), 'f', -1, 32),
			strconv.FormatFloat(float64(r.Load), 'f', -1, 32),
			strconv.FormatFloat(float64(r.Temp), 'f', -1, 32),
			strconv.FormatInt(r.Ram, 10),
		})
	}

	db.Table("records").Order("time desc").Find(&compRecs)
	fComp, err = os.Create("../../data/compressed_records.csv")
	assert.NoError(t, err)
	defer fComp.Close()
	wComp = csv.NewWriter(fComp)
	defer wComp.Flush()
	wComp.Write([]string{"Client", "Time", "Cpu", "Gpu", "Load", "Temp", "Ram"})
	for _, r := range compRecs {
		wComp.Write([]string{
			r.Client,
			r.Time.ToTime().Format(time.RFC3339),
			strconv.FormatFloat(float64(r.Cpu), 'f', -1, 32),
			strconv.FormatFloat(float64(r.Gpu), 'f', -1, 32),
			strconv.FormatFloat(float64(r.Load), 'f', -1, 32),
			strconv.FormatFloat(float64(r.Temp), 'f', -1, 32),
			strconv.FormatInt(r.Ram, 10),
		})
	}
}

func TestMigrateOldRecordsDoesNotDeadlockWithSingleSQLiteConnection(t *testing.T) {
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{})
	assert.NoError(t, err)
	sqlDB, err := db.DB()
	assert.NoError(t, err)
	sqlDB.SetMaxOpenConns(1)
	sqlDB.SetMaxIdleConns(1)

	assert.NoError(t, db.AutoMigrate(&models.Record{}))
	assert.NoError(t, db.Table("records_long_term").AutoMigrate(&models.Record{}))
	assert.NoError(t, db.Exec("CREATE UNIQUE INDEX IF NOT EXISTS idx_records_lt_client_time ON records_long_term (client, time)").Error)

	rec := models.Record{
		Client: testClientUUID,
		Time:   models.FromTime(time.Now().Add(-6 * time.Hour)),
		Cpu:    42,
	}
	assert.NoError(t, db.Create(&rec).Error)

	done := make(chan error, 1)
	go func() {
		done <- migrateOldRecords(db)
	}()

	select {
	case err := <-done:
		assert.NoError(t, err)
	case <-time.After(2 * time.Second):
		t.Fatal("migrateOldRecords deadlocked with a single SQLite connection")
	}
}

// TestMigrateOldRecordsBatchFlushDoesNotDeadlockWithSingleSQLiteConnection verifies
// that when the compacted batch reaches recordCompactionWriteBatchSize entries, the
// DB write does not deadlock with the open rows cursor on a single SQLite connection.
// We simulate this by inserting enough records to produce more than one batch worth
// of groups (each group produces one compacted record).
func TestMigrateOldRecordsBatchFlushDoesNotDeadlockWithSingleSQLiteConnection(t *testing.T) {
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{})
	assert.NoError(t, err)
	sqlDB, err := db.DB()
	assert.NoError(t, err)
	sqlDB.SetMaxOpenConns(1)
	sqlDB.SetMaxIdleConns(1)

	assert.NoError(t, db.AutoMigrate(&models.Record{}))
	assert.NoError(t, db.Table("records_long_term").AutoMigrate(&models.Record{}))
	assert.NoError(t, db.Exec("CREATE UNIQUE INDEX IF NOT EXISTS idx_records_lt_client_time ON records_long_term (client, time)").Error)

	// Insert enough records to produce > recordCompactionWriteBatchSize groups.
	// Each unique (client, 15min-slot) pair = one group = one compacted record.
	// We use distinct clients to guarantee distinct groups.
	now := time.Now()
	for i := 0; i < recordCompactionWriteBatchSize+5; i++ {
		rec := models.Record{
			Client: "client-" + strconv.Itoa(i),
			Time:   models.FromTime(now.Add(-6 * time.Hour).Add(time.Duration(i) * time.Minute)),
			Cpu:    float32(i),
		}
		assert.NoError(t, db.Create(&rec).Error)
	}

	done := make(chan error, 1)
	go func() {
		done <- migrateOldRecords(db)
	}()

	select {
	case err := <-done:
		assert.NoError(t, err)
	case <-time.After(2 * time.Second):
		t.Fatal("migrateOldRecords batch flush deadlocked with a single SQLite connection")
	}
}

// TestMigrateGPURecordsBatchFlushDoesNotDeadlockWithSingleSQLiteConnection verifies
// that GPU record compaction does not deadlock on a single SQLite connection when
// the batch reaches write threshold.
func TestMigrateGPURecordsBatchFlushDoesNotDeadlockWithSingleSQLiteConnection(t *testing.T) {
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{})
	assert.NoError(t, err)
	sqlDB, err := db.DB()
	assert.NoError(t, err)
	sqlDB.SetMaxOpenConns(1)
	sqlDB.SetMaxIdleConns(1)

	assert.NoError(t, db.AutoMigrate(&models.GPURecord{}))
	assert.NoError(t, db.Table("gpu_records_long_term").AutoMigrate(&models.GPURecord{}))
	assert.NoError(t, db.Exec("CREATE UNIQUE INDEX IF NOT EXISTS idx_gpu_lt_client_identity_time ON gpu_records_long_term (client, device_id, device_index, device_name, time)").Error)

	now := time.Now()
	for i := 0; i < recordCompactionWriteBatchSize+5; i++ {
		rec := models.GPURecord{
			Client:      "gpu-client-" + strconv.Itoa(i),
			DeviceIndex: 0,
			DeviceName:  "GPU-" + strconv.Itoa(i),
			Time:        models.FromTime(now.Add(-6 * time.Hour)),
			Utilization: float32(i),
		}
		assert.NoError(t, db.Create(&rec).Error)
	}

	done := make(chan error, 1)
	go func() {
		done <- migrateGPURecords(db)
	}()

	select {
	case err := <-done:
		assert.NoError(t, err)
	case <-time.After(2 * time.Second):
		t.Fatal("migrateGPURecords batch flush deadlocked with a single SQLite connection")
	}
}

// TestMigrateGPURecordsKeysetPaginatesByDeviceName verifies that when GPU records
// exceed one page and pagination depends on (client, device_index, device_name), all
// records are correctly migrated across pages. This specifically tests the keyset
// WHERE clause ordering for the device_name field.
func TestMigrateGPURecordsKeysetPaginatesByDeviceName(t *testing.T) {
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{})
	assert.NoError(t, err)
	sqlDB, err := db.DB()
	assert.NoError(t, err)
	sqlDB.SetMaxOpenConns(1)
	sqlDB.SetMaxIdleConns(1)

	assert.NoError(t, db.AutoMigrate(&models.GPURecord{}))
	assert.NoError(t, db.Table("gpu_records_long_term").AutoMigrate(&models.GPURecord{}))
	assert.NoError(t, db.Exec("CREATE UNIQUE INDEX IF NOT EXISTS idx_gpu_lt_client_identity_time ON gpu_records_long_term (client, device_id, device_index, device_name, time)").Error)

	// All records share the same client + device_index; only device_name varies.
	// This forces pagination to advance via the "device_name > ?" keyset condition.
	base := time.Now().Add(-6 * time.Hour).Truncate(15 * time.Minute)
	total := recordCompactionReadPageSize + 10

	recs := make([]models.GPURecord, 0, total)
	for i := 0; i < total; i++ {
		recs = append(recs, models.GPURecord{
			Client:      "same-client",
			DeviceIndex: 0,
			DeviceName:  fmt.Sprintf("GPU-%05d", i),
			Time:        models.FromTime(base),
			Utilization: float32(i % 100),
		})
	}
	// Use CreateInBatches to avoid SQLite "too many SQL variables" error.
	assert.NoError(t, db.CreateInBatches(&recs, 100).Error)

	done := make(chan error, 1)
	go func() {
		done <- migrateGPURecords(db)
	}()

	select {
	case err := <-done:
		assert.NoError(t, err)
	case <-time.After(5 * time.Second):
		t.Fatal("migrateGPURecords keyset pagination deadlocked or timed out")
	}

	// All 4106 records have distinct device names, so they produce 4106 distinct groups
	// (client, device_index, device_name, slot). All should be migrated to long_term.
	var count int64
	assert.NoError(t, db.Table("gpu_records_long_term").Count(&count).Error)
	assert.Equal(t, int64(total), count, "expected all records migrated to long_term")

	// gpu_records should be empty after deletion (all were before deleteBefore)
	var remain int64
	assert.NoError(t, db.Table("gpu_records").Count(&remain).Error)
	assert.Equal(t, int64(0), remain)
}

// TestMigrateOldRecordsCrossBoundary tests that a 15-minute group is not split
// across client boundaries. All records are anchored at now-6h, which is strictly
// before deleteBefore=now-5h, so they are migrated but not deleted. The -3h record
// stays in the original table. Key assertions:
//   - Exactly 2 long-term groups (one per client, per slot) — no cross-client splitting
//   - All 5 old records are migrated to long_term (not deleted from original table)
func TestMigrateOldRecordsCrossBoundary(t *testing.T) {
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{})
	assert.NoError(t, err)
	assert.NoError(t, db.AutoMigrate(&models.Record{}))
	assert.NoError(t, db.Table("records_long_term").AutoMigrate(&models.Record{}))
	assert.NoError(t, db.Exec("CREATE UNIQUE INDEX IF NOT EXISTS idx_records_lt_client_time ON records_long_term (client, time)").Error)

	now := time.Now()
	// Anchor at now-6h: slot = 06:00. All old records at slot.Add(1..13) are in
	// [now-5h59m, now-5h47m], which is strictly before deleteBefore=now-5h,
	// so they will be migrated but not deleted. This avoids the edge case where
	// slot.Add(N) lands exactly on or after now-5h.
	slot := now.Add(-6 * time.Hour).Truncate(15 * time.Minute)

	clientA := "client-cross-A"
	clientB := "client-cross-B"

	recs := []models.Record{
		// Old records: all strictly before deleteBefore=now-5h → migrated, not deleted
		{Client: clientA, Time: models.FromTime(slot.Add(1 * time.Minute)), Cpu: 10}, // now-5h59m
		{Client: clientA, Time: models.FromTime(slot.Add(5 * time.Minute)), Cpu: 20}, // now-5h55m
		{Client: clientA, Time: models.FromTime(slot.Add(9 * time.Minute)), Cpu: 30}, // now-5h51m
		{Client: clientB, Time: models.FromTime(slot.Add(3 * time.Minute)), Cpu: 15}, // now-5h57m
		{Client: clientB, Time: models.FromTime(slot.Add(7 * time.Minute)), Cpu: 25}, // now-5h53m
		// Recent record: NOT migrated (time > now-4h), NOT deleted (time > now-5h)
		{Client: clientA, Time: models.FromTime(now.Add(-3 * time.Hour)), Cpu: 99},
	}
	for _, r := range recs {
		assert.NoError(t, db.Create(&r).Error)
	}

	assert.NoError(t, migrateOldRecords(db))

	// Verify long-term: exactly 2 groups (one per client, per slot)
	// Key invariant: the streaming implementation must NOT split groups by client.
	var longRecs []models.Record
	assert.NoError(t, db.Table("records_long_term").Find(&longRecs).Error)
	assert.Equal(t, 2, len(longRecs), "expected one group per client, not split across clients")

	// Verify each client appears exactly once
	cpuByClient := make(map[string]float32)
	for _, r := range longRecs {
		cpuByClient[r.Client] = r.Cpu
	}
	assert.Contains(t, cpuByClient, clientA, "client A should have a long-term record")
	assert.Contains(t, cpuByClient, clientB, "client B should have a long-term record")
	assert.GreaterOrEqual(t, cpuByClient[clientA], float32(10), "client A CPU in range [10,30]")
	assert.LessOrEqual(t, cpuByClient[clientA], float32(30), "client A CPU in range [10,30]")
	assert.GreaterOrEqual(t, cpuByClient[clientB], float32(15), "client B CPU in range [15,25]")
	assert.LessOrEqual(t, cpuByClient[clientB], float32(25), "client B CPU in range [15,25]")

	// Verify remaining: only the -3h record survives in original table
	// (5 old records were migrated AND deleted; -3h record was neither)
	var remain []models.Record
	assert.NoError(t, db.Table("records").Find(&remain).Error)
	assert.Equal(t, 1, len(remain), "expected only the -3h record to remain in original table")
	assert.Equal(t, "client-cross-A", remain[0].Client)
}

// TestMigrateGPURecordsGroupsByDevice tests that GPU compaction groups by the full
// (client, device_id, device_index, device_name, slot) key and does not mix devices.
func TestMigrateGPURecordsGroupsByDevice(t *testing.T) {
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{})
	assert.NoError(t, err)
	assert.NoError(t, db.AutoMigrate(&models.GPURecord{}))
	assert.NoError(t, db.Table("gpu_records_long_term").AutoMigrate(&models.GPURecord{}))
	assert.NoError(t, db.Exec("CREATE UNIQUE INDEX IF NOT EXISTS idx_gpu_lt_client_identity_time ON gpu_records_long_term (client, device_id, device_index, device_name, time)").Error)

	now := time.Now()
	// All at -5h30m: migratable AND deletable (within deleteBefore=now-5h window)
	slot := now.Add(-5*time.Hour - 30*time.Minute).Truncate(15 * time.Minute)

	recs := []models.GPURecord{
		{Client: "gpu-c1", DeviceIndex: 0, DeviceName: "GPU-A", Time: models.FromTime(slot.Add(1 * time.Minute)), Utilization: 10},
		{Client: "gpu-c1", DeviceIndex: 0, DeviceName: "GPU-A", Time: models.FromTime(slot.Add(5 * time.Minute)), Utilization: 30},
		{Client: "gpu-c1", DeviceIndex: 1, DeviceName: "GPU-B", Time: models.FromTime(slot.Add(1 * time.Minute)), Utilization: 20},
		{Client: "gpu-c1", DeviceIndex: 1, DeviceName: "GPU-B", Time: models.FromTime(slot.Add(4 * time.Minute)), Utilization: 40},
	}
	for _, r := range recs {
		assert.NoError(t, db.Create(&r).Error)
	}

	assert.NoError(t, migrateGPURecords(db))

	var longRecs []models.GPURecord
	assert.NoError(t, db.Table("gpu_records_long_term").Find(&longRecs).Error)
	assert.Equal(t, 2, len(longRecs), "expected one group per device index, not mixed")

	utilByDevice := make(map[int]float32)
	for _, r := range longRecs {
		utilByDevice[r.DeviceIndex] = r.Utilization
	}
	// Device 0: [10,30] → index=0.7 → 10 + 0.7*(30-10) = 24
	if v, ok := utilByDevice[0]; ok {
		assert.Equal(t, float32(24), v)
	}
	// Device 1: [20,40] → index=0.7 → 20 + 0.7*(40-20) = 34
	if v, ok := utilByDevice[1]; ok {
		assert.Equal(t, float32(34), v)
	}
}

func TestMigrateGPURecordsDoesNotMixStableIDsAtSameLegacyIndex(t *testing.T) {
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{})
	assert.NoError(t, err)
	assert.NoError(t, db.AutoMigrate(&models.GPURecord{}))
	assert.NoError(t, db.Table("gpu_records_long_term").AutoMigrate(&models.GPURecord{}))
	assert.NoError(t, db.Exec("CREATE UNIQUE INDEX idx_gpu_lt_identity ON gpu_records_long_term (client, device_id, device_index, device_name, time)").Error)

	slot := time.Now().Add(-6 * time.Hour).Truncate(15 * time.Minute)
	recs := []models.GPURecord{
		{Client: "gpu-stable", DeviceID: "amd:uid:a", DeviceIndex: 0, DeviceName: "Same Model", Time: models.FromTime(slot.Add(time.Minute)), Utilization: 10},
		{Client: "gpu-stable", DeviceID: "nvidia:uuid:b", DeviceIndex: 0, DeviceName: "Same Model", Time: models.FromTime(slot.Add(2 * time.Minute)), Utilization: 90},
	}
	assert.NoError(t, db.Create(&recs).Error)
	assert.NoError(t, migrateGPURecords(db))

	var compacted []models.GPURecord
	assert.NoError(t, db.Table("gpu_records_long_term").Order("device_id").Find(&compacted).Error)
	if assert.Len(t, compacted, 2) {
		assert.Equal(t, "amd:uid:a", compacted[0].DeviceID)
		assert.Equal(t, float32(10), compacted[0].Utilization)
		assert.Equal(t, "nvidia:uuid:b", compacted[1].DeviceID)
		assert.Equal(t, float32(90), compacted[1].Utilization)
	}
}

func TestMergeRecordHistoryIsGloballyAscendingAcrossStorageTiers(t *testing.T) {
	base := time.Now().UTC().Truncate(time.Hour)
	recent := []models.Record{
		{Client: "ordered", Time: models.FromTime(base.Add(-2 * time.Hour)), Cpu: 20},
		{Client: "ordered", Time: models.FromTime(base.Add(-3 * time.Hour)), Cpu: 10},
	}
	longTerm := []models.Record{
		{Client: "ordered", Time: models.FromTime(base.Add(-5 * time.Hour)), Cpu: 2},
		{Client: "ordered", Time: models.FromTime(base.Add(-6 * time.Hour)), Cpu: 1},
	}

	merged := mergeRecordHistory(recent, longTerm)
	if assert.Len(t, merged, 4) {
		assert.Equal(t, []float32{1, 2, 10, 20}, []float32{merged[0].Cpu, merged[1].Cpu, merged[2].Cpu, merged[3].Cpu})
	}
}

func TestMergeGPURecordHistoryUsesTimeThenStableDeviceIdentity(t *testing.T) {
	base := time.Now().UTC().Truncate(time.Hour)
	recent := []models.GPURecord{
		{Client: "ordered-gpu", DeviceID: "nvidia:b", DeviceIndex: 0, DeviceName: "same", Time: models.FromTime(base.Add(-2 * time.Hour))},
		{Client: "ordered-gpu", DeviceID: "amd:a", DeviceIndex: 1, DeviceName: "same", Time: models.FromTime(base.Add(-2 * time.Hour))},
	}
	longTerm := []models.GPURecord{
		{Client: "ordered-gpu", DeviceID: "nvidia:b", DeviceIndex: 0, DeviceName: "same", Time: models.FromTime(base.Add(-6 * time.Hour))},
	}

	merged := mergeGPURecordHistory(recent, longTerm)
	if assert.Len(t, merged, 3) {
		assert.True(t, merged[0].Time.ToTime().Before(merged[1].Time.ToTime()))
		assert.Equal(t, "amd:a", merged[1].DeviceID)
		assert.Equal(t, "nvidia:b", merged[2].DeviceID)
	}
}

func TestGetLoadRecordsCombinedStreamSingleClient(t *testing.T) {
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{})
	assert.NoError(t, err)
	assert.NoError(t, db.AutoMigrate(&models.Record{}))
	assert.NoError(t, db.Table("records_long_term").AutoMigrate(&models.Record{}))

	now := time.Now()
	uuid := "stream-test-client"
	// Insert 100 recent records for one client (within 4 hours)
	for i := 0; i < 100; i++ {
		rec := models.Record{
			Client: uuid,
			Time:   models.FromTime(now.Add(-time.Duration(i) * 10 * time.Minute)),
			Cpu:    float32(i),
		}
		assert.NoError(t, db.Create(&rec).Error)
	}
	// Insert 50 long-term records
	for i := 0; i < 50; i++ {
		rec := models.Record{
			Client: uuid,
			Time:   models.FromTime(now.Add(-time.Duration(i+6) * time.Hour)),
			Cpu:    float32(i + 100),
		}
		assert.NoError(t, db.Table("records_long_term").Create(&rec).Error)
	}

	var collected []models.Record
	err = GetLoadRecordsCombinedStream(db, uuid, now.Add(-24*time.Hour), now, 4000, func(batch []models.Record) error {
		collected = append(collected, batch...)
		return nil
	})
	assert.NoError(t, err)
	// Single client in 4h window: ~16 recent buckets + ~18 long-term records within 24h window
	assert.GreaterOrEqual(t, len(collected), 20, "should collect both recent and long-term records")
}

func TestGetLoadRecordsCombinedStreamMultiClient(t *testing.T) {
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{})
	assert.NoError(t, err)
	assert.NoError(t, db.AutoMigrate(&models.Record{}))
	assert.NoError(t, db.Table("records_long_term").AutoMigrate(&models.Record{}))

	now := time.Now()
	clients := []string{"client-A", "client-B", "client-C"}
	for _, c := range clients {
		for i := 0; i < 20; i++ {
			rec := models.Record{
				Client: c,
				Time:   models.FromTime(now.Add(-time.Duration(i) * 10 * time.Minute)),
				Cpu:    float32(i),
			}
			assert.NoError(t, db.Create(&rec).Error)
		}
		for i := 0; i < 10; i++ {
			rec := models.Record{
				Client: c,
				Time:   models.FromTime(now.Add(-time.Duration(i+6) * time.Hour)),
				Cpu:    float32(i + 100),
			}
			assert.NoError(t, db.Table("records_long_term").Create(&rec).Error)
		}
	}

	var collected []models.Record
	err = getLoadRecordsCombinedStream(db, "", now.Add(-24*time.Hour), now, 4000, func(batch []models.Record) error {
		collected = append(collected, batch...)
		return nil
	})
	assert.NoError(t, err)
	// 3 clients × ~16 recent 15-min buckets = ~48 records (within 4h window)
	assert.GreaterOrEqual(t, len(collected), 30, "should collect records from all clients")
}

func TestGetLoadRecordsCombinedStreamMaxCount(t *testing.T) {
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{})
	assert.NoError(t, err)
	assert.NoError(t, db.AutoMigrate(&models.Record{}))
	assert.NoError(t, db.Table("records_long_term").AutoMigrate(&models.Record{}))

	now := time.Now()
	uuid := "maxcount-test"
	for i := 0; i < 200; i++ {
		rec := models.Record{
			Client: uuid,
			Time:   models.FromTime(now.Add(-time.Duration(i) * 10 * time.Minute)),
			Cpu:    float32(i),
		}
		assert.NoError(t, db.Create(&rec).Error)
	}

	var collected []models.Record
	err = GetLoadRecordsCombinedStream(db, uuid, now.Add(-24*time.Hour), now, 50, func(batch []models.Record) error {
		collected = append(collected, batch...)
		return nil
	})
	assert.NoError(t, err)
	assert.LessOrEqual(t, len(collected), 50, "maxCount should strictly limit output")
}

func TestHistoryScanLimitIsDerivedAndHardCapped(t *testing.T) {
	assert.Equal(t, defaultHistoryResultLimit*historyScanRowsPerResult, historyScanLimit(0))
	assert.Equal(t, 10*historyScanRowsPerResult, historyScanLimit(10))
	assert.Equal(t, maxHistoryRawRowsPerQuery, historyScanLimit(maxHistoryRawRowsPerQuery))
}
