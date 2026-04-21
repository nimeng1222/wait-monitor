package client

import (
	"errors"
	"net/http"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/wait/wait/database/models"
	"github.com/wait/wait/database/tasks"
)

func TaskResult(c *gin.Context) {
	// 使用 IdentityMiddleware 已注入的 client_uuid，不再读取 query token
	clientUUID, exists := c.Get("client_uuid")
	if !exists {
		c.JSON(http.StatusUnauthorized, gin.H{"status": "error", "message": "Unauthorized: missing client identity"})
		return
	}
	clientId, ok := clientUUID.(string)
	if !ok || clientId == "" {
		c.JSON(http.StatusUnauthorized, gin.H{"status": "error", "message": "Unauthorized: invalid client identity"})
		return
	}

	var req struct {
		TaskId     string    `json:"task_id" binding:"required"`
		Result     string    `json:"result" binding:"required"`
		ExitCode   int       `json:"exit_code"`
		FinishedAt time.Time `json:"finished_at" binding:"required"`
	}
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(400, gin.H{"status": "error", "message": "Invalid request"})
		return
	}

	if err := tasks.SaveTaskResult(req.TaskId, clientId, req.Result, req.ExitCode, models.FromTime(req.FinishedAt)); err != nil {
		if errors.Is(err, tasks.ErrTaskResultNotFound) {
			c.JSON(http.StatusNotFound, gin.H{"status": "error", "message": "Task result record not found"})
			return
		}
		c.JSON(http.StatusInternalServerError, gin.H{"status": "error", "message": "Failed to update task result: " + err.Error()})
		return
	}

	c.JSON(200, gin.H{"status": "success", "message": "Task result updated successfully"})
}
