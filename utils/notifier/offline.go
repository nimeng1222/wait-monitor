package notifier

import (
	"context"
	"fmt"
	"log"
	"sync"
	"time"

	"github.com/wait/wait/config"
	"github.com/wait/wait/database/clients"
	"github.com/wait/wait/database/dbcore"
	"github.com/wait/wait/database/models"
	messageevent "github.com/wait/wait/database/models/messageEvent"
	dmonitoring "github.com/wait/wait/database/monitoring"
	"github.com/wait/wait/utils/messageSender"
	"github.com/wait/wait/utils/renewal"
)

// notificationState 保存单个客户端的通知状态。
// 通过在结构体中嵌入互斥锁，实现每个客户端细粒度的锁定，比全局锁更高效。
// Lock hierarchy: incidentMu -> mu. review-2026-11-30 P2-8
type notificationState struct {
	mu                  sync.Mutex         // 保护内存状态字段（快锁，不持锁做 I/O）
	incidentMu          sync.Mutex         // 串行化该客户端的 incident 打开/恢复 DB 转换，防宽限期唤醒与重连竞态
	pendingOfflineSince time.Time          // 客户端离线的时间。为零值表示客户端在线或已发送离线通知。
	isFirstConnection   bool               // 标记是否为首次上线连接。
	isConnExist         bool               // 标记是否存在连接
	connectionID        int64              // 当前连接ID，用于区分不同的连接会话，防止竞态条件
	registeredConnID    int64              // 由 RegisterConnection 同步登记的最新连接ID
	lastOfflineConnID   int64              // 已触发 OfflineNotification 的连接ID，防延迟 OnlineNotification 误取消其宽限期
	deleted             bool               // 客户端已被删除，终止在途宽限期协程
	graceCancel         context.CancelFunc // review-2026-12-10: cancellable per-client grace timer
}

// clientStates 使用 sync.Map 实现对客户端状态的并发访问。
// 映射关系：clientID (string) -> *notificationState
var (
	clientStates   sync.Map
	offlineBaseMu  sync.RWMutex
	offlineBaseCtx context.Context
)

// Test seams for deterministic offline/online concurrency tests. review-2026-11-30 / 2026-12-10
// When offlineGraceSleepFn is nil (production default), OfflineNotification waits
// via a cancellable context.WithCancel + time.NewTimer so reconnect/delete/shutdown
// cancels the timer immediately instead of leaking a sleeping goroutine.
var (
	offlineGraceSleepFn     func(time.Duration)
	offlineSendEventFn      = messageSender.SendEventDetailed
	offlineRecordIncidentFn = dmonitoring.RecordExternalIncident
)

// SetOfflineNotificationContext binds per-client offline grace timers to the
// server shutdown context. review-2026-12-10
func SetOfflineNotificationContext(ctx context.Context) {
	offlineBaseMu.Lock()
	offlineBaseCtx = ctx
	offlineBaseMu.Unlock()
}

func currentOfflineBaseContext() context.Context {
	offlineBaseMu.RLock()
	ctx := offlineBaseCtx
	offlineBaseMu.RUnlock()
	if ctx == nil {
		return context.Background()
	}
	return ctx
}

// CancelAllOfflineGraceTimers cancels every active per-client offline grace timer
// during graceful shutdown. review-2026-12-10
func CancelAllOfflineGraceTimers() {
	clientStates.Range(func(_, val any) bool {
		if state, ok := val.(*notificationState); ok {
			state.mu.Lock()
			if state.graceCancel != nil {
				state.graceCancel()
				state.graceCancel = nil
			}
			state.mu.Unlock()
		}
		return true
	})
}

func cancelGraceTimerLocked(state *notificationState) {
	if state.graceCancel != nil {
		state.graceCancel()
		state.graceCancel = nil
	}
}

func waitOfflineGrace(ctx context.Context, d time.Duration) bool {
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-timer.C:
		return true
	}
}

