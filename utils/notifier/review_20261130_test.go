package notifier

import (
	"context"
	"encoding/json"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/wait/wait/common"
	"github.com/wait/wait/config"
	"github.com/wait/wait/database/clients"
	"github.com/wait/wait/database/dbcore"
	"github.com/wait/wait/database/models"
	messageevent "github.com/wait/wait/database/models/messageEvent"
	dmonitoring "github.com/wait/wait/database/monitoring"
	"github.com/wait/wait/database/trafficstate"
	"github.com/wait/wait/utils/messageSender"
	"github.com/wait/wait/ws"
)

// review-2026-11-30 P2-8: RegisterConnection records connectionID synchronously
// so fast disconnect before async OnlineNotification still enters grace period,
// and reconnect during grace period cannot leave a phantom open incident.
func TestOfflineOnlineConnectionRaceAndGracePeriod(t *testing.T) {
	db := dbcore.GetDBInstance()
	prevNotif, _ := config.GetAs[bool](config.NotificationEnabledKey, false)
	t.Cleanup(func() { _ = config.Set(config.NotificationEnabledKey, prevNotif) })
	_ = config.Set(config.NotificationEnabledKey, true)

	clientUUID, _, err := clients.CreateClientWithName("offline-race-node")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		ClearClientState(clientUUID)
		_ = clients.DeleteClient(clientUUID)
	})
	_ = db.Create(&models.OfflineNotification{Client: clientUUID, Enable: true, GracePeriod: 1}).Error

	graceEntered := make(chan struct{})
	graceRelease := make(chan struct{})
	var graceOnce sync.Once
	prevSleep := offlineGraceSleepFn
	offlineGraceSleepFn = func(time.Duration) {
		graceOnce.Do(func() { close(graceEntered) })
		<-graceRelease
	}
	t.Cleanup(func() { offlineGraceSleepFn = prevSleep })

	var sentOfflineAlerts atomic.Int32
	onlineSendDone := make(chan struct{}, 2)
	prevSend := offlineSendEventFn
	offlineSendEventFn = func(ev models.EventMessage) (messageSender.DeliveryStatus, error) {
		if ev.Event == messageevent.Offline {
			sentOfflineAlerts.Add(1)
		} else if ev.Event == messageevent.Online {
			select {
			case onlineSendDone <- struct{}{}:
			default:
			}
		}
		return messageSender.DeliveryDelivered, nil
	}
	t.Cleanup(func() { offlineSendEventFn = prevSend })

	var openCalls atomic.Int32
	prevRecord := offlineRecordIncidentFn
	offlineRecordIncidentFn = func(fingerprint, sourceType, sourceID, nodeUUID, title, msg, severity string, active bool, at time.Time) (dmonitoring.ExternalTransition, error) {
		if active {
			openCalls.Add(1)
		}
		return dmonitoring.ExternalTransition{IncidentID: 1, Changed: true}, nil
	}
	t.Cleanup(func() { offlineRecordIncidentFn = prevRecord })

	// 1. Synchronous connect registration, immediate disconnect (connID 1),
	// followed by a delayed OnlineNotification for the ALREADY-ENDED connID 1.
	RegisterConnection(clientUUID, 1)
	OfflineNotification(clientUUID, 1)
	select {
	case <-graceEntered:
	case <-time.After(2 * time.Second):
		t.Fatal("expected OfflineNotification to enter grace period despite synchronous fast disconnect")
	}
	// Delayed OnlineNotification(connID 1) must NOT cancel the grace timer for connID 1.
	OnlineNotification(clientUUID, 1)

	// 2. Now client reconnects with a newer connID 2 BEFORE grace period ends.
	RegisterConnection(clientUUID, 2)
	OnlineNotification(clientUUID, 2)

	// Release grace timer for old connID 1 -> must see connID changed and NOT open phantom incident!
	close(graceRelease)
	select {
	case <-onlineSendDone:
	case <-time.After(time.Second):
	}
	time.Sleep(50 * time.Millisecond)

	if got := openCalls.Load(); got != 0 {
		t.Fatalf("grace wake-up opened phantom offline incident after reconnect: openCalls=%d", got)
	}
	if got := sentOfflineAlerts.Load(); got != 0 {
		t.Fatalf("grace wake-up sent phantom offline alert after reconnect: sentOfflineAlerts=%d", got)
	}
}

