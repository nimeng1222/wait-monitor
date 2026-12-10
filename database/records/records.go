package records

import (
	"context"
	"fmt"
	"log"
	"os"
	"sort"
	"strings"
	"time"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"

	"github.com/wait/wait/cmd/flags"
	"github.com/wait/wait/database/dbcore"
	"github.com/wait/wait/database/models"
)

func RecordOne(rec models.Record) error {
	db := dbcore.GetDBInstance()
	return db.Create(&rec).Error
}

func RecordGPU(rec models.GPURecord) error {
	db := dbcore.GetDBInstance()
	return db.Create(&rec).Error
}

func DeleteAll() error {
	db := dbcore.GetDBInstance()
	if err := db.Exec("DELETE FROM records_long_term").Error; err != nil {
		return err
	}
	if err := db.Exec("DELETE FROM gpu_records_long_term").Error; err != nil {
		return err
	}
	if err := db.Exec("DELETE FROM gpu_records").Error; err != nil {
		return err
	}
	return db.Exec("DELETE FROM records").Error
}

// maxClientHistoryRowsPerTier bounds per-tier reads in GetRecordsByClientAndTime
// and GetGPURecordsByClientAndTime to prevent unbounded OOM reads. review-2026-11-30
var maxClientHistoryRowsPerTier = 50000

// GetGPURecordsByClientAndTime 获取GPU记录数据
func GetGPURecordsByClientAndTime(uuid string, start, end time.Time) ([]models.GPURecord, error) {
	return GetGPURecordsByClientAndTimeWithContext(context.Background(), uuid, start, end, maxClientHistoryRowsPerTier)
}

// GetGPURecordsByClientAndTimeWithContext fetches GPU records using the read-only
// SQLite pool with request context cancellation and explicit per-tier row bounds.
// review-2026-12-10
func GetGPURecordsByClientAndTimeWithContext(ctx context.Context, uuid string, start, end time.Time, maxRows int) ([]models.GPURecord, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	limit := maxRows
	if limit <= 0 || limit > maxClientHistoryRowsPerTier {
		limit = maxClientHistoryRowsPerTier
	}
	db := dbcore.GetReadDB().WithContext(ctx)

	fourHoursAgo := time.Now().Add(-4*time.Hour - time.Minute)
	endParam := models.FromTime(end)

	var recentRecords []models.GPURecord
	recentStart := start
	if end.After(fourHoursAgo) {
		if recentStart.Before(fourHoursAgo) {
			recentStart = fourHoursAgo
		}
		// review-2026-11-30 P1-8: bind LocalTime parameters so SQLite compares matching format/TZ,
		// and bound rows per tier (ORDER BY time DESC + Limit) before merge sorts ascending.
		err := db.Where("client = ? AND time >= ? AND time <= ?", uuid, models.FromTime(recentStart), endParam).
			Order("time DESC, device_id ASC, device_index ASC").Limit(limit).Find(&recentRecords).Error
		if err != nil {
			log.Printf("Error fetching recent GPU records for client %s between %s and %s: %v", uuid, recentStart, end, err)
			return nil, err
		}
	}

	var longTermRecords []models.GPURecord
	err := db.Table("gpu_records_long_term").Where("client = ? AND time >= ? AND time <= ?", uuid, models.FromTime(start), endParam).
		Order("time DESC, device_id ASC, device_index ASC").Limit(limit).Find(&longTermRecords).Error
	if err != nil {
		// review Low：同 GetRecordsByClientAndTime，不再静默返回 partial data。
		log.Printf("Error fetching long-term GPU records for client %s between %s and %s: %v", uuid, start, end, err)
		return nil, err
	}

	return mergeGPURecordHistory(recentRecords, longTermRecords), nil
}

func mergeGPURecordHistory(recentRecords, longTermRecords []models.GPURecord) []models.GPURecord {
	records := make([]models.GPURecord, 0, len(recentRecords)+len(longTermRecords))
	records = append(records, recentRecords...)
	records = append(records, longTermRecords...)
	sort.SliceStable(records, func(i, j int) bool {
		leftTime := records[i].Time.ToTime()
		rightTime := records[j].Time.ToTime()
		if !leftTime.Equal(rightTime) {
			return leftTime.Before(rightTime)
		}
		if records[i].DeviceID != records[j].DeviceID {
			return records[i].DeviceID < records[j].DeviceID
		}
		if records[i].DeviceIndex != records[j].DeviceIndex {
			return records[i].DeviceIndex < records[j].DeviceIndex
		}
		return records[i].DeviceName < records[j].DeviceName
	})
	return records
}

func GetLatestRecord(uuid string) (Record []models.Record, err error) {
	db := dbcore.GetReadDB()
	err = db.Where("client = ?", uuid).Order("time DESC").Limit(1).Find(&Record).Error
	return
}

func GetFirstRecordAtOrAfter(uuid string, start, end time.Time) (models.Record, bool, error) {
	return getFirstRecordAtOrAfterDB(dbcore.GetReadDB(), uuid, start, end)
}