// RegisterConnection synchronously records connectionID on connect (before any
// async OnlineNotification goroutine runs and before defer OfflineNotification).
// review-2026-11-30 P2-8 / review-2026-12-10: cancels any pending offline grace timer.
func RegisterConnection(clientID string, connectionID int64) {
	if clientID == "" || connectionID == 0 {
		return
	}
	state := getOrInitState(clientID)
	state.mu.Lock()
	cancelGraceTimerLocked(state)
	state.deleted = false
	state.connectionID = connectionID
	state.registeredConnID = connectionID
	state.pendingOfflineSince = time.Time{}
	state.mu.Unlock()
}

// ClearClientState removes in-memory offline/traffic notifier state when a
// client is deleted so in-flight grace-period timers and caches do not linger.
// review-2026-11-30 P2-6 / review-2026-12-10: cancels any pending offline grace timer.
func ClearClientState(clientID string) {
	if clientID == "" {
		return
	}
	if val, ok := clientStates.LoadAndDelete(clientID); ok {
		if state, ok := val.(*notificationState); ok {
			state.mu.Lock()
			cancelGraceTimerLocked(state)
			state.deleted = true
			state.pendingOfflineSince = time.Time{}
			state.connectionID = 0
			state.registeredConnID = 0
			state.mu.Unlock()
		}
	}
	clearTrafficCacheForClient(clientID)
}

// getNotificationConfig 获取指定客户端的通知配置。
// 返回配置对象和一个布尔值，指示全局和该客户端是否启用通知。
func getNotificationConfig(clientID string) (*models.OfflineNotification, bool) {
	notiConf := models.OfflineNotification{Client: clientID}
	db := dbcore.GetDBInstance()
	if err := db.Model(&models.OfflineNotification{}).Where("client = ?", clientID).FirstOrCreate(&notiConf).Error; err != nil {
		log.Printf("Failed to get or create offline notification config for client %s: %v", clientID, err)
		return nil, false
	}
	conf, err := config.GetAs[bool](config.NotificationEnabledKey, false)
	return &notiConf, err == nil && conf && notiConf.Enable
}

// getOrInitState 从 sync.Map 获取客户端状态，不存在则新建并存储。
func getOrInitState(clientID string) *notificationState {
	// 原子性地加载或存储该客户端的状态。
	val, _ := clientStates.LoadOrStore(clientID, &notificationState{isFirstConnection: true})
	return val.(*notificationState)
}

