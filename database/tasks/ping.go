package tasks

import (
	"context"
	"errors"
	"slices"
	"time"

	"github.com/wait/wait/database/dbcore"
	"github.com/wait/wait/database/models"
	"github.com/wait/wait/utils"
	"github.com/wait/wait/utils/ratelimit"
	"gorm.io/gorm"
)

func AddPingTask(clients []string, name string, target, task_type string, interval int) (uint, error) {
	db := dbcore.GetDBInstance()
	task := models.PingTask{
		Clients:  clients,
		Name:     name,
		Type:     task_type,
		Target:   target,
		Interval: interval,
	}
	err := db.Transaction(func(tx *gorm.DB) error {
		if err := tx.Create(&task).Error; err != nil {
			return err
		}

		// Append by id to avoid races between concurrent create requests.
		result := tx.Model(&models.PingTask{}).Where("id = ?", task.Id).Update("weight", int(task.Id))
		if result.Error != nil {
			return result.Error
		}
		if result.RowsAffected == 0 {
			return gorm.ErrRecordNotFound
		}

		return nil
	})
	if err != nil {
		return 0, err
	}
	ReloadPingSchedule()
	return task.Id, nil
}

func DeletePingTask(id []uint) error {
	db := dbcore.GetDBInstance()
	result := db.Where("id IN ?", id).Delete(&models.PingTask{})
	// review-2026-11-30: check result.Error before RowsAffected so DB errors
	// are not masked as ErrRecordNotFound.
	if result.Error != nil {
		return result.Error
	}
	if result.RowsAffected == 0 {
		return gorm.ErrRecordNotFound
	}
	ReloadPingSchedule()
	return nil
}

func EditPingTask(tasks []*models.PingTask) error {
	db := dbcore.GetDBInstance()
	// 单事务批量更新：合并多次 UPDATE 为一次提交，减少 SQLite 单写者的 fsync 与锁开销，
	// 并保证部分失败时整体回滚（review-fix P-H2）。同时补上原实现漏掉的 result.Error 检查。
	if err := db.Transaction(func(tx *gorm.DB) error {
		for _, task := range tasks {
			result := tx.Model(&models.PingTask{}).Where("id = ?", task.Id).Updates(task)
			if result.Error != nil {
				return result.Error
			}
			if result.RowsAffected == 0 {
				return gorm.ErrRecordNotFound
			}
		}
		return nil
	}); err != nil {
		return err
	}
	ReloadPingSchedule()
	return nil
}

func GetAllPingTasks() ([]models.PingTask, error) {
	db := dbcore.GetDBInstance()
	var tasks []models.PingTask
	if err := db.Order("weight ASC").Order("id ASC").Find(&tasks).Error; err != nil {
		return nil, err
	}
	return tasks, nil
}

func GetPingTasksByClient(uuid string) []models.PingTask {
	// 原实现用 `clients LIKE '%"uuid"%'` 对 JSON longtext 做无法命中索引的全表模糊匹配，
	// 且存在 uuid 互为子串时的误匹配风险（review-fix P-M1）。ping 任务表通常很小，
	// 改为全量加载后按 StringArray 精确成员判定，既去掉了脆弱的子串匹配，也更清晰。
	all, err := GetAllPingTasks()
	if err != nil {
		return nil
	}
	var tasks []models.PingTask
	for _, task := range all {
		for _, c := range task.Clients {
			if c == uuid {
				tasks = append(tasks, task)
				break
			}
		}
	}
	return tasks
}

func UpdatePingTaskOrder(order map[uint]int) error {
	db := dbcore.GetDBInstance()
	err := db.Transaction(func(tx *gorm.DB) error {
		for id, weight := range order {
			result := tx.Model(&models.PingTask{}).Where("id = ?", id).Update("weight", weight)
			if result.Error != nil {
				return result.Error
			}
			if result.RowsAffected == 0 {
				return gorm.ErrRecordNotFound
			}
		}
		return nil
	})
	if err != nil {
		return err
	}
	ReloadPingSchedule()
	return nil
}

// review-2026-09-20 R06: both transports share validation and admission quotas.
var (
	ErrInvalidPingResult = errors.New("invalid or unassigned ping result")
	ErrPingRateLimited   = errors.New("ping result quota exceeded")
	pingNodeLimiter      = ratelimit.New(ratelimit.WithMaxBurst(1200))
	pingGlobalLimiter    = ratelimit.New(ratelimit.WithMaxBurst(120000))
)

func SavePingRecord(record models.PingRecord) error {
	if ok, _ := pingNodeLimiter.Allow(record.Client); !ok {
		return ErrPingRateLimited
	}
	if ok, _ := pingGlobalLimiter.Allow("all"); !ok {
		return ErrPingRateLimited
	}
	now := time.Now()
	if record.Client == "" || record.TaskId == 0 || record.Value < -1 || record.Value > 120000 || record.Time.ToTime().Before(now.Add(-24*time.Hour)) {
		return ErrInvalidPingResult
	}
	db := dbcore.GetDBInstance()
	var task models.PingTask
	if err := db.First(&task, record.TaskId).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return ErrInvalidPingResult
		}
		return err
	}
	if !slices.Contains(task.Clients, record.Client) {
		return ErrInvalidPingResult
	}
	if record.Time.ToTime().After(now) {
		record.Time = models.FromTime(now)
	}
	return db.Create(&record).Error
}

