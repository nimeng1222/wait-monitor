package admin

import (
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/gin-gonic/gin"
	"github.com/wait/wait/api"
	"github.com/wait/wait/database/models"
	"github.com/wait/wait/database/tasks"
)

const (
	minPingTaskIntervalSeconds = 10
	maxPingTaskIntervalSeconds = 86400
	maxPingTaskNameRunes       = 128
	maxPingTaskTargetLen       = 2048
)

func hasControlRune(s string) bool {
	for _, r := range s {
		if r < 0x20 || r == 0x7f {
			return true
		}
	}
	return false
}

// validatePingTaskFields validates ping task parameters on create/edit.
// review-2026-12-10
func validatePingTaskFields(name, target, taskType string, interval int) (cleanName, cleanTarget, cleanType string, err error) {
	cleanName = strings.TrimSpace(name)
	if cleanName == "" || utf8.RuneCountInString(cleanName) > maxPingTaskNameRunes || hasControlRune(cleanName) {
		return "", "", "", fmt.Errorf("name must be 1-%d characters with no control characters", maxPingTaskNameRunes)
	}
	cleanTarget = strings.TrimSpace(target)
	if cleanTarget == "" || len(cleanTarget) > maxPingTaskTargetLen || hasControlRune(cleanTarget) {
		return "", "", "", fmt.Errorf("target must be 1-%d bytes with no control characters", maxPingTaskTargetLen)
	}
	cleanType = strings.ToLower(strings.TrimSpace(taskType))
	switch cleanType {
	case "icmp", "tcp", "http":
	default:
		return "", "", "", fmt.Errorf("type must be one of icmp, tcp, http")
	}
	if interval < minPingTaskIntervalSeconds || interval > maxPingTaskIntervalSeconds {
		return "", "", "", fmt.Errorf("interval must be between %d and %d seconds", minPingTaskIntervalSeconds, maxPingTaskIntervalSeconds)
	}
	return cleanName, cleanTarget, cleanType, nil
}

// POST body: clients []string, target, task_type string, interval int
func AddPingTask(c *gin.Context) {
	var req struct {
		Clients  []string `json:"clients" binding:"required"`
		Name     string   `json:"name" binding:"required"`
		Target   string   `json:"target" binding:"required"`
		TaskType string   `json:"type" binding:"required"`     // icmp, tcp, http
		Interval int      `json:"interval" binding:"required"` // 间隔时间，单位秒
	}

	if err := c.ShouldBindJSON(&req); err != nil {
		api.RespondErrorInternal(c, http.StatusBadRequest, "Invalid request body", err)
		return
	}
	name, target, taskType, err := validatePingTaskFields(req.Name, req.Target, req.TaskType, req.Interval)
	if err != nil {
		api.RespondError(c, http.StatusBadRequest, err.Error())
		return
	}

	if taskID, err := tasks.AddPingTask(req.Clients, name, target, taskType, req.Interval); err != nil {
		api.RespondErrorInternal(c, http.StatusInternalServerError, "Request failed", err)
	} else {
		tasks.InvalidatePingTaskMembershipCache()
		api.RespondSuccess(c, gin.H{"task_id": taskID})
	}
}

// POST body: id []uint
func DeletePingTask(c *gin.Context) {
	var req struct {
		ID []uint `json:"id" binding:"required"`
	}
	if err := c.ShouldBindJSON(&req); err != nil {
		api.RespondErrorInternal(c, http.StatusBadRequest, "Invalid request body", err)
		return
	}
	if len(req.ID) == 0 {
		api.RespondError(c, http.StatusBadRequest, "Task IDs cannot be empty")
		return
	}

	if err := tasks.DeletePingTask(req.ID); err != nil {
		api.RespondErrorInternal(c, http.StatusInternalServerError, "Request failed", err)
	} else {
		tasks.InvalidatePingTaskMembershipCache()
		api.RespondSuccess(c, nil)
	}
}

// POST body: tasks []*models.PingTask
func EditPingTask(c *gin.Context) {
	var req struct {
		Tasks []*models.PingTask `json:"tasks" binding:"required"`
	}

	if err := c.ShouldBindJSON(&req); err != nil {
		api.RespondError(c, http.StatusBadRequest, "Invalid request data")
		return
	}
	if len(req.Tasks) == 0 {
		api.RespondError(c, http.StatusBadRequest, "Tasks cannot be empty")
		return
	}
	for _, task := range req.Tasks {
		if task == nil || task.Id == 0 {
			api.RespondError(c, http.StatusBadRequest, "Each task must have a valid id")
			return
		}
		name, target, taskType, err := validatePingTaskFields(task.Name, task.Target, task.Type, task.Interval)
		if err != nil {
			api.RespondError(c, http.StatusBadRequest, err.Error())
			return
		}
		task.Name = name
		task.Target = target
		task.Type = taskType
	}

	if err := tasks.EditPingTask(req.Tasks); err != nil {
		api.RespondErrorInternal(c, http.StatusInternalServerError, "Request failed", err)
	} else {
		tasks.InvalidatePingTaskMembershipCache()
		api.RespondSuccess(c, nil)
	}
}

func GetAllPingTasks(c *gin.Context) {
	tasks, err := tasks.GetAllPingTasks()
	if err != nil {
		api.RespondErrorInternal(c, http.StatusInternalServerError, "Request failed", err)
		return
	}

	api.RespondSuccess(c, tasks)
}

func OrderPingTask(c *gin.Context) {
	var req map[string]int
	if err := c.ShouldBindJSON(&req); err != nil {
		api.RespondErrorInternal(c, http.StatusBadRequest, "Invalid or missing request body", err)
		return
	}

	order := make(map[uint]int, len(req))
	for idStr, weight := range req {
		id, err := strconv.ParseUint(idStr, 10, 64)
		if err != nil {
			// review-2026-12-10: do not echo raw unescaped input in error messages.
			api.RespondError(c, http.StatusBadRequest, "Invalid task id")
			return
		}
		order[uint(id)] = weight
	}

	if err := tasks.UpdatePingTaskOrder(order); err != nil {
		api.RespondErrorInternal(c, http.StatusInternalServerError, "Request failed", err)
		return
	}

	api.RespondSuccess(c, nil)
}
