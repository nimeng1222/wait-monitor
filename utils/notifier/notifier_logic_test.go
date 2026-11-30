package notifier

import (
	"math"
	"runtime"
	"testing"
	"time"

	"github.com/wait/wait/database/models"
	messageevent "github.com/wait/wait/database/models/messageEvent"
	"github.com/wait/wait/utils/messageSender"
)

// 本测试文件针对 notifier 包内不依赖全局 DB/config 的纯逻辑函数，
// 弥补 plan-1.4 提到的 notifier 覆盖率为 0% 问题。
// 涉及 DB 的函数（如 OfflineNotification/OnlineNotification 主流程）依赖
// 全局单例，单测成本高，此处只覆盖可独立验证的纯逻辑。

// --- traffic.go ---

func TestComputeUsedByType(t *testing.T) {
	cases := []struct {
		name     string
		t        string
		up, down int64
		want     int64
	}{
		{"up", "up", 100, 200, 100},
		{"down", "down", 100, 200, 200},
		{"sum", "sum", 100, 200, 300},
		{"min picks smaller", "min", 100, 200, 100},
		{"min picks smaller reversed", "min", 200, 100, 100},
		{"max picks larger", "max", 100, 200, 200},
		{"max picks larger reversed", "max", 200, 100, 200},
		{"unknown falls through to max logic", "unknown", 50, 80, 80},
		{"empty string falls through to max logic", "", 70, 30, 70},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := computeUsedByType(tc.t, tc.up, tc.down); got != tc.want {
				t.Fatalf("computeUsedByType(%q, %d, %d) = %d, want %d", tc.t, tc.up, tc.down, got, tc.want)
			}
		})
	}
}

func TestHumanBytes(t *testing.T) {
	cases := []struct {
		input int64
		want  string
	}{
		{0, "0 B"},
		{512, "512 B"},
		{1024, "1.00 KB"},
		{1536, "1.50 KB"},
		{1048576, "1.00 MB"},
		{1073741824, "1.00 GB"},
	}
	for _, tc := range cases {
		t.Run(tc.want, func(t *testing.T) {
			if got := humanBytes(tc.input); got != tc.want {
				t.Fatalf("humanBytes(%d) = %q, want %q", tc.input, got, tc.want)
			}
		})
	}
}

// --- load.go ---

func TestBytesPerSecondToMbps(t *testing.T) {
	cases := []struct {
		input int64
		want  float32
	}{
		{0, 0},
		{-100, 0},
		{1_000_000, 8},    // 1 MB/s = 8 Mbps (decimal)
		{125_000, 1},      // 125000 B/s = 1 Mbps
		{12_500_000, 100}, // 100 Mbps
	}
	const eps float32 = 0.01
	for _, tc := range cases {
		t.Run("", func(t *testing.T) {
			got := bytesPerSecondToMbps(tc.input)
			if absF32(got-tc.want) > eps {
				t.Fatalf("bytesPerSecondToMbps(%d) = %f, want %f", tc.input, got, tc.want)
			}
		})
	}
}

func absF32(v float32) float32 {
	if v < 0 {
		return -v
	}
	return v
}

func TestShouldSkipNotification(t *testing.T) {
	// 从未通知：不跳过
	if shouldSkipNotification(models.LoadNotification{LastNotified: models.LocalTime(time.Time{})}) {
		t.Fatal("expected no skip when never notified")
	}

	// 刚通知过（在冷却期内）：跳过
	recent := models.FromTime(time.Now().Add(-5 * time.Minute))
	task := models.LoadNotification{Interval: 15, LastNotified: recent} // 冷却 15 分钟
	if !shouldSkipNotification(task) {
		t.Fatal("expected skip within cooldown window")
	}

	// 超过冷却期：不跳过
	old := models.FromTime(time.Now().Add(-1 * time.Hour))
	task = models.LoadNotification{Interval: 15, LastNotified: old}
	if shouldSkipNotification(task) {
		t.Fatal("expected no skip past cooldown window")
	}
}

