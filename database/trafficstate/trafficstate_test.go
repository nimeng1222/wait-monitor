package trafficstate

import (
	"fmt"
	"sync"
	"testing"
	"time"

	"gorm.io/driver/sqlite"
	"gorm.io/gorm"

	"github.com/wait/wait/common"
	"github.com/wait/wait/database/dbcore"
	"github.com/wait/wait/database/models"
)

// 流量月结状态上收 hub 后的状态机回归测试。全部走真实实现：
// 内存 SQLite + GORM AutoMigrate + GORM Create 播种，不 mock 被测函数。
// review-2026-10-05

var trafficTestLoc = models.GetAppLocation()

func newTrafficTestDB(t *testing.T) {
	t.Helper()
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{})
	if err != nil {
		t.Fatalf("open in-memory sqlite: %v", err)
	}
	if err := db.AutoMigrate(&models.Record{}, &models.TrafficState{}); err != nil {
		t.Fatalf("auto migrate: %v", err)
	}
	if err := db.Table("records_long_term").AutoMigrate(&models.Record{}); err != nil {
		t.Fatalf("auto migrate records_long_term: %v", err)
	}
	restore := dbcore.OverrideDBForTest(db)
	t.Cleanup(restore)
	// 状态机主存储在内存：每个用例独立内存库，必须清空全局内存态，
	// 否则上一个用例的条目会跨库污染。review-2026-10-25 N01
	ResetMemoryForTest()
	t.Cleanup(ResetMemoryForTest)
}

// flushAndLoad 把内存态脏条目落库后读取该节点的持久化状态。
// review-2026-10-25 N01：落库由 FlushDirty 批量完成，断言数据库前需先 flush。
func flushAndLoad(t *testing.T, uuid string) models.TrafficState {
	t.Helper()
	if err := FlushDirty(); err != nil {
		t.Fatalf("flush dirty states: %v", err)
	}
	var state models.TrafficState
	if err := dbcore.GetDBInstance().First(&state, "client_uuid = ?", uuid).Error; err != nil {
		t.Fatalf("load state: %v", err)
	}
	return state
}

// report 构造一条带 bootId 的上报。
func report(bootID string, updatedAt time.Time, totalUp, totalDown int64) *common.Report {
	return &common.Report{
		Network:   common.NetworkReport{TotalUp: totalUp, TotalDown: totalDown, BootID: bootID},
		UpdatedAt: updatedAt,
	}
}

// Feed the production write path before reading cycle usage. review-2026-10-23 R03
func ingestCycleUsage(uuid string, client models.Client, rep *common.Report) (int64, int64) {
	SyncReport(uuid, client, rep)
	return CycleUsage(uuid, client, rep)
}

func clientMonthStart() models.Client {
	return models.Client{UUID: "traffic-ut-client", TrafficResetType: "month_start"}
}

// 验收 1a：agent 重启（boot_id 变）流量不丢、不累加重复。
func TestRebootKeepsAccumulatedUsageAndContinues(t *testing.T) {
	newTrafficTestDB(t)
	client := clientMonthStart()
	uuid := client.UUID
	sep15 := time.Date(2026, time.September, 15, 12, 0, 0, 0, trafficTestLoc)

	cases := []struct {
		bootID           string
		totalUp, totalDn int64
		wantUp, wantDown int64
		note             string
	}{
		{"boot-1", 1000, 800, 0, 0, "首条上报：基线对齐，周期用量从 0 起"},
		{"boot-1", 1500, 1200, 500, 400, "同 boot 正常增量"},
		{"boot-2", 300, 200, 500, 400, "重启后：旧周期用量保留，新读数只做基线对齐"},
		{"boot-2", 900, 700, 1100, 900, "重启后增量正常累计，不重复计入重启前部分"},
	}
	for i, tc := range cases {
		gotUp, gotDown := ingestCycleUsage(uuid, client, report(tc.bootID, sep15.Add(time.Duration(i)*time.Second), tc.totalUp, tc.totalDn))
		if gotUp != tc.wantUp || gotDown != tc.wantDown {
			t.Fatalf("%s: cycle = (%d, %d), want (%d, %d)", tc.note, gotUp, gotDown, tc.wantUp, tc.wantDown)
		}
	}

	// 状态落库断言：boot 已切换、基线=最近一次读数。
	state := flushAndLoad(t, uuid)
	if state.BootID != "boot-2" || state.BaselineUp != 900 || state.BaselineDown != 700 {
		t.Fatalf("persisted state = boot %q baseline (%d, %d), want boot-2 (900, 700)", state.BootID, state.BaselineUp, state.BaselineDown)
	}
}

