package auditlog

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

// audit log 历史是「每条调用同步 db.Create」，被挂在 IdentityMiddleware 的 API key
// 认证路径上（api/Auth.go:63）。高频 API key 请求会让每请求一次同步 INSERT，
// 挤在 SQLite 单写连接上串行化所有 API 调用（review-P1 #10）。
//
// 改造：Log 入队到 buffered channel，单后台 goroutine 批量 flush 到 DB。
// 对调用方语义不变（fire-and-forget），失败仅记日志不阻塞业务路径。
//
// 容量 2048：按经验 audit 高峰约几百条/秒，2048 缓冲足以吸收突发；
// 满了之后丢弃新条目（避免反向拖垮业务 goroutine）。
//
// 进程退出：Close 停止接收新条目，drain 队列并做最后一次 flush（见 Close 注释）。

const (
	auditQueueCapacity = 2048
	auditFlushInterval = 2 * time.Second
	auditFlushBatch    = 256
	// dropWarnInterval 是「队列满丢弃」告警的最小间隔：持续过载时每条丢弃都打日志
	// 会造成日志风暴，限频为每秒最多一条，并附累计丢弃总数。
	dropWarnInterval = time.Second
)

type auditEntry struct {
	ip      string
	uuid    string
	message string
	msgType string
	time    time.Time
}

var (
	// queueMu 保护「检查 queueClosed + 入队」与 Close 之间的互斥：
	// Close 先在 queueMu 内置 queueClosed，再关闭 stopCh 让 worker drain，
	// 保证 Close 返回时不会有生产者向已无人消费的队列里塞条目。
	queueMu     sync.Mutex
	queueClosed bool

	auditQueue = make(chan auditEntry, auditQueueCapacity)
	stopCh     = make(chan struct{})
	workerDone = make(chan struct{})
	startOnce  sync.Once
	closeOnce  sync.Once

	droppedTotal      atomic.Uint64
	lastDropWarnNanos atomic.Int64
)

// startAuditWorker 启动后台 flush goroutine（只启动一次）。
// 必须在 dbcore 初始化后调用，所以走 sync.Once + 首次 Log 时触发。
// 调用方必须持有 queueMu：channel 实例在测试重建（resetForTest）后需要重新捕获。
func startAuditWorker() {
	// 捕获当前 channel 实例为局部变量，worker 全程只用局部副本，
	// 不再访问包级变量，避免与 resetForTest 的重建产生数据竞争。
	q, stop, done := auditQueue, stopCh, workerDone
	go runAuditWorker(q, stop, done)
}

func runAuditWorker(queue chan auditEntry, stop <-chan struct{}, done chan<- struct{}) {
	defer close(done)
	batch := make([]auditEntry, 0, auditFlushBatch)
	indexEnsured := false
	flush := func() {
		if len(batch) == 0 {
			return
		}
		// 转成 models.Log 切片批量 Create。
		logs := make([]*models.Log, len(batch))
		for i, e := range batch {
			logs[i] = &models.Log{
				IP:      e.ip,
				UUID:    e.uuid,
				Message: e.message,
				MsgType: e.msgType,
				Time:    models.FromTime(e.time),
			}
		}
		db := dbcore.GetDBInstance()
		if db == nil {
			// DB 还没初始化好（启动早期），直接丢弃避免无限堆积。
			batch = batch[:0]
			return
		}
		if !indexEnsured {
			ensureLogTimeIndex(db)
			indexEnsured = true
		}
		if err := db.Create(&logs).Error; err != nil {
			logutil.Error("AUDIT", "failed to persist audit log batch",
				slog.Int("batch_size", len(logs)),
				slog.String("error", err.Error()),
			)
		}
		batch = batch[:0]
	}

	ticker := time.NewTicker(auditFlushInterval)
	defer ticker.Stop()
	for {
		select {
		case e := <-queue:
			batch = append(batch, e)
			// 凑满一批就 flush，不必等 ticker。
			if len(batch) >= auditFlushBatch {
				flush()
			}
		case <-ticker.C:
			flush()
		case <-stop:
			// Close 被调用：此时 queueClosed 已置位，不会再有新条目入队，
			// drain 掉队列里剩余的条目，最后 flush 一次再退出。
			for {
				select {
				case e := <-queue:
					batch = append(batch, e)
					if len(batch) >= auditFlushBatch {
						flush()
					}
				default:
					flush()
					return
				}
			}
		}
	}
}

