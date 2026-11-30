package notifier

import (
	"strings"
	"testing"
	"time"

	"gorm.io/driver/sqlite"
	"gorm.io/gorm"

	"github.com/wait/wait/common"
	"github.com/wait/wait/database/clients"
	"github.com/wait/wait/database/dbcore"
	"github.com/wait/wait/database/models"
	"github.com/wait/wait/database/trafficstate"
	"github.com/wait/wait/ws"
)

// 验收 1e：CheckTraffic 的告警口径必须 = "当周期已用"（与 dashboard 一致）。
// 走真实链路：内存 SQLite 播种 Client，真实 trafficstate 状态机喂上报，
// 只把"发通知"与"读配置"两个外部副作用替换为接缝。review-2026-10-05
func TestCheckTrafficUsesCycleUsageBasis(t *testing.T) {
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{})
	if err != nil {
		t.Fatalf("open in-memory sqlite: %v", err)
	}
	if err := db.AutoMigrate(&models.Client{}, &models.Record{}, &models.TrafficState{}); err != nil {
		t.Fatalf("auto migrate: %v", err)
	}
	restoreDB := dbcore.OverrideDBForTest(db)
	defer restoreDB()
	// 状态机主存储在内存：换库必须清空全局内存态（review-2026-10-25 N01）。
	trafficstate.ResetMemoryForTest()
	t.Cleanup(trafficstate.ResetMemoryForTest)

	const uuid = "alert-cycle-basis-client"
	// 注意：TrafficLimit >= 1 MiB 才按字节原样使用（更小的值会被
	// normalizeTrafficLimit 当作旧版"纯 GB 数字"放大），测试值必须避开。
	const mib = int64(1024 * 1024)
	client := models.Client{
		UUID:             uuid,
		Token:            "alert-cycle-basis-token",
		Name:             "alert basis",
		TrafficLimit:     2000 * mib,
		TrafficLimitType: "sum",
		TrafficResetType: "month_start",
	}
	if err := db.Create(&client).Error; err != nil {
		t.Fatalf("seed client: %v", err)
	}
	clients.InvalidateClientCache()
	t.Cleanup(clients.InvalidateClientCache)

	// 驱动真实状态机：boot-1 两次上报累计入账 1200/600 MiB；随后重启
	// （boot-2），最新上报的原始计数只剩几百字节，周期用量仍应为 1800 MiB。
	now := time.Now()
	trafficstate.SyncReport(uuid, client, &common.Report{
		Network:   common.NetworkReport{TotalUp: 100 * mib, TotalDown: 50 * mib, BootID: "boot-1"},
		UpdatedAt: now.Add(-3 * time.Minute),
	})
	trafficstate.SyncReport(uuid, client, &common.Report{
		Network:   common.NetworkReport{TotalUp: 1300 * mib, TotalDown: 650 * mib, BootID: "boot-1"},
		UpdatedAt: now.Add(-2 * time.Minute),
	})
	trafficstate.SyncReport(uuid, client, &common.Report{
		Network:   common.NetworkReport{TotalUp: 300, TotalDown: 100, BootID: "boot-2"},
		UpdatedAt: now.Add(-time.Minute),
	})
	latest := &common.Report{
		Network:   common.NetworkReport{TotalUp: 300, TotalDown: 100, BootID: "boot-2"},
		UpdatedAt: now,
	}
	ws.SetLatestReport(uuid, latest)
	defer ws.DeleteLatestReport(uuid)

	trafficCache.Flush()
	defer trafficCache.Flush()

	var events []models.EventMessage
	originalPctFn := trafficLimitPctFn
	originalSendEventFn := sendEventFn
	t.Cleanup(func() {
		trafficLimitPctFn = originalPctFn
		sendEventFn = originalSendEventFn
	})
	trafficLimitPctFn = func() (float64, error) { return 80.0, nil }
	sendEventFn = func(event models.EventMessage) error {
		events = append(events, event)
		return nil
	}

	CheckTraffic()

	// 周期已用 1800 MiB / 上限 2000 MiB = 90% → 触发 90% 步进告警。
	// 若按旧的"原始累计"口径（sum=400 字节）则不会触发任何告警 ——
	// 有事件本身就证明口径已切换为周期用量。
	if len(events) != 1 {
		t.Fatalf("expected exactly 1 traffic event on cycle basis, got %d", len(events))
	}
	if events[0].Event != "Traffic" {
		t.Fatalf("event type = %q, want Traffic", events[0].Event)
	}
	if len(events[0].Clients) != 1 || events[0].Clients[0].UUID != uuid {
		t.Fatalf("event clients = %+v, want [%s]", events[0].Clients, uuid)
	}
	if !strings.Contains(events[0].Message, "90%") {
		t.Fatalf("event message = %q, want it to report the 90%% cycle step", events[0].Message)
	}
	if !strings.Contains(events[0].Message, "1.76 GB") { // humanBytes(1800 MiB)
		t.Fatalf("event message = %q, want cycle used bytes 1800 MiB (1.76 GB)", events[0].Message)
	}

	// 阈值步进去重：同一步进不重复告警。
	events = nil
	CheckTraffic()
	if len(events) != 0 {
		t.Fatalf("same step must not alert twice, got %d events", len(events))
	}
}

