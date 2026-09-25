package cmd

import (
	"context"
	"log"
	"time"

	"github.com/wait/wait/api"
	"github.com/wait/wait/config"
	"github.com/wait/wait/database/accounts"
	"github.com/wait/wait/database/auditlog"
	"github.com/wait/wait/database/dbcore"
	d_notification "github.com/wait/wait/database/notification"
	"github.com/wait/wait/database/records"
	"github.com/wait/wait/database/tasks"
	"github.com/wait/wait/utils/messageSender"
	"github.com/wait/wait/utils/notifier"
	"github.com/wait/wait/utils/synthetic"
)

// DoScheduledWork runs all periodic background tasks.
// Extracted from server.go to reduce startup/routing complexity.
func DoScheduledWork(ctx context.Context) {
	tasks.ReloadPingSchedule()
	d_notification.ReloadLoadNotificationSchedule()
	go synthetic.Run(ctx)

	// records.CompactRecord() // called on tick, not startup
	go notifier.CheckExpireScheduledWork(ctx)

	// 第二期：告警持续未恢复达到 route 配置时长后升级到第二渠道。
	// 内联评估只覆盖有自然发送点的来源，巡检兜底 offline 这类一次性通知。
	go messageSender.RunEscalationSweep(ctx)

	// 30 分钟一次的重清理（DELETE 四张表 + 压缩 + auditlog）放在独立 goroutine，
	// 不再阻塞每分钟的 SaveClientReportToDB（drain）。
	// 原设计两者共用一个 select 串行执行，清理大表跑起来会卡住 drain，
	// api.Records 由 drain 做分钟裁剪；将重清理隔离后也能避免缓存触及全局硬上限，
	// 或历史图表因过时样本被裁掉而出现缺口（review-P0 #1 / review-2026-08-16 P1-9）。
	go runHeavyCleanup(ctx)

	minute := time.NewTicker(60 * time.Second)
	defer minute.Stop()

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

// runHeavyCleanup 每 30 分钟跑一次重清理任务，与 drain 循环解耦。
// 即使单轮清理耗时超过 60s，也不会阻塞 SaveClientReportToDB，避免历史数据缺口。
// 清理函数内部已对 error 打日志，这里不需要再处理。
func runHeavyCleanup(ctx context.Context) {
	ticker := time.NewTicker(30 * time.Minute)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			runHeavyCleanupOnce(ctx)
		}
	}
}

// runHeavyCleanupOnce 抽出来便于测试与未来手工触发。
func runHeavyCleanupOnce(ctx context.Context) {
	cfg, err := config.GetManyAs[config.Legacy]()
	if err != nil {
		log.Printf("[scheduled] heavy cleanup: load legacy config failed, skip: %v", err)
		return
	}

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
	// tasks 表本身（models.Task）历史无清理，会无限堆积。补一个同 cutoff 的清理
	// （review-P0 #4）。task_results 和 tasks 用同一保留窗口，语义一致。
	if err := tasks.ClearTasksByTimeBefore(cutoff); err != nil {
		log.Printf("[scheduled] ClearTasksByTimeBefore failed: %v", err)
	}
	pingCutoff := time.Now().Add(-time.Hour * time.Duration(cfg.PingRecordPreserveTime))
	if err := tasks.DeletePingRecordsBefore(pingCutoff); err != nil {
		log.Printf("[scheduled] DeletePingRecordsBefore failed: %v", err)
	}
	auditlog.RemoveOldLogs()
	// 清理过期 session（review-P1 #12）。历史只在被访问时删，长期运行会堆积。
	if err := accounts.DeleteExpiredSessions(); err != nil {
		log.Printf("[scheduled] DeleteExpiredSessions failed: %v", err)
	}
	// 大量 DELETE 之后跑一次 incremental_vacuum 回收磁盘空间（review-P1 #11）。
	// 对 auto_vacuum=INCREMENTAL 的库生效；对老库（NONE）是 no-op，无副作用。
	dbcore.RunIncrementalVacuum()
}
