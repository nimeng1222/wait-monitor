package accounts

import (
	"log/slog"
	"sync"
	"sync/atomic"
	"time"

	"github.com/wait/wait/database/dbcore"
	"github.com/wait/wait/database/models"
	logutil "github.com/wait/wait/utils/log"
	"gorm.io/gorm"
)

// latest_online 历史是「每个 admin 请求同步 UpdateLatest」，挂在 IdentityMiddleware
// 的 session 认证路径上（api/Auth.go:76）。前端 Dashboard 每秒级 RPC 调用，
// 每次都触发一次 UPDATE sessions，挤在 SQLite 单写者连接上与 SaveClientReportToDB
// 的 drain INSERT 竞争 WAL 写锁（review High）。
//
// latest_online 的唯一消费者是 admin session 列表展示「最后在线」（软实时审计），
// 2s 批写窗口对 UI 显示无可见影响。改造：EnqueueUpdateLatest 入队 buffered channel，
// 单后台 goroutine 用 sync.Map 按 SessionPublicID 去重（同 session 高频请求只保留
// 最新 ua/ip），2s ticker 批量 Updates。
//
// 设计照搬 database/auditlog/log.go（同为 IdentityMiddleware 路径上的写放大优化）。

const (
	latestQueueCapacity = 2048
	latestFlushInterval = 2 * time.Second
	latestFlushBatch    = 256
	// dropWarnInterval 是「队列满丢弃」告警的最小间隔：持续过载时限频为每秒最多一条。
	latestDropWarnInterval = time.Second
)

type latestEntry struct {
	session string // SessionPublicID(session) 后的稳定标识
	ua      string
	ip      string
}

var (
	latestQueueMu    sync.Mutex
	latestQueueClose bool

	latestQueue = make(chan latestEntry, latestQueueCapacity)
	latestStop  = make(chan struct{})
	latestDone  = make(chan struct{})
	latestStart sync.Once
	latestClose sync.Once

	latestDroppedTotal      atomic.Uint64
	latestLastDropWarnNanos atomic.Int64
)

// startLatestWorker 启动后台 flush goroutine（只启动一次）。
// 必须在 dbcore 初始化后调用，走 sync.Once + 首次 EnqueueUpdateLatest 触发。
// 调用方必须持有 latestQueueMu：channel 实例在测试重建（resetLatestForTest）后
// 需要重新捕获。
func startLatestWorker() {
	q, stop, done := latestQueue, latestStop, latestDone
	go runLatestWorker(q, stop, done)
}

func runLatestWorker(queue <-chan latestEntry, stop <-chan struct{}, done chan<- struct{}) {
	defer close(done)
	// pending 按 SessionPublicID 去重：同 session 多次 Enqueue 只保留最新 ua/ip。
	// 用 sync.Map 便于"取所有待写项"时无锁遍历；写入侧由单 goroutine 串行，
	// 不存在并发写同一 key 的竞态。
	pending := sync.Map{}
	// flush 每次最多写 latestFlushBatch 条；返回 false 表示 pending 已清空。
	flush := func() bool {
		batch := make([]latestEntry, 0, latestFlushBatch)
		pending.Range(func(k, v any) bool {
			pending.Delete(k)
			batch = append(batch, v.(latestEntry))
			return len(batch) < latestFlushBatch
		})
		if len(batch) == 0 {
			return false
		}
		db := dbcore.GetDBInstance()
		if db == nil {
			// DB 还没初始化好（启动早期），直接丢弃避免无限堆积。
			logutil.Warn("AUTH", "session latest-online batch dropped: database not ready",
				slog.Int("dropped", len(batch)),
			)
			return true
		}
		// 单事务批量落库：把每条 session 的 UPDATE 合并成一次提交，显著减少 SQLite
		// 单写者的 fsync 次数（review-fix P-H2）。个别行失败不回滚整批，
		// 保持原有 best-effort 语义；失败按批聚合记一条日志（DB 连接故障时
		// 逐行打日志会造成一批最多 256 条的日志洪峰）。
		now := models.FromTime(time.Now())
		rowFailures := 0
		var lastRowErr error
		if err := db.Transaction(func(tx *gorm.DB) error {
			for _, e := range batch {
				if err := tx.Model(&models.Session{}).Where("session = ?", e.session).Updates(map[string]interface{}{
					"latest_online":     now,
					"latest_user_agent": e.ua,
					"latest_ip":         e.ip,
				}).Error; err != nil {
					rowFailures++
					lastRowErr = err
				}
			}
			return nil
		}); err != nil {
			logutil.Error("AUTH", "session latest-online batch transaction failed",
				slog.Int("count", len(batch)),
				slog.String("error", err.Error()),
			)
		}
		if rowFailures > 0 {
			logutil.Error("AUTH", "failed to persist some session latest-online updates",
				slog.Int("failed", rowFailures),
				slog.Int("batch", len(batch)),
				slog.String("error", lastRowErr.Error()),
			)
		}
		return true
	}

	ticker := time.NewTicker(latestFlushInterval)
	defer ticker.Stop()
	for {
		select {
		case e := <-queue:
			// sync.Map.Store 自带去重：同 session 后入者覆盖前者。
			pending.Store(e.session, e)
		case <-ticker.C:
			flush()
		case <-stop:
			// Close 被调用：drain 队列里剩余条目，循环 flush 直至 pending 清空
			//（单次 flush 最多 latestFlushBatch 条，一次调用可能清不完）。
			for {
				select {
				case e := <-queue:
					pending.Store(e.session, e)
				default:
					if !flush() {
						return
					}
				}
			}
		}
	}
}

