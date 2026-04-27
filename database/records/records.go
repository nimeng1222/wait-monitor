package records

import (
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

func DeleteRecordBefore(before time.Time) error {
	db := dbcore.GetDBInstance()
	db.Table("records_long_term").Where("time < ?", before).Delete(&models.Record{})
	db.Table("gpu_records_long_term").Where("time < ?", before).Delete(&models.GPURecord{})
	db.Where("time < ?", before).Delete(&models.GPURecord{})
	return db.Where("time < ?", before).Delete(&models.Record{}).Error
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

const recordCompactionWriteBatchSize = 256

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

func migrateOldRecords(db *gorm.DB) error {
	compressBefore := time.Now().Add(-4 * time.Hour)
	deleteBefore := compressBefore.Add(-1 * time.Hour)

	rows, err := db.Table("records").
		Where("time < ?", compressBefore).
		Order("client ASC").
		Order("time ASC").
		Rows()
	if err != nil {
		return err
	}
	defer rows.Close()

	var (
		currentClient string
		currentSlot   time.Time
		currentGroup  recordGroupData
		hasCurrent    bool
		compacted     []models.Record
	)

	flushCurrent := func() error {
		if !hasCurrent {
			return nil
		}
		compacted = append(compacted, currentGroup.Build(currentClient, currentSlot))
		currentGroup = recordGroupData{}
		hasCurrent = false
		return nil
	}

	for rows.Next() {
		var record models.Record
		if err := db.ScanRows(rows, &record); err != nil {
			return err
		}
		slot := record.Time.ToTime().Truncate(15 * time.Minute)
		if !hasCurrent {
			currentClient = record.Client
			currentSlot = slot
			hasCurrent = true
		} else if currentClient != record.Client || !currentSlot.Equal(slot) {
			if err := flushCurrent(); err != nil {
				return err
			}
			currentClient = record.Client
			currentSlot = slot
			hasCurrent = true
		}
		currentGroup.Add(record)
	}
	if err := rows.Err(); err != nil {
		return err
	}
	if err := flushCurrent(); err != nil {
		return err
	}

	if err := rows.Close(); err != nil {
		return err
	}

	for start := 0; start < len(compacted); start += recordCompactionWriteBatchSize {
		end := start + recordCompactionWriteBatchSize
		if end > len(compacted) {
			end = len(compacted)
		}
		if err := flushRecordCompactionBatch(db, compacted[start:end]); err != nil {
			return err
		}
	}
	return db.Table("records").Where("time < ?", deleteBefore).Delete(&models.Record{}).Error
}

// migrateGPURecords 压缩GPU记录数据
func migrateGPURecords(db *gorm.DB) error {
	compressBefore := time.Now().Add(-4 * time.Hour)
	deleteBefore := compressBefore.Add(-1 * time.Hour)

	rows, err := db.Table("gpu_records").
		Where("time < ?", compressBefore).
		Order("client ASC").
		Order("device_index ASC").
		Order("device_name ASC").
		Order("time ASC").
		Rows()
	if err != nil {
		return err
	}
	defer rows.Close()

	var (
		currentClient      string
		currentDeviceIndex int
		currentDeviceName  string
		currentSlot        time.Time
		currentGroup       gpuGroupData
		hasCurrent         bool
		compacted          []models.GPURecord
	)

	flushCurrent := func() error {
		if !hasCurrent {
			return nil
		}
		compacted = append(compacted, currentGroup.Build(currentClient, currentDeviceIndex, currentDeviceName, currentSlot))
		currentGroup = gpuGroupData{}
		hasCurrent = false
		return nil
	}

	for rows.Next() {
		var record models.GPURecord
		if err := db.ScanRows(rows, &record); err != nil {
			return err
		}
		slot := record.Time.ToTime().Truncate(15 * time.Minute)
		if !hasCurrent {
			currentClient = record.Client
			currentDeviceIndex = record.DeviceIndex
			currentDeviceName = record.DeviceName
			currentSlot = slot
			hasCurrent = true
		} else if currentClient != record.Client || currentDeviceIndex != record.DeviceIndex || currentDeviceName != record.DeviceName || !currentSlot.Equal(slot) {
			if err := flushCurrent(); err != nil {
				return err
			}
			currentClient = record.Client
			currentDeviceIndex = record.DeviceIndex
			currentDeviceName = record.DeviceName
			currentSlot = slot
			hasCurrent = true
		}
		currentGroup.Add(record)
	}
	if err := rows.Err(); err != nil {
		return err
	}
	if err := flushCurrent(); err != nil {
		return err
	}

	if err := rows.Close(); err != nil {
		return err
	}

	for start := 0; start < len(compacted); start += recordCompactionWriteBatchSize {
		end := start + recordCompactionWriteBatchSize
		if end > len(compacted) {
			end = len(compacted)
		}
		if err := flushGPUCompactionBatch(db, compacted[start:end]); err != nil {
			return err
		}
	}
	return db.Where("time < ?", deleteBefore).Delete(&models.GPURecord{}).Error
}
