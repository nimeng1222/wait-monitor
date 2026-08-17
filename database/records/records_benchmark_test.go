package records

import (
	"fmt"
	"testing"
	"time"

	"github.com/wait/wait/database/models"
	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
)

const benchmarkRecordClient = "bench-client"

func openBenchmarkRecordDB(b testing.TB) *gorm.DB {
	b.Helper()

	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{})
	if err != nil {
		b.Fatalf("open benchmark db: %v", err)
	}
	if err := db.AutoMigrate(&models.Record{}, &models.GPURecord{}); err != nil {
		b.Fatalf("migrate benchmark db: %v", err)
	}
	if err := db.Table("records_long_term").AutoMigrate(&models.Record{}); err != nil {
		b.Fatalf("migrate long-term records table: %v", err)
	}
	if err := db.Table("gpu_records_long_term").AutoMigrate(&models.GPURecord{}); err != nil {
		b.Fatalf("migrate long-term gpu table: %v", err)
	}
	if err := db.Exec("CREATE UNIQUE INDEX IF NOT EXISTS idx_records_lt_client_time ON records_long_term (client, time)").Error; err != nil {
		b.Fatalf("create records long-term index: %v", err)
	}
	if err := db.Exec("CREATE UNIQUE INDEX IF NOT EXISTS idx_gpu_records_lt_client_identity_time ON gpu_records_long_term (client, device_id, device_index, device_name, time)").Error; err != nil {
		b.Fatalf("create gpu long-term index: %v", err)
	}

	return db
}

func benchmarkRecord(client string, timestamp time.Time, index int) models.Record {
	return models.Record{
		Client:         client,
		Time:           models.FromTime(timestamp),
		Cpu:            float32(index % 100),
		Gpu:            float32((index * 2) % 100),
		Load:           float32(index%16) / 2,
		Temp:           float32(35 + index%50),
		Ram:            int64(index) * 1024,
		RamTotal:       8 << 30,
		Swap:           int64(index%512) * 1024,
		SwapTotal:      2 << 30,
		Disk:           int64(index) * 4096,
		DiskTotal:      128 << 30,
		NetIn:          int64(index) * 128,
		NetOut:         int64(index) * 256,
		NetTotalUp:     int64(index) * 512,
		NetTotalDown:   int64(index) * 1024,
		Process:        80 + index%40,
		Connections:    20 + index%30,
		ConnectionsUdp: 10 + index%15,
	}
}

func seedBenchmarkRecords(b testing.TB, db *gorm.DB, clients, minutesPerClient int, start time.Time) int {
	b.Helper()

	const batchSize = 512
	batch := make([]models.Record, 0, batchSize)
	total := 0

	flush := func() {
		if len(batch) == 0 {
			return
		}
		if err := db.CreateInBatches(batch, batchSize).Error; err != nil {
			b.Fatalf("seed benchmark records: %v", err)
		}
		batch = batch[:0]
	}

	for clientIndex := 0; clientIndex < clients; clientIndex++ {
		clientID := fmt.Sprintf("%s-%03d", benchmarkRecordClient, clientIndex)
		for minute := 0; minute < minutesPerClient; minute++ {
			batch = append(batch, benchmarkRecord(clientID, start.Add(time.Duration(minute)*time.Minute), total))
			total++
			if len(batch) == cap(batch) {
				flush()
			}
		}
	}
	flush()
	return total
}

func BenchmarkRecordInsertOneByOneSQLite(b *testing.B) {
	db := openBenchmarkRecordDB(b)
	now := time.Now().Add(-time.Hour)

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		rec := benchmarkRecord(benchmarkRecordClient, now.Add(time.Duration(i)*time.Second), i)
		if err := db.Create(&rec).Error; err != nil {
			b.Fatalf("insert record: %v", err)
		}
	}
}

func BenchmarkRecordInsertInBatchesSQLite(b *testing.B) {
	const batchSize = 256
	db := openBenchmarkRecordDB(b)
	now := time.Now().Add(-time.Hour)
	batch := make([]models.Record, batchSize)

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		for j := 0; j < batchSize; j++ {
			batch[j] = benchmarkRecord(benchmarkRecordClient, now.Add(time.Duration(i*batchSize+j)*time.Second), i*batchSize+j)
		}
		if err := db.CreateInBatches(batch, batchSize).Error; err != nil {
			b.Fatalf("insert record batch: %v", err)
		}
	}
}

func BenchmarkFlushRecordCompactionBatchSQLite(b *testing.B) {
	const batchSize = recordCompactionWriteBatchSize
	db := openBenchmarkRecordDB(b)
	now := time.Now().Add(-24 * time.Hour)
	batch := make([]models.Record, batchSize)

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		for j := 0; j < batchSize; j++ {
			batch[j] = benchmarkRecord(benchmarkRecordClient, now.Add(time.Duration(i*batchSize+j)*15*time.Minute), i*batchSize+j)
		}
		if err := flushRecordCompactionBatch(db, batch); err != nil {
			b.Fatalf("flush compaction batch: %v", err)
		}
	}
}

func BenchmarkMigrateOldRecordsSQLite(b *testing.B) {
	const (
		clients          = 10
		minutesPerClient = 12 * 60
	)

	b.ReportAllocs()
	for i := 0; i < b.N; i++ {
		db := openBenchmarkRecordDB(b)
		start := time.Now().Add(-24 * time.Hour)
		total := seedBenchmarkRecords(b, db, clients, minutesPerClient, start)

		b.StartTimer()
		if err := migrateOldRecords(db); err != nil {
			b.Fatalf("migrate old records: %v", err)
		}
		b.StopTimer()

		if i == 0 {
			b.ReportMetric(float64(total), "records/input")
		}
	}
}