// review-2026-11-30 P2-6: if a client is deleted during the offline grace period,
// the waking goroutine must verify the client no longer exists and skip alerting.
func TestOfflineNotificationSkipsDeletedClientAfterGracePeriod(t *testing.T) {
	db := dbcore.GetDBInstance()
	prevNotif, _ := config.GetAs[bool](config.NotificationEnabledKey, false)
	t.Cleanup(func() { _ = config.Set(config.NotificationEnabledKey, prevNotif) })
	_ = config.Set(config.NotificationEnabledKey, true)

	clientUUID, _, err := clients.CreateClientWithName("offline-deleted-node")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ClearClientState(clientUUID) })
	_ = db.Create(&models.OfflineNotification{Client: clientUUID, Enable: true, GracePeriod: 1}).Error

	graceEntered := make(chan struct{})
	graceRelease := make(chan struct{})
	var graceOnce sync.Once
	prevSleep := offlineGraceSleepFn
	offlineGraceSleepFn = func(time.Duration) {
		graceOnce.Do(func() { close(graceEntered) })
		<-graceRelease
	}
	t.Cleanup(func() { offlineGraceSleepFn = prevSleep })

	var openCalls atomic.Int32
	prevRecord := offlineRecordIncidentFn
	offlineRecordIncidentFn = func(fingerprint, sourceType, sourceID, nodeUUID, title, msg, severity string, active bool, at time.Time) (dmonitoring.ExternalTransition, error) {
		if active {
			openCalls.Add(1)
		}
		return dmonitoring.ExternalTransition{}, nil
	}
	t.Cleanup(func() { offlineRecordIncidentFn = prevRecord })

	var sentAlerts atomic.Int32
	prevSend := offlineSendEventFn
	offlineSendEventFn = func(ev models.EventMessage) (messageSender.DeliveryStatus, error) {
		sentAlerts.Add(1)
		return messageSender.DeliveryDelivered, nil
	}
	t.Cleanup(func() { offlineSendEventFn = prevSend })

	RegisterConnection(clientUUID, 10)
	OfflineNotification(clientUUID, 10)
	<-graceEntered

	// Delete client while grace period is sleeping.
	if err := clients.DeleteClient(clientUUID); err != nil {
		t.Fatal(err)
	}
	close(graceRelease)
	time.Sleep(50 * time.Millisecond)

	if got := openCalls.Load(); got != 0 {
		t.Fatalf("expected 0 offline incidents for deleted client, got %d", got)
	}
	if got := sentAlerts.Load(); got != 0 {
		t.Fatalf("expected 0 offline alerts for deleted client, got %d", got)
	}
}