// 低于起始阈值时不告警。
func TestCheckTrafficSkipsBelowStartThreshold(t *testing.T) {
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{})
	if err != nil {
		t.Fatalf("open in-memory sqlite: %v", err)
	}
	if err := db.AutoMigrate(&models.Client{}, &models.Record{}, &models.TrafficState{}); err != nil {
		t.Fatalf("auto migrate: %v", err)
	}
	restoreDB := dbcore.OverrideDBForTest(db)
	defer restoreDB()
	// 状态机主存储在内存：换库必须清空全局内存态（review-2026-10-25 N01）。
	trafficstate.ResetMemoryForTest()
	t.Cleanup(trafficstate.ResetMemoryForTest)

	const uuid = "alert-below-threshold-client"
	const mib = int64(1024 * 1024)
	client := models.Client{
		UUID:             uuid,
		Token:            "alert-below-threshold-token",
		Name:             "alert below",
		TrafficLimit:     1024 * mib, // 1 GiB，按字节原样使用
		TrafficLimitType: "sum",
		TrafficResetType: "month_start",
	}
	if err := db.Create(&client).Error; err != nil {
		t.Fatalf("seed client: %v", err)
	}
	clients.InvalidateClientCache()
	t.Cleanup(clients.InvalidateClientCache)

	now := time.Now()
	trafficstate.SyncReport(uuid, client, &common.Report{
		Network:   common.NetworkReport{TotalUp: 10 * mib, TotalDown: 10 * mib, BootID: "boot-1"},
		UpdatedAt: now.Add(-time.Minute),
	})
	trafficstate.SyncReport(uuid, client, &common.Report{
		Network:   common.NetworkReport{TotalUp: 30 * mib, TotalDown: 30 * mib, BootID: "boot-1"},
		UpdatedAt: now,
	})
	ws.SetLatestReport(uuid, &common.Report{
		Network:   common.NetworkReport{TotalUp: 30 * mib, TotalDown: 30 * mib, BootID: "boot-1"},
		UpdatedAt: now,
	})
	defer ws.DeleteLatestReport(uuid)

	trafficCache.Flush()
	defer trafficCache.Flush()

	var events []models.EventMessage
	originalPctFn := trafficLimitPctFn
	originalSendEventFn := sendEventFn
	t.Cleanup(func() {
		trafficLimitPctFn = originalPctFn
		sendEventFn = originalSendEventFn
	})
	trafficLimitPctFn = func() (float64, error) { return 80.0, nil }
	sendEventFn = func(event models.EventMessage) error {
		events = append(events, event)
		return nil
	}

	CheckTraffic()

	if len(events) != 0 {
		t.Fatalf("usage far below threshold must not alert, got %d events", len(events))
	}
}
