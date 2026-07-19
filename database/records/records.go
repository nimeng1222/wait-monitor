package records

import (
	"fmt"
	"log"
	"sort"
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

// GetGPURecordsByClientAndTime 获取GPU记录数据
func GetGPURecordsByClientAndTime(uuid string, start, end time.Time) ([]models.GPURecord, error) {
	db := dbcore.GetDBInstance()
	var records []models.GPURecord

	fourHoursAgo := time.Now().Add(-4*time.Hour - time.Minute)

	var recentRecords []models.GPURecord
	recentStart := start
	if end.After(fourHoursAgo) {
		if recentStart.Before(fourHoursAgo) {
			recentStart = fourHoursAgo
		}
		err := db.Where("client = ? AND time >= ? AND time <= ?", uuid, recentStart, end).
			Order("time ASC, device_index ASC").Find(&recentRecords).Error
		if err != nil {
			log.Printf("Error fetching recent GPU records for client %s between %s and %s: %v", uuid, recentStart, end, err)
			return nil, err
		}
	}

	var longTermRecords []models.GPURecord
	err := db.Table("gpu_records_long_term").Where("client = ? AND time >= ? AND time <= ?", uuid, start, end).
		Order("time ASC, device_index ASC").Find(&longTermRecords).Error
	if err != nil {
		log.Printf("Error fetching long-term GPU records for client %s between %s and %s: %v", uuid, start, end, err)
		return recentRecords, nil
	}

	// 合并结果 - 不再需要类型转换
	records = append(records, recentRecords...)
	records = append(records, longTermRecords...)

	return records, nil
}

func GetLatestRecord(uuid string) (Record []models.Record, err error) {
	db := dbcore.GetDBInstance()
	err = db.Where("client = ?", uuid).Order("time DESC").Limit(1).Find(&Record).Error
	return
}

func GetFirstRecordAtOrAfter(uuid string, start, end time.Time) (models.Record, bool, error) {
	db := dbcore.GetDBInstance()
	var candidates []models.Record

	queryFirst := func(table string) error {
		var record models.Record
		query := db.Where("client = ? AND time >= ? AND time <= ?", uuid, start, end).Order("time ASC").Limit(1)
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
func DeleteRecordBefore(before time.Time) error {
	const deletionBatchSize = 1000

	type target struct {
		label string
		del   func(tx *gorm.DB) (int64, error)
	}
	targets := []target{
		{"records", func(tx *gorm.DB) (int64, error) {
			r := tx.Where("time < ?", before).Limit(deletionBatchSize).Delete(&models.Record{})
			return r.RowsAffected, r.Error
		}},
		{"gpu_records", func(tx *gorm.DB) (int64, error) {
			r := tx.Where("time < ?", before).Limit(deletionBatchSize).Delete(&models.GPURecord{})
			return r.RowsAffected, r.Error
		}},
		{"records_long_term", func(tx *gorm.DB) (int64, error) {
			r := tx.Table("records_long_term").Where("time < ?", before).Limit(deletionBatchSize).Delete(&models.Record{})
			return r.RowsAffected, r.Error
		}},
		{"gpu_records_long_term", func(tx *gorm.DB) (int64, error) {
			r := tx.Table("gpu_records_long_term").Where("time < ?", before).Limit(deletionBatchSize).Delete(&models.GPURecord{})
			return r.RowsAffected, r.Error
		}},
	}

	for _, t := range targets {
		for {
			var affected int64
			err := dbcore.GetDBInstance().Transaction(func(tx *gorm.DB) error {
				n, derr := t.del(tx)
				affected = n
				return derr
			})
			if err != nil {
				return fmt.Errorf("delete %s (batch): %w", t.label, err)
			}
			// 没删到一批说明这张表清完了；继续下一张。
			if affected < deletionBatchSize {
				break
			}
			// 删满一批，说明可能还有更多，继续循环。
		}
	}
	return nil
}

func GetRecordsByClientAndTime(uuid string, start, end time.Time) ([]models.Record, error) {
	db := dbcore.GetDBInstance()
	var records []models.Record

	fourHoursAgo := time.Now().Add(-4*time.Hour - time.Minute)

	var recentRecords []models.Record
	recentStart := start
	if end.After(fourHoursAgo) {
		if recentStart.Before(fourHoursAgo) {
			recentStart = fourHoursAgo
		}
		err := db.Where("client = ? AND time >= ? AND time <= ?", uuid, recentStart, end).Order("time ASC").Find(&recentRecords).Error
		if err != nil {
			log.Printf("Error fetching recent records for client %s between %s and %s: %v", uuid, recentStart, end, err)
			return nil, err
		}
	}

	var long_term []models.Record
	err := db.Table("records_long_term").Where("client = ? AND time >= ? AND time <= ?", uuid, start, end).Order("time ASC").Find(&long_term).Error
	if err != nil {
		log.Printf("Error fetching long-term records for client %s between %s and %s: %v", uuid, start, end, err)
		return recentRecords, nil
	}

	if len(long_term) == 0 {
		// 没有查到long_term，返回全部recentRecords
		records = append(records, recentRecords...)
		return records, nil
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
	records = append(records, groupedList...)
	records = append(records, long_term...)
	return records, nil
}

func GetAllRecords() ([]models.Record, error) {
	db := dbcore.GetDBInstance()
	var records []models.Record
	var long_term []models.Record
	err := db.Table("records").Order("time ASC").Find(&records).Error
	if err != nil {
		log.Printf("Error fetching all records: %v", err)
		return nil, err
	}
	err = db.Table("records_long_term").Order("time ASC").Find(&long_term).Error
	if err != nil {
		log.Printf("Error fetching long-term records: %v", err)
		return records, nil
	}
	records = append(records, long_term...)
	return records, nil
}

// getLoadRecordsCombinedStream streams records for a client (or all clients) within a time range,
// applying 15-min bucket aggregation for recent records. Records are sent to callback in batches,
// bounded by maxCount total output. This avoids loading all records into memory at once.
// The caller parameter allows the caller to inject a specific DB connection (e.g., for testing).
func getLoadRecordsCombinedStream(callerDB *gorm.DB, uuid string, start, end time.Time, maxCount int, callback func([]models.Record) error) error {
	if maxCount <= 0 {
		maxCount = 4000
	}
	db := callerDB
	if db == nil {
		db = dbcore.GetDBInstance()
	}
	fourHoursAgo := time.Now().Add(-4*time.Hour - time.Minute)

	// Track total records sent via callback; enforce maxCount ceiling.
	totalSent := 0

	// Build base query conditions
	var recentStart time.Time
	recentHasData := end.After(fourHoursAgo)
	if recentHasData {
		recentStart = start
		if recentStart.Before(fourHoursAgo) {
			recentStart = fourHoursAgo
		}
	}

	// Process recent records with 15-min bucket aggregation via streaming
	if recentHasData {
		query := db.Table("records").Where("time >= ? AND time <= ?", recentStart, end).Order("client ASC, time ASC")
		if uuid != "" {
			query = query.Where("client = ?", uuid)
		}
		rows, err := query.Rows()
		if err != nil {
			return err
		}
		defer rows.Close() // SQLite safety: close cursor before any writes

		type bucketKey struct {
			c    string
			slot time.Time
		}
		grouped := make(map[bucketKey]models.Record)
		for rows.Next() {
			var rec models.Record
			if err := rows.Scan(
				&rec.Client, &rec.Time, &rec.Cpu, &rec.Gpu,
				&rec.Ram, &rec.RamTotal, &rec.Swap, &rec.SwapTotal,
				&rec.Load, &rec.Temp, &rec.Disk, &rec.DiskTotal,
				&rec.NetIn, &rec.NetOut, &rec.NetTotalUp, &rec.NetTotalDown,
				&rec.Process, &rec.Connections, &rec.ConnectionsUdp,
			); err != nil {
				return err
			}
			k := bucketKey{c: rec.Client, slot: rec.Time.ToTime().Truncate(15 * time.Minute)}
			if old, ok := grouped[k]; !ok || rec.Time.ToTime().After(old.Time.ToTime()) {
				grouped[k] = rec
			}
		}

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
	if totalSent >= maxCount {
		return nil
	}

	// Stream long-term records directly
	query := db.Table("records_long_term").Where("time >= ? AND time <= ?", start, end).Order("client ASC, time ASC")
	if uuid != "" {
		query = query.Where("client = ?", uuid)
	}
	rows, err := query.Rows()
	if err != nil {
		return err
	}
	defer rows.Close()

	batch := make([]models.Record, 0, 256)
	for rows.Next() {
		var rec models.Record
		if err := rows.Scan(
			&rec.Client, &rec.Time, &rec.Cpu, &rec.Gpu,
			&rec.Ram, &rec.RamTotal, &rec.Swap, &rec.SwapTotal,
			&rec.Load, &rec.Temp, &rec.Disk, &rec.DiskTotal,
			&rec.NetIn, &rec.NetOut, &rec.NetTotalUp, &rec.NetTotalDown,
			&rec.Process, &rec.Connections, &rec.ConnectionsUdp,
		); err != nil {
			return err
		}
		batch = append(batch, rec)
		if len(batch) >= 256 || totalSent+len(batch) >= maxCount {
			remaining := maxCount - totalSent
			if remaining < len(batch) {
				batch = batch[:remaining]
			}
			if err := callback(batch); err != nil {
				return err
			}
			totalSent += len(batch)
			batch = batch[:0]
			if totalSent >= maxCount {
				break
			}
		}
	}
	if totalSent < maxCount && len(batch) > 0 {
		if err := callback(batch); err != nil {
			return err
		}
	}
	return nil
}

// GetLoadRecordsCombinedStream is the exported wrapper for getLoadRecordsCombinedStream.
func GetLoadRecordsCombinedStream(callerDB *gorm.DB, uuid string, start, end time.Time, maxCount int, callback func([]models.Record) error) error {
	return getLoadRecordsCombinedStream(callerDB, uuid, start, end, maxCount, callback)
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

	if flags.DatabaseType == "sqlite" {
		db.Exec("PRAGMA wal_checkpoint(TRUNCATE);")
	}
	//log.Printf("Record compaction completed")
	return nil
}

const recordCompactionWriteBatchSize = 256 // flush to DB after this many compacted records
const recordCompactionReadPageSize = 4096  // raw records per keyset page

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
	g.Temp = append(g.Temp, record.Temp)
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

	return models.Record{
		Client:         clientUUID,
		Time:           models.FromTime(timeSlot),
		Cpu:            getFloat32Percentile(g.Cpu, highPercentile),
		Gpu:            getFloat32Percentile(g.Gpu, highPercentile),
		Load:           getFloat32Percentile(g.Load, highPercentile),
		Temp:           getFloat32Percentile(g.Temp, highPercentile),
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

func (g *gpuGroupData) Build(client string, deviceIndex int, deviceName string, timeSlot time.Time) models.GPURecord {
	const highPercentile = 0.7

	return models.GPURecord{
		Client:      client,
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
			"cpu", "gpu", "load", "temp",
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
		Columns: []clause.Column{{Name: "client"}, {Name: "device_index"}, {Name: "device_name"}, {Name: "time"}},
		DoUpdates: clause.AssignmentColumns([]string{
			"mem_total", "mem_used", "utilization", "temperature",
		}),
	}).Create(&batch).Error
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
		query := db.Table("records").
			Where("time < ?", compressBefore).
			Order("client ASC").
			Order("time ASC")

		if lastClient != "" {
			query = query.Where(
				"client > ? OR (client = ? AND time > ?)",
				lastClient, lastClient, lastTime,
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

	return db.Table("records").Where("time < ?", deleteBefore).Delete(&models.Record{}).Error
}

// migrateGPURecords reads old GPU records in pages using keyset pagination,
// flushing completed groups only after each page's rows cursor is closed.
// Group boundary: (client, device_index, device_name, time_slot).
func migrateGPURecords(db *gorm.DB) error {
	compressBefore := time.Now().Add(-4 * time.Hour)
	deleteBefore := compressBefore.Add(-1 * time.Hour)

	var (
		lastClient      string
		lastDeviceIndex int
		lastDeviceName  string
		lastTime        time.Time
		compactedBatch  []models.GPURecord

		pendingClient      string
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

	emitGroup := func(client string, deviceIndex int, deviceName string, slot time.Time, group gpuGroupData) {
		compactedBatch = append(compactedBatch, group.Build(client, deviceIndex, deviceName, slot))
	}

	for {
		query := db.Table("gpu_records").
			Where("time < ?", compressBefore).
			Order("client ASC").
			Order("device_index ASC").
			Order("device_name ASC").
			Order("time ASC")

		if lastClient != "" {
			query = query.Where(
				"client > ? OR (client = ? AND device_index > ?) OR "+
					"(client = ? AND device_index = ? AND device_name > ?) OR "+
					"(client = ? AND device_index = ? AND device_name = ? AND time > ?)",
				lastClient,
				lastClient, lastDeviceIndex,
				lastClient, lastDeviceIndex, lastDeviceName,
				lastClient, lastDeviceIndex, lastDeviceName, lastTime,
			)
		}

		rows, err := query.Limit(recordCompactionReadPageSize).Rows()
		if err != nil {
			return err
		}

		var (
			pageLastClient      string
			pageLastDeviceIndex int
			pageLastDeviceName  string
			pageLastTime        time.Time
			pageCount           int
			hitLimit            bool
			currentClient       string
			currentDeviceIndex  int
			currentDeviceName   string
			currentSlot         time.Time
			currentGroup        gpuGroupData
			hasCurrent          bool
		)

		if hasPending {
			currentClient = pendingClient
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
			pageLastDeviceIndex = record.DeviceIndex
			pageLastDeviceName = record.DeviceName
			pageLastTime = record.Time.ToTime()
			slot := pageLastTime.Truncate(15 * time.Minute)

			if !hasCurrent {
				currentClient = record.Client
				currentDeviceIndex = record.DeviceIndex
				currentDeviceName = record.DeviceName
				currentSlot = slot
				currentGroup.Add(record)
				hasCurrent = true
			} else if currentClient != record.Client || currentDeviceIndex != record.DeviceIndex || currentDeviceName != record.DeviceName || !currentSlot.Equal(slot) {
				emitGroup(currentClient, currentDeviceIndex, currentDeviceName, currentSlot, currentGroup)
				currentGroup = gpuGroupData{}
				currentClient = record.Client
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
				emitGroup(currentClient, currentDeviceIndex, currentDeviceName, currentSlot, currentGroup)
				hasPending = false
			}
			if err := flushBatch(); err != nil {
				return err
			}
			break
		}

		if hasCurrent {
			pendingClient = currentClient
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
		lastDeviceIndex = pageLastDeviceIndex
		lastDeviceName = pageLastDeviceName
		lastTime = pageLastTime
	}

	return db.Where("time < ?", deleteBefore).Delete(&models.GPURecord{}).Error
}
