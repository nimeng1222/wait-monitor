package monitoring

import (
	"strconv"
	"testing"
	"time"

	"github.com/wait/wait/database/models"
	"gorm.io/gorm"
)

func TestEscalationDueRequiresWindowAndUnresolvedIncident(t *testing.T) {
	db := setupMonitoringTestDB(t)
	now := time.Now().UTC().Truncate(time.Second)
	seedEscalatableSyntheticCheck(t, db, 7)
	incident := models.Incident{
		Fingerprint: "synthetic:7", SourceType: "synthetic", SourceID: "7", RuleID: "7",
		Title: "probe down", Message: "timeout", Severity: "critical", Status: "open",
		FirstSeenAt: models.FromTime(now.Add(-30 * time.Minute)),
		LastSeenAt:  models.FromTime(now),
		// R2 前提：升级前该 incident 必须已成功送达过告警。
		NotificationSent: true,
	}
	if err := db.Create(&incident).Error; err != nil {
		t.Fatalf("create incident: %v", err)
	}

	// 未到升级时长：不触发。
	if due, err := EscalationDue(incident.Id, 60, now); err != nil || due {
		t.Fatalf("due before the window = %v (err %v), want false", due, err)
	}
	// 到达时长且未升级：触发。
	if due, err := EscalationDue(incident.Id, 10, now); err != nil || !due {
		t.Fatalf("due inside the window = %v (err %v), want true", due, err)
	}

	// 恢复后不再触发。
	if err := db.Model(&models.Incident{}).Where("id = ?", incident.Id).Update("status", "resolved").Error; err != nil {
		t.Fatalf("resolve incident: %v", err)
	}
	if due, err := EscalationDue(incident.Id, 10, now); err != nil || due {
		t.Fatalf("resolved incident reported due = %v (err %v)", due, err)
	}

	// 重新打开并记录升级：此后不再触发（事件行即幂等标记）。
	if err := db.Model(&models.Incident{}).Where("id = ?", incident.Id).Update("status", "open").Error; err != nil {
		t.Fatalf("reopen incident: %v", err)
	}
	performed, err := RecordEscalation(incident.Id, "still unresolved", now)
	if err != nil || !performed {
		t.Fatalf("RecordEscalation performed=%v err=%v", performed, err)
	}
	repeat, err := RecordEscalation(incident.Id, "still unresolved", now)
	if err != nil || repeat {
		t.Fatalf("RecordEscalation was not idempotent: performed=%v err=%v", repeat, err)
	}
	if due, err := EscalationDue(incident.Id, 10, now); err != nil || due {
		t.Fatalf("escalation still due after being recorded: due=%v err=%v", due, err)
	}

	events, err := ListIncidentEvents(incident.Id)
	if err != nil {
		t.Fatalf("list events: %v", err)
	}
	escalations := 0
	for _, event := range events {
		if event.Type == IncidentEscalatedEventType {
			escalations++
		}
	}
	if escalations != 1 {
		t.Fatalf("escalated events = %d, want 1", escalations)
	}
}

func TestEscalationDueRespectsMuteAndSuppression(t *testing.T) {
	db := setupMonitoringTestDB(t)
	now := time.Now().UTC().Truncate(time.Second)
	muted := models.Incident{
		Fingerprint: "load:1:node-1", SourceType: "load", SourceID: "1", RuleID: "1",
		Title: "cpu high", Severity: "warning", Status: "open",
		FirstSeenAt:      models.FromTime(now.Add(-30 * time.Minute)),
		LastSeenAt:       models.FromTime(now),
		MuteMode:         "until_recovery",
		MutedAt:          models.FromTime(now.Add(-5 * time.Minute)),
		NotificationSent: true,
	}
	if err := db.Create(&muted).Error; err != nil {
		t.Fatalf("create incident: %v", err)
	}
	if due, err := EscalationDue(muted.Id, 10, now); err != nil || due {
		t.Fatalf("muted incident escalated: due=%v err=%v", due, err)
	}
	if !IsIncidentMuted(muted, now) {
		t.Fatal("IsIncidentMuted did not report the muted incident")
	}

	suppressed := models.Incident{
		Fingerprint: "network:1:node-1", SourceType: "network", SourceID: "1", RuleID: "1",
		Title: "ping loss", Severity: "warning", Status: "open", Suppressed: true,
		FirstSeenAt:      models.FromTime(now.Add(-30 * time.Minute)),
		LastSeenAt:       models.FromTime(now),
		NotificationSent: true,
	}
	if err := db.Create(&suppressed).Error; err != nil {
		t.Fatalf("create suppressed incident: %v", err)
	}
	if due, err := EscalationDue(suppressed.Id, 10, now); err != nil || due {
		t.Fatalf("suppressed incident escalated: due=%v err=%v", due, err)
	}
}