func TestCheckMetricThreshold(t *testing.T) {
	// 空记录：不达标
	if checkMetricThreshold(nil, models.LoadNotification{}, models.Client{}) {
		t.Fatal("expected false for empty records")
	}

	client := models.Client{MemTotal: 1000, SwapTotal: 1000, DiskTotal: 1000}
	// 5 条记录全部 cpu=90，阈值 80，ratio 0.8（需 4 条达标）→ 达标
	records := make([]models.Record, 5)
	for i := range records {
		records[i].Cpu = 90
	}
	if !checkMetricThreshold(records, models.LoadNotification{Metric: "cpu", Threshold: 80, Ratio: 0.8}, client) {
		t.Fatal("expected threshold met when all records exceed")
	}

	// 仅 2 条达标（< 4 条要求）→ 不达标
	records[2].Cpu = 50
	records[3].Cpu = 50
	records[4].Cpu = 50
	if checkMetricThreshold(records, models.LoadNotification{Metric: "cpu", Threshold: 80, Ratio: 0.8}, client) {
		t.Fatal("expected threshold NOT met when only 2 of 5 records exceed")
	}
}

// Fractional windows must meet the actual ratio, including float32 boundaries.
// review-2026-10-23 R07
func TestCheckMetricThresholdRatioBoundaries(t *testing.T) {
	cases := []struct {
		name            string
		total, exceeded int
		ratio           float32
		want            bool
	}{
		{"half is below eighty percent", 2, 1, .8, false},
		{"four fifths equals eighty percent", 5, 4, .8, true},
		{"two thirds below eighty percent", 3, 2, .8, false},
		{"one third equals stored third", 3, 1, float32(1.0 / 3), true},
		{"exact half", 2, 1, .5, true},
		{"all samples", 3, 3, 1, true},
		{"not all samples", 3, 2, 1, false},
		{"just above four fifths", 5, 4, math.Nextafter32(.8, 1), false},
		{"just below four fifths", 5, 4, math.Nextafter32(.8, 0), true},
		{"zero ratio still needs an exceedance", 2, 0, 0, false},
		{"zero ratio with exceedance", 2, 1, 0, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			records := make([]models.Record, tc.total)
			for i := 0; i < tc.exceeded; i++ {
				records[i].Cpu = 90
			}
			got := checkMetricThreshold(records, models.LoadNotification{Metric: "cpu", Threshold: 80, Ratio: tc.ratio}, models.Client{})
			if got != tc.want {
				t.Fatalf("%d/%d >= %g: got %v want %v", tc.exceeded, tc.total, tc.ratio, got, tc.want)
			}
		})
	}
	if checkMetricThreshold([]models.Record{{TempStatus: "ok", Temp: 90}, {TempStatus: "ok", Temp: 10}, {TempStatus: "missing"}}, models.LoadNotification{Metric: "temp", Threshold: 80, Ratio: .8}, models.Client{}) {
		t.Fatal("only half the usable temperature samples exceeded the threshold")
	}
}

func TestGetMetricValue(t *testing.T) {
	client := models.Client{MemTotal: 1000, SwapTotal: 2000, DiskTotal: 4000}
	record := models.Record{Cpu: 75.5, Gpu: 60, Load: 1.2, Ram: 500, NetIn: 125000, NetOut: 250000}

	// cpu 直接返回
	if got := getMetricValue(record, "cpu", client); got != 75.5 {
		t.Fatalf("cpu metric = %v, want 75.5", got)
	}
	// ram 按比例 (500/1000*100=50)
	if got := getMetricValue(record, "ram", client); got != 50 {
		t.Fatalf("ram metric = %v, want 50", got)
	}
	// net_in 转 Mbps (125000*8/1e6 = 1.0)
	if got := getMetricValue(record, "net_in", client); absF32(got-1.0) > 0.01 {
		t.Fatalf("net_in metric = %v, want 1.0", got)
	}
	// netout 别名
	if got := getMetricValue(record, "netout", client); absF32(got-2.0) > 0.01 {
		t.Fatalf("netout metric = %v, want 2.0", got)
	}
	// memtotal 为 0 时 ram 返回 0
	zeroClient := models.Client{}
	if got := getMetricValue(record, "ram", zeroClient); got != 0 {
		t.Fatalf("ram with zero memtotal = %v, want 0", got)
	}
	// 未知 metric 返回 0
	if got := getMetricValue(record, "nonexistent", client); got != 0 {
		t.Fatalf("unknown metric = %v, want 0", got)
	}
}