// getFirstRecordAtOrAfterDB 是 GetFirstRecordAtOrAfter 的核心实现，db 显式
// 传入：生产路径走单例，测试可注入内存库播真实数据。review-2026-10-05
func getFirstRecordAtOrAfterDB(db *gorm.DB, uuid string, start, end time.Time) (models.Record, bool, error) {
	var candidates []models.Record

	queryFirst := func(table string) error {
		var record models.Record
		// review-2026-11-30 P1-8: wrap LocalTime bounds for SQLite comparison accuracy.
		query := db.Where("client = ? AND time >= ? AND time <= ?", uuid, models.FromTime(start), models.FromTime(end)).Order("time ASC").Limit(1)
		if table != "" {
			query = query.Table(table)
		}
		result := query.Find(&record)
		if result.Error != nil {
			return result.Error
		}
		if result.RowsAffected > 0 {
			candidates = append(candidates, record)
		}
		return nil
	}

	if err := queryFirst(""); err != nil {
		return models.Record{}, false, err
	}
	if err := queryFirst("records_long_term"); err != nil {
		return models.Record{}, false, err
	}
	if len(candidates) == 0 {
		return models.Record{}, false, nil
	}

	first := candidates[0]
	for _, candidate := range candidates[1:] {
		if candidate.Time.ToTime().Before(first.Time.ToTime()) {
			first = candidate
		}
	}
	return first, true, nil
}

// DeleteRecordBefore 删除所有早于 before 的监控记录（recent + long_term + GPU）。
//
// 历史实现是单事务内 4 张表各一条无 LIMIT 的 DELETE，在保留期数据量大时会
// 形成单事务几十万行的巨型 DELETE，长时间阻塞 WAL 单写者，导致全站读写卡顿
// （review-P0 #2）。现改为分批删除：每张表按 deletionBatchSize 循环 LIMIT 删除，
// 每批一个独立事务（释放写锁），直到没有可删行；任一批失败即返回错误。
//
// 之所以不放在单事务里：单写者 SQLite 下长事务会阻塞 drain 等高频写入，
// 反而引发 SaveClientReportToDB 错过 60s 缓存窗口。分批后每批 < 1s，
// 中间能让出连接给 drain。
const recordDeletionBatchSize = 1000

// resolveTableName 解析 model 对应的物理表名；tableName 非空时直接沿用。
func resolveTableName(db *gorm.DB, tableName string, model interface{}) (string, error) {
	if tableName != "" {
		return tableName, nil
	}
	stmt := &gorm.Statement{DB: db}
	if err := stmt.Parse(model); err != nil {
		return "", fmt.Errorf("resolve table name: %w", err)
	}
	if stmt.Schema == nil || stmt.Schema.Table == "" {
		return "", fmt.Errorf("resolve table name: empty schema for %T", model)
	}
	return stmt.Schema.Table, nil
}

// deleteByTimeInBatches 分批删除 time < before 的行：每批 recordDeletionBatchSize 条、
// 每批一个独立事务（及时释放 WAL 单写锁），直到删空。tableName 非空时覆盖 model 默认表。
// 统一 DeleteRecordBefore 与压缩收尾删除的删法，避免任何一处退化为无 LIMIT 的巨型
// DELETE 长时间独占单写者（review-fix P-H1）。
//
// 这里必须用原生 SQL 而不是 GORM 的 .Limit()。
//
// gorm.io/driver/sqlite 注册的 DeleteClauses 是 {"DELETE","FROM","WHERE","RETURNING"} ——
// 不含 "LIMIT"，所以 tx.Where(...).Limit(n).Delete(...) 里的 LIMIT 会被**静默丢弃**，
// 生成的仍是无界的 DELETE FROM t WHERE time < ?。也就是说上面那段"分批"注释描述的
// 保护，在 SQLite 驱动下从来没有生效过：一次数百万行的 DELETE 会在
// SetMaxOpenConns(1) 下独占唯一连接直到结束，期间所有 agent 上报与看板广播全部阻塞。
// 改用 rowid 子查询显式限量。review-2026-07-26 P0-5
func deleteByTimeInBatches(db *gorm.DB, label, tableName string, model interface{}, before time.Time) error {
	table, err := resolveTableName(db, tableName, model)
	if err != nil {
		return fmt.Errorf("delete %s: %w", label, err)
	}
	// table 只来自内部常量或 GORM schema，不含用户输入；仍用引号包裹避免关键字冲突。
	stmt := fmt.Sprintf(
		`DELETE FROM "%s" WHERE rowid IN (SELECT rowid FROM "%s" WHERE time < ? LIMIT ?)`,
		table, table,
	)

	beforeParam := models.FromTime(before) // review-2026-11-30 P1-8
	for {
		var affected int64
		err := db.Transaction(func(tx *gorm.DB) error {
			r := tx.Exec(stmt, beforeParam, recordDeletionBatchSize)
			affected = r.RowsAffected
			return r.Error
		})
		if err != nil {
			return fmt.Errorf("delete %s (batch): %w", label, err)
		}
		// 未删满一批说明该表已清空。
		if affected < recordDeletionBatchSize {
			return nil
		}
	}
}

func DeleteRecordBefore(before time.Time) error {
	db := dbcore.GetDBInstance()
	if err := deleteByTimeInBatches(db, "records", "", &models.Record{}, before); err != nil {
		return err
	}
	if err := deleteByTimeInBatches(db, "gpu_records", "", &models.GPURecord{}, before); err != nil {
		return err
	}
	if err := deleteByTimeInBatches(db, "records_long_term", "records_long_term", &models.Record{}, before); err != nil {
		return err
	}
	return deleteByTimeInBatches(db, "gpu_records_long_term", "gpu_records_long_term", &models.GPURecord{}, before)
}