func TestEscalationDueZeroMinutesDisabled(t *testing.T) {
	setupMonitoringTestDB(t)
	if due, err := EscalationDue(1, 0, time.Now()); err != nil || due {
		t.Fatalf("zero minutes reported due=%v err=%v", due, err)
	}
}

// R2 回归：从未成功送达过告警的 incident 不升级——否则第二渠道会成为用户的
// 第一次接触，绕过首告警策略。
func TestEscalationRequiresDeliveredAlert(t *testing.T) {
	db := setupMonitoringTestDB(t)
	now := time.Now().UTC().Truncate(time.Second)
	seedEscalatableSyntheticCheck(t, db, 9)
	incident := models.Incident{
		Fingerprint: "synthetic:9", SourceType: "synthetic", SourceID: "9", RuleID: "9",
		Title: "probe down", Severity: "critical", Status: "open",
		FirstSeenAt: models.FromTime(now.Add(-30 * time.Minute)),
		LastSeenAt:  models.FromTime(now),
	}
	if err := db.Create(&incident).Error; err != nil {
		t.Fatalf("create incident: %v", err)
	}
	if due, err := EscalationDue(incident.Id, 10, now); err != nil || due {
		t.Fatalf("incident without a delivered alert escalated: due=%v err=%v", due, err)
	}
	if err := db.Model(&models.Incident{}).Where("id = ?", incident.Id).Update("notification_sent", true).Error; err != nil {
		t.Fatalf("mark delivered: %v", err)
	}
	if due, err := EscalationDue(incident.Id, 10, now); err != nil || !due {
		t.Fatalf("delivered incident not due: due=%v err=%v", due, err)
	}
}

// R2 回归：incident 创建后才开的维护窗口同样抑制升级——incident 行上的
// Suppressed 快照表达不了这一点，必须发送前重新计算。
func TestEscalationDueReEvaluatesMaintenanceWindowAtSendTime(t *testing.T) {
	db := setupMonitoringTestDB(t)
	now := time.Now().UTC().Truncate(time.Second)
	seedEscalatableSyntheticCheck(t, db, 11)
	incident := models.Incident{
		Fingerprint: "synthetic:11", SourceType: "synthetic", SourceID: "11", RuleID: "11",
		Title: "probe down", Severity: "critical", Status: "open",
		FirstSeenAt:      models.FromTime(now.Add(-30 * time.Minute)),
		LastSeenAt:       models.FromTime(now),
		NotificationSent: true,
	}
	if err := db.Create(&incident).Error; err != nil {
		t.Fatalf("create incident: %v", err)
	}
	if due, err := EscalationDue(incident.Id, 10, now); err != nil || !due {
		t.Fatalf("baseline escalation not due: due=%v err=%v", due, err)
	}
	window := models.MaintenanceWindow{
		Name: "late window", StartsAt: models.FromTime(now.Add(-time.Minute)),
		EndsAt: models.FromTime(now.Add(time.Hour)), Enabled: true,
	}
	if err := db.Create(&window).Error; err != nil {
		t.Fatalf("create maintenance window: %v", err)
	}
	if due, err := EscalationDue(incident.Id, 10, now); err != nil || due {
		t.Fatalf("maintenance window opened later did not suppress escalation: due=%v err=%v", due, err)
	}
}

