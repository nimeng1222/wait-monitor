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
	go notifier.CheckExpireScheduledWork(ctx)

	ticker := time.NewTicker(30 * time.Minute)
	minute := time.NewTicker(60 * time.Second)

	for {
		cfg, err := config.GetManyAs[config.Legacy]()
		if err != nil {
			// 配置加载失败时跳过本轮：零值 cfg 会导致 RecordEnabled=false 触发误删记录、
			// RecordPreserveTime=0 导致 cutoff=now() 删除全部过期数据（audit-H2）。
			log.Printf("[scheduled] load legacy config failed, skip this cycle: %v", err)
			select {
			case <-ctx.Done():
				return
			case <-time.After(30 * time.Second):
			}
			continue
		}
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