func GetRecordsByClientAndTime(uuid string, start, end time.Time) ([]models.Record, error) {
	return GetRecordsByClientAndTimeWithContext(context.Background(), uuid, start, end, maxClientHistoryRowsPerTier)
}

// GetRecordsByClientAndTimeWithContext fetches client records using the read-only
// SQLite pool with request context cancellation and explicit per-tier row bounds.
// review-2026-12-10
func GetRecordsByClientAndTimeWithContext(ctx context.Context, uuid string, start, end time.Time, maxRows int) ([]models.Record, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	limit := maxRows
	if limit <= 0 || limit > maxClientHistoryRowsPerTier {
		limit = maxClientHistoryRowsPerTier
	}
	db := dbcore.GetReadDB().WithContext(ctx)

	fourHoursAgo := time.Now().Add(-4*time.Hour - time.Minute)
	endParam := models.FromTime(end)

	var recentRecords []models.Record
	recentStart := start
	if end.After(fourHoursAgo) {
		if recentStart.Before(fourHoursAgo) {
			recentStart = fourHoursAgo
		}
		// review-2026-11-30 P1-8: bind LocalTime parameters and bound per-tier row reads.
		err := db.Where("client = ? AND time >= ? AND time <= ?", uuid, models.FromTime(recentStart), endParam).
			Order("time DESC").Limit(limit).Find(&recentRecords).Error
		if err != nil {
			log.Printf("Error fetching recent records for client %s between %s and %s: %v", uuid, recentStart, end, err)
			return nil, err
		}
	}

	var long_term []models.Record
	err := db.Table("records_long_term").Where("client = ? AND time >= ? AND time <= ?", uuid, models.FromTime(start), endParam).
		Order("time DESC").Limit(limit).Find(&long_term).Error
	if err != nil {
		// review Low：原实现返回 (recentRecords, nil) 静默吞错，调用方拿到残缺历史
		// 曲线却显示成"正常"，比直接 500 更糟（用户无法判断完整性）。改为返回 error，
		// 与 191 行 recent 失败处理对齐。调用方 handler 已有 error → 500 的处理路径。
		log.Printf("Error fetching long-term records for client %s between %s and %s: %v", uuid, start, end, err)
		return nil, err
	}

	return mergeRecordHistory(recentRecords, long_term), nil
}

func mergeRecordHistory(recentRecords, longTermRecords []models.Record) []models.Record {
	if len(longTermRecords) == 0 {
		records := append([]models.Record(nil), recentRecords...)
		sort.SliceStable(records, func(i, j int) bool {
			return records[i].Time.ToTime().Before(records[j].Time.ToTime())
		})
		return records
	}

	// 查到了long_term，recentRecords按15分钟分组，每组只保留一条（取最新一条）
	grouped := make(map[string]models.Record)
	for _, rec := range recentRecords {
		key := rec.Time.ToTime().Truncate(15 * time.Minute).Format(time.RFC3339)
		if old, ok := grouped[key]; !ok || rec.Time.ToTime().After(old.Time.ToTime()) {
			grouped[key] = rec
		}
	}
	var groupedList []models.Record
	for _, rec := range grouped {
		groupedList = append(groupedList, rec)
	}
	sort.Slice(groupedList, func(i, j int) bool {
		return groupedList[i].Time.ToTime().Before(groupedList[j].Time.ToTime())
	})
	records := make([]models.Record, 0, len(groupedList)+len(longTermRecords))
	records = append(records, groupedList...)
	records = append(records, longTermRecords...)
	// recent 与 long-term 的时间范围可能重叠，不能依赖拼接顺序。
	// review-2026-08-16 P2-28
	sort.SliceStable(records, func(i, j int) bool {
		return records[i].Time.ToTime().Before(records[j].Time.ToTime())
	})
	return records
}

const (
	defaultHistoryResultLimit = 4000
	// Recent records are reduced into 15-minute buckets, so allow a bounded
	// amount of raw input per requested output point while retaining a hard cap.
	historyScanRowsPerResult  = 16
	maxHistoryRawRowsPerQuery = 100000
)

func historyScanLimit(maxCount int) int {
	if maxCount <= 0 {
		maxCount = defaultHistoryResultLimit
	}
	if maxCount >= maxHistoryRawRowsPerQuery/historyScanRowsPerResult {
		return maxHistoryRawRowsPerQuery
	}
	return maxCount * historyScanRowsPerResult
}

func getLoadRecordsCombinedStream(callerDB *gorm.DB, uuid string, start, end time.Time, maxCount int, callback func([]models.Record) error) error {
	return getLoadRecordsCombinedStreamContext(context.Background(), callerDB, uuid, start, end, maxCount, callback)
}

