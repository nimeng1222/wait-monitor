// Package trafficstate 实现 hub 侧的节点流量状态机：流量事实源从 agent 上收
// 到 hub 之后，agent 只上报原始累计计数（内核自开机以来，重启清零）+ bootId；
// 本包负责重启判定、计数回退容忍、周期（月结）窗口归属与周期用量结算。
//
// 三种核心情形：
//
//  1. agent 重启（bootId 变化）：原始计数与旧计数不可比。已入账用量保存在
//     CycleUp/CycleDown 中不丢；基线直接对齐到新 boot 的当前读数，之后的增量
//     正常累计 —— 续算不累丢、不重复。
//  2. 计数回退（同 bootId 下 raw 变小，如网卡计数器溢出/重置）：只做基线
//     对齐，已入账用量保持不变，绝不把回退算成负数或新增量。
//  3. 跨周期（月结窗口滚动）：检测到 CycleStart 不等于当前窗口起点时，清零
//     周期用量、基线对齐当前读数并记录新窗口起点，旧周期用量随之"结算"。
//
// 兼容性：上报不带 bootId（老版本 agent）时不建状态，走 records
// 基线法（窗口起点后第一条记录为基线），与历史行为完全一致。
//
// 状态转换由上报接入点（api/client）与读路径（jsonRpc 广播/RPC、notifier
// 告警）共同驱动；转换对同一条上报幂等（重复应用增量为 0），per-uuid 分片锁
// 保证同一节点的转换串行。review-2026-10-05
package trafficstate

import (
	"errors"
	"fmt"
	"hash/fnv"
	"log"
	"sync"
	"time"

	"gorm.io/gorm"

	"github.com/wait/wait/common"
	"github.com/wait/wait/database/dbcore"
	"github.com/wait/wait/database/models"
	recordsdb "github.com/wait/wait/database/records"

	cache "github.com/patrickmn/go-cache"
) // legacyBaselineCache 延续原 api/jsonRpc 的 cycleTrafficCache：老 agent 基线
// 查询结果按窗口缓存，TTL 到窗口结束为止。
var legacyBaselineCache = cache.New(1*time.Minute, 2*time.Minute)

// nodeLockShards 是 per-uuid 分片锁：同一节点的状态转换串行，不同节点互不影响。
const nodeLockShards = 64

var nodeLocks [nodeLockShards]sync.Mutex

func nodeLock(uuid string) *sync.Mutex {
	h := fnv.New32a()
	_, _ = h.Write([]byte(uuid))
	return &nodeLocks[h.Sum32()%nodeLockShards]
}

// daysInMonth 返回某月天数（app 时区）。自 api/jsonRpc 迁入。review-2026-10-05
func daysInMonth(year int, month time.Month) int {
	return time.Date(year, month+1, 0, 0, 0, 0, 0, models.GetAppLocation()).Day()
}

// monthlyAnchor 返回某月中"重置日"对应日期（超出月末则取月末）。自 api/jsonRpc 迁入。
func monthlyAnchor(year int, month time.Month, day int) time.Time {
	if day < 1 {
		day = 1
	}
	maxDay := daysInMonth(year, month)
	if day > maxDay {
		day = maxDay
	}
	return time.Date(year, month, day, 0, 0, 0, 0, models.GetAppLocation())
}

// ResetWindow 返回节点当前所处的流量结算窗口 [start, end)。
// TrafficResetType=month_start 按自然月；purchase_day 按购买日锚定的月周期；
// 其它（含 none/空）无窗口，返回 ok=false。自 api/jsonRpc 迁入。review-2026-10-05
func ResetWindow(client models.Client, now time.Time) (time.Time, time.Time, bool) {
	now = now.In(models.GetAppLocation())
	switch client.TrafficResetType {
	case "month_start":
		start := time.Date(now.Year(), now.Month(), 1, 0, 0, 0, 0, models.GetAppLocation())
		return start, start.AddDate(0, 1, 0), true
	case "purchase_day":
		purchaseDate := client.PurchaseDate.ToTime()
		if purchaseDate.IsZero() {
			return time.Time{}, time.Time{}, false
		}
		day := purchaseDate.In(models.GetAppLocation()).Day()
		start := monthlyAnchor(now.Year(), now.Month(), day)
		if start.After(now) {
			start = monthlyAnchor(now.AddDate(0, -1, 0).Year(), now.AddDate(0, -1, 0).Month(), day)
		}
		end := monthlyAnchor(start.AddDate(0, 1, 0).Year(), start.AddDate(0, 1, 0).Month(), day)
		return start, end, true
	default:
		return time.Time{}, time.Time{}, false
	}
}