// review-2026-11-30: CheckTraffic does not cache threshold steps on send failure,
// clears cache when usage drops below threshold, and prevents concurrent overlap.
func TestCheckTrafficCacheRetryResetAndOverlapGuard(t *testing.T) {
	_ = dbcore.GetDBInstance()
	trafficCache.Flush()
	clients.InvalidateClientCache()
	t.Cleanup(func() {
		trafficCache.Flush()
		clients.InvalidateClientCache()
		checkTrafficRunning.Store(false)
	})

	clientUUID, _, err := clients.CreateClientWithName("traffic-retry-node")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		ws.DeleteLatestReport(clientUUID)
		_ = trafficstate.Delete(clientUUID)
		_ = clients.DeleteClient(clientUUID)
		clients.InvalidateClientCache()
	})
	const limitBytes = int64(10) << 30 // 10 GiB (above legacy GB-scaling threshold)
	if err := clients.SaveClient(map[string]interface{}{
		"uuid":               clientUUID,
		"traffic_limit":      float64(limitBytes),
		"traffic_limit_type": "sum",
		"traffic_reset_type": "none",
	}); err != nil {
		t.Fatal(err)
	}
	clients.InvalidateClientCache()

	prevPct := trafficLimitPctFn
	trafficLimitPctFn = func() (float64, error) { return 80.0, nil }
	t.Cleanup(func() { trafficLimitPctFn = prevPct })

	var sendAttempts atomic.Int32
	var shouldFail atomic.Bool
	shouldFail.Store(true)
	prevSend := sendEventFn
	sendEventFn = func(ev models.EventMessage) error {
		sendAttempts.Add(1)
		if shouldFail.Load() {
			return errors.New("provider timeout")
		}
		return nil
	}
	t.Cleanup(func() { sendEventFn = prevSend })

	// 85% usage (8.5 GiB of 10 GiB, above 80% threshold).
	ws.SetLatestReport(clientUUID, &common.Report{
		UUID:      clientUUID,
		UpdatedAt: time.Now(),
		Network:   common.NetworkReport{TotalUp: int64(4) << 30, TotalDown: (int64(4) << 30) + (int64(512) << 20)},
	})

	// Run 1: sendEventFn fails -> must NOT cache threshold step!
	CheckTraffic()
	if got := sendAttempts.Load(); got != 1 {
		t.Fatalf("expected 1 send attempt on run 1, got %d", got)
	}

	// Run 2: sendEventFn succeeds -> must retry and deliver, THEN cache!
	shouldFail.Store(false)
	CheckTraffic()
	if got := sendAttempts.Load(); got != 2 {
		t.Fatalf("expected retry send on run 2 after failed run 1, got %d attempts", got)
	}

	// Run 3: still at 85% -> cached, must NOT resend.
	CheckTraffic()
	if got := sendAttempts.Load(); got != 2 {
		t.Fatalf("expected cached 85%% step not to resend, got %d attempts", got)
	}

	// Drop usage below 80% (2 GiB = 20%) -> cache must clear!
	ws.SetLatestReport(clientUUID, &common.Report{
		UUID:      clientUUID,
		UpdatedAt: time.Now(),
		Network:   common.NetworkReport{TotalUp: int64(1) << 30, TotalDown: int64(1) << 30},
	})
	CheckTraffic()

	// Cross 85% again -> must alert again because cache was cleared below threshold!
	ws.SetLatestReport(clientUUID, &common.Report{
		UUID:      clientUUID,
		UpdatedAt: time.Now(),
		Network:   common.NetworkReport{TotalUp: int64(4) << 30, TotalDown: (int64(4) << 30) + (int64(512) << 20)},
	})
	CheckTraffic()
	if got := sendAttempts.Load(); got != 3 {
		t.Fatalf("expected re-alert after dropping below threshold, got %d attempts", got)
	}

	// Overlap guard: if checkTrafficRunning is already true, CheckTraffic returns immediately.
	checkTrafficRunning.Store(true)
	ws.SetLatestReport(clientUUID, &common.Report{
		UUID:      clientUUID,
		UpdatedAt: time.Now(),
		Network:   common.NetworkReport{TotalUp: int64(6) << 30, TotalDown: int64(5) << 30},
	})
	CheckTraffic()
	checkTrafficRunning.Store(false)
	if got := sendAttempts.Load(); got != 3 {
		t.Fatalf("expected overlapping CheckTraffic call to be skipped, got %d attempts", got)
	}
}