// getLoadRecordsCombinedStreamContext streams records for a client (or all clients)
// within a time range. Both emitted records and raw rows read from SQLite are bounded.
// callerDB allows tests to inject an isolated database.
func getLoadRecordsCombinedStreamContext(ctx context.Context, callerDB *gorm.DB, uuid string, start, end time.Time, maxCount int, callback func([]models.Record) error) error {
	if maxCount <= 0 {
		maxCount = defaultHistoryResultLimit
	}
	if ctx == nil {
		ctx = context.Background()
	}
	db := callerDB
	if db == nil {
		db = dbcore.GetReadDB()
	}
	db = db.WithContext(ctx)
	fourHoursAgo := time.Now().Add(-4*time.Hour - time.Minute)

	// Track total records sent via callback; enforce maxCount ceiling.
	totalSent := 0
	scanRemaining := historyScanLimit(maxCount)

	// Build base query conditions
	var recentStart time.Time
	recentHasData := end.After(fourHoursAgo)
	if recentHasData {
		recentStart = start
		if recentStart.Before(fourHoursAgo) {
			recentStart = fourHoursAgo
		}
	}

	// Explicit column list keeps Scan order stable after AutoMigrate appends
	// temp_status at the end of existing tables. review-2026-09-23 T3A
	const recordSelectColumns = "client, time, cpu, gpu, ram, ram_total, swap, swap_total, load, temp, temp_status, disk, disk_total, net_in, net_out, net_total_up, net_total_down, process, connections, connections_udp"

	// Process recent records with 15-min bucket aggregation via streaming
	if recentHasData && scanRemaining > 0 {
		// review-2026-11-30 P1-8: bind LocalTime values so non-UTC queries match stored format.
		query := db.Table("records").Select(recordSelectColumns).Where("time >= ? AND time <= ?", models.FromTime(recentStart), models.FromTime(end)).Order("time DESC").Limit(scanRemaining)
		if uuid != "" {
			query = query.Where("client = ?", uuid)
		}
		rows, err := query.Rows()
		if err != nil {
			return err
		}
		type bucketKey struct {
			c    string
			slot time.Time
		}
		grouped := make(map[bucketKey]models.Record)
		scanned := 0
		for rows.Next() {
			var rec models.Record
			if err := rows.Scan(
				&rec.Client, &rec.Time, &rec.Cpu, &rec.Gpu,
				&rec.Ram, &rec.RamTotal, &rec.Swap, &rec.SwapTotal,
				&rec.Load, &rec.Temp, &rec.TempStatus, &rec.Disk, &rec.DiskTotal,
				&rec.NetIn, &rec.NetOut, &rec.NetTotalUp, &rec.NetTotalDown,
				&rec.Process, &rec.Connections, &rec.ConnectionsUdp,
			); err != nil {
				_ = rows.Close()
				return err
			}
			scanned++
			k := bucketKey{c: rec.Client, slot: rec.Time.ToTime().Truncate(15 * time.Minute)}
			if old, ok := grouped[k]; !ok || rec.Time.ToTime().After(old.Time.ToTime()) {
				grouped[k] = rec
			}
		}
		if err := rows.Err(); err != nil {
			_ = rows.Close()
			return err
		}
		if err := rows.Close(); err != nil {
			return err
		}
		scanRemaining -= scanned

		batch := make([]models.Record, 0, len(grouped))
		for _, rec := range grouped {
			batch = append(batch, rec)
		}
		sort.Slice(batch, func(i, j int) bool { return batch[i].Time.ToTime().Before(batch[j].Time.ToTime()) })

		// Enforce maxCount: truncate batch if reaching limit
		if totalSent+len(batch) > maxCount {
			if totalSent >= maxCount {
				batch = nil
			} else {
				batch = batch[:maxCount-totalSent]
			}
		}
		if len(batch) > 0 {
			if err := callback(batch); err != nil {
				return err
			}
			totalSent += len(batch)
		}
	}

	// If already at limit, skip long-term records
	if totalSent >= maxCount || scanRemaining <= 0 {
		return nil
	}

	// Stream long-term records directly
	// review-2026-11-30 P1-8: bind LocalTime values so non-UTC queries match stored format.
	query := db.Table("records_long_term").Select(recordSelectColumns).Where("time >= ? AND time <= ?", models.FromTime(start), models.FromTime(end)).Order("time DESC").Limit(scanRemaining)
	if uuid != "" {
		query = query.Where("client = ?", uuid)
	}
	rows, err := query.Rows()
	if err != nil {
		return err
	}
	batch := make([]models.Record, 0, 256)
	for rows.Next() {
		var rec models.Record
		if err := rows.Scan(
			&rec.Client, &rec.Time, &rec.Cpu, &rec.Gpu,
			&rec.Ram, &rec.RamTotal, &rec.Swap, &rec.SwapTotal,
			&rec.Load, &rec.Temp, &rec.TempStatus, &rec.Disk, &rec.DiskTotal,
			&rec.NetIn, &rec.NetOut, &rec.NetTotalUp, &rec.NetTotalDown,
			&rec.Process, &rec.Connections, &rec.ConnectionsUdp,
		); err != nil {
			_ = rows.Close()
			return err
		}
		batch = append(batch, rec)
		if len(batch) >= 256 || totalSent+len(batch) >= maxCount {
			remaining := maxCount - totalSent
			if remaining < len(batch) {
				batch = batch[:remaining]
			}
			if err := callback(batch); err != nil {
				_ = rows.Close()
				return err
			}
			totalSent += len(batch)
			batch = batch[:0]
			if totalSent >= maxCount {
				break
			}
		}
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return err
	}
	if err := rows.Close(); err != nil {
		return err
	}
	if totalSent < maxCount && len(batch) > 0 {
		if err := callback(batch); err != nil {
			return err
		}
		totalSent += len(batch)
	}
	return nil
}

// GetLoadRecordsCombinedStream is the exported wrapper for getLoadRecordsCombinedStream.
func GetLoadRecordsCombinedStream(callerDB *gorm.DB, uuid string, start, end time.Time, maxCount int, callback func([]models.Record) error) error {
	return getLoadRecordsCombinedStream(callerDB, uuid, start, end, maxCount, callback)
}