// 验收 1b：同 boot_id 下计数回退（网卡计数器溢出/重置）不误算为负、不虚增。
func TestCounterRegressionUnderSameBootNeverNegative(t *testing.T) {
	newTrafficTestDB(t)
	client := clientMonthStart()
	uuid := client.UUID
	sep15 := time.Date(2026, time.September, 15, 12, 0, 0, 0, trafficTestLoc)

	cases := []struct {
		totalUp, totalDn int64
		wantUp, wantDown int64
		note             string
	}{
		{1000, 1000, 0, 0, "首条上报"},
		{1500, 1600, 500, 600, "正常增量"},
		{400, 300, 500, 600, "计数回退：用量保持不变，绝不为负"},
		{700, 650, 800, 950, "回退后从新基线继续累计"},
	}
	for i, tc := range cases {
		gotUp, gotDown := ingestCycleUsage(uuid, client, report("boot-1", sep15.Add(time.Duration(i)*time.Second), tc.totalUp, tc.totalDn))
		if gotUp != tc.wantUp || gotDown != tc.wantDown {
			t.Fatalf("%s: cycle = (%d, %d), want (%d, %d)", tc.note, gotUp, gotDown, tc.wantUp, tc.wantDown)
		}
	}
}

// 验收 1c：跨周期（月结窗口滚动）结算正确：进入新窗口清零重计，旧周期不带入。
func TestCycleRolloverSettlesPreviousWindow(t *testing.T) {
	newTrafficTestDB(t)
	client := clientMonthStart()
	uuid := client.UUID
	sep20 := time.Date(2026, time.September, 20, 12, 0, 0, 0, trafficTestLoc)
	oct2 := time.Date(2026, time.October, 2, 12, 0, 0, 0, trafficTestLoc)

	if up, down := ingestCycleUsage(uuid, client, report("boot-1", sep20, 1000, 500)); up != 0 || down != 0 {
		t.Fatalf("first report of September: cycle = (%d, %d), want (0, 0)", up, down)
	}
	if up, down := ingestCycleUsage(uuid, client, report("boot-1", sep20.Add(time.Hour), 1600, 900)); up != 600 || down != 400 {
		t.Fatalf("late September usage: cycle = (%d, %d), want (600, 400)", up, down)
	}
	// 10 月窗口滚动：即使原始计数继续增长（未重启），周期用量也要清零重计。
	if up, down := ingestCycleUsage(uuid, client, report("boot-1", oct2, 1700, 1000)); up != 0 || down != 0 {
		t.Fatalf("first report of October window: cycle = (%d, %d), want (0, 0)", up, down)
	}
	if up, down := ingestCycleUsage(uuid, client, report("boot-1", oct2.Add(time.Hour), 2000, 1300)); up != 300 || down != 300 {
		t.Fatalf("October usage: cycle = (%d, %d), want (300, 300)", up, down)
	}

	state := flushAndLoad(t, uuid)
	if !state.CycleStart.ToTime().Equal(time.Date(2026, time.October, 1, 0, 0, 0, 0, trafficTestLoc)) {
		t.Fatalf("CycleStart = %v, want 2026-10-01", state.CycleStart.ToTime())
	}
}

// 同一条上报被重复应用（如读路径与接入路径并发驱动同一状态机）不得重复入账。
func TestReapplyingSameReportIsIdempotent(t *testing.T) {
	newTrafficTestDB(t)
	client := clientMonthStart()
	uuid := client.UUID
	sep15 := time.Date(2026, time.September, 15, 12, 0, 0, 0, trafficTestLoc)

	rep := report("boot-1", sep15, 1000, 800)
	if up, down := ingestCycleUsage(uuid, client, rep); up != 0 || down != 0 {
		t.Fatalf("first apply: cycle = (%d, %d), want (0, 0)", up, down)
	}
	rep2 := report("boot-1", sep15.Add(time.Second), 1500, 1200)
	if up, down := ingestCycleUsage(uuid, client, rep2); up != 500 || down != 400 {
		t.Fatalf("second apply: cycle = (%d, %d), want (500, 400)", up, down)
	}
	// 重复应用同一条上报：增量为 0。
	for i := 0; i < 3; i++ {
		if up, down := ingestCycleUsage(uuid, client, rep2); up != 500 || down != 400 {
			t.Fatalf("reapply #%d: cycle = (%d, %d), want (500, 400)", i+1, up, down)
		}
	}
	// 接入路径同步同一条上报也应无副作用。
	SyncReport(uuid, client, rep2)
	if up, down := ingestCycleUsage(uuid, client, rep2); up != 500 || down != 400 {
		t.Fatalf("after SyncReport of same report: cycle = (%d, %d), want (500, 400)", up, down)
	}
}