// review-2026-11-30: executeLoadNotificationTask skips resolving incidents for
// clients whose record query errored, and SetLoadNotificationContext stops cleanly.
func TestLoadNotificationSkipsResolveOnQueryErrorAndRespectsContext(t *testing.T) {
	prevClients := loadGetClientsByUUIDs
	loadGetClientsByUUIDs = func(uuids []string) ([]models.Client, error) {
		return []models.Client{
			{UUID: "node-err", Name: "Errored Node"},
			{UUID: "node-ok", Name: "Healthy Node"},
		}, nil
	}
	t.Cleanup(func() { loadGetClientsByUUIDs = prevClients })

	prevRecs := loadGetRecordsFn
	loadGetRecordsFn = func(clientUUID string, start, end time.Time) ([]models.Record, error) {
		if clientUUID == "node-err" {
			return nil, errors.New("sqlite busy")
		}
		return []models.Record{{Client: clientUUID, Time: models.Now(), Cpu: 10}}, nil
	}
	t.Cleanup(func() { loadGetRecordsFn = prevRecs })

	var recordedNodes []string
	prevRecord := loadRecordIncidentFn
	loadRecordIncidentFn = func(fingerprint, sourceType, sourceID, nodeUUID, title, msg, severity string, active bool, at time.Time) (dmonitoring.ExternalTransition, error) {
		recordedNodes = append(recordedNodes, nodeUUID)
		return dmonitoring.ExternalTransition{}, nil
	}
	t.Cleanup(func() { loadRecordIncidentFn = prevRecord })

	executeLoadNotificationTask(models.LoadNotification{
		Id:        99,
		Name:      "high-cpu",
		Clients:   models.StringArray{"node-err", "node-ok"},
		Metric:    "cpu",
		Threshold: 80,
		Ratio:     0.8,
		Interval:  5,
	})

	for _, n := range recordedNodes {
		if n == "node-err" {
			t.Fatal("load notifier erroneously tried to resolve incident for client with DB read error")
		}
	}
	if len(recordedNodes) != 1 || recordedNodes[0] != "node-ok" {
		t.Fatalf("expected incident check only for node-ok, got %v", recordedNodes)
	}

	// Verify SetLoadNotificationContext + Stop terminates loops cleanly.
	svc := &LoadNotificationService{
		tickers: make(map[int]*time.Ticker),
		tasks:   make(map[int][]models.LoadNotification),
	}
	ctx, cancel := context.WithCancel(context.Background())
	svc.SetBaseContext(ctx)
	if err := svc.Reload([]models.LoadNotification{{Id: 1, Interval: 10}}); err != nil {
		t.Fatal(err)
	}
	cancel()
	svc.Stop()
}

