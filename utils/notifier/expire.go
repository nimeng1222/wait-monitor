package notifier

import (
	"context"
	"fmt"
	"math"
	"time"

	"github.com/wait/wait/config"
	"github.com/wait/wait/database/clients"
	"github.com/wait/wait/database/models"
	messageevent "github.com/wait/wait/database/models/messageEvent"
	"github.com/wait/wait/database/subscriptions"
	"github.com/wait/wait/utils/messageSender"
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
func CheckExpireScheduledWork(ctx context.Context) {
	for {
		now := time.Now()
		next := time.Date(now.Year(), now.Month(), now.Day(), 9, 0, 0, 0, now.Location()) // UTC 9AM = CST 17PM
		if now.After(next) {
			next = next.Add(24 * time.Hour)
		}
		if waitOrCancel(ctx, next.Sub(now)) {
			return
		}

		cfg, err := config.GetMany(map[string]any{
			config.ExpireNotificationEnabledKey:  false,
			config.ExpireNotificationLeadDaysKey: 7,
		})
		if err != nil {
			if waitOrCancel(ctx, time.Second) {
				return
			}
			continue
		}

		clients_all, err := clients.GetAllClientBasicInfo()
		if err != nil {
			if waitOrCancel(ctx, time.Second) {
				return
			}
			continue
		}

		checkTime := time.Now()

		// 过期提醒检查（仅当启用过期通知时）
		if cfg[config.ExpireNotificationEnabledKey].(bool) {
			notificationLeadDays := int(cfg[config.ExpireNotificationLeadDaysKey].(float64)) // Json unmarshal 会将数字解析为 float64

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
			return
		}
		for _, client := range clients_all {
			renewal.CheckAndAutoRenewal(client)
		}

		subs, err := subscriptions.GetAllSubscriptions()
		if err != nil {
			continue
		}
		for _, sub := range subs {
			renewal.CheckAndAutoRenewSubscription(sub)
		}
	}

}