// noteQueueFullDrop 记录一次丢弃并限频告警：每秒最多一条，附累计丢弃总数。
func noteQueueFullDrop(msgType string) {
	total := droppedTotal.Add(1)
	now := time.Now().UnixNano()
	last := lastDropWarnNanos.Load()
	if now-last < int64(dropWarnInterval) {
		return
	}
	if !lastDropWarnNanos.CompareAndSwap(last, now) {
		return
	}
	logutil.Warn("AUDIT", "audit log queue full, dropping entries",
		slog.String("type", msgType),
		slog.Uint64("dropped_total", total),
	)
}

// Log 入队一条审计日志。非阻塞：channel 满时丢弃新条目并限频告警，
// 避免反压拖慢业务路径（audit log 丢失可接受，业务请求不能被 audit 卡住）。
// Close 之后调用为 no-op。
func Log(ip, uuid, message, msgType string) {
	queueMu.Lock()
	startOnce.Do(startAuditWorker)
	if queueClosed {
		queueMu.Unlock()
		return
	}
	select {
	case auditQueue <- auditEntry{ip: ip, uuid: uuid, message: message, msgType: msgType, time: time.Now()}:
	default:
		// 队列满：限频告警，避免每个被丢弃的条目都打日志造成日志风暴。
		noteQueueFullDrop(msgType)
	}
	queueMu.Unlock()
}

// Close 停止接收新审计日志，drain 队列中未 flush 的条目并做最后一次 flush，
// 然后阻塞等待 worker 退出后返回。幂等，可在 shutdown 路径调用。
//
// 不会死锁：worker 不持有/不需要 queueMu，Close 只是等待 worker 完成
// 可能正在进行中的 DB 写入；queueClosed 置位后 Log 全部变为 no-op，
// 不会有新条目在 drain 之后进入队列。
func Close() {
	closeOnce.Do(func() {
		queueMu.Lock()
		queueClosed = true
		// 即使进程从未 Log 过也要确保 worker 已启动，否则 drain 无人执行。
		startOnce.Do(startAuditWorker)
		stop, done := stopCh, workerDone
		queueMu.Unlock()

		close(stop)
		<-done
	})
}

// resetForTest 仅供测试：重建队列与同步原语，使每个测试用例相互隔离。
// 调用前必须确保旧 worker 已退出（先 Close）。
func resetForTest() {
	queueMu.Lock()
	defer queueMu.Unlock()
	auditQueue = make(chan auditEntry, auditQueueCapacity)
	stopCh = make(chan struct{})
	workerDone = make(chan struct{})
	startOnce = sync.Once{}
	closeOnce = sync.Once{}
	queueClosed = false
	droppedTotal.Store(0)
	lastDropWarnNanos.Store(0)
}

func EventLog(eventType, message string) {
	Log("", "", message, eventType)
}

const auditLogDeletionBatchSize = 500

func ensureLogTimeIndex(db *gorm.DB) {
	if db == nil {
		return
	}
	// review-2026-11-30 N13: ensure index exists even on pre-existing databases
	// where AutoMigrate may not have run yet with the new tag.
	_ = db.Exec("CREATE INDEX IF NOT EXISTS idx_logs_time ON logs (time)").Error
}

// Delete logs older than 30 days in bounded batches using LocalTime binding.
// review-2026-11-30 P1-8 N13
func RemoveOldLogs() {
	removeOldLogsInDB(dbcore.GetDBInstance(), time.Now().AddDate(0, 0, -30))
}

func removeOldLogsInDB(db *gorm.DB, threshold time.Time) {
	if db == nil {
		return
	}
	ensureLogTimeIndex(db)
	cutoff := models.FromTime(threshold)
	for {
		var affected int64
		err := db.Transaction(func(tx *gorm.DB) error {
			// Never use GORM .Limit() on DELETE: SQLite driver silently drops LIMIT.
			r := tx.Exec(
				`DELETE FROM logs WHERE rowid IN (SELECT rowid FROM logs WHERE time < ? LIMIT ?)`,
				cutoff, auditLogDeletionBatchSize,
			)
			affected = r.RowsAffected
			return r.Error
		})
		if err != nil {
			logutil.Error("AUDIT", "failed to remove old audit logs",
				slog.String("threshold", threshold.Format(time.RFC3339)),
				slog.String("error", err.Error()),
			)
			return
		}
		if affected < auditLogDeletionBatchSize {
			return
		}
	}
}