// 未配置结算窗口（TrafficResetType=none/未知）时，带 bootId 的节点返回跨重启
// 累计的生命周期用量（区别于老 agent 的原始计数透传：重启不清零）。
func TestNoWindowAccumulatesLifetimeAcrossReboots(t *testing.T) {
	newTrafficTestDB(t)
	client := models.Client{UUID: "traffic-ut-client", TrafficResetType: "none"}
	uuid := client.UUID
	day1 := time.Date(2026, time.September, 15, 12, 0, 0, 0, trafficTestLoc)
	day2 := time.Date(2026, time.September, 20, 12, 0, 0, 0, trafficTestLoc)

	if up, down := ingestCycleUsage(uuid, client, report("boot-1", day1, 1000, 500)); up != 0 || down != 0 {
		t.Fatalf("first report: cycle = (%d, %d), want (0, 0)", up, down)
	}
	// 重启后生命周期累计继续（300 + 新增 700 = 1000），而不是回到原始读数。
	if up, down := ingestCycleUsage(uuid, client, report("boot-2", day2, 300, 200)); up != 0 || down != 0 {
		t.Fatalf("after reboot: cycle = (%d, %d), want (0, 0)", up, down)
	}
	if up, down := ingestCycleUsage(uuid, client, report("boot-2", day2.Add(time.Hour), 1000, 900)); up != 700 || down != 700 {
		t.Fatalf("lifetime accumulation: cycle = (%d, %d), want (700, 700)", up, down)
	}
}

// 验收 1d（前半）：带 bootId 的节点首次出现时，用 records 基线桥接本周期
// 已用量（agent 从老版本升级 / 节点中途接入不丢周期用量）。
func TestFirstStateSeedsCycleUsageFromRecordsBaseline(t *testing.T) {
	newTrafficTestDB(t)
	client := clientMonthStart()
	uuid := client.UUID
	oct1 := time.Date(2026, time.October, 1, 0, 0, 0, 0, trafficTestLoc)
	oct15 := time.Date(2026, time.October, 15, 12, 0, 0, 0, trafficTestLoc)

	// 窗口起点后的第一条记录：原始累计 400（老 agent 时期写入）。
	seed := models.Record{
		Client:       uuid,
		Time:         models.FromTime(oct1.Add(10 * time.Minute)),
		NetTotalUp:   400,
		NetTotalDown: 250,
	}
	if err := dbcore.GetDBInstance().Create(&seed).Error; err != nil {
		t.Fatalf("seed record: %v", err)
	}

	// agent 升级后首条带 bootId 的上报：原始读数 1000 → 周期用量应立即为 600。
	if up, down := ingestCycleUsage(uuid, client, report("boot-9", oct15, 1000, 700)); up != 600 || down != 450 {
		t.Fatalf("seeded cycle = (%d, %d), want (600, 450)", up, down)
	}
	// 之后继续正常增量。
	if up, down := ingestCycleUsage(uuid, client, report("boot-9", oct15.Add(time.Minute), 1200, 800)); up != 800 || down != 550 {
		t.Fatalf("continued cycle = (%d, %d), want (800, 550)", up, down)
	}
}