// GetLoadRecordsCombinedStreamContext is the request-aware variant used by
// public history APIs so a disconnected caller cancels an in-progress DB read.
func GetLoadRecordsCombinedStreamContext(ctx context.Context, callerDB *gorm.DB, uuid string, start, end time.Time, maxCount int, callback func([]models.Record) error) error {
	return getLoadRecordsCombinedStreamContext(ctx, callerDB, uuid, start, end, maxCount, callback)
}

// walTruncateThresholdBytes is the -wal size threshold above which routine
// scheduled compaction escalates from PASSIVE to TRUNCATE checkpointing.
// Package-level var allows unit tests to verify escalation cleanly. review-2026-12-10
var walTruncateThresholdBytes int64 = 64 << 20

// CheckpointWALTruncate executes PRAGMA wal_checkpoint(TRUNCATE) on SQLite.
// Intended for graceful shutdown rather than routine periodic cleanup.
// review-2026-12-10
func CheckpointWALTruncate() error {
	if flags.DatabaseType != "sqlite" && flags.DatabaseType != "" {
		return nil
	}
	db := dbcore.GetDBInstance()
	if db == nil {
		return nil
	}
	return db.Exec("PRAGMA wal_checkpoint(TRUNCATE);").Error
}

func sqliteWALPath(dbFile string) string {
	trimmed := strings.TrimSpace(dbFile)
	if trimmed == "" || trimmed == ":memory:" {
		return ""
	}
	lower := strings.ToLower(trimmed)
	if strings.HasPrefix(lower, "file::memory:") || strings.Contains(lower, "mode=memory") {
		return ""
	}
	if strings.HasPrefix(lower, "file:") {
		trimmed = trimmed[len("file:"):]
	}
	if idx := strings.IndexByte(trimmed, '?'); idx >= 0 {
		trimmed = trimmed[:idx]
	}
	trimmed = strings.TrimSpace(trimmed)
	if trimmed == "" {
		return ""
	}
	return trimmed + "-wal"
}

func checkpointWALRoutine(db *gorm.DB, dbFile string) string {
	if flags.DatabaseType != "sqlite" && flags.DatabaseType != "" {
		return ""
	}
	if walPath := sqliteWALPath(dbFile); walPath != "" {
		if info, err := os.Stat(walPath); err == nil && info.Size() > walTruncateThresholdBytes {
			db.Exec("PRAGMA wal_checkpoint(TRUNCATE);")
			return "TRUNCATE"
		}
	}
	db.Exec("PRAGMA wal_checkpoint(PASSIVE);")
	return "PASSIVE"
}

// 压缩数据库
func CompactRecord() error {
	db := dbcore.GetDBInstance()
	err := migrateOldRecords(db)
	if err != nil {
		log.Printf("Error migrating old records: %v", err)
		return err
	}

	err = migrateGPURecords(db)
	if err != nil {
		log.Printf("Error migrating GPU records: %v", err)
		return err
	}

	// review-2026-12-10: use non-blocking PASSIVE checkpoint during routine compaction;
	// only escalate to TRUNCATE when -wal exceeds 64 MiB.
	checkpointWALRoutine(db, flags.DatabaseFile)
	//log.Printf("Record compaction completed")
	return nil
}

const recordCompactionWriteBatchSize = 256 // flush to DB after this many compacted records
var recordCompactionReadPageSize = 4096    // raw records per keyset page (var for pagination tests)

type recordGroupData struct {
	Cpu            []float32
	Gpu            []float32
	Load           []float32
	Temp           []float32
	Ram            []int64
	RamTotal       []int64
	Swap           []int64
	SwapTotal      []int64
	Disk           []int64
	DiskTotal      []int64
	NetIn          []int64
	NetOut         []int64
	NetTotalUp     []int64
	NetTotalDown   []int64
	Process        []int
	Connections    []int
	ConnectionsUdp []int
}

func (g *recordGroupData) Add(record models.Record) {
	g.Cpu = append(g.Cpu, record.Cpu)
	g.Gpu = append(g.Gpu, record.Gpu)
	g.Load = append(g.Load, record.Load)
	// Only valid host-temperature samples participate in compaction. Missing /
	// legacy zeros must not drag the P70 down to 0. review-2026-09-23 T3A
	if record.TempStatus == "ok" {
		g.Temp = append(g.Temp, record.Temp)
	}
	g.Ram = append(g.Ram, record.Ram)
	g.RamTotal = append(g.RamTotal, record.RamTotal)
	g.Swap = append(g.Swap, record.Swap)
	g.SwapTotal = append(g.SwapTotal, record.SwapTotal)
	g.Disk = append(g.Disk, record.Disk)
	g.DiskTotal = append(g.DiskTotal, record.DiskTotal)
	g.NetIn = append(g.NetIn, record.NetIn)
	g.NetOut = append(g.NetOut, record.NetOut)
	g.NetTotalUp = append(g.NetTotalUp, record.NetTotalUp)
	g.NetTotalDown = append(g.NetTotalDown, record.NetTotalDown)
	g.Process = append(g.Process, record.Process)
	g.Connections = append(g.Connections, record.Connections)
	g.ConnectionsUdp = append(g.ConnectionsUdp, record.ConnectionsUdp)
}