// OfflineNotification 在启用通知且未在宽限期内发送的情况下，发送客户端离线通知。
func OfflineNotification(clientID string, endedConnectionID int64) {
	if _, err := clients.GetClientByUUID(clientID); err != nil {
		return
	}

	notiConf, enabled := getNotificationConfig(clientID)

	gracePeriod := time.Duration(0)
	if notiConf != nil {
		gracePeriod = time.Duration(notiConf.GracePeriod) * time.Second
	}
	if gracePeriod <= 0 {
		gracePeriod = 5 * time.Minute // 默认宽限期
	}

	now := time.Now()
	state := getOrInitState(clientID)

	state.mu.Lock()
	// 如果已处于待通知状态，则不做处理。
	// 只有当离线事件来自当前的连接会话时，我们才认为它有效。
	if state.deleted || !state.pendingOfflineSince.IsZero() || state.connectionID != endedConnectionID {
		state.mu.Unlock()
		return
	}
	// 标记该客户端为待离线，并记录 endedConnectionID 防止延迟的 OnlineNotification 误取消宽限期。
	// review-2026-11-30 P2-8 / review-2026-12-10: create a cancellable per-client grace timer context.
	cancelGraceTimerLocked(state)
	graceCtx, graceCancel := context.WithCancel(currentOfflineBaseContext())
	state.graceCancel = graceCancel
	state.pendingOfflineSince = now
	state.lastOfflineConnID = endedConnectionID
	state.mu.Unlock()

	// Capture seam functions synchronously before launching the goroutine so
	// concurrent tests restoring seams in t.Cleanup never race. review-2026-11-30
	sleepFn := offlineGraceSleepFn
	recordFn := offlineRecordIncidentFn
	sendFn := offlineSendEventFn

	// 新建协程，等待宽限期后判断是否需要发送通知。
	go func(startTime time.Time, expectedConnectionID int64) {
		defer graceCancel()
		if sleepFn != nil {
			sleepFn(gracePeriod)
			if graceCtx.Err() != nil {
				return
			}
		} else if !waitOfflineGrace(graceCtx, gracePeriod) {
			return
		}

		// review-2026-11-30 P2-6 P2-8: serialize per-client incident transitions
		// under incidentMu so a grace-period wake-up cannot open a phantom offline
		// incident after reconnect, and re-verify the client still exists in DB.
		var (
			freshClient  models.Client
			transition   dmonitoring.ExternalTransition
			shouldNotify bool
			message      string
		)
		func() {
			state.incidentMu.Lock()
			defer state.incidentMu.Unlock()

			state.mu.Lock()
			if state.deleted || state.pendingOfflineSince.IsZero() || state.connectionID != expectedConnectionID {
				currentID := state.connectionID
				state.mu.Unlock()
				log.Printf("%s is reconnected or deleted new connID: %d, old connID: %d", clientID, currentID, expectedConnectionID)
				return
			}
			state.mu.Unlock()

			// P2-6: re-verify client still exists after grace-period sleep before
			// opening any incident or writing offline_notifications.
			loadedClient, err := clients.GetClientByUUID(clientID)
			if err != nil {
				state.mu.Lock()
				if state.connectionID == expectedConnectionID {
					state.pendingOfflineSince = time.Time{}
				}
				state.mu.Unlock()
				return
			}
			freshClient = loadedClient

			// Re-check under state.mu in case a reconnect arrived during GetClientByUUID.
			state.mu.Lock()
			if state.deleted || state.pendingOfflineSince.IsZero() || state.connectionID != expectedConnectionID {
				state.mu.Unlock()
				return
			}
			state.pendingOfflineSince = time.Time{}
			state.isConnExist = false
			state.isFirstConnection = false
			state.mu.Unlock()

			message = fmt.Sprintf("🔴%s is offline", freshClient.Name)
			tr, err := recordFn("offline:"+clientID, "offline", clientID, clientID,
				freshClient.Name+" is offline", message, "critical", true, time.Now())
			if err != nil {
				log.Printf("Failed to record offline incident for client %s: %v", clientID, err)
				return
			}
			transition = tr
			shouldNotify = true
		}()

		if !shouldNotify {
			return
		}
		if !enabled || transition.Suppressed {
			return
		}
		go func(msg string, targetClient models.Client, tr dmonitoring.ExternalTransition) {
			// R5: 只有渠道真实送达才记录通知计数；被抑制的并发重复由持锁方确认。
			status, err := sendFn(models.EventMessage{
				Event:      messageevent.Offline,
				Clients:    []models.Client{targetClient},
				Time:       time.Now(),
				Message:    msg,
				Emoji:      "🔴",
				IncidentID: tr.IncidentID,
				DedupeKey:  "offline:" + clientID,
			})
			if err != nil {
				log.Println("Failed to send offline notification:", err)
				return
			}
			if status != messageSender.DeliveryDelivered {
				return
			}
			if err := dmonitoring.RecordIncidentNotification(tr.IncidentID, msg, time.Now()); err != nil {
				log.Printf("Failed to record offline incident notification for client %s: %v", clientID, err)
			}
		}(message, freshClient, transition)

		// 更新数据库中的最后通知时间（锁外）
		// review-2026-11-30 P1-8: bind LocalTime instead of raw time.Time.
		db := dbcore.GetDBInstance()
		if err := db.Model(&models.OfflineNotification{}).Where("client = ?", clientID).Update("last_notified", models.FromTime(now)).Error; err != nil {
			log.Printf("Failed to update last_notified for client %s: %v", clientID, err)
		}
	}(now, endedConnectionID)
}