// 验收 1d（后半）：老 agent（无 bootId）走 records 基线路径，结果与迁移前
// cycleTrafficTotals 的行为一致（含缓存与"无基线时透传原始计数"）。
func TestLegacyAgentUsesRecordsBaselinePath(t *testing.T) {
	newTrafficTestDB(t)
	client := clientMonthStart()
	uuid := client.UUID
	// review-2026-11-30 P3-1: derive window relative to time.Now() so the test
	// never becomes a calendar time-bomb once a hardcoded month passes.
	now := time.Now().In(trafficTestLoc)
	monthStart := time.Date(now.Year(), now.Month(), 1, 0, 0, 0, 0, trafficTestLoc)
	if time.Until(monthStart.AddDate(0, 1, 0)) < 2*time.Minute {
		monthStart = monthStart.AddDate(0, 1, 0)
	}
	sampleTime := monthStart.Add(12 * time.Hour)

	// 基线记录：窗口起点后第一条，原始累计 500。
	seed := models.Record{
		Client:       uuid,
		Time:         models.FromTime(monthStart.Add(10 * time.Minute)),
		NetTotalUp:   500,
		NetTotalDown: 300,
	}
	if err := dbcore.GetDBInstance().Create(&seed).Error; err != nil {
		t.Fatalf("seed record: %v", err)
	}

	legacyRep := &common.Report{
		Network:   common.NetworkReport{TotalUp: 1500, TotalDown: 1200},
		UpdatedAt: sampleTime,
	}
	if up, down := ingestCycleUsage(uuid, client, legacyRep); up != 1000 || down != 900 {
		t.Fatalf("legacy cycle = (%d, %d), want (1000, 900)", up, down)
	}

	// 基线已按窗口缓存（TTL 到窗口结束）：再次调用结果一致且不回库也成立。
	cacheKey := fmt.Sprintf("%s:%d", uuid, monthStart.Unix())
	if _, found := legacyBaselineCache.Get(cacheKey); !found {
		t.Fatal("expected legacy baseline to be cached for the window")
	}
	if up, down := ingestCycleUsage(uuid, client, legacyRep); up != 1000 || down != 900 {
		t.Fatalf("legacy cycle after cache hit = (%d, %d), want (1000, 900)", up, down)
	}

	// 无基线节点：透传原始计数（历史行为）。
	noBaseline := &common.Report{
		Network:   common.NetworkReport{TotalUp: 700, TotalDown: 600},
		UpdatedAt: sampleTime,
	}
	if up, down := ingestCycleUsage("legacy-uuid-without-records", client, noBaseline); up != 700 || down != 600 {
		t.Fatalf("legacy without baseline = (%d, %d), want raw (700, 600)", up, down)
	}

	// 老 agent 不产生状态行。
	var count int64
	if err := dbcore.GetDBInstance().Model(&models.TrafficState{}).Where("client_uuid = ?", uuid).Count(&count).Error; err != nil {
		t.Fatalf("count states: %v", err)
	}
	if count != 0 {
		t.Fatalf("legacy reports must not create traffic_states rows, got %d", count)
	}
}

// 验收 1e 的基础：状态机对"重启后最新上报"返回的周期用量与仪表盘一致
// （CheckTraffic 直接复用 CycleUsage，告警口径测试见 notifier 包）。
func TestCycleUsageConsistentAcrossReads(t *testing.T) {
	newTrafficTestDB(t)
	client := clientMonthStart()
	uuid := client.UUID
	sep15 := time.Date(2026, time.September, 15, 12, 0, 0, 0, trafficTestLoc)

	SyncReport(uuid, client, report("boot-1", sep15, 1000, 500))
	SyncReport(uuid, client, report("boot-1", sep15.Add(time.Minute), 1600, 900))
	latest := report("boot-2", sep15.Add(2*time.Minute), 200, 100)
	SyncReport(uuid, client, latest)

	// 读路径拿到与最新上报一致的结果，多次读取稳定。
	// 重启上报只做基线对齐（重启前已入账 600/400 保留），不重复入账。
	want := int64(600)
	for i := 0; i < 3; i++ {
		up, down := CycleUsage(uuid, client, latest)
		if up != want || down != 400 {
			t.Fatalf("read #%d: cycle = (%d, %d), want (%d, 400)", i+1, up, down, want)
		}
	}
	// 重启后的新增量正常累计。
	after := report("boot-2", sep15.Add(3*time.Minute), 500, 400)
	if up, down := ingestCycleUsage(uuid, client, after); up != 900 || down != 700 {
		t.Fatalf("post-reboot growth: cycle = (%d, %d), want (900, 700)", up, down)
	}
}

