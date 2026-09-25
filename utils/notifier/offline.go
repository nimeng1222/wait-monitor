package notifier

import (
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
type notificationState struct {
	mu                  sync.Mutex // 互斥锁，保护该客户端状态
	pendingOfflineSince time.Time  // 客户端离线的时间。为零值表示客户端在线或已发送离线通知。
	isFirstConnection   bool       // 标记是否为首次上线连接。
	isConnExist         bool       // 标记是否存在连接
	connectionID        int64      // 连接ID，用于区分不同的连接会话，防止竞态条件
}

// clientStates 使用 sync.Map 实现对客户端状态的并发访问。
// 映射关系：clientID (string) -> *notificationState
var clientStates sync.Map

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
	client, err := clients.GetClientByUUID(clientID)
	if err != nil {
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
	if !state.pendingOfflineSince.IsZero() || state.connectionID != endedConnectionID {
		state.mu.Unlock()
		return
	}
	// 标记该客户端为待离线。
	state.pendingOfflineSince = now
	state.mu.Unlock()

	// 新建协程，等待宽限期后判断是否需要发送通知。
	//
	// 关于 time.Sleep 的取舍（review-P2 #39）：
	// 更优的做法是 time.AfterFunc + 存 timer 到 state，重连时 Stop 旧 timer，
	// 避免 grace period 内的 goroutine 堆积。但当前实现已有 connectionID 兜底
	// （重连后旧 goroutine 跑完 Sleep 会发现 connectionID 变了直接 return），
	// goroutine 不会永久泄漏，只是宽限期内的瞬时占用。考虑到改 state 结构
	// （加 timer 字段、处理并发取消）的复杂度和风险，暂保留现状，后续如果出现
	// 大规模抖动导致 goroutine 堆积的真实问题再升级。
	go func(startTime time.Time, expectedConnectionID int64) {
		time.Sleep(gracePeriod)

		// 锁内仅做状态机判断与重置（audit-M3：原实现持锁期间执行阻塞式 DB 写，
		// DB 慢时阻塞该 client 所有后续 Online/Offline 通知）。锁外再执行通知发送与 DB 写。
		shouldNotify := false
		func() {
			state.mu.Lock()
			defer state.mu.Unlock()

			// 检查离线状态是否仍为本次协程启动时的状态。
			// 若为零值，说明客户端已重连。
			// 当前的 connectionID 是否还是我们触发离线时的那个ID。如果不是，说明客户端重连过，本次离线通知已失效。
			if state.pendingOfflineSince.IsZero() || state.connectionID != expectedConnectionID {
				log.Printf("%s is reconnected new connID: %d, old connID: %d", clientID, state.connectionID, expectedConnectionID)
				return
			}

			// 即将发送通知，重置待通知状态。
			// 需要多一个boolean 是因为pendingOfflineSince在offline睡眠后才修改，可能导致online判断不对
			state.pendingOfflineSince = time.Time{}
			state.isConnExist = false
			shouldNotify = true
		}()

		if !shouldNotify {
			return
		}

		// Send notification（锁外）
		message := fmt.Sprintf("🔴%s is offline", client.Name)
		transition, err := dmonitoring.RecordExternalIncident("offline:"+clientID, "offline", clientID, clientID,
			client.Name+" is offline", message, "critical", true, time.Now())
		if err != nil {
			log.Printf("Failed to record offline incident for client %s: %v", clientID, err)
			return
		}
		if !enabled || transition.Suppressed {
			return
		}
		go func(msg string) {
			// R5: 只有渠道真实送达才记录通知计数；被抑制的并发重复由持锁方确认。
			status, err := messageSender.SendEventDetailed(models.EventMessage{
				Event:      messageevent.Offline,
				Clients:    []models.Client{client},
				Time:       time.Now(),
				Message:    msg,
				Emoji:      "🔴",
				IncidentID: transition.IncidentID,
				DedupeKey:  "offline:" + clientID,
			})
			if err != nil {
				log.Println("Failed to send offline notification:", err)
				return
			}
			if status != messageSender.DeliveryDelivered {
				return
			}
			if err := dmonitoring.RecordIncidentNotification(transition.IncidentID, msg, time.Now()); err != nil {
				log.Printf("Failed to record offline incident notification for client %s: %v", clientID, err)
			}
		}(message)

		// 更新数据库中的最后通知时间（锁外）
		db := dbcore.GetDBInstance()
		if err := db.Model(&models.OfflineNotification{}).Where("client = ?", clientID).Update("last_notified", now).Error; err != nil {
			log.Printf("Failed to update last_notified for client %s: %v", clientID, err)
		}
	}(now, endedConnectionID)
}

// OnlineNotification 在启用通知的情况下，发送客户端上线通知。
func OnlineNotification(clientID string, connectionID int64) {
	client, err := clients.GetClientByUUID(clientID)
	if err != nil {
		return
	}
	// 上线时检测续费
	renewal.CheckAndAutoRenewal(client)
	_, enabled := getNotificationConfig(clientID)
	message := fmt.Sprintf("🟢%s is online", client.Name)
	transition, err := dmonitoring.RecordExternalIncident("offline:"+clientID, "offline", clientID, clientID,
		client.Name+" is offline", message, "critical", false, time.Now())
	if err != nil {
		log.Printf("Failed to resolve offline incident for client %s: %v", clientID, err)
	}

	state := getOrInitState(clientID)

	state.mu.Lock()
	state.connectionID = connectionID

	// 规则1：首次连接不通知。
	if state.isFirstConnection {
		state.isFirstConnection = false
		// 同时清除任何待离线状态（如服务器重启时客户端本已离线）
		state.pendingOfflineSince = time.Time{}
		state.isConnExist = true
		state.mu.Unlock()
		return
	}

	// 检查客户端是否处于待离线状态。
	wasPending := !state.pendingOfflineSince.IsZero()
	// 上线时总是清除待离线状态。
	state.pendingOfflineSince = time.Time{}

	// 规则2：宽限期内重连，不通知。
	if wasPending {
		state.mu.Unlock()
		return
	}

	// 规则3: 没断开后重连, 不通知
	// 为了解决OfflineNotify中不是全程加锁
	if state.isConnExist {
		log.Printf("%s has connection exist: %d", clientID, connectionID)
		state.mu.Unlock()
		return
	} else {
		state.isConnExist = true
	}
	state.mu.Unlock()

	// 规则4：客户端离线足够久已记录，现在重新上线；通知仍由原开关控制。
	if err != nil || !enabled || transition.Suppressed || !transition.Changed {
		return
	}
	go func(msg string) {
		status, err := messageSender.SendEventDetailed(models.EventMessage{
			Event:      messageevent.Online,
			Clients:    []models.Client{client},
			Time:       time.Now(),
			Message:    msg,
			Emoji:      "🟢",
			IncidentID: transition.IncidentID,
			DedupeKey:  "online:" + clientID,
		})
		if err != nil {
			log.Println("Failed to send online notification:", err)
			return
		}
		if status != messageSender.DeliveryDelivered {
			return
		}
		if err := dmonitoring.RecordIncidentNotification(transition.IncidentID, msg, time.Now()); err != nil {
			log.Printf("Failed to record online incident notification for client %s: %v", clientID, err)
		}
	}(message)
}
