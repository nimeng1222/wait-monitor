package cmd

import (
	"context"
	"time"

	"github.com/wait/wait/config"
	"github.com/wait/wait/database/records"
	"github.com/wait/wait/database/tasks"
	d_notification "github.com/wait/wait/database/notification"
	"github.com/wait/wait/utils/notifier"
	"github.com/wait/wait/api"
	"github.com/wait/wait/database/auditlog"
)

// DoScheduledWork runs all periodic background tasks.
// Extracted from server.go to reduce startup/routing complexity.
func DoScheduledWork(ctx context.Context) {
	tasks.ReloadPingSchedule()
	d_notification.ReloadLoadNotificationSchedule()

	// records.CompactRecord() // called on tick, not startup
	go notifier.CheckExpireScheduledWork()

	ticker := time.NewTicker(30 * time.Minute)
	minute := time.NewTicker(60 * time.Second)

	for {
		cfg, _ := config.GetManyAs[config.Legacy]()
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			records.DeleteRecordBefore(time.Now().Add(-time.Hour * time.Duration(cfg.RecordPreserveTime)))
			records.CompactRecord()
			tasks.ClearTaskResultsByTimeBefore(time.Now().Add(-time.Hour * time.Duration(cfg.RecordPreserveTime)))
			tasks.DeletePingRecordsBefore(time.Now().Add(-time.Hour * time.Duration(cfg.PingRecordPreserveTime)))
			auditlog.RemoveOldLogs()
		case <-minute.C:
			api.SaveClientReportToDB()
			if !cfg.RecordEnabled {
				records.DeleteAll()
				tasks.DeleteAllPingRecords()
			}
			go notifier.CheckTraffic()
		}
	}
}