// Both stale readers and out-of-order admission must leave the newest boot,
// baseline and accumulated traffic intact. review-2026-10-23 R03
func TestStaleReportsCannotReplayTrafficOrRevertBoot(t *testing.T) {
	newTrafficTestDB(t)
	client := clientMonthStart()
	now := time.Date(2026, 10, 23, 10, 0, 0, 123456701, trafficTestLoc)
	old := report("boot-1", now, 1000, 1000)
	latest := report("boot-1", now.Add(time.Nanosecond), 1200, 1300)
	SyncReport(client.UUID, client, old)
	SyncReport(client.UUID, client, latest)
	for _, snapshot := range []*common.Report{old, latest, report("boot-1", now.Add(time.Hour), 9000, 9000)} {
		if up, down := CycleUsage(client.UUID, client, snapshot); up != 200 || down != 300 {
			t.Fatalf("read mutated traffic: (%d, %d), want (200, 300)", up, down)
		}
	}
	SyncReport(client.UUID, client, report("boot-2", now.Add(2*time.Nanosecond), 50, 60))
	SyncReport(client.UUID, client, old)
	SyncReport(client.UUID, client, latest)
	newest := report("boot-2", now.Add(3*time.Nanosecond), 100, 160)
	SyncReport(client.UUID, client, newest)
	SyncReport(client.UUID, client, report("boot-1", newest.UpdatedAt, 9000, 9000))
	if up, down := CycleUsage(client.UUID, client, old); up != 250 || down != 400 {
		t.Fatalf("stale/equal reports changed usage: (%d, %d), want (250, 400)", up, down)
	}
	state := flushAndLoad(t, client.UUID)
	if state.BootID != "boot-2" || state.BaselineUp != 100 || state.LastReportAt != newest.UpdatedAt.UnixNano() {
		t.Fatalf("state rewound: %+v", state)
	}
}

func TestOldMonthAndClientSnapshotCannotResetCurrentUsage(t *testing.T) {
	newTrafficTestDB(t)
	client := clientMonthStart()
	old := report("boot-1", time.Date(2026, 9, 30, 23, 59, 59, 0, trafficTestLoc), 1000, 1000)
	rollover := report("boot-1", old.UpdatedAt.Add(2*time.Second), 1200, 1200)
	latest := report("boot-1", rollover.UpdatedAt.Add(time.Second), 1400, 1500)
	for _, rep := range []*common.Report{old, rollover, latest} {
		SyncReport(client.UUID, client, rep)
	}
	staleClient := client
	staleClient.TrafficResetType = "purchase_day"
	staleClient.PurchaseDate = models.FromTime(old.UpdatedAt)
	CycleUsage(client.UUID, staleClient, old)
	SyncReport(client.UUID, staleClient, old)
	if up, down := CycleUsage(client.UUID, client, latest); up != 200 || down != 300 {
		t.Fatalf("old month/config reset usage: (%d, %d), want (200, 300)", up, down)
	}
}

func TestCycleUsageDoesNotCreateMissingState(t *testing.T) {
	newTrafficTestDB(t)
	client := clientMonthStart()
	rep := report("boot-1", time.Now(), 1000, 1000)
	if up, down := CycleUsage(client.UUID, client, rep); up != 0 || down != 0 {
		t.Fatalf("unadmitted report has usage (%d, %d)", up, down)
	}
	if err := FlushDirty(); err != nil {
		t.Fatalf("flush: %v", err)
	}
	var count int64
	if err := dbcore.GetDBInstance().Model(&models.TrafficState{}).Count(&count).Error; err != nil || count != 0 {
		t.Fatalf("read created state: count=%d err=%v", count, err)
	}
}

func TestExistingStateWithoutWatermarkAcceptsNextReport(t *testing.T) {
	newTrafficTestDB(t)
	client := clientMonthStart()
	now := time.Date(2026, 10, 23, 10, 0, 0, 0, trafficTestLoc)
	state := firstState(client.UUID, client, "boot-1", 1000, 1000, now)
	if err := saveState(dbcore.GetDBInstance(), &state); err != nil {
		t.Fatal(err)
	}
	if up, down := ingestCycleUsage(client.UUID, client, report("boot-1", now.Add(time.Second), 1200, 1300)); up != 200 || down != 300 {
		t.Fatalf("pre-migration row did not advance: (%d, %d)", up, down)
	}
}