// seedEscalatableSyntheticCheck 造一个开关全开的 synthetic check，供 incident 的
// 来源校验使用。
func seedEscalatableSyntheticCheck(t *testing.T, db *gorm.DB, id uint) models.SyntheticCheck {
	t.Helper()
	check := models.SyntheticCheck{
		Id: id, Name: "check", Type: "http", Target: "https://example.com/health", Method: "GET",
		ExpectedStatus: 200, IntervalSeconds: 60, TimeoutSeconds: 10, FailureThreshold: 1,
		RecoveryThreshold: 1, CooldownSeconds: 1800, NotificationEnabled: true, Enabled: true,
	}
	if err := db.Create(&check).Error; err != nil {
		t.Fatalf("create check %d: %v", id, err)
	}
	return check
}

// seedEscalatableIncident 造一个「已送达告警、打开足够久」的 open incident。
func seedEscalatableIncident(t *testing.T, db *gorm.DB, sourceType, ruleID string) models.Incident {
	t.Helper()
	now := time.Now().UTC().Truncate(time.Second)
	incident := models.Incident{
		Fingerprint: "esc-src:" + sourceType + ":" + ruleID, SourceType: sourceType,
		SourceID: ruleID, RuleID: ruleID, Title: sourceType + " alert", Message: "failing",
		Severity: "critical", Status: "open",
		FirstSeenAt: models.FromTime(now.Add(-30 * time.Minute)),
		LastSeenAt:  models.FromTime(now),
		// 升级前提：该 incident 成功送达过告警（NotificationSent 只是快照，
		// 真正的开关校验走来源对象）。
		NotificationSent: true,
	}
	if err := db.Create(&incident).Error; err != nil {
		t.Fatalf("create incident: %v", err)
	}
	return incident
}

// R2 回归：synthetic 升级前必须重新读取 SyntheticCheck 的通知开关——
// disabled / notification_enabled=false 都不得升级，Restore 后才恢复可升级。
func TestEscalationDueRejectsDisabledSyntheticCheck(t *testing.T) {
	db := setupMonitoringTestDB(t)
	now := time.Now().UTC().Truncate(time.Second)

	check := models.SyntheticCheck{
		Name: "checkout", Type: "http", Target: "https://example.com/health", Method: "GET",
		ExpectedStatus: 200, IntervalSeconds: 60, TimeoutSeconds: 10, FailureThreshold: 1,
		RecoveryThreshold: 1, CooldownSeconds: 1800, NotificationEnabled: true, Enabled: true,
	}
	if err := db.Create(&check).Error; err != nil {
		t.Fatalf("create check: %v", err)
	}
	incident := seedEscalatableIncident(t, db, "synthetic", strconv.FormatUint(uint64(check.Id), 10))

	// 基线：开关全开 → 到窗即可升级。
	if due, err := EscalationDue(incident.Id, 10, now); err != nil || !due {
		t.Fatalf("baseline escalation not due: due=%v err=%v", due, err)
	}

	// 关掉 NotificationEnabled：即使已送达过告警也不升级。
	if err := db.Model(&models.SyntheticCheck{}).Where("id = ?", check.Id).
		Update("notification_enabled", false).Error; err != nil {
		t.Fatalf("disable notifications: %v", err)
	}
	if due, err := EscalationDue(incident.Id, 10, now); err != nil || due {
		t.Fatalf("escalated a check with notifications disabled: due=%v err=%v", due, err)
	}

	// 重新打开通知、但 disabled 整个 check：同样不得升级。
	if err := db.Model(&models.SyntheticCheck{}).Where("id = ?", check.Id).
		Updates(map[string]any{"notification_enabled": true, "enabled": false}).Error; err != nil {
		t.Fatalf("disable check: %v", err)
	}
	if due, err := EscalationDue(incident.Id, 10, now); err != nil || due {
		t.Fatalf("escalated a disabled check: due=%v err=%v", due, err)
	}

	// 两个开关都恢复：重新可升级（发送前重新读取，而不是只看 incident 快照）。
	if err := db.Model(&models.SyntheticCheck{}).Where("id = ?", check.Id).
		Update("enabled", true).Error; err != nil {
		t.Fatalf("re-enable check: %v", err)
	}
	if due, err := EscalationDue(incident.Id, 10, now); err != nil || !due {
		t.Fatalf("escalation not restored after re-enabling: due=%v err=%v", due, err)
	}

	// check 被删除：来源对象不存在，不得升级。
	if err := db.Delete(&models.SyntheticCheck{}, check.Id).Error; err != nil {
		t.Fatalf("delete check: %v", err)
	}
	if due, err := EscalationDue(incident.Id, 10, now); err != nil || due {
		t.Fatalf("escalated an incident whose check was deleted: due=%v err=%v", due, err)
	}
}