func (g *recordGroupData) Build(clientUUID string, timeSlot time.Time) models.Record {
	const highPercentile = 0.7

	tempValue := float32(0)
	tempStatus := "missing"
	if len(g.Temp) > 0 {
		tempValue = getFloat32Percentile(g.Temp, highPercentile)
		tempStatus = "ok"
	}

	return models.Record{
		Client:         clientUUID,
		Time:           models.FromTime(timeSlot),
		Cpu:            getFloat32Percentile(g.Cpu, highPercentile),
		Gpu:            getFloat32Percentile(g.Gpu, highPercentile),
		Load:           getFloat32Percentile(g.Load, highPercentile),
		Temp:           tempValue,
		TempStatus:     tempStatus,
		Ram:            getInt64Percentile(g.Ram, highPercentile),
		RamTotal:       getInt64Percentile(g.RamTotal, highPercentile),
		Swap:           getInt64Percentile(g.Swap, highPercentile),
		SwapTotal:      getInt64Percentile(g.SwapTotal, highPercentile),
		Disk:           getInt64Percentile(g.Disk, highPercentile),
		DiskTotal:      getInt64Percentile(g.DiskTotal, highPercentile),
		NetIn:          getInt64Percentile(g.NetIn, 0.2),
		NetOut:         getInt64Percentile(g.NetOut, 0.2),
		NetTotalUp:     getInt64Percentile(g.NetTotalUp, highPercentile),
		NetTotalDown:   getInt64Percentile(g.NetTotalDown, highPercentile),
		Process:        getIntPercentile(g.Process, highPercentile),
		Connections:    getIntPercentile(g.Connections, highPercentile),
		ConnectionsUdp: getIntPercentile(g.ConnectionsUdp, highPercentile),
	}
}

type gpuGroupData struct {
	MemTotal    []int64
	MemUsed     []int64
	Utilization []float32
	Temperature []int
}

func (g *gpuGroupData) Add(record models.GPURecord) {
	g.MemTotal = append(g.MemTotal, record.MemTotal)
	g.MemUsed = append(g.MemUsed, record.MemUsed)
	g.Utilization = append(g.Utilization, record.Utilization)
	g.Temperature = append(g.Temperature, record.Temperature)
}

func (g *gpuGroupData) Build(client, deviceID string, deviceIndex int, deviceName string, timeSlot time.Time) models.GPURecord {
	const highPercentile = 0.7

	return models.GPURecord{
		Client:      client,
		DeviceID:    deviceID,
		DeviceIndex: deviceIndex,
		Time:        models.FromTime(timeSlot),
		DeviceName:  deviceName,
		MemTotal:    getInt64Percentile(g.MemTotal, highPercentile),
		MemUsed:     getInt64Percentile(g.MemUsed, highPercentile),
		Utilization: getFloat32Percentile(g.Utilization, highPercentile),
		Temperature: getIntPercentile(g.Temperature, highPercentile),
	}
}

func getPercentile(values []float64, percentile float64) float64 {
	if len(values) == 0 {
		return 0
	}
	sortedValues := make([]float64, len(values))
	copy(sortedValues, values)
	sort.Float64s(sortedValues)
	index := float64(len(sortedValues)-1) * percentile
	lowerIndex := int(index)
	if lowerIndex >= len(sortedValues)-1 {
		return sortedValues[len(sortedValues)-1]
	}
	frac := index - float64(lowerIndex)
	return sortedValues[lowerIndex] + frac*(sortedValues[lowerIndex+1]-sortedValues[lowerIndex])
}

func getInt64Percentile(values []int64, percentile float64) int64 {
	if len(values) == 0 {
		return 0
	}
	floats := make([]float64, len(values))
	for i, v := range values {
		floats[i] = float64(v)
	}
	return int64(getPercentile(floats, percentile))
}

func getIntPercentile(values []int, percentile float64) int {
	if len(values) == 0 {
		return 0
	}
	floats := make([]float64, len(values))
	for i, v := range values {
		floats[i] = float64(v)
	}
	return int(getPercentile(floats, percentile))
}

func getFloat32Percentile(values []float32, percentile float64) float32 {
	if len(values) == 0 {
		return 0
	}
	floats := make([]float64, len(values))
	for i, v := range values {
		floats[i] = float64(v)
	}
	return float32(getPercentile(floats, percentile))
}

func flushRecordCompactionBatch(db *gorm.DB, batch []models.Record) error {
	if len(batch) == 0 {
		return nil
	}

	return db.Table("records_long_term").Clauses(clause.OnConflict{
		Columns: []clause.Column{{Name: "client"}, {Name: "time"}},
		DoUpdates: clause.AssignmentColumns([]string{
			"cpu", "gpu", "load", "temp", "temp_status",
			"ram", "ram_total", "swap", "swap_total",
			"disk", "disk_total",
			"net_in", "net_out", "net_total_up", "net_total_down",
			"process", "connections", "connections_udp",
		}),
	}).Create(&batch).Error
}

func flushGPUCompactionBatch(db *gorm.DB, batch []models.GPURecord) error {
	if len(batch) == 0 {
		return nil
	}

	return db.Table("gpu_records_long_term").Clauses(clause.OnConflict{
		Columns: []clause.Column{{Name: "client"}, {Name: "device_id"}, {Name: "device_index"}, {Name: "device_name"}, {Name: "time"}},
		DoUpdates: clause.AssignmentColumns([]string{
			"mem_total", "mem_used", "utilization", "temperature",
		}),
	}).CreateInBatches(&batch, 128).Error
}