// Upgrading an existing SQLite table must preserve accumulated usage and then
// establish the report watermark on the next real admission. review-2026-10-23 R03
func TestWatermarkMigrationPreservesExistingUsage(t *testing.T) {
	newTrafficTestDB(t)
	db := dbcore.GetDBInstance()
	client := clientMonthStart()
	state := models.TrafficState{
		ClientUUID: client.UUID, BootID: "boot", BaselineUp: 1500, BaselineDown: 1500,
		CycleUp: 500, CycleDown: 500, HasCycle: true,
		CycleStart: models.FromTime(time.Date(2026, 10, 1, 0, 0, 0, 0, trafficTestLoc)),
	}
	if err := db.Create(&state).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Migrator().DropColumn(&models.TrafficState{}, "LastReportAt"); err != nil {
		t.Fatal(err)
	}
	if err := db.AutoMigrate(&models.TrafficState{}); err != nil {
		t.Fatal(err)
	}
	var migrated models.TrafficState
	if err := db.First(&migrated, "client_uuid = ?", client.UUID).Error; err != nil {
		t.Fatal(err)
	}
	if migrated.CycleUp != 500 || migrated.BaselineUp != 1500 || migrated.LastReportAt != 0 {
		t.Fatalf("migration changed existing usage: %+v", migrated)
	}
	latest := report("boot", time.Date(2026, 10, 23, 12, 0, 0, 0, trafficTestLoc), 1600, 1600)
	SyncReport(client.UUID, client, latest)
	if up, down := CycleUsage(client.UUID, client, latest); up != 600 || down != 600 {
		t.Fatalf("migrated cycle = (%d, %d), want (600, 600)", up, down)
	}
	migrated = flushAndLoad(t, client.UUID)
	if migrated.LastReportAt != latest.UpdatedAt.UnixNano() {
		t.Fatalf("next admission did not establish watermark: %d", migrated.LastReportAt)
	}
}

func TestClientConfigAppliesOnNewReport(t *testing.T) {
	newTrafficTestDB(t)
	client := clientMonthStart()
	now := time.Date(2026, 10, 23, 12, 0, 0, 0, trafficTestLoc)
	SyncReport(client.UUID, client, report("boot", now, 1000, 1000))
	latest := report("boot", now.Add(time.Second), 1200, 1200)
	SyncReport(client.UUID, client, latest)
	changed := client
	changed.TrafficResetType = "purchase_day"
	changed.PurchaseDate = models.FromTime(time.Date(2026, 8, 15, 0, 0, 0, 0, trafficTestLoc))
	if up, _ := CycleUsage(client.UUID, changed, latest); up != 200 {
		t.Fatalf("a read applied configuration to an old report: %d", up)
	}
	next := report("boot", now.Add(2*time.Second), 1400, 1400)
	SyncReport(client.UUID, changed, next)
	if up, _ := CycleUsage(client.UUID, changed, next); up != 0 {
		t.Fatalf("new admission did not adopt the new window: %d", up)
	}
	if up, _ := CycleUsage(client.UUID, client, latest); up != 0 {
		t.Fatalf("stale configuration rewound the new window: %d", up)
	}
}

// Calendar shifts must start from the first day before clamping the anchor.
// review-2026-10-23 R05
func TestPurchaseDayWindowsAtShortMonthsAndYearBoundary(t *testing.T) {
	cases := []struct {
		name            string
		day             int
		now, start, end string
	}{
		{"31 January", 31, "2026-01-31", "2026-01-31", "2026-02-28"},
		{"31 before March anchor", 31, "2026-03-29", "2026-02-28", "2026-03-31"},
		{"31 March anchor", 31, "2026-03-31", "2026-03-31", "2026-04-30"},
		{"31 short month", 31, "2026-04-30", "2026-04-30", "2026-05-31"},
		{"31 leap February", 31, "2028-02-29", "2028-02-29", "2028-03-31"},
		{"30 before March anchor", 30, "2026-03-29", "2026-02-28", "2026-03-30"},
		{"29 non-leap February", 29, "2026-02-28", "2026-02-28", "2026-03-29"},
		{"1 new year", 1, "2027-01-01", "2027-01-01", "2027-02-01"},
		{"31 before new-year anchor", 31, "2027-01-01", "2026-12-31", "2027-01-31"},
	}
	parse := func(value string) time.Time {
		date, err := time.ParseInLocation("2006-01-02", value, trafficTestLoc)
		if err != nil {
			t.Fatal(err)
		}
		return date
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			client := models.Client{TrafficResetType: "purchase_day", PurchaseDate: models.FromTime(time.Date(2026, 1, tc.day, 0, 0, 0, 0, trafficTestLoc))}
			start, end, ok := ResetWindow(client, parse(tc.now))
			if !ok || !start.Equal(parse(tc.start)) || !end.Equal(parse(tc.end)) {
				t.Fatalf("window=(%s,%s), want (%s,%s)", start, end, tc.start, tc.end)
			}
		})
	}
}