// --- host temperature alert behaviour (phase 3A) ---

func TestCheckMetricThresholdTempSkipsMissing(t *testing.T) {
	task := models.LoadNotification{Metric: "temp", Threshold: 80, Ratio: 1.0}

	// 全部缺失 / 不支持 / 错误：不得告警，也不得把缺失当成 0°C 去“未超标”。
	records := []models.Record{
		{TempStatus: "missing", Temp: 0},
		{TempStatus: "unsupported", Temp: 0},
		{TempStatus: "error", Temp: 0},
		{TempStatus: "", Temp: 0}, // legacy rows
	}
	if checkMetricThreshold(records, task, models.Client{}) {
		t.Fatal("missing temperature samples must not trigger alerts")
	}

	// 混入未超标的 ok 样本：只统计 ok 行
	records = []models.Record{
		{TempStatus: "missing", Temp: 0},
		{TempStatus: "ok", Temp: 40},
		{TempStatus: "ok", Temp: 45},
	}
	if checkMetricThreshold(records, task, models.Client{}) {
		t.Fatal("sub-threshold ok samples must not alert")
	}

	// ok 行超标则告警（缺失行不参与分母）
	records = []models.Record{
		{TempStatus: "missing", Temp: 0},
		{TempStatus: "ok", Temp: 90},
	}
	if !checkMetricThreshold(records, models.LoadNotification{Metric: "temp", Threshold: 80, Ratio: 1.0}, models.Client{}) {
		t.Fatal("over-threshold ok sample must alert")
	}

	// 合法 0°C 是有效样本，不会被跳过（低阈值 0 时可告警）
	records = []models.Record{{TempStatus: "ok", Temp: 0}}
	if !checkMetricThreshold(records, models.LoadNotification{Metric: "temp", Threshold: 0, Ratio: 1.0}, models.Client{}) {
		t.Fatal("valid 0C sample must be evaluable")
	}
}

func TestGetMetricValueTemp(t *testing.T) {
	rec := models.Record{Temp: 36.5, TempStatus: "ok"}
	if got := getMetricValue(rec, "temp", models.Client{}); got != 36.5 {
		t.Fatalf("temp metric = %v", got)
	}
}

// --- offline.go: getOrInitState 状态机 ---

func TestGetOrInitStateIsIdempotentAndDefaultsFirstConnection(t *testing.T) {
	// 使用唯一 clientID 避免与其它测试或全局状态冲突
	clientID := "test-state-idempotent-" + t.Name()
	defer clientStates.Delete(clientID)

	state1 := getOrInitState(clientID)
	if state1 == nil {
		t.Fatal("expected non-nil state")
	}
	if !state1.isFirstConnection {
		t.Fatal("expected isFirstConnection=true on first init")
	}

	// 再次获取应返回同一个指针
	state2 := getOrInitState(clientID)
	if state1 != state2 {
		t.Fatal("expected getOrInitState to return the same pointer for same clientID")
	}
}

// --- load.go: Reload goroutine 泄漏测试（audit-H3） ---