// noteLatestQueueFullDrop 记录一次丢弃并限频告警。
func noteLatestQueueFullDrop() {
	total := latestDroppedTotal.Add(1)
	now := time.Now().UnixNano()
	last := latestLastDropWarnNanos.Load()
	if now-last < int64(latestDropWarnInterval) {
		return
	}
	if !latestLastDropWarnNanos.CompareAndSwap(last, now) {
		return
	}
	logutil.Warn("AUTH", "session latest-online queue full, dropping updates",
		slog.Uint64("dropped_total", total),
	)
}

// EnqueueUpdateLatest 把一次 session latest-online 更新入队，由后台 worker 批量落库。
// 非阻塞：channel 满时丢弃并限频告警，避免反压拖慢请求路径。
// latest_online 是软实时展示字段，少量丢弃可接受；session 认证本身不能被卡住。
// Close 之后调用为 no-op。
func EnqueueUpdateLatest(session, userAgent, ip string) {
	publicID := SessionPublicID(session)
	if publicID == "" {
		return
	}
	latestQueueMu.Lock()
	latestStart.Do(startLatestWorker)
	if latestQueueClose {
		latestQueueMu.Unlock()
		return
	}
	select {
	case latestQueue <- latestEntry{session: publicID, ua: userAgent, ip: ip}:
	default:
		noteLatestQueueFullDrop()
	}
	latestQueueMu.Unlock()
}

// CloseLatestWorker 停止接收新更新，drain 队列中未 flush 的条目并做最后一次 flush，
// 然后阻塞等待 worker 退出后返回。幂等，可在 shutdown 路径调用。
func CloseLatestWorker() {
	latestClose.Do(func() {
		latestQueueMu.Lock()
		latestQueueClose = true
		// 即使进程从未 Enqueue 过也要确保 worker 已启动，否则 drain 无人执行。
		latestStart.Do(startLatestWorker)
		stop, done := latestStop, latestDone
		latestQueueMu.Unlock()

		close(stop)
		<-done
	})
}

// resetLatestForTest 仅供测试：重建队列与同步原语，使每个测试用例相互隔离。
// 调用前必须确保旧 worker 已退出（先 CloseLatestWorker）。
func resetLatestForTest() {
	latestQueueMu.Lock()
	defer latestQueueMu.Unlock()
	latestQueue = make(chan latestEntry, latestQueueCapacity)
	latestStop = make(chan struct{})
	latestDone = make(chan struct{})
	latestStart = sync.Once{}
	latestClose = sync.Once{}
	latestQueueClose = false
	latestDroppedTotal.Store(0)
	latestLastDropWarnNanos.Store(0)
}