func TestPurchaseDay31TrafficResetsOnActualAnchor(t *testing.T) {
	newTrafficTestDB(t)
	client := models.Client{UUID: "purchase31", TrafficResetType: "purchase_day", PurchaseDate: models.FromTime(time.Date(2026, 1, 31, 0, 0, 0, 0, trafficTestLoc))}
	march28 := time.Date(2026, 3, 28, 12, 0, 0, 0, trafficTestLoc)
	ingestCycleUsage(client.UUID, client, report("boot", march28, 1000, 1000))
	if up, _ := ingestCycleUsage(client.UUID, client, report("boot", march28.Add(24*time.Hour), 1200, 1200)); up != 200 {
		t.Fatalf("March 29 usage=%d, want 200", up)
	}
	if up, _ := ingestCycleUsage(client.UUID, client, report("boot", march28.Add(72*time.Hour), 1600, 1600)); up != 0 {
		t.Fatalf("March 31 usage=%d, want 0", up)
	}
}

// 内存态架构回归（review-2026-10-25 N01）：上报只更新内存、不产生数据库写；
// 读路径在 flush 之前即可见最新值；FlushDirty 批量落库并清除脏标记，
// 无脏条目时再次 flush 不产生任何变更。
func TestMemoryStateVisibleBeforeFlushAndPersistedByFlush(t *testing.T) {
	newTrafficTestDB(t)
	client := clientMonthStart()
	uuid := client.UUID
	sep15 := time.Date(2026, time.September, 15, 12, 0, 0, 0, trafficTestLoc)

	SyncReport(uuid, client, report("boot-1", sep15, 1000, 800))
	latest := report("boot-1", sep15.Add(time.Second), 1500, 1200)
	SyncReport(uuid, client, latest)

	// 上报接入不得产生数据库写（N01 的核心约束：写放大只在 flush 发生）。
	var count int64
	if err := dbcore.GetDBInstance().Model(&models.TrafficState{}).Count(&count).Error; err != nil || count != 0 {
		t.Fatalf("ingest must not persist before flush: count=%d err=%v", count, err)
	}
	if up, down := CycleUsage(uuid, client, latest); up != 500 || down != 400 {
		t.Fatalf("in-memory usage before flush = (%d, %d), want (500, 400)", up, down)
	}

	if err := FlushDirty(); err != nil {
		t.Fatalf("flush: %v", err)
	}
	state := flushAndLoad(t, uuid)
	if state.CycleUp != 500 || state.CycleDown != 400 || state.LastReportAt != latest.UpdatedAt.UnixNano() {
		t.Fatalf("flushed state = cycle(%d, %d) watermark %d", state.CycleUp, state.CycleDown, state.LastReportAt)
	}

	// 脏标记已清：再次 flush 不改变持久化内容。
	before := state
	if err := FlushDirty(); err != nil {
		t.Fatalf("second flush: %v", err)
	}
	if after := flushAndLoad(t, uuid); after != before {
		t.Fatalf("idle flush changed persisted state: %+v → %+v", before, after)
	}

	// 新上报重新置脏，下一次 flush 更新落库。
	next := report("boot-1", sep15.Add(2*time.Second), 2000, 1600)
	SyncReport(uuid, client, next)
	if up, down := CycleUsage(uuid, client, next); up != 1000 || down != 800 {
		t.Fatalf("usage after new report = (%d, %d), want (1000, 800)", up, down)
	}
	state = flushAndLoad(t, uuid)
	if state.CycleUp != 1000 || state.CycleDown != 800 || state.LastReportAt != next.UpdatedAt.UnixNano() {
		t.Fatalf("second flush state = cycle(%d, %d) watermark %d", state.CycleUp, state.CycleDown, state.LastReportAt)
	}
}