// review-2026-11-30: expire notifier supports int/float64/json.Number lead days
// and retries transient DB errors with backoff inside the same run.
func TestExpireLeadDaysParsingAndTransientRetryBackoff(t *testing.T) {
	if got := parseExpireLeadDays(14, 7); got != 14 {
		t.Fatalf("int lead days = %d, want 14", got)
	}
	if got := parseExpireLeadDays(float64(10), 7); got != 10 {
		t.Fatalf("float64 lead days = %d, want 10", got)
	}
	if got := parseExpireLeadDays(json.Number("5"), 7); got != 5 {
		t.Fatalf("json.Number lead days = %d, want 5", got)
	}
	if got := parseExpireLeadDays(0, 7); got != 7 {
		t.Fatalf("zero lead days fallback = %d, want 7", got)
	}

	prevBackoff := expireRetryBaseBackoff
	expireRetryBaseBackoff = time.Millisecond
	t.Cleanup(func() { expireRetryBaseBackoff = prevBackoff })

	prevCfg := expireGetConfigFn
	expireGetConfigFn = func() (map[string]any, error) {
		return map[string]any{
			config.ExpireNotificationEnabledKey:  true,
			config.ExpireNotificationLeadDaysKey: float64(7),
		}, nil
	}
	t.Cleanup(func() { expireGetConfigFn = prevCfg })

	var clientCalls atomic.Int32
	prevClients := expireGetClientsFn
	expireGetClientsFn = func() ([]models.Client, error) {
		if clientCalls.Add(1) < 3 {
			return nil, errors.New("transient sqlite lock")
		}
		return []models.Client{{
			UUID:      "exp-node",
			Name:      "Expiring VPS",
			ExpiredAt: models.FromTime(time.Now().Add(48 * time.Hour)),
		}}, nil
	}
	t.Cleanup(func() { expireGetClientsFn = prevClients })

	prevSubs := expireGetSubscriptionsFn
	expireGetSubscriptionsFn = func() ([]models.Subscription, error) { return nil, nil }
	t.Cleanup(func() { expireGetSubscriptionsFn = prevSubs })

	prevRenewClient := expireAutoRenewClientFn
	expireAutoRenewClientFn = func(models.Client) {}
	t.Cleanup(func() { expireAutoRenewClientFn = prevRenewClient })

	prevRenewSub := expireAutoRenewSubFn
	expireAutoRenewSubFn = func(models.Subscription) {}
	t.Cleanup(func() { expireAutoRenewSubFn = prevRenewSub })

	var sentCount atomic.Int32
	prevSend := expireSendEventFn
	expireSendEventFn = func(ev models.EventMessage) error {
		sentCount.Add(1)
		return nil
	}
	t.Cleanup(func() { expireSendEventFn = prevSend })

	cancelled := executeExpireCheck(context.Background())
	if cancelled {
		t.Fatal("expected executeExpireCheck not cancelled")
	}
	if got := clientCalls.Load(); got != 3 {
		t.Fatalf("expected 3 attempts (2 transient errors + 1 success), got %d", got)
	}
	if got := sentCount.Load(); got != 1 {
		t.Fatalf("expected 1 expiration notification after retry recovery, got %d", got)
	}
}

// review-2026-12-10: cancellable offline grace timer exits promptly on reconnect/clear,
// load metric validation uses strict allowlist (no reflect fallback), and batched record query works.
func TestOfflineGraceTimerCancellationAndLoadAllowlist(t *testing.T) {
	// Ensure allowlist accepts known metrics and rejects arbitrary Record fields.
	for _, good := range []string{"cpu", "ram", "load", "disk", "net_in", "net_out", "swap", "temp", "process", "connections", "connections_udp"} {
		if !IsAllowedLoadMetric(good) {
			t.Fatalf("expected metric %q to be allowed", good)
		}
	}
	for _, bad := range []string{"Client", "Time", "client", "", "unknown_field"} {
		if IsAllowedLoadMetric(bad) {
			t.Fatalf("expected metric %q to be rejected", bad)
		}
		if got := getMetricValue(models.Record{Cpu: 50, Client: "abc"}, bad, models.Client{}); got != 0 {
			t.Fatalf("expected getMetricValue(%q) to return 0, got %v", bad, got)
		}
	}

	// Cancellable grace wait exits well before full grace duration when cancelled via ClearClientState.
	clientUUID := "cancel-grace-test-node"
	t.Cleanup(func() { ClearClientState(clientUUID) })

	start := time.Now()
	ctx, cancel := context.WithCancel(context.Background())
	state := &notificationState{connectionID: 1, graceCancel: cancel}
	clientStates.Store(clientUUID, state)

	done := make(chan bool, 1)
	go func() {
		done <- waitOfflineGrace(ctx, 10*time.Second)
	}()
	time.Sleep(20 * time.Millisecond)
	ClearClientState(clientUUID)
	select {
	case completed := <-done:
		if completed {
			t.Fatal("expected cancelled grace timer to return completed=false")
		}
		if elapsed := time.Since(start); elapsed > 2*time.Second {
			t.Fatalf("grace timer cancellation took too long: %v", elapsed)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("grace timer did not exit after ClearClientState")
	}
}