// R2 回归：offline incident 必须尊重 OfflineNotification.Enable 这个逐客户端开关。
func TestEscalationDueRespectsOfflineSwitch(t *testing.T) {
	db := setupMonitoringTestDB(t)
	now := time.Now().UTC().Truncate(time.Second)

	clientUUID := "11111111-1111-1111-1111-111111111111"
	offline := models.OfflineNotification{Client: clientUUID, Enable: true, GracePeriod: 180}
	if err := db.Create(&offline).Error; err != nil {
		t.Fatalf("create offline config: %v", err)
	}
	incident := seedEscalatableIncident(t, db, "offline", clientUUID)
	if due, err := EscalationDue(incident.Id, 10, now); err != nil || !due {
		t.Fatalf("baseline escalation not due: due=%v err=%v", due, err)
	}
	if err := db.Model(&models.OfflineNotification{}).Where("client = ?", clientUUID).
		Update("enable", false).Error; err != nil {
		t.Fatalf("disable offline notifications: %v", err)
	}
	if due, err := EscalationDue(incident.Id, 10, now); err != nil || due {
		t.Fatalf("escalated an offline incident with notifications disabled: due=%v err=%v", due, err)
	}
}

// R2 回归：维护窗口的规则匹配必须带来源类型——相同数字 ID 不跨来源互相抑制；
// node_uuids 仍按节点匹配；全局窗口仍对所有来源生效。
func TestMaintenanceWindowDoesNotCrossSourceRuleIDs(t *testing.T) {
	db := setupMonitoringTestDB(t)
	now := time.Now().UTC().Truncate(time.Second)

	const ruleID = "7"
	loadNode := "22222222-2222-2222-2222-222222222222"
	networkNode := "44444444-4444-4444-4444-444444444444"

	// 同一个数字 7：synthetic check 7 与 load 规则 7 同时存在。
	check := seedEscalatableSyntheticCheck(t, db, 7)
	load := models.LoadNotification{Id: 7, Name: "load-7", Metric: "cpu", Threshold: 80, Ratio: 0.8, Interval: 15}
	if err := db.Create(&load).Error; err != nil {
		t.Fatalf("create load rule: %v", err)
	}
	window := models.MaintenanceWindow{
		Name: "check-7 window", StartsAt: models.FromTime(now.Add(-time.Hour)),
		EndsAt: models.FromTime(now.Add(time.Hour)), CheckIDs: models.StringArray{ruleID}, Enabled: true,
	}
	if err := db.Create(&window).Error; err != nil {
		t.Fatalf("create maintenance window: %v", err)
	}

	syntheticIncident := seedEscalatableIncident(t, db, "synthetic", ruleID)
	loadIncident := seedEscalatableIncident(t, db, "load", ruleID)
	loadIncident.NodeUUID = loadNode
	if err := db.Model(&models.Incident{}).Where("id = ?", loadIncident.Id).
		Update("node_uuid", loadNode).Error; err != nil {
		t.Fatalf("set load node: %v", err)
	}
	networkIncident := seedEscalatableIncident(t, db, "network", ruleID)
	networkIncident.NodeUUID = networkNode
	if err := db.Model(&models.Incident{}).Where("id = ?", networkIncident.Id).
		Update("node_uuid", networkNode).Error; err != nil {
		t.Fatalf("set network node: %v", err)
	}

	// 1) synthetic 7 与 load 7 共存：check_ids=["7"] 只抑制 synthetic incident，
	//    load/network incident 不因同编号被抑制。
	if due, err := EscalationDue(syntheticIncident.Id, 10, now); err != nil || due {
		t.Fatalf("synthetic incident not suppressed by its own window: due=%v err=%v", due, err)
	}
	if due, err := EscalationDue(loadIncident.Id, 10, now); err != nil || !due {
		t.Fatalf("load incident suppressed by a synthetic check window (cross-source): due=%v err=%v", due, err)
	}
	if due, err := EscalationDue(networkIncident.Id, 10, now); err != nil || !due {
		t.Fatalf("network incident suppressed by a check_ids entry: due=%v err=%v", due, err)
	}

	// 2) 删除 synthetic 7 后，同一窗口仍然不抑制 load——check_ids 的归属不随
	//    数据库里的对象变化而改变。
	if err := db.Delete(&models.SyntheticCheck{}, check.Id).Error; err != nil {
		t.Fatalf("delete check: %v", err)
	}
	if due, err := EscalationDue(loadIncident.Id, 10, now); err != nil || !due {
		t.Fatalf("load incident suppressed after the synthetic check was deleted: due=%v err=%v", due, err)
	}

	// 3) 新增同编号对象不能改变窗口归属：先把窗口改成没有 synthetic check 的编号 8，
	//    再创建 load 规则 8——窗口仍只属于 synthetic id 空间。
	if err := db.Model(&models.MaintenanceWindow{}).Where("id = ?", window.Id).
		Update("check_ids", models.StringArray{"8"}).Error; err != nil {
		t.Fatalf("re-scope window: %v", err)
	}
	load8 := models.LoadNotification{Id: 8, Name: "load-8", Metric: "ram", Threshold: 90, Ratio: 0.5, Interval: 5}
	if err := db.Create(&load8).Error; err != nil {
		t.Fatalf("create load rule 8: %v", err)
	}
	load8Incident := seedEscalatableIncident(t, db, "load", "8")
	load8Incident.NodeUUID = "55555555-5555-5555-5555-555555555555"
	if err := db.Model(&models.Incident{}).Where("id = ?", load8Incident.Id).
		Update("node_uuid", load8Incident.NodeUUID).Error; err != nil {
		t.Fatalf("set load8 node: %v", err)
	}
	if due, err := EscalationDue(load8Incident.Id, 10, now); err != nil || !due {
		t.Fatalf("newly created load rule 8 was suppressed by a check_ids window: due=%v err=%v", due, err)
	}
	// 同一窗口对真正拥有该编号的 synthetic incident 生效。
	synthetic8Incident := seedEscalatableIncident(t, db, "synthetic", "8")
	seedEscalatableSyntheticCheck(t, db, 8)
	if due, err := EscalationDue(synthetic8Incident.Id, 10, now); err != nil || due {
		t.Fatalf("synthetic incident not suppressed by the window for its own check: due=%v err=%v", due, err)
	}

	// 4) node_uuids 仍按节点范围匹配（与来源无关）。
	nodeWindow := models.MaintenanceWindow{
		Name: "node window", StartsAt: models.FromTime(now.Add(-time.Hour)),
		EndsAt:    models.FromTime(now.Add(time.Hour)),
		NodeUUIDs: models.StringArray{loadIncident.NodeUUID}, Enabled: true,
	}
	if err := db.Create(&nodeWindow).Error; err != nil {
		t.Fatalf("create node window: %v", err)
	}
	if due, err := EscalationDue(loadIncident.Id, 10, now); err != nil || due {
		t.Fatalf("node-scoped window did not suppress the load incident: due=%v err=%v", due, err)
	}
	if due, err := EscalationDue(networkIncident.Id, 10, now); err != nil || !due {
		t.Fatalf("node window leaked to another node's incident: due=%v err=%v", due, err)
	}

	// 5) 全局窗口（既无 check_ids 也无 node_uuids）对所有来源生效。
	globalWindow := models.MaintenanceWindow{
		Name: "global", StartsAt: models.FromTime(now.Add(-time.Hour)),
		EndsAt: models.FromTime(now.Add(time.Hour)), Enabled: true,
	}
	if err := db.Create(&globalWindow).Error; err != nil {
		t.Fatalf("create global window: %v", err)
	}
	for _, incident := range []models.Incident{syntheticIncident, loadIncident, networkIncident} {
		if due, err := EscalationDue(incident.Id, 10, now); err != nil || due {
			t.Fatalf("global window did not suppress incident %d: due=%v err=%v", incident.Id, due, err)
		}
	}
}