// migrateOldRecords reads old records in pages using keyset pagination, flushes completed
// groups to DB only after each page's rows cursor is closed, and carries over groups
// that span page boundaries. This avoids both unbounded memory growth and SQLite
// single-connection deadlocks (no DB writes while rows are open).
//
// Safety: DB writes happen only after rows.Close() completes.
// Correctness: a group is only emitted when a boundary is detected (complete group).
// Cross-page groups: in-progress group state is carried over to the next page.
func migrateOldRecords(db *gorm.DB) error {
	compressBefore := time.Now().Add(-4 * time.Hour)
	deleteBefore := compressBefore.Add(-1 * time.Hour)

	var (
		// Keyset cursor: last processed raw record's (client, time).
		// Empty on first page; set from the last record of the previous page.
		lastClient string
		lastTime   time.Time

		// Compacted records accumulated for batch writing.
		compactedBatch []models.Record

		// In-progress group state, carried over across pages when a group spans pages.
		pendingClient string
		pendingSlot   time.Time
		pendingGroup  recordGroupData
		hasPending    bool
	)

	flushBatch := func() error {
		if len(compactedBatch) == 0 {
			return nil
		}
		if err := flushRecordCompactionBatch(db, compactedBatch); err != nil {
			return err
		}
		compactedBatch = compactedBatch[:0]
		return nil
	}

	// emitGroup emits a completed group to the batch (if non-empty).
	// The caller must not hold an open rows cursor when calling this.
	emitGroup := func(client string, slot time.Time, group recordGroupData) {
		compactedBatch = append(compactedBatch, group.Build(client, slot))
		if len(compactedBatch) >= recordCompactionWriteBatchSize {
			// Will be flushed after rows.Close() in the caller.
		}
	}

	for {
		// review-2026-11-30 P1-8: bind LocalTime values for both compressBefore and
		// keyset cursor lastTime so SQLite string comparison matches stored fixed-width
		// fractional timestamps and never double-counts boundary rows.
		query := db.Table("records").
			Where("time < ?", models.FromTime(compressBefore)).
			Order("client ASC").
			Order("time ASC")

		if lastClient != "" {
			query = query.Where(
				"client > ? OR (client = ? AND time > ?)",
				lastClient, lastClient, models.FromTime(lastTime),
			)
		}

		rows, err := query.Limit(recordCompactionReadPageSize).Rows()
		if err != nil {
			return err
		}

		var (
			pageLastClient string
			pageLastTime   time.Time
			pageCount      int
			hitLimit       bool // true if page was full (more data may exist)
			currentClient  string
			currentSlot    time.Time
			currentGroup   recordGroupData
			hasCurrent     bool
		)

		// If we have a pending group from the previous page, resume it.
		if hasPending {
			currentClient = pendingClient
			currentSlot = pendingSlot
			currentGroup = pendingGroup
			hasCurrent = true
		}

		for rows.Next() {
			var record models.Record
			if err := db.ScanRows(rows, &record); err != nil {
				rows.Close()
				return err
			}
			pageCount++
			pageLastClient = record.Client
			pageLastTime = record.Time.ToTime()
			slot := pageLastTime.Truncate(15 * time.Minute)

			if !hasCurrent {
				currentClient = record.Client
				currentSlot = slot
				currentGroup.Add(record)
				hasCurrent = true
			} else if currentClient != record.Client || !currentSlot.Equal(slot) {
				// Group boundary: previous group is complete.
				emitGroup(currentClient, currentSlot, currentGroup)
				currentGroup = recordGroupData{}
				currentClient = record.Client
				currentSlot = slot
				currentGroup.Add(record)
				// hasCurrent stays true
			} else {
				currentGroup.Add(record)
			}
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			return err
		}

		// rows.Close() must complete before any DB write.
		if err := rows.Close(); err != nil {
			return err
		}

		hitLimit = pageCount == recordCompactionReadPageSize
		if !hitLimit {
			// Not a full page: no more data. Emit the last in-progress group if any.
			if hasCurrent {
				emitGroup(currentClient, currentSlot, currentGroup)
				hasPending = false
			}
			// Final flush of compacted batch.
			if err := flushBatch(); err != nil {
				return err
			}
			break
		}

		// Full page: carry the in-progress group to the next page.
		if hasCurrent {
			pendingClient = currentClient
			pendingSlot = currentSlot
			pendingGroup = currentGroup
			hasPending = true
		}

		// Flush completed groups (already in compactedBatch) after rows.Close().
		if err := flushBatch(); err != nil {
			return err
		}

		// Advance cursor to the last record of this page.
		lastClient = pageLastClient
		lastTime = pageLastTime
	}

	// 分批删除，避免压缩收尾一条无 LIMIT 的巨型 DELETE 独占单写者（review-fix P-H1）。
	return deleteByTimeInBatches(db, "records", "records", &models.Record{}, deleteBefore)
}

