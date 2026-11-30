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
// 状态转换只由上报接入点（api/client）驱动。读路径不应用其持有的快照，
// 报告时间水位还会拒绝乱序/重复的接入；per-uuid 分片锁保证转换串行。
// review-2026-10-23 R03
package trafficstate

import (
	"errors"
	"fmt"
	"hash/fnv"
	"log"
	"strings"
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

// ─── 内存态 + 批量落库（review-2026-10-25 N01/N02）─────────────────────────
//
// 上报以每节点每秒 1 条的频率到达。如果每条都做一次 SELECT + UPDATE，写压力
// 随节点数线性放大（N 节点 = 2N 语句/秒），全部挤在单连接 SQLite 上，还会让
// 推送快照的读查询排队。因此状态机的主存储放在内存：
//
//   - 上报（SyncReport）只更新内存条目，per-node 锁保证转换串行；
//   - 读路径（CycleUsage）内存命中即返回，不再每帧每节点查库；
//   - 后台 ticker 每 10s 调用 FlushDirty，用单个事务批量 upsert 脏条目。
//
// 正确性依据：原始计数是绝对值，落库间隔内进程崩溃最多丢"最后一次 flush 之后
// 的入账"，但下一条上报会从持久化基线继续算增量（LastReportAt 水位保证乱序/
// 重复上报不会重复入账），总量不丢不重。
type memEntry struct {
	state models.TrafficState
	dirty bool
}

var (
	// flushMu serializes FlushDirty and Delete so concurrent flushes do not race
	// and a FlushDirty snapshot can never resurrect a deleted client's row.
	// Lock hierarchy: flushMu -> nodeLock(uuid) -> memMu.
	// review-2026-11-30 P2-5 P2-6
	flushMu sync.Mutex
	memMu   sync.Mutex
	memMap  = make(map[string]*memEntry)
)

// ResetMemoryForTest 清空内存态。仅测试使用：每个用例独立内存库，
// 全局内存条目必须随之作废，避免跨用例污染（跨包测试同样需要调用）。
func ResetMemoryForTest() {
	flushMu.Lock()
	defer flushMu.Unlock()
	memMu.Lock()
	memMap = make(map[string]*memEntry)
	memMu.Unlock()
	legacyBaselineCache.Flush()
}

// Delete atomically removes a client's in-memory and persisted traffic state.
// Acquiring flushMu then nodeLock(uuid) prevents any concurrent FlushDirty from
// resurrecting the deleted row. review-2026-11-30 P2-6
func Delete(uuid string) error {
	if uuid == "" {
		return nil
	}
	flushMu.Lock()
	defer flushMu.Unlock()

	mu := nodeLock(uuid)
	mu.Lock()
	defer mu.Unlock()

	memMu.Lock()
	delete(memMap, uuid)
	memMu.Unlock()

	prefix := uuid + ":"
	for k := range legacyBaselineCache.Items() {
		if strings.HasPrefix(k, prefix) {
			legacyBaselineCache.Delete(k)
		}
	}

	db := dbcore.GetDBInstance()
	if db == nil {
		return nil
	}
	if !db.Migrator().HasTable(&models.TrafficState{}) {
		return nil
	}
	return db.Where("client_uuid = ?", uuid).Delete(&models.TrafficState{}).Error
}

// loadEntryLocked 返回节点的内存态条目；未命中时从数据库加载一次
// （行不存在时得到零值条目，由调用方决定 firstState 还是 advance）。
// 调用方必须持有该 uuid 的 nodeLock，保证同一节点的加载与状态转换串行；
// 条目字段（state/dirty）的读写同样只在持有该锁时进行。
func loadEntryLocked(uuid string) (*memEntry, error) {
	memMu.Lock()
	if entry, ok := memMap[uuid]; ok {
		memMu.Unlock()
		return entry, nil
	}
	memMu.Unlock()

	db := dbcore.GetDBInstance()
	if db == nil {
		return nil, errors.New("trafficstate: db unavailable")
	}
	var state models.TrafficState
	// 用 Find+RowsAffected 而不是 First：新节点首条上报查不到行是常态，
	// 不应触发 GORM 的 not-found 错误日志。
	res := db.Limit(1).Find(&state, "client_uuid = ?", uuid)
	if res.Error != nil {
		return nil, res.Error
	}

	entry := &memEntry{state: state}
	memMu.Lock()
	if existing, ok := memMap[uuid]; ok {
		// 防御：同 uuid 的加载理论上已被 nodeLock 串行化，命中说明有
		// 未持锁的写入路径，返回先到的条目保持单一事实源。
		memMu.Unlock()
		return existing, nil
	}
	memMap[uuid] = entry
	memMu.Unlock()
	return entry, nil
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
		// Shift from a month boundary: AddDate on the 29th–31st can normalize
		// into the following month instead of selecting the intended month.
		// review-2026-10-23 R05
		month := time.Date(now.Year(), now.Month(), 1, 0, 0, 0, 0, models.GetAppLocation())
		start := monthlyAnchor(month.Year(), month.Month(), day)
		if start.After(now) {
			month = month.AddDate(0, -1, 0)
			start = monthlyAnchor(month.Year(), month.Month(), day)
		}
		nextMonth := month.AddDate(0, 1, 0)
		end := monthlyAnchor(nextMonth.Year(), nextMonth.Month(), day)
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

// CycleUsage 返回该节点当前已入账的周期流量。带 bootId 的读路径读内存态
// （未命中时从库加载一次并缓存），不能用旧快照重放计数、切换 boot 或反向
// 滚动月份。内存优先使仪表盘快照构建不再"每帧每节点一次查询"。
// review-2026-10-23 R03、review-2026-10-25 N02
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
	mu := nodeLock(uuid)
	mu.Lock()
	defer mu.Unlock()
	entry, err := loadEntryLocked(uuid)
	if err != nil {
		log.Printf("[trafficstate] read failed for %s: %v", uuid, err)
		return 0, 0
	}
	return entry.state.CycleUp, entry.state.CycleDown
}

// SyncReport 供上报接入点调用：把一条已通过准入的上报应用到内存状态机。
// 不产生数据库往返；持久化由 FlushDirty 批量完成。
// 错误只记日志不向上传播 —— 状态机故障不得阻断上报接收。
func SyncReport(uuid string, client models.Client, rep *common.Report) {
	if rep == nil || rep.Network.BootID == "" {
		return
	}
	if err := ingest(uuid, client, rep); err != nil {
		log.Printf("[trafficstate] ingest sync failed for %s: %v", uuid, err)
	}
}

// ingest 把一条上报应用到内存态（调用方可见语义与旧 applyReport 完全一致）。
func ingest(uuid string, client models.Client, rep *common.Report) error {
	now := rep.UpdatedAt
	if now.IsZero() {
		now = time.Now()
	}
	rawUp, rawDown := rep.Network.TotalUp, rep.Network.TotalDown
	bootID := rep.Network.BootID
	if rawUp < 0 || rawDown < 0 {
		return fmt.Errorf("%w: negative raw counters", common.ErrInvalidReport)
	}

	mu := nodeLock(uuid)
	mu.Lock()
	defer mu.Unlock()

	entry, err := loadEntryLocked(uuid)
	if err != nil {
		return err
	}
	state := &entry.state
	if state.ClientUUID == "" {
		*state = firstState(uuid, client, bootID, rawUp, rawDown, now)
	} else {
		// Server-assigned report time orders arrivals even when old boot/month
		// snapshots are delayed behind a newer report. Equal timestamps are
		// duplicates; an existing pre-migration row starts with a zero watermark.
		// review-2026-10-23 R03
		if state.LastReportAt != 0 && now.UnixNano() <= state.LastReportAt {
			return nil
		}
		advanceState(state, client, bootID, rawUp, rawDown, now)
	}
	state.LastReportAt = now.UnixNano()
	entry.dirty = true
	return nil
}

// FlushDirty 把内存中的脏状态批量落库（单事务）。
//
// 锁序：先取 per-node 锁做快照复制，释放后再开事务 —— 绝不在持有 nodeLock
// 时等待数据库连接，也不在事务内取 nodeLock，避免与 ingest 的
// （nodeLock → DB 读）路径形成死锁。
//
// 落库失败时保持 dirty，下轮重试；成功清除脏标记前比对 LastReportAt 水位，
// 落库期间到达的新上报不会被误清。
func FlushDirty() error {
	// review-2026-11-30 P2-5: serialize flushes (and coordinate with Delete).
	flushMu.Lock()
	defer flushMu.Unlock()

	memMu.Lock()
	if len(memMap) == 0 {
		memMu.Unlock()
		return nil
	}
	uuids := make([]string, 0, len(memMap))
	for uuid := range memMap {
		uuids = append(uuids, uuid)
	}
	memMu.Unlock()

	type pendingState struct {
		uuid  string
		state models.TrafficState
	}
	batch := make([]pendingState, 0, len(uuids))
	for _, uuid := range uuids {
		// dirty/state 的读写都只在持有 per-node 锁时进行（见 memEntry 注释）。
		mu := nodeLock(uuid)
		mu.Lock()
		memMu.Lock()
		entry := memMap[uuid]
		if entry != nil && entry.dirty {
			batch = append(batch, pendingState{uuid: uuid, state: entry.state})
		}
		memMu.Unlock()
		mu.Unlock()
	}
	if len(batch) == 0 {
		return nil
	}

	db := dbcore.GetDBInstance()
	if db == nil {
		return errors.New("trafficstate: db unavailable")
	}
	if err := db.Transaction(func(tx *gorm.DB) error {
		for i := range batch {
			if err := saveState(tx, &batch[i].state); err != nil {
				return fmt.Errorf("save traffic state for %s: %w", batch[i].uuid, err)
			}
		}
		return nil
	}); err != nil {
		return err
	}

	for i := range batch {
		mu := nodeLock(batch[i].uuid)
		mu.Lock()
		memMu.Lock()
		if entry := memMap[batch[i].uuid]; entry != nil && entry.dirty &&
			entry.state.LastReportAt == batch[i].state.LastReportAt {
			entry.dirty = false
		}
		memMu.Unlock()
		mu.Unlock()
	}
	return nil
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
	if bootChanged {
		// 重启：旧计数的最后读数已入账（Baseline=最近一次已入账读数），重启
		// 瞬间与上次观测之间的增量不可观测、按丢失处理；基线对齐新读数，
		// 周期已用量保持不变 —— 不丢已入账部分，也不会重复入账。
		state.BootID = bootID
		state.BaselineUp, state.BaselineDown = rawUp, rawDown
	} else {
		// review-2026-11-30: handle up/down counter regressions independently so a
		// single-direction wrap/reset does not discard the other direction's valid delta.
		if rawUp >= state.BaselineUp {
			state.CycleUp += rawUp - state.BaselineUp
		}
		if rawDown >= state.BaselineDown {
			state.CycleDown += rawDown - state.BaselineDown
		}
		state.BaselineUp, state.BaselineDown = rawUp, rawDown
	}

	// 周期窗口滚动（月结）：进入新窗口即结算旧周期。
	start, _, hasWindow := ResetWindow(client, now)
	if !hasWindow {
		// 未配置结算窗口：HasCycle 保持不变（保持生命周期累计）。
		return
	}
	if !state.HasCycle {
		// review-2026-11-30 P2-15: when adopting a cycle window for the first time
		// on an existing unwindowed state, bridge from records baseline if present.
		state.CycleStart = models.FromTime(start)
		state.HasCycle = true
		state.CycleUp, state.CycleDown = 0, 0
		if baseline, found, err := recordsdb.GetFirstRecordAtOrAfter(state.ClientUUID, start, now); err == nil && found {
			state.CycleUp = subtractCounter(rawUp, baseline.NetTotalUp)
			state.CycleDown = subtractCounter(rawDown, baseline.NetTotalDown)
		}
		state.BaselineUp, state.BaselineDown = rawUp, rawDown
		return
	}
	if !state.CycleStart.ToTime().Equal(start) {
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
