package cmd

import (
	"context"
	"log"
	"time"

	"github.com/wait/wait/api"
	"github.com/wait/wait/config"
	"github.com/wait/wait/database/auditlog"
	d_notification "github.com/wait/wait/database/notification"
	"github.com/wait/wait/database/records"
	"github.com/wait/wait/database/tasks"
	"github.com/wait/wait/utils/notifier"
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
			cutoff := time.Now().Add(-time.Hour * time.Duration(cfg.RecordPreserveTime))
			if err := records.DeleteRecordBefore(cutoff); err != nil {
				log.Printf("[scheduled] DeleteRecordBefore failed: %v", err)
			}
			if err := records.CompactRecord(); err != nil {
				log.Printf("[scheduled] CompactRecord failed: %v", err)
			}
			if err := tasks.ClearTaskResultsByTimeBefore(cutoff); err != nil {
				log.Printf("[scheduled] ClearTaskResultsByTimeBefore failed: %v", err)
			}
			pingCutoff := time.Now().Add(-time.Hour * time.Duration(cfg.PingRecordPreserveTime))
			if err := tasks.DeletePingRecordsBefore(pingCutoff); err != nil {
				log.Printf("[scheduled] DeletePingRecordsBefore failed: %v", err)
			}
			auditlog.RemoveOldLogs()
		case <-minute.C:
			if err := api.SaveClientReportToDB(); err != nil {
				log.Printf("[scheduled] SaveClientReportToDB failed: %v", err)
			}
			if !cfg.RecordEnabled {
				if err := records.DeleteAll(); err != nil {
					log.Printf("[scheduled] DeleteAll records failed: %v", err)
				}
				if err := tasks.DeleteAllPingRecords(); err != nil {
					log.Printf("[scheduled] DeleteAllPingRecords failed: %v", err)
				}
			}
			go notifier.CheckTraffic()
		}
	}
}
