package renewal

import (
	"fmt"
	"sync"
	"time"

	"github.com/wait/wait/database/auditlog"
	"github.com/wait/wait/database/clients"
	"github.com/wait/wait/database/models"
	messageevent "github.com/wait/wait/database/models/messageEvent"
	"github.com/wait/wait/utils/messageSender"
	"github.com/wait/wait/ws"
)

// renewalClientLocks serializes auto-renewal attempts per client UUID so
// concurrent online events and daily expiry sweeps cannot double-renew.
// review-2026-11-30
var renewalClientLocks sync.Map

func renewalLockForClient(uuid string) *sync.Mutex {
	val, _ := renewalClientLocks.LoadOrStore(uuid, &sync.Mutex{})
	return val.(*sync.Mutex)
}

func CheckAndAutoRenewal(client models.Client) {
	if !client.AutoRenewal || client.UUID == "" {
		return
	}
	// review-2026-11-30: use ws.IsOnline so HTTP POST agents (tracked via
	// presenceOnly) are eligible for auto-renewal, not just WebSocket agents.
	if !ws.IsOnline(client.UUID) {
		return
	}

	mu := renewalLockForClient(client.UUID)
	mu.Lock()
	defer mu.Unlock()

	clientExpireTime := client.ExpiredAt.ToTime()
	checkTime := time.Now()

	// 如果到期时间小于0002年，跳过
	if clientExpireTime.Year() < 2 {
		return
	}

	// 检查是否已过期或当天过期
	if clientExpireTime.Before(checkTime) || clientExpireTime.Format("2006-01-02") == checkTime.Format("2006-01-02") {
		// 计算过期时间距离创建时间的总天数，判断是否为长期账单
		now := time.Now()
		hundredYearsFromNow := now.AddDate(100, 0, 0)

		// 如果过期时间超过当前时间100年，视为长期/一次性账单，不续费
		if clientExpireTime.After(hundredYearsFromNow) {
			return
		}

		// 如果有账单周期且不为0，进行自动续费
		if client.BillingCycle > 0 {
			// 根据账单周期计算新的过期时间
			billingCycle := client.BillingCycle

			// 如果服务器的过期时间太早了，那么直接设置为从当前时间算的下一个到期时间
			baseTime := clientExpireTime
			if clientExpireTime.Before(now.AddDate(0, 0, -30)) { // 过期时间超过30天前
				baseTime = now
			}

			newExpireTime, ok := clients.CalculateExpiryTime(baseTime, billingCycle)
			if !ok {
				return
			}

			// review-2026-11-30: optimistic conditional update on expired_at prevents
			// double-renewal even when callers hold stale copies of models.Client.
			renewed, err := clients.RenewClientIfExpiryMatches(client.UUID, clientExpireTime, baseTime, newExpireTime)
			if err != nil {
				auditlog.EventLog("renewal", fmt.Sprintf("Failed to renew client %s (%s): %v", client.Name, client.UUID, err))
				return
			}
			if !renewed {
				return
			}

			auditlog.EventLog("renewal", fmt.Sprintf("Auto-renewed client: %s until %s",
				client.Name, newExpireTime.Format("2006-01-02")))

			messageSender.SendEvent(models.EventMessage{
				Event:   messageevent.Renew,
				Clients: []models.Client{client},
				Time:    time.Now(),
				Emoji:   "🔄",
				Message: fmt.Sprintf("• %s until %s\n", client.Name, newExpireTime.Format("2006-01-02")),
				Source:  models.NotificationRouteSourceRenewal,
			})
		}
	}
}