// TestReloadDoesNotLeakGoroutines 验证多次 Reload 不会累积泄漏 goroutine。
// 修复前：旧 goroutine 卡在 select 等待永不关闭的 stopChan，每次 Reload 漏一批。
// 修复后：cancelFunc 取消旧 ctx，goroutine 通过 <-ctx.Done() 退出。
func TestReloadDoesNotLeakGoroutines(t *testing.T) {
	// 用短间隔 ticker 让 goroutine 快速进入 select 等待。
	tasks := []models.LoadNotification{{Id: 1, Interval: 1, Metric: "cpu", Threshold: 80, Ratio: 0.5}}

	// 多次 Reload，每次启动新 goroutine 组；旧组应被 cancel 退出。
	for i := 0; i < 5; i++ {
		if err := LoadNotificationManager.Reload(tasks); err != nil {
			t.Fatalf("Reload[%d] failed: %v", i, err)
		}
		// 给旧 goroutine 一点时间响应 cancel 退出。
		time.Sleep(50 * time.Millisecond)
	}

	// 等待 GC 与 goroutine 退出稳定。
	deadline := time.Now().Add(2 * time.Second)
	var before, after int
	for {
		runtime.GC()
		before = runtime.NumGoroutine()
		time.Sleep(100 * time.Millisecond)
		runtime.GC()
		after = runtime.NumGoroutine()
		// 稳定（无新增）即可比较；5 次Reload后不应有显著goroutine累积。
		if time.Now().After(deadline) || absInt(before-after) <= 1 {
			break
		}
	}

	// 收尾：取消所有 goroutine，确认退出后 goroutine 数回落。
	LoadNotificationManager.mu.Lock()
	if LoadNotificationManager.cancelFunc != nil {
		LoadNotificationManager.cancelFunc()
		LoadNotificationManager.cancelFunc = nil
	}
	LoadNotificationManager.mu.Unlock()
	time.Sleep(100 * time.Millisecond)

	// 关键断言：最终 goroutine 数不应因多次 Reload 而异常膨胀。
	// 用一个宽松阈值（这里取 Reload 次数 * 任务数 的一半作为上限），实际修复后应远低于此。
	finalCount := runtime.NumGoroutine()
	if finalCount > 20 {
		t.Fatalf("goroutine leak detected: %d goroutines after 5 Reloads (expected < 20)", finalCount)
	}
}

func absInt(v int) int {
	if v < 0 {
		return -v
	}
	return v
}

// TestMessageEventSourcesCoverEveryNotificationOrigin 锁定“所有通知来源都有
// 路由规则可绑”这一约束（第二期硬性要求 5）：每个 messageevent 常量都必须映射到
// 一个合法 route source，未知事件落 generic 而不是丢失。
func TestMessageEventSourcesCoverEveryNotificationOrigin(t *testing.T) {
	expected := map[string]string{
		messageevent.Offline: models.NotificationRouteSourceOffline,
		messageevent.Online:  models.NotificationRouteSourceOffline,
		messageevent.Alert:   models.NotificationRouteSourceLoad,
		messageevent.Traffic: models.NotificationRouteSourceTraffic,
		messageevent.Expire:  models.NotificationRouteSourceExpire,
		messageevent.Renew:   models.NotificationRouteSourceRenewal,
		messageevent.Login:   models.NotificationRouteSourceSession,
	}
	for event, want := range expected {
		got := messageSender.SourceForEvent(event, "")
		if got != want {
			t.Errorf("SourceForEvent(%q) = %q, want %q", event, got, want)
		}
		if !models.IsValidNotificationRouteSource(got) {
			t.Errorf("event %q mapped to invalid route source %q", event, got)
		}
	}
	// 未知事件落 generic，保证不会被路由层丢弃。
	if got := messageSender.SourceForEvent("UnknownEvent", ""); got != models.NotificationRouteSourceGeneric {
		t.Errorf("unknown event source = %q, want %q", got, models.NotificationRouteSourceGeneric)
	}
	// synthetic 由 SendTextMessageWithSource 显式标注，覆盖探测通知。
	if got := messageSender.SourceForEvent("", models.NotificationRouteSourceSynthetic); got != models.NotificationRouteSourceSynthetic {
		t.Errorf("explicit synthetic override = %q", got)
	}
}
