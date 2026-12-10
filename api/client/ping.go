package client

import (
	"errors"
	"net/http"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/wait/wait/api"
	"github.com/wait/wait/database/models"
	dmonitoring "github.com/wait/wait/database/monitoring"
	"github.com/wait/wait/database/tasks"
)

func GetPingTasks(c *gin.Context) {
	clientUUID := api.ClientUUIDFromContext(c)
	if clientUUID == "" {
		api.RespondError(c, http.StatusUnauthorized, "Unauthorized")
		return
	}

	result := tasks.GetPingTasksByClient(clientUUID)
	c.JSON(http.StatusOK, result)
}

func UploadPingResult(c *gin.Context) {
	clientUUID := api.ClientUUIDFromContext(c)
	if clientUUID == "" {
		api.RespondError(c, http.StatusUnauthorized, "Unauthorized")
		return
	}

	var req struct {
		TaskID     uint      `json:"task_id" binding:"required"`
		Value      int       `json:"value"`
		PingType   string    `json:"ping_type"`
		FinishedAt time.Time `json:"finished_at" binding:"required"`
	}
	api.ApplyRequestBodyLimit(c, 1<<20)
	if err := c.ShouldBindJSON(&req); err != nil {
		api.RespondErrorInternal(c, http.StatusBadRequest, "Invalid request", err)
		return
	}

	record := models.PingRecord{
		Client: clientUUID,
		TaskId: req.TaskID,
		Value:  req.Value,
		Time:   models.FromTime(req.FinishedAt),
	}
	// review-2026-12-10: enqueue ping records for batched persistence; handle
	// full queue gracefully with a rate-limited warning without breaking alerting.
	if err := savePingRecordAsyncFn(record); err != nil {
		if errors.Is(err, tasks.ErrInvalidPingResult) {
			api.RespondError(c, 400, err.Error())
			return
		}
		if errors.Is(err, tasks.ErrPingRateLimited) {
			api.RespondError(c, 429, err.Error())
			return
		}
		if errors.Is(err, tasks.ErrPingQueueFull) {
			logPingQueueFullWarn("rest", clientUUID)
		} else {
			api.RespondErrorInternal(c, http.StatusInternalServerError, "Failed to save ping result", err)
			return
		}
	}
	if err := dmonitoring.RecordPingResult(req.TaskID, clientUUID, req.Value, time.Now()); err != nil {
		api.RespondErrorInternal(c, http.StatusInternalServerError, "Failed to record ping incident", err)
		return
	}

	c.JSON(http.StatusOK, gin.H{"status": "success"})
}