// OnlineNotification 在启用通知的情况下，发送客户端上线通知。
func OnlineNotification(clientID string, connectionID int64) {
	state := getOrInitState(clientID)

	// review-2026-11-30 P2-8: serialize per-client incident resolve with offline
	// grace-period open transitions so reconnect never races with offline open.
	state.incidentMu.Lock()
	var (
		client     models.Client
		enabled    bool
		message    string
		transition dmonitoring.ExternalTransition
		shouldSend bool
	)
	func() {
		defer state.incidentMu.Unlock()

		state.mu.Lock()
		if state.deleted {
			state.mu.Unlock()
			return
		}
		// If a newer connection was already registered synchronously, drop this stale online event.
		if state.registeredConnID != 0 && state.registeredConnID != connectionID {
			state.mu.Unlock()
			return
		}
		// If this exact connection already disconnected before OnlineNotification ran,
		// do not cancel its pending offline grace period or resolve an incident.
		if state.lastOfflineConnID == connectionID {
			state.isFirstConnection = false
			state.mu.Unlock()
			return
		}
		state.mu.Unlock()

		loadedClient, err := clients.GetClientByUUID(clientID)
		if err != nil {
			return
		}
		client = loadedClient

		// 上线时检测续费
		renewal.CheckAndAutoRenewal(client)
		_, enabled = getNotificationConfig(clientID)

		state.mu.Lock()
		if state.deleted || (state.registeredConnID != 0 && state.registeredConnID != connectionID) || state.lastOfflineConnID == connectionID {
			state.mu.Unlock()
			return
		}
		cancelGraceTimerLocked(state)
		state.connectionID = connectionID
		wasFirst := state.isFirstConnection
		wasPending := !state.pendingOfflineSince.IsZero()
		wasConnExist := state.isConnExist
		state.isFirstConnection = false
		state.pendingOfflineSince = time.Time{}
		state.isConnExist = true
		state.mu.Unlock()

		message = fmt.Sprintf("🟢%s is online", client.Name)
		tr, recErr := offlineRecordIncidentFn("offline:"+clientID, "offline", clientID, clientID,
			client.Name+" is offline", message, "critical", false, time.Now())
		if recErr != nil {
			log.Printf("Failed to resolve offline incident for client %s: %v", clientID, recErr)
			return
		}
		transition = tr

		// 规则1：首次连接不通知；规则2：宽限期内重连不通知；规则3：没断开后重连不通知。
		if wasFirst || wasPending || wasConnExist {
			if !wasFirst && !wasPending && wasConnExist {
				log.Printf("%s has connection exist: %d", clientID, connectionID)
			}
			return
		}
		// 规则4：客户端离线足够久已记录，现在重新上线；通知仍由原开关控制。
		if enabled && !transition.Suppressed && transition.Changed {
			shouldSend = true
		}
	}()

	if !shouldSend {
		return
	}
	sendFn := offlineSendEventFn
	go func(msg string, targetClient models.Client, tr dmonitoring.ExternalTransition) {
		status, err := sendFn(models.EventMessage{
			Event:      messageevent.Online,
			Clients:    []models.Client{targetClient},
			Time:       time.Now(),
			Message:    msg,
			Emoji:      "🟢",
			IncidentID: tr.IncidentID,
			DedupeKey:  "online:" + clientID,
		})
		if err != nil {
			log.Println("Failed to send online notification:", err)
			return
		}
		if status != messageSender.DeliveryDelivered {
			return
		}
		if err := dmonitoring.RecordIncidentNotification(tr.IncidentID, msg, time.Now()); err != nil {
			log.Printf("Failed to record online incident notification for client %s: %v", clientID, err)
		}
	}(message, client, transition)
}
