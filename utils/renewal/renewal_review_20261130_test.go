package renewal

import (
	"sync"
	"testing"
	"time"

	"github.com/wait/wait/database/clients"
	"github.com/wait/wait/database/dbcore"
	"github.com/wait/wait/database/models"
	"github.com/wait/wait/ws"
)

// review-2026-11-30: CheckAndAutoRenewal uses ws.IsOnline (supporting HTTP POST
// presence in addition to WS) and serializes + optimistically locks renewal so
// concurrent callers cannot double-renew one client.
func TestCheckAndAutoRenewalSupportsHTTPPresenceAndPreventsDoubleRenewal(t *testing.T) {
	_ = dbcore.GetDBInstance()
	clientUUID, _, err := clients.CreateClientWithName("renew-http-node")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		ws.ClearPresence(clientUUID)
		_ = clients.DeleteClient(clientUUID)
	})

	// Expired 1 hour ago with 30-day monthly billing cycle, AutoRenewal enabled.
	purchase := time.Now().Truncate(time.Second).AddDate(0, -1, 0).Add(-time.Hour)
	expiredAt := time.Now().Truncate(time.Second).Add(-time.Hour)
	if err := clients.SaveClient(map[string]interface{}{
		"uuid":          clientUUID,
		"auto_renewal":  true,
		"billing_cycle": 30,
		"purchase_date": purchase.Format(time.RFC3339),
		"expired_at":    expiredAt.Format(time.RFC3339),
	}); err != nil {
		t.Fatal(err)
	}

	// Mark online via HTTP POST keep-alive presence (no WebSocket connection).
	ws.KeepAlivePresence(clientUUID, 1, time.Minute)
	if !ws.IsOnline(clientUUID) {
		t.Fatal("expected HTTP presence client to report ws.IsOnline == true")
	}

	c, err := clients.GetClientByUUID(clientUUID)
	if err != nil {
		t.Fatal(err)
	}

	// Fire 8 concurrent CheckAndAutoRenewal calls with the same snapshot;
	// optimistic lock + per-client lock must renew exactly ONCE (1 month, not 8).
	var wg sync.WaitGroup
	wg.Add(8)
	for i := 0; i < 8; i++ {
		go func() {
			defer wg.Done()
			CheckAndAutoRenewal(c)
		}()
	}
	wg.Wait()

	updated, err := clients.GetClientByUUID(clientUUID)
	if err != nil {
		t.Fatal(err)
	}
	expectedNewExp := expiredAt.AddDate(0, 1, 0)
	diff := updated.ExpiredAt.ToTime().Sub(expectedNewExp)
	if diff < -5*time.Second || diff > 5*time.Second {
		t.Fatalf("expected single 1-month renewal to ~%v, got %v (double-renewal?)", expectedNewExp, updated.ExpiredAt.ToTime())
	}
}

// review-2026-11-30: CheckAndAutoRenewSubscription guards Year() < 2 so a zero
// or year-1 ExpiredAt cannot trigger a massive/infinite date advancement loop.
func TestCheckAndAutoRenewSubscriptionGuardsYearLessThanTwo(t *testing.T) {
	done := make(chan struct{})
	go func() {
		defer close(done)
		CheckAndAutoRenewSubscription(models.Subscription{
			ID:               99999,
			SubscriptionName: "zero-date-sub",
			AutoRenewal:      true,
			BillingCycle:     30,
			NextRenewalAt:    models.FromTime(time.Date(1, 1, 1, 0, 0, 0, 0, time.UTC)),
		})
	}()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("CheckAndAutoRenewSubscription did not return promptly for Year() < 2")
	}
}
