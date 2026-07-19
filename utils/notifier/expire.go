package notifier

import (
	"context"
	"fmt"
	"log/slog"
	"math"
	"time"

	"github.com/wait/wait/config"
	"github.com/wait/wait/database/clients"
	"github.com/wait/wait/database/models"
	messageevent "github.com/wait/wait/database/models/messageEvent"
	"github.com/wait/wait/database/subscriptions"
	"github.com/wait/wait/utils/messageSender"
	logutil "github.com/wait/wait/utils/log"
	"github.com/wait/wait/utils/renewal"
)

// waitOrCancel 等待 duration，期间若 ctx 被取消则立即返回 true。
// 用于将原本的 time.Sleep 改造为可响应优雅关闭的等待（audit-M4）。
func waitOrCancel(ctx context.Context, duration time.Duration) bool {
	if duration <= 0 {
		select {
		case <-ctx.Done():
			return true
		default:
			return false
		}
	}
	select {
	case <-ctx.Done():
		return true
	case <-time.After(duration):
		return false
	}
}

// CheckExpireScheduledWork 运行过期/续费定时检查。
// ctx 用于在服务器优雅关闭时停止本循环（audit-M4：原先仅靠 time.Sleep，无法响应关闭信号）。
//
// 加了 defer recover：原本 cfg[key].(T) 这种裸类型断言在 json unmarshal 异常
// 时会 panic，单 goroutine panic 会让过期通知功能静默死亡（review-P1 #17）。
// recover 后等 1 分钟再进入下一轮，避免 panic 紧接着立刻再 panic 形成忙循环。
func CheckExpireScheduledWork(ctx context.Context) {
	for {
		if expired := runExpireCycle(ctx); expired {
			return
		}
	}
}

// runExpireCycle 跑一轮过期检查，返回 true 表示 ctx 已取消应退出。
// 单轮内的 panic 被 recover 兜底，记日志后继续下一轮。
func runExpireCycle(ctx context.Context) (ctxCancelled bool) {
	defer func() {
		if r := recover(); r != nil {
			logutil.Error("NOTIFIER", "CheckExpireScheduledWork panic recovered",
				slog.Any("panic", r),
			)
			// 防止 panic 紧接着立即重入形成忙循环：等 1 分钟或 ctx 取消。
			if waitOrCancel(ctx, time.Minute) {
				ctxCancelled = true
			}
		}
	}()

	now := time.Now()
	next := time.Date(now.Year(), now.Month(), now.Day(), 9, 0, 0, 0, now.Location()) // UTC 9AM = CST 17PM
	if now.After(next) {
		next = next.Add(24 * time.Hour)
	}
	if waitOrCancel(ctx, next.Sub(now)) {
		return true
	}

	cfg, err := config.GetMany(map[string]any{
		config.ExpireNotificationEnabledKey:  false,
		config.ExpireNotificationLeadDaysKey: 7,
	})
	if err != nil {
		if waitOrCancel(ctx, time.Second) {
			return true
		}
		return false
	}

	clients_all, err := clients.GetAllClientBasicInfo()
	if err != nil {
		if waitOrCancel(ctx, time.Second) {
			return true
		}
		return false
	}

	checkTime := time.Now()

	// 过期提醒检查（仅当启用过期通知时）。
	// 用带 ok 的类型断言代替裸 .(bool)：cfg[key] 在 json unmarshal 异常时可能缺失，
	// 裸断言会 panic（review-P1 #17）。默认值 fallback 到 false / 7。
	expireEnabled, _ := cfg[config.ExpireNotificationEnabledKey].(bool)
	leadDaysVal := cfg[config.ExpireNotificationLeadDaysKey]
	notificationLeadDays := 7
	if f, ok := leadDaysVal.(float64); ok && int(f) > 0 {
		notificationLeadDays = int(f)
	}

	if expireEnabled {
		type clientToExpireInfo struct {
			Name     string
			DaysLeft int
		}

		var clientLeadToExpire []clientToExpireInfo

		for _, client := range clients_all {
			clientExpireTime := client.ExpiredAt.ToTime()

			if clientExpireTime.Before(checkTime) {
				continue
			}

			notificationThreshold := checkTime.Add(time.Duration(notificationLeadDays) * 24 * time.Hour)

			if clientExpireTime.Before(notificationThreshold) || clientExpireTime.Equal(notificationThreshold) {
				remainingDuration := clientExpireTime.Sub(checkTime)
				daysLeft := int(math.Ceil(remainingDuration.Hours() / 24))

				clientLeadToExpire = append(clientLeadToExpire, clientToExpireInfo{
					Name:     client.Name,
					DaysLeft: daysLeft,
				})
			}
		}

		if len(clientLeadToExpire) > 0 {
			message := ""
			for _, clientInfo := range clientLeadToExpire {
				message += fmt.Sprintf("• %s (%dd)\n", clientInfo.Name, clientInfo.DaysLeft)
			}
			messageSender.SendEvent(models.EventMessage{
				Event:   messageevent.Expire,
				Time:    time.Now(),
				Message: message,
				Emoji:   "⏳",
			})
		}
	}

	// 等待1秒，防止多次触发
	if waitOrCancel(ctx, time.Second) {
		return true
	}
	for _, client := range clients_all {
		renewal.CheckAndAutoRenewal(client)
	}

	subs, err := subscriptions.GetAllSubscriptions()
	if err != nil {
		// 子函数返回 false 表示「未取消，外层继续下一轮」。
		return false
	}
	for _, sub := range subs {
		renewal.CheckAndAutoRenewSubscription(sub)
	}
	return false
}
