package messageSender

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/wait/wait/database"
	"github.com/wait/wait/database/dbcore"
	"github.com/wait/wait/database/models"
)

// TestRunEscalationSweepStopsOnContextCancel 保证巡检 goroutine 可被优雅关闭。
// 触发条件本身的语义（持续未恢复 / 已升级 / 已恢复 / mute）在
// database/monitoring 的 escalation 测试里覆盖真实 incident 表。
func TestRunEscalationSweepStopsOnContextCancel(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		RunEscalationSweep(ctx)
		close(done)
	}()
	cancel()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("escalation sweep did not stop after context cancellation")
	}
}

// TestRunEscalationPassWithoutRoutesDoesNothing 空路由表时巡检必须安全返回。
func TestRunEscalationPassWithoutRoutesDoesNothing(t *testing.T) {
	setupRouterDB(t)
	runEscalationPass()
}

// TestRunEscalationPassDeliversThroughRoute 覆盖巡检 → 路由 → 渠道的完整路径：
// 持续未恢复的 incident 升级到第二渠道，且只升级一次（幂等）。
func TestRunEscalationPassDeliversThroughRoute(t *testing.T) {
	setupRouterDB(t)
	enableNotifications(t)

	now := nowFn()
	if err := database.UpsertNotificationRoute(&models.NotificationRoute{
		Source:              "offline",
		Enabled:             true,
		Providers:           models.StringArray{"sweep-a"},
		EscalationProviders: models.StringArray{"sweep-b"},
		EscalationMinutes:   10,
	}); err != nil {
		t.Fatalf("upsert route: %v", err)
	}
	primary := newMockSender("sweep-a")
	secondary := newMockSender("sweep-b")
	installMock(t, "sweep-a", primary)
	installMock(t, "sweep-b", secondary)
	previous := routeResolver
	routeResolver = func(source, ruleID string) (models.NotificationRoute, bool) {
		if source == "offline" {
			return models.NotificationRoute{Source: "offline", Enabled: true,
				Providers: models.StringArray{"sweep-a"}, EscalationProviders: models.StringArray{"sweep-b"},
				EscalationMinutes: 10}, true
		}
		return models.NotificationRoute{}, false
	}
	t.Cleanup(func() { routeResolver = previous })

	db := dbcore.GetDBInstance()
	// offline incident 的来源开关：升级前会重新读取 OfflineNotification（R2）。
	if err := dbcoreExec(t, `INSERT INTO offline_notifications (client, enable, grace_period)
		VALUES ('node-1', 1, 180)`); err != nil {
		t.Fatalf("seed offline notification config: %v", err)
	}
	t.Cleanup(func() { dbcoreExec(t, "DELETE FROM offline_notifications") })
	incident := models.Incident{
		Fingerprint: "offline:node-1", SourceType: "offline", SourceID: "node-1", RuleID: "node-1",
		Title: "node-1 is offline", Message: "offline", Severity: "critical", Status: "open",
		FirstSeenAt: models.FromTime(now.Add(-30 * time.Minute)),
		LastSeenAt:  models.FromTime(now),
		// 升级的前提：该 incident 至少成功送达过一次告警（R2）。
		NotificationSent: true,
	}
	if err := db.Create(&incident).Error; err != nil {
		t.Fatalf("create incident: %v", err)
	}
	t.Cleanup(func() { db.Where("fingerprint = ?", incident.Fingerprint).Delete(&models.Incident{}) })

	runEscalationPass()
	// EscalationOnly：巡检只投递升级层，不重发主渠道告警。
	if got := primary.attemptCount(); got != 0 {
		t.Fatalf("primary attempts = %d, want 0 (sweep only escalates)", got)
	}
	if got := secondary.attemptCount(); got != 1 {
		t.Fatalf("escalation channel attempts = %d, want 1", got)
	}
	received := secondary.received()
	if len(received) != 1 || !strings.HasPrefix(received[0].Message, "[ESCALATED] ") {
		t.Fatalf("escalation message was not marked: %#v", received)
	}

	// 再跑一轮：incident 已有 escalated 事件，不应重复发送。
	runEscalationPass()
	if got := secondary.attemptCount(); got != 1 {
		t.Fatalf("escalation channel attempts = %d after a second pass, want 1", got)
	}
}
