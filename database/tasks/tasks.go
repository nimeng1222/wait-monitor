package tasks

import (
	"errors"
	"time"

	"github.com/wait/wait/database/dbcore"
	"github.com/wait/wait/database/models"
)

var ErrTaskResultNotFound = errors.New("task result not found")

// SaveTaskResult 更新已有任务结果行。远程 exec 已整体移除，不再产生新任务；
// 该函数仅服务保留的 POST /api/clients/task/result 上报入口（老版本 agent 仍在用），
// 查不到对应行时返回 ErrTaskResultNotFound。review-2026-10-05
func SaveTaskResult(taskId, clientId, result string, exitCode int, timestamp models.LocalTime) error {
	updateResult := dbcore.GetDBInstance().
		Model(&models.TaskResult{}).
		Where("task_id = ? AND client = ?", taskId, clientId).
		Updates(map[string]interface{}{
			"result":      result,
			"exit_code":   exitCode,
			"finished_at": timestamp,
		})
	if updateResult.Error != nil {
		return updateResult.Error
	}
	if updateResult.RowsAffected == 0 {
		return ErrTaskResultNotFound
	}
	return nil
}

func ClearTaskResultsByTimeBefore(before time.Time) error {
	// review-2026-11-30 P1-8: bind LocalTime cutoff for SQLite format/timezone accuracy.
	return dbcore.GetDBInstance().Where("created_at < ?", models.FromTime(before)).Delete(&models.TaskResult{}).Error
}

// ClearTasksByTimeBefore 清理创建时间早于 before 的 Task 记录。
// 历史上只清理了 task_results，tasks 表本身会无限堆积（review-P0 #4）。
// 用与 ClearTaskResultsByTimeBefore 一致的 created_at 维度，语义对齐。
// 注意：分批删除由 DeleteRecordBefore 类的策略负责，这里仍走 GORM 单条 Delete
// （Task 表数据量通常远小于 records，单事务删除可接受）。
func ClearTasksByTimeBefore(before time.Time) error {
	// review-2026-11-30 P1-8: bind LocalTime cutoff for SQLite format/timezone accuracy.
	return dbcore.GetDBInstance().Where("created_at < ?", models.FromTime(before)).Delete(&models.Task{}).Error
}