// review-2026-09-20 performance: bound each writer transaction, not GORM DELETE Limit.
// review-2026-11-30 P1-8: bind LocalTime cutoff for SQLite format/timezone accuracy.
func DeletePingRecordsBefore(cutoff time.Time) error {
	db := dbcore.GetDBInstance()
	cutoffParam := models.FromTime(cutoff)
	for {
		result := db.Exec("DELETE FROM ping_records WHERE rowid IN (SELECT rowid FROM ping_records WHERE time < ? LIMIT 1000)", cutoffParam)
		if result.Error != nil {
			return result.Error
		}
		if result.RowsAffected < 1000 {
			return nil
		}
	}
}

// DeletePingRecords 删除指定任务的 ping 记录。
//
// 与 DeleteAllPingRecords 一致：命中 0 行不是错误。原实现在 RowsAffected == 0 时
// 返回 ErrRecordNotFound，还顺带把真正的 result.Error **吞掉**（那一行永远到不了）——
// 于是"删了个空任务"会报错，而"删除时数据库出错"反而可能被当成成功。
// review-2026-07-26 复审
func DeletePingRecords(id []uint) error {
	db := dbcore.GetDBInstance()
	result := db.Where("task_id IN ?", id).Delete(&models.PingRecord{})
	return result.Error
}

// DeleteAllPingRecords 清空 ping 记录表。
//
// 空表不是错误：这个函数被 60 秒一次的定时清理调用，原实现在 RowsAffected == 0 时
// 返回 ErrRecordNotFound，于是"本来就没有可删的记录"这个完全正常的状态，会让调用方
// 每分钟打一条错误日志。真正的错误只有 result.Error。review-2026-07-26 P2
func DeleteAllPingRecords() error {
	db := dbcore.GetDBInstance()
	result := db.Exec("DELETE FROM ping_records")
	return result.Error
}
func ReloadPingSchedule() error {
	db := dbcore.GetDBInstance()
	var pingTasks []models.PingTask
	if err := db.Find(&pingTasks).Error; err != nil {
		return err
	}
	return utils.ReloadPingSchedule(pingTasks)
}

func GetPingRecords(uuid string, taskId int, start, end time.Time) ([]models.PingRecord, error) {
	return getPingRecords(context.Background(), uuid, taskId, start, end, 0)
}

// GetPingRecordsLimited applies the result bound in SQL so public history
// requests never load an unbounded matching set before downsampling it.
func GetPingRecordsLimited(ctx context.Context, uuid string, taskId int, start, end time.Time, maxCount int) ([]models.PingRecord, error) {
	if maxCount <= 0 {
		return nil, nil
	}
	return getPingRecords(ctx, uuid, taskId, start, end, maxCount)
}

func getPingRecords(ctx context.Context, uuid string, taskId int, start, end time.Time, maxCount int) ([]models.PingRecord, error) {
	db := dbcore.GetDBInstance()
	var records []models.PingRecord
	dbQuery := db.WithContext(ctx).Model(&models.PingRecord{})
	if uuid != "" {
		dbQuery = dbQuery.Where("client = ?", uuid)
	}
	if taskId >= 0 {
		dbQuery = dbQuery.Where("task_id = ?", uint(taskId))
	}
	// review-2026-11-30 P1-8: bind LocalTime bounds for SQLite format/timezone accuracy.
	dbQuery = dbQuery.Where("time >= ? AND time <= ?", models.FromTime(start), models.FromTime(end)).Order("time DESC")
	if maxCount > 0 {
		dbQuery = dbQuery.Limit(maxCount)
	}
	if err := dbQuery.Find(&records).Error; err != nil {
		return nil, err
	}
	return records, nil
}

// GetPingRecordsByClients fetches ping records for multiple clients in a single query.
func GetPingRecordsByClients(uuids []string, start, end time.Time) ([]models.PingRecord, error) {
	if len(uuids) == 0 {
		return nil, nil
	}
	return PublicPingRecords(context.Background(), uuids, -1, start, end)
}

// PublicPingRecords bounds allocations and database time before application aggregation.
// Oversized windows fail explicitly instead of showing truncated statistics. R04.
const MaxPublicPingRecords = 50000

var ErrPingHistoryTooLarge = errors.New("ping history exceeds query budget; use fewer nodes or a shorter time range")

func PublicPingRecords(ctx context.Context, uuids []string, taskID int, start, end time.Time) ([]models.PingRecord, error) {
	if len(uuids) == 0 && taskID <= 0 {
		return nil, errors.New("a client or positive task ID is required")
	}
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	return queryPublicPingRecords(ctx, uuids, taskID, start, end)
}

// review-2026-09-20 R04-CI: keep the production deadline at the public boundary,
// so row-budget tests do not depend on scanning 50,001 rows within three seconds.
// review-2026-11-30 P1-8: bind LocalTime bounds for SQLite format/timezone accuracy.
func queryPublicPingRecords(ctx context.Context, uuids []string, taskID int, start, end time.Time) ([]models.PingRecord, error) {
	query := dbcore.GetDBInstance().WithContext(ctx).Model(&models.PingRecord{}).Where("time >= ? AND time <= ?", models.FromTime(start), models.FromTime(end))
	if len(uuids) > 0 {
		query = query.Where("client IN ?", uuids)
	}
	if taskID > 0 {
		query = query.Where("task_id = ?", taskID)
	}
	var records []models.PingRecord
	err := query.Order("time DESC").Limit(MaxPublicPingRecords + 1).Find(&records).Error
	if err != nil {
		return nil, err
	}
	if len(records) > MaxPublicPingRecords {
		return nil, ErrPingHistoryTooLarge
	}
	return records, nil
}
