package admin

import (
	"strconv"
	"strings"

	"github.com/gin-gonic/gin"
	"github.com/wait/wait/api"
	"github.com/wait/wait/database/models"
	"github.com/wait/wait/database/tasks"
)

func GetTasks(c *gin.Context) {
	dbTasks, err := tasks.GetTasks(tasks.TaskQueryOptions{
		Limit:       parseTaskListLimit(c.Query("limit")),
		RiskLevel:   c.Query("risk_level"),
		RequestedBy: c.Query("requested_by"),
		Client:      c.Query("client"),
		Keyword:     c.Query("keyword"),
	})
	if err != nil {
		api.RespondErrorInternal(c, 500, "Failed to retrieve tasks", err)
		return
	}
	responseTasks := make([]gin.H, 0, len(dbTasks))
	taskIds := make([]string, 0, len(dbTasks))
	for _, t := range dbTasks {
		taskIds = append(taskIds, t.TaskId)
	}
	// 批量取结果并按 task_id 分组，消除 N+1（review-fix P-H2）。
	resultsByTask, err := tasks.GetTaskResultsByTaskIds(taskIds)
	if err != nil {
		api.RespondErrorInternal(c, 500, "Failed to retrieve task results", err)
		return
	}
	for _, t := range dbTasks {
		responseTasks = append(responseTasks, buildTaskResponse(t, resultsByTask[t.TaskId]))
	}
	api.RespondSuccess(c, responseTasks)
}

func GetTaskById(c *gin.Context) {
	taskId := c.Param("task_id")
	if taskId == "" {
		api.RespondError(c, 400, "Task ID is required")
		return
	}
	task, err := tasks.GetTaskByTaskId(taskId)
	if err != nil {
		api.RespondErrorInternal(c, 500, "Failed to retrieve task", err)
		return
	}
	if task == nil {
		api.RespondError(c, 404, "Task not found")
		return
	}
	results, err := tasks.GetTaskResultsByTaskId(taskId)
	if err != nil {
		api.RespondErrorInternal(c, 500, "Failed to retrieve task results", err)
		return
	}
	api.RespondSuccess(c, buildTaskResponse(*task, results))
}

func GetTasksByClientId(c *gin.Context) {
	clientId := c.Param("uuid")
	if clientId == "" {
		api.RespondError(c, 400, "Client ID is required")
		return
	}
	tasks, err := tasks.GetTasksByClientId(clientId)
	if err != nil {
		api.RespondErrorInternal(c, 500, "Failed to retrieve tasks", err)
		return
	}
	if len(tasks) == 0 {
		api.RespondError(c, 404, "No tasks found for this client")
		return
	}
	api.RespondSuccess(c, tasks)
}

func GetSpecificTaskResult(c *gin.Context) {
	taskId := c.Param("task_id")
	clientId := c.Param("uuid")
	if taskId == "" || clientId == "" {
		api.RespondError(c, 400, "Task ID and Client ID are required")
		return
	}
	result, err := tasks.GetSpecificTaskResult(taskId, clientId)
	if err != nil {
		api.RespondErrorInternal(c, 500, "Failed to retrieve task result", err)
		return
	}
	if result == nil {
		api.RespondError(c, 404, "No result found for this task and client")
		return
	}
	api.RespondSuccess(c, result)
}

// Param: task_id
func GetTaskResultsByTaskId(c *gin.Context) {
	taskId := c.Param("task_id")
	if taskId == "" {
		api.RespondError(c, 400, "Task ID is required")
		return
	}
	results, err := tasks.GetTaskResultsByTaskId(taskId)
	if err != nil {
		api.RespondErrorInternal(c, 500, "Failed to retrieve task results", err)
		return
	}
	if len(results) == 0 {
		api.RespondError(c, 404, "No results found for this task")
		return
	}
	api.RespondSuccess(c, results)
}

func parseTaskListLimit(value string) int {
	value = strings.TrimSpace(value)
	if value == "" {
		return 0
	}
	limit, err := strconv.Atoi(value)
	if err != nil || limit <= 0 {
		return 0
	}
	if limit > 100 {
		return 100
	}
	return limit
}

func buildTaskResponse(task models.Task, results []models.TaskResult) gin.H {
	filteredResults := make([]gin.H, 0, len(results))
	clients := []string(task.Clients)
	if clients == nil {
		clients = []string{}
	}
	successCount := 0
	failedCount := 0
	pendingCount := 0

	for _, r := range results {
		filteredResults = append(filteredResults, gin.H{
			"client":      r.Client,
			"result":      r.Result,
			"exit_code":   r.ExitCode,
			"finished_at": r.FinishedAt,
			"created_at":  r.CreatedAt,
		})

		if r.FinishedAt == nil {
			pendingCount++
			continue
		}
		if r.ExitCode != nil && *r.ExitCode == 0 {
			successCount++
			continue
		}
		failedCount++
	}

	finishedCount := successCount + failedCount
	status := "pending"
	switch {
	case len(results) == 0 || finishedCount == 0:
		status = "pending"
	case pendingCount > 0:
		status = "running"
	case failedCount == 0:
		status = "success"
	case successCount == 0:
		status = "failed"
	default:
		status = "partial"
	}

	return gin.H{
		"task_id":         task.TaskId,
		"clients":         clients,
		"command":         task.Command,
		"reason":          task.Reason,
		"risk_level":      task.RiskLevel,
		"requested_by":    task.RequestedBy,
		"request_ip":      task.RequestIP,
		"created_at":      task.CreatedAt,
		"status":          status,
		"requested_count": len(task.Clients),
		"finished_count":  finishedCount,
		"success_count":   successCount,
		"failed_count":    failedCount,
		"pending_count":   pendingCount,
		"results":         filteredResults,
	}
}

func GetAllTaskResultByUUID(c *gin.Context) {
	clientId := c.Param("uuid")
	if clientId == "" {
		api.RespondError(c, 400, "Client ID is required")
		return
	}
	results, err := tasks.GetAllTasksResultByUUID(clientId)
	if err != nil {
		api.RespondErrorInternal(c, 500, "Failed to retrieve tasks", err)
		return
	}
	if len(results) == 0 {
		api.RespondError(c, 404, "No tasks found for this client")
		return
	}
	api.RespondSuccess(c, results)
}
