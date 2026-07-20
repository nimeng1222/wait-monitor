package tasks

import (
	"time"

	"github.com/wait/wait/database/dbcore"
	"github.com/wait/wait/database/models"
	"github.com/wait/wait/utils"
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
	if result.RowsAffected == 0 {
		return gorm.ErrRecordNotFound
	}
	ReloadPingSchedule()
	return result.Error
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

// SavePingRecord 写入一条 ping 结果。HTTP（UploadPingResult）与 WS（ping_result）
// 两条上报路径都经过此函数。
// FinishedAt 来自 agent 上报，时钟异常/恶意的 agent 可写入未来时间戳，导致记录
// 永远清不掉（清理用 time < cutoff）且污染统计（review-P2 #41）。这里统一把
// 未来时间戳 clamp 到服务端 now，两处调用方不再各自重复 clamp。
// 注：task_id 无对应 PingTask 时记录仍会写入（SQLite 未启用外键约束），与历史行为一致。
func SavePingRecord(record models.PingRecord) error {
	db := dbcore.GetDBInstance()
	if now := time.Now(); record.Time.ToTime().After(now) {
		record.Time = models.FromTime(now)
	}
	return db.Create(&record).Error
}

func DeletePingRecordsBefore(time time.Time) error {
	db := dbcore.GetDBInstance()
	err := db.Where("time < ?", time).Delete(&models.PingRecord{}).Error
	return err
}

func DeletePingRecords(id []uint) error {
	db := dbcore.GetDBInstance()
	result := db.Where("task_id IN ?", id).Delete(&models.PingRecord{})
	if result.RowsAffected == 0 {
		return gorm.ErrRecordNotFound
	}
	return result.Error
}

func DeleteAllPingRecords() error {
	db := dbcore.GetDBInstance()
	result := db.Exec("DELETE FROM ping_records")
	if result.RowsAffected == 0 {
		return gorm.ErrRecordNotFound
	}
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
	db := dbcore.GetDBInstance()
	var records []models.PingRecord
	dbQuery := db.Model(&models.PingRecord{})
	if uuid != "" {
		dbQuery = dbQuery.Where("client = ?", uuid)
	}
	if taskId >= 0 {
		dbQuery = dbQuery.Where("task_id = ?", uint(taskId))
	}
	if err := dbQuery.Where("time >= ? AND time <= ?", start, end).Order("time DESC").Find(&records).Error; err != nil {
		return nil, err
	}
	return records, nil
}

// GetPingRecordsByClients fetches ping records for multiple clients in a single query.
func GetPingRecordsByClients(uuids []string, start, end time.Time) ([]models.PingRecord, error) {
	if len(uuids) == 0 {
		return nil, nil
	}
	db := dbcore.GetDBInstance()
	var records []models.PingRecord
	if err := db.Model(&models.PingRecord{}).
		Where("client IN ? AND time >= ? AND time <= ?", uuids, start, end).
		Order("time DESC").
		Find(&records).Error; err != nil {
		return nil, err
	}
	return records, nil
}
