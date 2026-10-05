package trafficstate

import (
	"fmt"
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
}

// report 构造一条带 bootId 的上报。
func report(bootID string, updatedAt time.Time, totalUp, totalDown int64) *common.Report {
	return &common.Report{
		Network:   common.NetworkReport{TotalUp: totalUp, TotalDown: totalDown, BootID: bootID},
		UpdatedAt: updatedAt,
	}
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
	for _, tc := range cases {
		gotUp, gotDown := CycleUsage(uuid, client, report(tc.bootID, sep15, tc.totalUp, tc.totalDn))
		if gotUp != tc.wantUp || gotDown != tc.wantDown {
			t.Fatalf("%s: cycle = (%d, %d), want (%d, %d)", tc.note, gotUp, gotDown, tc.wantUp, tc.wantDown)
		}
	}

	// 状态落库断言：boot 已切换、基线=最近一次读数。
	var state models.TrafficState
	if err := dbcore.GetDBInstance().First(&state, "client_uuid = ?", uuid).Error; err != nil {
		t.Fatalf("load state: %v", err)
	}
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
	for _, tc := range cases {
		gotUp, gotDown := CycleUsage(uuid, client, report("boot-1", sep15, tc.totalUp, tc.totalDn))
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

	if up, down := CycleUsage(uuid, client, report("boot-1", sep20, 1000, 500)); up != 0 || down != 0 {
		t.Fatalf("first report of September: cycle = (%d, %d), want (0, 0)", up, down)
	}
	if up, down := CycleUsage(uuid, client, report("boot-1", sep20.Add(time.Hour), 1600, 900)); up != 600 || down != 400 {
		t.Fatalf("late September usage: cycle = (%d, %d), want (600, 400)", up, down)
	}
	// 10 月窗口滚动：即使原始计数继续增长（未重启），周期用量也要清零重计。
	if up, down := CycleUsage(uuid, client, report("boot-1", oct2, 1700, 1000)); up != 0 || down != 0 {
		t.Fatalf("first report of October window: cycle = (%d, %d), want (0, 0)", up, down)
	}
	if up, down := CycleUsage(uuid, client, report("boot-1", oct2.Add(time.Hour), 2000, 1300)); up != 300 || down != 300 {
		t.Fatalf("October usage: cycle = (%d, %d), want (300, 300)", up, down)
	}

	var state models.TrafficState
	if err := dbcore.GetDBInstance().First(&state, "client_uuid = ?", uuid).Error; err != nil {
		t.Fatalf("load state: %v", err)
	}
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
	if up, down := CycleUsage(uuid, client, rep); up != 0 || down != 0 {
		t.Fatalf("first apply: cycle = (%d, %d), want (0, 0)", up, down)
	}
	rep2 := report("boot-1", sep15.Add(time.Second), 1500, 1200)
	if up, down := CycleUsage(uuid, client, rep2); up != 500 || down != 400 {
		t.Fatalf("second apply: cycle = (%d, %d), want (500, 400)", up, down)
	}
	// 重复应用同一条上报：增量为 0。
	for i := 0; i < 3; i++ {
		if up, down := CycleUsage(uuid, client, rep2); up != 500 || down != 400 {
			t.Fatalf("reapply #%d: cycle = (%d, %d), want (500, 400)", i+1, up, down)
		}
	}
	// 接入路径同步同一条上报也应无副作用。
	SyncReport(uuid, client, rep2)
	if up, down := CycleUsage(uuid, client, rep2); up != 500 || down != 400 {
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

	if up, down := CycleUsage(uuid, client, report("boot-1", day1, 1000, 500)); up != 0 || down != 0 {
		t.Fatalf("first report: cycle = (%d, %d), want (0, 0)", up, down)
	}
	// 重启后生命周期累计继续（300 + 新增 700 = 1000），而不是回到原始读数。
	if up, down := CycleUsage(uuid, client, report("boot-2", day2, 300, 200)); up != 0 || down != 0 {
		t.Fatalf("after reboot: cycle = (%d, %d), want (0, 0)", up, down)
	}
	if up, down := CycleUsage(uuid, client, report("boot-2", day2.Add(time.Hour), 1000, 900)); up != 700 || down != 700 {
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
	if up, down := CycleUsage(uuid, client, report("boot-9", oct15, 1000, 700)); up != 600 || down != 450 {
		t.Fatalf("seeded cycle = (%d, %d), want (600, 450)", up, down)
	}
	// 之后继续正常增量。
	if up, down := CycleUsage(uuid, client, report("boot-9", oct15.Add(time.Minute), 1200, 800)); up != 800 || down != 550 {
		t.Fatalf("continued cycle = (%d, %d), want (800, 550)", up, down)
	}
}

// 验收 1d（后半）：老 agent（无 bootId）走 records 基线路径，结果与迁移前
// cycleTrafficTotals 的行为一致（含缓存与"无基线时透传原始计数"）。
func TestLegacyAgentUsesRecordsBaselinePath(t *testing.T) {
	newTrafficTestDB(t)
	client := clientMonthStart()
	uuid := client.UUID
	oct1 := time.Date(2026, time.October, 1, 0, 0, 0, 0, trafficTestLoc)
	oct15 := time.Date(2026, time.October, 15, 12, 0, 0, 0, trafficTestLoc)

	// 基线记录：窗口起点后第一条，原始累计 500。
	seed := models.Record{
		Client:       uuid,
		Time:         models.FromTime(oct1.Add(10 * time.Minute)),
		NetTotalUp:   500,
		NetTotalDown: 300,
	}
	if err := dbcore.GetDBInstance().Create(&seed).Error; err != nil {
		t.Fatalf("seed record: %v", err)
	}

	legacyRep := &common.Report{
		Network:   common.NetworkReport{TotalUp: 1500, TotalDown: 1200},
		UpdatedAt: oct15,
	}
	if up, down := CycleUsage(uuid, client, legacyRep); up != 1000 || down != 900 {
		t.Fatalf("legacy cycle = (%d, %d), want (1000, 900)", up, down)
	}

	// 基线已按窗口缓存（TTL 到窗口结束）：再次调用结果一致且不回库也成立。
	cacheKey := fmt.Sprintf("%s:%d", uuid, oct1.Unix())
	if _, found := legacyBaselineCache.Get(cacheKey); !found {
		t.Fatal("expected legacy baseline to be cached for the window")
	}
	if up, down := CycleUsage(uuid, client, legacyRep); up != 1000 || down != 900 {
		t.Fatalf("legacy cycle after cache hit = (%d, %d), want (1000, 900)", up, down)
	}

	// 无基线节点：透传原始计数（历史行为）。
	noBaseline := &common.Report{
		Network:   common.NetworkReport{TotalUp: 700, TotalDown: 600},
		UpdatedAt: oct15,
	}
	if up, down := CycleUsage("legacy-uuid-without-records", client, noBaseline); up != 700 || down != 600 {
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
	if up, down := CycleUsage(uuid, client, after); up != 900 || down != 700 {
		t.Fatalf("post-reboot growth: cycle = (%d, %d), want (900, 700)", up, down)
	}
}
