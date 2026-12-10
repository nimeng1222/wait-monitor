package notification

import (
	"math"
	"net/http"
	"strings"

	"github.com/gin-gonic/gin"
	"github.com/wait/wait/api"
	"github.com/wait/wait/database/models"
	"github.com/wait/wait/database/notification"
	"github.com/wait/wait/utils/notifier"
)

func validateLoadRuleParams(metric string, threshold, ratio float32, interval int) (string, string) {
	normalized := strings.ToLower(strings.TrimSpace(metric))
	if !notifier.IsAllowedLoadMetric(normalized) {
		return "", "Invalid metric; allowed values are cpu, ram, load, disk, net_in, net_out, swap, temp, process, connections, connections_udp"
	}
	if math.IsNaN(float64(threshold)) || math.IsInf(float64(threshold), 0) || threshold < 0 {
		return "", "Threshold must be a finite non-negative number"
	}
	if math.IsNaN(float64(ratio)) || math.IsInf(float64(ratio), 0) || ratio <= 0 || ratio > 1 {
		return "", "Ratio must be between 0 and 1"
	}
	if interval > 4*60 || interval <= 0 {
		return "", "Interval must be between 1 and 240 minutes"
	}
	return normalized, ""
}

// POST body: clients []string, name string, metric string, threshold float32, ratio float32, interval int
func AddLoadNotification(c *gin.Context) {
	var req struct {
		Clients   []string `json:"clients" binding:"required"`
		Name      string   `json:"name"`
		Metric    string   `json:"metric" binding:"required"`
		Threshold float32  `json:"threshold" binding:"required"` // 阈值百分比
		Ratio     float32  `json:"ratio" binding:"required"`     // 达标时间比
		Interval  int      `json:"interval" binding:"required"`  // 间隔时间，单位秒
	}

	if err := c.ShouldBindJSON(&req); err != nil {
		api.RespondErrorInternal(c, http.StatusBadRequest, "Invalid request body", err)
		return
	}

	normalizedMetric, errMsg := validateLoadRuleParams(req.Metric, req.Threshold, req.Ratio, req.Interval)
	if errMsg != "" {
		api.RespondError(c, http.StatusBadRequest, errMsg)
		return
	}

	if taskID, err := notification.AddLoadNotification(req.Clients, req.Name, normalizedMetric, req.Threshold, req.Ratio, req.Interval); err != nil {
		api.RespondErrorInternal(c, http.StatusInternalServerError, "Request failed", err)
	} else {
		api.RespondSuccess(c, gin.H{"task_id": taskID})
	}
}

// POST body: id []uint
func DeleteLoadNotification(c *gin.Context) {
	var req struct {
		ID []uint `json:"id" binding:"required"`
	}
	if err := c.ShouldBindJSON(&req); err != nil {
		api.RespondErrorInternal(c, http.StatusBadRequest, "Invalid request body", err)
		return
	}
	// review-2026-11-30: return 400 instead of 500 on empty ID slice.
	if len(req.ID) == 0 {
		api.RespondError(c, http.StatusBadRequest, "At least one notification ID is required")
		return
	}

	if err := notification.DeleteLoadNotification(req.ID); err != nil {
		api.RespondErrorInternal(c, http.StatusInternalServerError, "Request failed", err)
	} else {
		api.RespondSuccess(c, nil)
	}
}

// POST body: id []uint, updates map[string]interface{}
func EditLoadNotification(c *gin.Context) {
	var req struct {
		Notifications []*models.LoadNotification `json:"notifications" binding:"required"`
	}

	if err := c.ShouldBindJSON(&req); err != nil {
		api.RespondError(c, http.StatusBadRequest, "Invalid request data")
		return
	}
	// review-2026-11-30: return 400 on empty slice and validate Ratio (0 < Ratio <= 1).
	if len(req.Notifications) == 0 {
		api.RespondError(c, http.StatusBadRequest, "At least one notification is required")
		return
	}

	// interval 校验（review-P1 #15）：EditLoadNotification 原先不校验 Interval，
	// 传 0 会在 ReloadLoadNotificationSchedule → time.NewTicker(0) panic（utils/notifier/load.go:60）。
	// 这里复用 AddLoadNotification 的同一规则（1-240 分钟、0 < Ratio <= 1），任何一条违规即整批拒绝，
	// 避免部分写入导致调度器状态不一致。
	for _, n := range req.Notifications {
		if n == nil {
			api.RespondError(c, http.StatusBadRequest, "Notification entry must not be null")
			return
		}
		normalizedMetric, errMsg := validateLoadRuleParams(n.Metric, n.Threshold, n.Ratio, n.Interval)
		if errMsg != "" {
			api.RespondError(c, http.StatusBadRequest, errMsg)
			return
		}
		n.Metric = normalizedMetric
	}

	if err := notification.EditLoadNotification(req.Notifications); err != nil {
		api.RespondErrorInternal(c, http.StatusInternalServerError, "Request failed", err)
	} else {
		// for _, notification := range req.Notifications {
		// 	notification.DeleteLoadNotification([]uint{notification.Id})
		// }
		api.RespondSuccess(c, nil)
	}
}

func GetAllLoadNotifications(c *gin.Context) {
	notifications, err := notification.GetAllLoadNotifications()
	if err != nil {
		api.RespondErrorInternal(c, http.StatusInternalServerError, "Request failed", err)
		return
	}

	api.RespondSuccess(c, notifications)
}