// review-2026-11-30 P2-5/P2-6: Delete acquires flushMu + nodeLock(uuid) and
// removes both memory and DB rows atomically so concurrent FlushDirty cannot
// resurrect a deleted client's traffic_states row.
func TestDeleteAndFlushDirtyCannotResurrectDeletedRow(t *testing.T) {
	newTrafficTestDB(t)
	client := clientMonthStart()
	now := time.Now().Truncate(time.Second)

	for i := 0; i < 20; i++ {
		ts := now.Add(time.Duration(i) * time.Second)
		SyncReport(client.UUID, client, report("boot-del", ts, int64(1000+i*100), int64(2000+i*100)))
		var wg sync.WaitGroup
		wg.Add(2)
		go func() {
			defer wg.Done()
			_ = FlushDirty()
		}()
		go func() {
			defer wg.Done()
			if err := Delete(client.UUID); err != nil {
				t.Errorf("Delete failed: %v", err)
			}
		}()
		wg.Wait()

		// After Delete + concurrent FlushDirty both finish, another FlushDirty
		// must NOT resurrect any row.
		if err := Delete(client.UUID); err != nil {
			t.Fatalf("final Delete: %v", err)
		}
		if err := FlushDirty(); err != nil {
			t.Fatalf("post-delete FlushDirty: %v", err)
		}
		var count int64
		if err := dbcore.GetDBInstance().Model(&models.TrafficState{}).Where("client_uuid = ?", client.UUID).Count(&count).Error; err != nil {
			t.Fatal(err)
		}
		if count != 0 {
			t.Fatalf("iter %d: FlushDirty resurrected deleted traffic_states row", i)
		}
	}
}

// review-2026-11-30: up and down counter regressions are evaluated independently
// so a single-direction wrap does not drop the other direction's valid delta.
func TestAdvanceStateHandlesSingleDirectionCounterWrapIndependently(t *testing.T) {
	newTrafficTestDB(t)
	client := clientMonthStart()
	now := time.Date(2026, time.October, 15, 12, 0, 0, 0, trafficTestLoc)

	SyncReport(client.UUID, client, report("boot-1", now, 1000, 5000))
	// Down counter wraps/resets to 200 (< 5000), while Up advances cleanly from 1000 -> 1400 (+400).
	next := report("boot-1", now.Add(5*time.Second), 1400, 200)
	SyncReport(client.UUID, client, next)

	up, down := CycleUsage(client.UUID, client, next)
	if up != 400 {
		t.Fatalf("expected valid up delta 400 to be preserved despite down wrap, got %d", up)
	}
	if down != 0 {
		t.Fatalf("expected down cycle usage 0 on regression reset, got %d", down)
	}

	// Subsequent report advances both directions from the updated baselines (1400, 200).
	after := report("boot-1", now.Add(10*time.Second), 1500, 350)
	SyncReport(client.UUID, client, after)
	up2, down2 := CycleUsage(client.UUID, client, after)
	if up2 != 500 || down2 != 150 {
		t.Fatalf("expected post-wrap cycle usage (500, 150), got (%d, %d)", up2, down2)
	}
}

// review-2026-11-30 P2-15: adopting a reset window for the first time (from a
// previously unwindowed state) bridges baseline usage from the records table.
func TestAdoptingInitialCycleBridgesFromRecordsBaseline(t *testing.T) {
	newTrafficTestDB(t)
	db := dbcore.GetDBInstance()
	now := time.Now().Truncate(time.Second)
	windowStart := time.Date(now.Year(), now.Month(), 1, 0, 0, 0, 0, trafficTestLoc)
	if now.Sub(windowStart) < 2*time.Minute {
		windowStart = now.Add(-10 * time.Minute)
	}

	uuid := "bridge-adopt-node"
	unwindowed := models.Client{UUID: uuid, TrafficResetType: "none"}
	// First report arrives while unwindowed -> creates HasCycle=false state.
	SyncReport(uuid, unwindowed, report("boot-1", windowStart.Add(30*time.Second), 1500, 2500))

	// Seed an earlier historical baseline record inside the month window.
	if err := db.Create(&models.Record{
		Client:       uuid,
		Time:         models.FromTime(windowStart.Add(5 * time.Second)),
		NetTotalUp:   1000,
		NetTotalDown: 2000,
	}).Error; err != nil {
		t.Fatal(err)
	}

	// Now client configures month_start reset -> next report adopts HasCycle=true
	// and bridges delta (1800-1000=800, 2900-2000=900) from the historical record.
	windowed := models.Client{UUID: uuid, TrafficResetType: "month_start"}
	latest := report("boot-1", windowStart.Add(time.Minute), 1800, 2900)
	SyncReport(uuid, windowed, latest)

	up, down := CycleUsage(uuid, windowed, latest)
	if up != 800 || down != 900 {
		t.Fatalf("adopting initial HasCycle did not bridge from records baseline: got (%d, %d), want (800, 900)", up, down)
	}
}
