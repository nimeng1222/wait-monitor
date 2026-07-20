package tasks

import (
	"errors"
	"strings"
	"time"

	"github.com/wait/wait/database/dbcore"
	"github.com/wait/wait/database/models"
	"gorm.io/gorm"
)

type CreateTaskOptions struct {
	Reason      string
	RiskLevel   string
	RequestedBy string
	RequestIP   string
	CreatedAt   models.LocalTime
}

type TaskQueryOptions struct {
	Limit       int
	RiskLevel   string
	RequestedBy string
	Client      string
	Keyword     string
}

var ErrTaskResultNotFound = errors.New("task result not found")

func CreateTask(taskId string, clients []string, command string, opts CreateTaskOptions) error {
	db := dbcore.GetDBInstance()
	createdAt := opts.CreatedAt
	if time.Time(createdAt).IsZero() {
		createdAt = models.FromTime(time.Now())
	}
	// Create a new task in the database with clients as JSON array
	task := models.Task{
		TaskId:      taskId,
		Clients:     models.StringArray(clients),
		Command:     command,
		Reason:      opts.Reason,
		RiskLevel:   opts.RiskLevel,
		RequestedBy: opts.RequestedBy,
		RequestIP:   opts.RequestIP,
		CreatedAt:   createdAt,
	}
	var taskResults []models.TaskResult
	for _, client := range clients {
		taskResults = append(taskResults, models.TaskResult{
			TaskId:     taskId,
			Client:     client,
			Result:     "",
			ExitCode:   nil,
			FinishedAt: nil,
			CreatedAt:  createdAt,
		})
	}
	return db.Transaction(func(tx *gorm.DB) error {
		if err := tx.Create(&task).Error; err != nil {
			return err
		}
		if len(taskResults) > 0 {
			if err := tx.Create(&taskResults).Error; err != nil {
				return err
			}
		}
		return nil
	})
}
func GetTaskByTaskId(taskId string) (*models.Task, error) {
	var task models.Task
	if err := dbcore.GetDBInstance().Where("task_id = ?", taskId).First(&task).Error; err != nil {
		return nil, err
	}
	return &task, nil
}
func GetTasksByClientId(clientId string) ([]models.Task, error) {
	var tasks []models.Task
	db := dbcore.GetDBInstance()
	query := db.Model(&models.Task{}).
		Distinct("tasks.*").
		Joins("JOIN task_results ON task_results.task_id = tasks.task_id").
		Where("task_results.client = ?", clientId)
	if err := query.Find(&tasks).Error; err != nil {
		return nil, err
	}
	return tasks, nil
}

func GetSpecificTaskResult(taskId, clientId string) (*models.TaskResult, error) {
	var result models.TaskResult
	if err := dbcore.GetDBInstance().Where("task_id = ? AND client = ?", taskId, clientId).First(&result).Error; err != nil {
		return nil, err
	}
	return &result, nil
}

func GetAllTasksResultByUUID(uuid string) ([]models.TaskResult, error) {
	var results []models.TaskResult
	if err := dbcore.GetDBInstance().Where("client = ?", uuid).Find(&results).Error; err != nil {
		return nil, err
	}
	return results, nil
}
func GetTasks(opts TaskQueryOptions) ([]models.Task, error) {
	var tasks []models.Task
	query := dbcore.GetDBInstance().Model(&models.Task{}).Order("created_at DESC")

	if riskLevel := strings.TrimSpace(opts.RiskLevel); riskLevel != "" {
		query = query.Where("LOWER(risk_level) = ?", strings.ToLower(riskLevel))
	}
	if requestedBy := strings.TrimSpace(opts.RequestedBy); requestedBy != "" {
		query = query.Where("requested_by = ?", requestedBy)
	}
	if client := strings.TrimSpace(opts.Client); client != "" {
		query = query.Joins("JOIN task_results ON task_results.task_id = tasks.task_id").Where("task_results.client = ?", client).Distinct("tasks.*")
	}
	if keyword := strings.TrimSpace(opts.Keyword); keyword != "" {
		likeKeyword := "%" + strings.ToLower(keyword) + "%"
		query = query.Where(
			"LOWER(tasks.task_id) LIKE ? OR LOWER(tasks.command) LIKE ? OR LOWER(tasks.reason) LIKE ? OR LOWER(tasks.request_ip) LIKE ?",
			likeKeyword,
			likeKeyword,
			likeKeyword,
			likeKeyword,
		)
	}
	if opts.Limit > 0 {
		query = query.Limit(opts.Limit)
	}

	if err := query.Find(&tasks).Error; err != nil {
		return nil, err
	}
	return tasks, nil
}

func GetAllTasks() ([]models.Task, error) {
	return GetTasks(TaskQueryOptions{})
}

func GetTaskResultsByTaskId(taskId string) ([]models.TaskResult, error) {
	var results []models.TaskResult
	if err := dbcore.GetDBInstance().Where("task_id = ?", taskId).Find(&results).Error; err != nil {
		return nil, err
	}
	return results, nil
}

// GetTaskResultsByTaskIds 一次性批量取多个任务的结果并按 task_id 分组，
// 消除 GetTasks handler 逐任务查询的 N+1（review-fix P-H2）。
func GetTaskResultsByTaskIds(taskIds []string) (map[string][]models.TaskResult, error) {
	grouped := make(map[string][]models.TaskResult, len(taskIds))
	if len(taskIds) == 0 {
		return grouped, nil
	}
	var results []models.TaskResult
	if err := dbcore.GetDBInstance().Where("task_id IN ?", taskIds).Find(&results).Error; err != nil {
		return nil, err
	}
	for _, r := range results {
		grouped[r.TaskId] = append(grouped[r.TaskId], r)
	}
	return grouped, nil
}
func DeleteTaskByTaskId(taskId string) error {
	return dbcore.GetDBInstance().Where("task_id = ?", taskId).Delete(&models.Task{}).Error
}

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
	return dbcore.GetDBInstance().Where("created_at < ?", before).Delete(&models.TaskResult{}).Error
}

// ClearTasksByTimeBefore 清理创建时间早于 before 的 Task 记录。
// 历史上只清理了 task_results，tasks 表本身会无限堆积（review-P0 #4）。
// 用与 ClearTaskResultsByTimeBefore 一致的 created_at 维度，语义对齐。
// 注意：分批删除由 DeleteRecordBefore 类的策略负责，这里仍走 GORM 单条 Delete
// （Task 表数据量通常远小于 records，单事务删除可接受）。
func ClearTasksByTimeBefore(before time.Time) error {
	return dbcore.GetDBInstance().Where("created_at < ?", before).Delete(&models.Task{}).Error
}
