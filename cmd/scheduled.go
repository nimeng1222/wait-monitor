package cmd

import (
	"context"
	"log"
	"sync"
	"time"

	"github.com/wait/wait/api"
	"github.com/wait/wait/config"
	"github.com/wait/wait/database/accounts"
	"github.com/wait/wait/database/auditlog"
	"github.com/wait/wait/database/dbcore"
	dmonitoring "github.com/wait/wait/database/monitoring"
	d_notification "github.com/wait/wait/database/notification"
	"github.com/wait/wait/database/records"
	"github.com/wait/wait/database/tasks"
	"github.com/wait/wait/database/trafficstate"
	"github.com/wait/wait/utils"
	"github.com/wait/wait/utils/messageSender"
	"github.com/wait/wait/utils/notifier"
	"github.com/wait/wait/utils/synthetic"
)

// trafficFlushWG tracks the periodic traffic-state flush goroutine so graceful
// shutdown can wait for it to stop before running the final synchronous flush
// after HTTP requests finish draining. review-2026-11-30 P2-5
// scheduledWorkWG tracks DoScheduledWork and its periodic background workers
// (including heavy cleanup) so shutdown waits cleanly before closing SQLite.
// review-2026-12-10
var (
	trafficFlushWG  sync.WaitGroup
	scheduledWorkWG sync.WaitGroup
)

func waitTrafficFlush() {
	trafficFlushWG.Wait()
}

func waitScheduledWork() {
	scheduledWorkWG.Wait()
}

// DoScheduledWork runs all periodic background tasks.
// Extracted from server.go to reduce startup/routing complexity.
func DoScheduledWork(ctx context.Context) {
	// review-2026-11-30 P2-12/P2-14: bind shutdown ctx so ping and load
	// notification scheduler loops exit cleanly on shutdown.
	utils.SetPingScheduleContext(ctx)
	defer utils.StopPingSchedule()
	notifier.SetLoadNotificationContext(ctx)
	defer notifier.StopLoadNotificationSchedule()
	notifier.SetOfflineNotificationContext(ctx)
	defer notifier.CancelAllOfflineGraceTimers()

	tasks.ReloadPingSchedule()
	d_notification.ReloadLoadNotificationSchedule()

	spawnScheduled := func(fn func(context.Context)) {
		scheduledWorkWG.Add(1)
		go func() {
			defer scheduledWorkWG.Done()
			fn(ctx)
		}()
	}

	spawnScheduled(synthetic.Run)

	// records.CompactRecord() // called on tick, not startup
	spawnScheduled(notifier.CheckExpireScheduledWork)

	// 第二期：告警持续未恢复达到 route 配置时长后升级到第二渠道。
	// 内联评估只覆盖有自然发送点的来源，巡检兜底 offline 这类一次性通知。
	spawnScheduled(messageSender.RunEscalationSweep)

	// 30 分钟一次的重清理（DELETE 四张表 + 压缩 + auditlog）放在独立 goroutine，
	// 不再阻塞每分钟的 SaveClientReportToDB（drain）。
	// 原设计两者共用一个 select 串行执行，清理大表跑起来会卡住 drain，
	// api.Records 由 drain 做分钟裁剪；将重清理隔离后也能避免缓存触及全局硬上限，
	// 或历史图表因过时样本被裁掉而出现缺口（review-P0 #1 / review-2026-08-16 P1-9）。
	spawnScheduled(runHeavyCleanup)

	// 流量状态机内存态定期批量落库（review-2026-10-25 N01 / review-2026-11-30 P2-5）：
	// 上报只更新内存，这里每 10s 用一个事务把脏条目 upsert；受 trafficFlushWG 跟踪，
	// 退出时由 listenAndServe 在 srv.Shutdown 排空在途请求后再做确定性收尾落库。
	trafficFlushWG.Add(1)
	go func() {
		defer trafficFlushWG.Done()
		runTrafficFlush(ctx)
	}()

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

// runTrafficFlush 定期把流量状态机的内存态脏条目批量落库
// （review-2026-10-25 N01 / review-2026-11-30 P2-5）。10s 窗口内进程崩溃最多丢一次
// flush 的入账，原始计数是绝对值，下一条上报会从持久化基线续算，总量不丢不重。
// 正常优雅关闭时，本协程响应 ctx.Done() 退出，由 listenAndServe 在 srv.Shutdown
// 排空所有在途请求后统一执行同步收尾 FlushDirty，避免与在途请求并发竞态。
func runTrafficFlush(ctx context.Context) {
	ticker := time.NewTicker(10 * time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			if err := trafficstate.FlushDirty(); err != nil {
				log.Printf("[scheduled] traffic flush failed: %v", err)
			}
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
	// review-2026-11-30 N14: batched retention pruning for old resolved incidents & events (>90d).
	if err := dmonitoring.PruneResolvedIncidents(ctx); err != nil {
		log.Printf("[scheduled] PruneResolvedIncidents failed: %v", err)
	}
	// 清理过期 session（review-P1 #12）。历史只在被访问时删，长期运行会堆积。
	if err := accounts.DeleteExpiredSessions(); err != nil {
		log.Printf("[scheduled] DeleteExpiredSessions failed: %v", err)
	}
	// 大量 DELETE 之后跑一次 incremental_vacuum 回收磁盘空间（review-P1 #11），
	// 并执行 PRAGMA optimize 刷新查询规划器统计信息（review-2026-12-10）。
	dbcore.RunIncrementalVacuum()
	dbcore.RunOptimize()
}