// subtractCounter 返回 current - baseline；基线缺失（<0）或回退时退化为
// current 本身。老 agent 路径沿用原语义。自 api/jsonRpc 迁入。review-2026-10-05
func subtractCounter(current, baseline int64) int64 {
	if current < 0 {
		return 0
	}
	if baseline < 0 || current < baseline {
		return current
	}
	return current - baseline
}

// CycleUsage 返回该节点"当前周期已用流量"(up, down)，并确保状态机已同步到
// rep 这条上报（幂等）。供 RPC/广播快照与流量告警共用，保证口径一致。
//
//   - rep 为 nil → (0, 0)。
//   - rep 不带 bootId → 老 agent 兼容路径（records 基线法），与历史行为一致。
//   - 带 bootId → 状态机路径；未配置结算窗口（TrafficResetType=none 等）时
//     返回跨重启累计的生命周期用量。
func CycleUsage(uuid string, client models.Client, rep *common.Report) (int64, int64) {
	if rep == nil {
		return 0, 0
	}
	if rep.Network.BootID == "" {
		return legacyCycleUsage(uuid, client, rep)
	}
	state, err := applyReport(dbcore.GetDBInstance(), uuid, client, rep)
	if err != nil {
		// 状态机不可用时降级为原始累计，监控与告警不中断（宁可偏差也不丢帧）。
		log.Printf("[trafficstate] sync failed for %s, degrading to raw counters: %v", uuid, err)
		return rep.Network.TotalUp, rep.Network.TotalDown
	}
	return state.CycleUp, state.CycleDown
}

// SyncReport 供上报接入点调用：把一条已通过准入的上报应用到状态机。
// 错误只记日志不向上传播 —— 状态机故障不得阻断上报接收。
func SyncReport(uuid string, client models.Client, rep *common.Report) {
	if rep == nil || rep.Network.BootID == "" {
		return
	}
	if _, err := applyReport(dbcore.GetDBInstance(), uuid, client, rep); err != nil {
		log.Printf("[trafficstate] ingest sync failed for %s: %v", uuid, err)
	}
}

// applyReport 把一条带 bootId 的上报应用到流量状态并落库，返回最新状态。
// 对同一条上报重复调用是安全的（第二次相对状态的增量为 0，无重复入账）。
func applyReport(db *gorm.DB, uuid string, client models.Client, rep *common.Report) (models.TrafficState, error) {
	var state models.TrafficState
	if db == nil {
		return state, errors.New("trafficstate: db unavailable")
	}
	now := rep.UpdatedAt
	if now.IsZero() {
		now = time.Now()
	}
	rawUp, rawDown := rep.Network.TotalUp, rep.Network.TotalDown
	bootID := rep.Network.BootID
	if rawUp < 0 || rawDown < 0 {
		return state, fmt.Errorf("%w: negative raw counters", common.ErrInvalidReport)
	}

	mu := nodeLock(uuid)
	mu.Lock()
	defer mu.Unlock()

	// 用 Find+RowsAffected 而不是 First：新节点首条上报查不到行是常态，
	// 不应每条都触发 GORM 的 not-found 错误日志。
	res := db.Limit(1).Find(&state, "client_uuid = ?", uuid)
	if res.Error != nil {
		return models.TrafficState{}, res.Error
	}
	if res.RowsAffected == 0 {
		state = firstState(uuid, client, bootID, rawUp, rawDown, now)
	} else {
		advanceState(&state, client, bootID, rawUp, rawDown, now)
	}

	if err := saveState(db, &state); err != nil {
		return models.TrafficState{}, err
	}
	return state, nil
}

// firstState 构造节点的初始状态。周期已用量尝试用 records 基线桥接：节点
// 新接入 / agent 从老版本升级到带 bootId 的版本时，本周期此前的用量不丢；
// records 缺失时从 0 开始。review-2026-10-05
func firstState(uuid string, client models.Client, bootID string, rawUp, rawDown int64, now time.Time) models.TrafficState {
	state := models.TrafficState{
		ClientUUID:   uuid,
		BootID:       bootID,
		BaselineUp:   rawUp,
		BaselineDown: rawDown,
	}
	start, _, hasWindow := ResetWindow(client, now)
	if !hasWindow {
		// 无结算窗口：从接入时刻起做跨重启的生命周期累计。
		return state
	}
	state.CycleStart = models.FromTime(start)
	state.HasCycle = true
	if baseline, found, err := recordsdb.GetFirstRecordAtOrAfter(uuid, start, now); err == nil && found {
		// 周期已用量 = 当前原始读数 − 窗口起点后的第一条记录（老口径），
		// 之后由 advanceState 继续增量累计。
		state.CycleUp = subtractCounter(rawUp, baseline.NetTotalUp)
		state.CycleDown = subtractCounter(rawDown, baseline.NetTotalDown)
	}
	return state
}

