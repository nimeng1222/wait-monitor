package renewal

import (
	"fmt"
	"time"

	"github.com/wait/wait/database/auditlog"
	"github.com/wait/wait/database/models"
	messageevent "github.com/wait/wait/database/models/messageEvent"
	"github.com/wait/wait/database/subscriptions"
	"github.com/wait/wait/utils/messageSender"
)

func CheckAndAutoRenewSubscription(sub models.Subscription) {
	if !sub.AutoRenewal {
		return
	}
	if sub.BillingCycle <= 0 {
		return
	}

	renewalTime := sub.NextRenewalAt.ToTime()
	// review-2026-11-30: guard year < 2 (e.g. non-UTC zero timestamps like 0001-01-01+08:00)
	// against spinning through thousands/millions of billing-cycle iterations.
	if renewalTime.IsZero() || renewalTime.Year() < 2 {
		return
	}

	now := time.Now()
	if renewalTime.After(now) {
		return
	}

	newRenewal := renewalTime
	for !newRenewal.After(now) {
		next := addBillingCycle(newRenewal, sub.BillingCycle)
		if !next.After(newRenewal) {
			return
		}
		newRenewal = next
	}

	err := subscriptions.UpdateSubscriptionFields(sub.ID, subscriptions.SubscriptionUpdateInput{
		NextRenewalAt: &newRenewal,
	})
	if err != nil {
		auditlog.EventLog("subscription-renewal", fmt.Sprintf("Failed to auto-renew subscription %s (%d): %v", sub.SubscriptionName, sub.ID, err))
		return
	}

	auditlog.EventLog("subscription-renewal", fmt.Sprintf("Auto-renewed subscription: %s until %s", sub.SubscriptionName, newRenewal.Format("2006-01-02")))
	messageSender.SendEvent(models.EventMessage{
		Event: messageevent.Renew,
		Time:  time.Now(),
		Emoji: "🔄",
		Message: fmt.Sprintf("• Subscription %s auto-renewed until %s\n",
			sub.SubscriptionName,
			newRenewal.Format("2006-01-02"),
		),
		Source: models.NotificationRouteSourceSubscription,
	})
}

func addBillingCycle(base time.Time, billingCycle int) time.Time {
	switch {
	case billingCycle >= 27 && billingCycle <= 32:
		return base.AddDate(0, 1, 0)
	case billingCycle >= 87 && billingCycle <= 95:
		return base.AddDate(0, 3, 0)
	case billingCycle >= 175 && billingCycle <= 185:
		return base.AddDate(0, 6, 0)
	case billingCycle >= 360 && billingCycle <= 370:
		return base.AddDate(1, 0, 0)
	case billingCycle >= 720 && billingCycle <= 750:
		return base.AddDate(2, 0, 0)
	case billingCycle >= 1080 && billingCycle <= 1150:
		return base.AddDate(3, 0, 0)
	case billingCycle >= 1800 && billingCycle <= 1850:
		return base.AddDate(5, 0, 0)
	default:
		return base.AddDate(0, 0, billingCycle)
	}
}
