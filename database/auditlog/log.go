package auditlog

import (
	"log/slog"
	"time"

	"github.com/wait/wait/database/dbcore"
	"github.com/wait/wait/database/models"
	logutil "github.com/wait/wait/utils/log"
)

func Log(ip, uuid, message, msgType string) {
	now := time.Now()
	db := dbcore.GetDBInstance()
	logEntry := &models.Log{
		IP:      ip,
		UUID:    uuid,
		Message: message,
		MsgType: msgType,
		Time:    models.FromTime(now),
	}
	if err := db.Create(logEntry).Error; err != nil {
		logutil.Error("AUDIT", "failed to persist audit log",
			slog.String("ip", ip),
			slog.String("uuid", uuid),
			slog.String("type", msgType),
			slog.String("message", message),
			slog.String("error", err.Error()),
		)
	}
}

func EventLog(eventType, message string) {
	Log("", "", message, eventType)
}

// Delete logs older than 30 days
func RemoveOldLogs() {
	db := dbcore.GetDBInstance()
	threshold := time.Now().AddDate(0, 0, -30)
	if err := db.Where("time < ?", threshold).Delete(&models.Log{}).Error; err != nil {
		logutil.Error("AUDIT", "failed to remove old audit logs",
			slog.String("threshold", threshold.Format(time.RFC3339)),
			slog.String("error", err.Error()),
		)
	}
}