// advanceState 把一条新上报应用到既有状态（见包注释的三种情形）。
func advanceState(state *models.TrafficState, client models.Client, bootID string, rawUp, rawDown int64, now time.Time) {
	bootChanged := bootID != "" && state.BootID != bootID
	switch {
	case bootChanged:
		// 重启：旧计数的最后读数已入账（Baseline=最近一次已入账读数），重启
		// 瞬间与上次观测之间的增量不可观测、按丢失处理；基线对齐新读数，
		// 周期已用量保持不变 —— 不丢已入账部分，也不会重复入账。
		state.BootID = bootID
		state.BaselineUp, state.BaselineDown = rawUp, rawDown
	case rawUp < state.BaselineUp || rawDown < state.BaselineDown:
		// 同 boot 下计数回退（网卡计数器溢出/重置）：只对齐基线，已入账
		// 用量不动，绝不产生负数或把回退当新增量。
		state.BaselineUp, state.BaselineDown = rawUp, rawDown
	default:
		state.CycleUp += rawUp - state.BaselineUp
		state.CycleDown += rawDown - state.BaselineDown
		state.BaselineUp, state.BaselineDown = rawUp, rawDown
	}

	// 周期窗口滚动（月结）：进入新窗口即结算旧周期。
	start, _, hasWindow := ResetWindow(client, now)
	if !hasWindow {
		// 未配置结算窗口：HasCycle 保持不变（保持生命周期累计）。
		return
	}
	if !state.HasCycle || !state.CycleStart.ToTime().Equal(start) {
		state.CycleStart = models.FromTime(start)
		state.HasCycle = true
		state.CycleUp, state.CycleDown = 0, 0
		state.BaselineUp, state.BaselineDown = rawUp, rawDown
	}
}

// saveState 幂等落库（按主键 upsert）。
func saveState(db *gorm.DB, state *models.TrafficState) error {
	state.UpdatedAt = models.Now()
	return db.Save(state).Error
}

// legacyCycleUsage 是老 agent（上报无 bootId）的兼容路径，与迁移前
// api/jsonRpc.cycleTrafficTotals 的行为逐语义一致：窗口起点后第一条 records
// 作为基线，按窗口缓存到窗口结束；无窗口时返回原始累计。review-2026-10-05
func legacyCycleUsage(uuid string, client models.Client, rep *common.Report) (int64, int64) {
	currentUp := rep.Network.TotalUp
	currentDown := rep.Network.TotalDown
	start, end, ok := ResetWindow(client, rep.UpdatedAt)
	if !ok {
		return currentUp, currentDown
	}
	// Check micro-cache: key = uuid:resetWindowStartUnix
	cacheKey := fmt.Sprintf("%s:%d", uuid, start.Unix())
	if v, ok := legacyBaselineCache.Get(cacheKey); ok {
		if s, ok := v.(string); ok {
			var cachedUp, cachedDown int64
			n, _ := fmt.Sscanf(s, "%d,%d", &cachedUp, &cachedDown)
			if n == 2 {
				return subtractCounter(currentUp, cachedUp), subtractCounter(currentDown, cachedDown)
			}
		}
	}
	baseline, found, err := recordsdb.GetFirstRecordAtOrAfter(uuid, start, rep.UpdatedAt)
	if err != nil || !found {
		return currentUp, currentDown
	}
	cycleUp := subtractCounter(currentUp, baseline.NetTotalUp)
	cycleDown := subtractCounter(currentDown, baseline.NetTotalDown)
	// Cache up to end of reset window. Skip caching if window already passed or TTL would be negligible.
	ttl := time.Until(end)
	if ttl <= time.Second {
		// Window already expired or too close: don't cache to avoid stale entries.
		return cycleUp, cycleDown
	}
	legacyBaselineCache.Set(cacheKey, fmt.Sprintf("%d,%d", baseline.NetTotalUp, baseline.NetTotalDown), ttl)
	return cycleUp, cycleDown
}