// migrateGPURecords reads old GPU records in pages using keyset pagination,
// flushing completed groups only after each page's rows cursor is closed.
// Group boundary: (client, device_id, device_index, device_name, time_slot).
// device_id is empty for legacy agents, preserving their former grouping.
func migrateGPURecords(db *gorm.DB) error {
	compressBefore := time.Now().Add(-4 * time.Hour)
	deleteBefore := compressBefore.Add(-1 * time.Hour)

	var (
		lastClient      string
		lastDeviceID    string
		lastDeviceIndex int
		lastDeviceName  string
		lastTime        time.Time
		compactedBatch  []models.GPURecord

		pendingClient      string
		pendingDeviceID    string
		pendingDeviceIndex int
		pendingDeviceName  string
		pendingSlot        time.Time
		pendingGroup       gpuGroupData
		hasPending         bool
	)

	flushBatch := func() error {
		if len(compactedBatch) == 0 {
			return nil
		}
		if err := flushGPUCompactionBatch(db, compactedBatch); err != nil {
			return err
		}
		compactedBatch = compactedBatch[:0]
		return nil
	}

	emitGroup := func(client, deviceID string, deviceIndex int, deviceName string, slot time.Time, group gpuGroupData) {
		compactedBatch = append(compactedBatch, group.Build(client, deviceID, deviceIndex, deviceName, slot))
	}

	for {
		// review-2026-11-30 P1-8: bind LocalTime values for both compressBefore and
		// keyset cursor lastTime so boundary rows with trailing fractional zeros are
		// never double-counted across pages.
		query := db.Table("gpu_records").
			Where("time < ?", models.FromTime(compressBefore)).
			Order("client ASC").
			Order("device_id ASC").
			Order("device_index ASC").
			Order("device_name ASC").
			Order("time ASC")

		if lastClient != "" {
			query = query.Where(
				"client > ? OR (client = ? AND device_id > ?) OR "+
					"(client = ? AND device_id = ? AND device_index > ?) OR "+
					"(client = ? AND device_id = ? AND device_index = ? AND device_name > ?) OR "+
					"(client = ? AND device_id = ? AND device_index = ? AND device_name = ? AND time > ?)",
				lastClient,
				lastClient, lastDeviceID,
				lastClient, lastDeviceID, lastDeviceIndex,
				lastClient, lastDeviceID, lastDeviceIndex, lastDeviceName,
				lastClient, lastDeviceID, lastDeviceIndex, lastDeviceName, models.FromTime(lastTime),
			)
		}

		rows, err := query.Limit(recordCompactionReadPageSize).Rows()
		if err != nil {
			return err
		}

		var (
			pageLastClient      string
			pageLastDeviceID    string
			pageLastDeviceIndex int
			pageLastDeviceName  string
			pageLastTime        time.Time
			pageCount           int
			hitLimit            bool
			currentClient       string
			currentDeviceID     string
			currentDeviceIndex  int
			currentDeviceName   string
			currentSlot         time.Time
			currentGroup        gpuGroupData
			hasCurrent          bool
		)

		if hasPending {
			currentClient = pendingClient
			currentDeviceID = pendingDeviceID
			currentDeviceIndex = pendingDeviceIndex
			currentDeviceName = pendingDeviceName
			currentSlot = pendingSlot
			currentGroup = pendingGroup
			hasCurrent = true
		}

		for rows.Next() {
			var record models.GPURecord
			if err := db.ScanRows(rows, &record); err != nil {
				rows.Close()
				return err
			}
			pageCount++
			pageLastClient = record.Client
			pageLastDeviceID = record.DeviceID
			pageLastDeviceIndex = record.DeviceIndex
			pageLastDeviceName = record.DeviceName
			pageLastTime = record.Time.ToTime()
			slot := pageLastTime.Truncate(15 * time.Minute)

			if !hasCurrent {
				currentClient = record.Client
				currentDeviceID = record.DeviceID
				currentDeviceIndex = record.DeviceIndex
				currentDeviceName = record.DeviceName
				currentSlot = slot
				currentGroup.Add(record)
				hasCurrent = true
			} else if currentClient != record.Client || currentDeviceID != record.DeviceID || currentDeviceIndex != record.DeviceIndex || currentDeviceName != record.DeviceName || !currentSlot.Equal(slot) {
				emitGroup(currentClient, currentDeviceID, currentDeviceIndex, currentDeviceName, currentSlot, currentGroup)
				currentGroup = gpuGroupData{}
				currentClient = record.Client
				currentDeviceID = record.DeviceID
				currentDeviceIndex = record.DeviceIndex
				currentDeviceName = record.DeviceName
				currentSlot = slot
				currentGroup.Add(record)
			} else {
				currentGroup.Add(record)
			}
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			return err
		}

		if err := rows.Close(); err != nil {
			return err
		}

		hitLimit = pageCount == recordCompactionReadPageSize
		if !hitLimit {
			if hasCurrent {
				emitGroup(currentClient, currentDeviceID, currentDeviceIndex, currentDeviceName, currentSlot, currentGroup)
				hasPending = false
			}
			if err := flushBatch(); err != nil {
				return err
			}
			break
		}

		if hasCurrent {
			pendingClient = currentClient
			pendingDeviceID = currentDeviceID
			pendingDeviceIndex = currentDeviceIndex
			pendingDeviceName = currentDeviceName
			pendingSlot = currentSlot
			pendingGroup = currentGroup
			hasPending = true
		}

		if err := flushBatch(); err != nil {
			return err
		}

		lastClient = pageLastClient
		lastDeviceID = pageLastDeviceID
		lastDeviceIndex = pageLastDeviceIndex
		lastDeviceName = pageLastDeviceName
		lastTime = pageLastTime
	}

	// 分批删除，避免压缩收尾一条无 LIMIT 的巨型 DELETE 独占单写者（review-fix P-H1）。
	return deleteByTimeInBatches(db, "gpu_records", "", &models.GPURecord{}, deleteBefore)
}
