package jsonRpc

import (
	"context"
	"fmt"
	"log"
	"math"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/wait/wait/api"
	"github.com/wait/wait/common"
	"github.com/wait/wait/config"
	"github.com/wait/wait/database"
	"github.com/wait/wait/database/clients"
	"github.com/wait/wait/database/models"
	recordsdb "github.com/wait/wait/database/records"
	"github.com/wait/wait/database/tasks"
	"github.com/wait/wait/utils"
	"github.com/wait/wait/utils/rpc"
	"github.com/wait/wait/ws"

	cache "github.com/patrickmn/go-cache"
)

// pingstats:<uuid>
var pingStatsCache = cache.New(1*time.Minute, 2*time.Minute)

// cycleTraffic:<uuid>:<resetWindowStartUnix>
// value = (cycleUp, cycleDown) as comma-separated string
var cycleTrafficCache = cache.New(1*time.Minute, 2*time.Minute)

// snapshot 辅助缓存：仪表盘推送（broadcast）与 RPC 都会高频构建全量快照，
// 这三类慢变化数据每帧都查 DB 是主要开销。短 TTL 缓存把每帧的 DB 查询压到接近 0。
//
// - snapshotHiddenMap:    hidden 节点 uuid 集合（admin 不需要，非 admin 用来过滤）
// - snapshotClientMap:    uuid → Client（只取 traffic reset 相关字段，cycleTrafficTotals 用）
// - snapshotPingTasks:    所有 ping 任务（ping stats 计算用）
//
// TTL 取 5s：这些字段改动频率远低于推送频率（推送合并窗口 250ms），
// 5s 足以把每秒数帧的 DB 压力降到每 5s 一次，同时不至于让刚改的 hidden/traffic 配置长时间不生效。
const snapshotAuxCacheTTL = 5 * time.Second

var (
	snapshotAuxMu        sync.RWMutex
	snapshotHiddenMap    map[string]bool
	snapshotClientMap    map[string]models.Client
	snapshotPingTasks    []models.PingTask
	snapshotAuxExpiresAt time.Time
)

// loadSnapshotAuxLocked（调用方持有 snapshotAuxMu 写锁）按需刷新三类辅助数据。
// hidden map 是 clientList 的子集，所以一次 GetAllClientBasicInfo 同时产出两者，
// 省掉单独的 GetHiddenClientUUIDMap 查询。
func refreshSnapshotAux() error {
	// 用 TTL 缓存版本（review-P1 #9）：dashboard 广播高频调用，全表扫描是 SQLite 主要压力。
	// 30s 一致性窗口对节点元数据（慢变化）可接受。
	clientList, err := clients.GetAllClientBasicInfoCached()
	if err != nil {
		return err
	}
	clientMap := make(map[string]models.Client, len(clientList))
	hidden := make(map[string]bool, len(clientList))
	for _, c := range clientList {
		clientMap[c.UUID] = c
		if c.Hidden {
			hidden[c.UUID] = true
		}
	}
	pingTasks, _ := tasks.GetAllPingTasks()

	snapshotAuxMu.Lock()
	snapshotHiddenMap = hidden
	snapshotClientMap = clientMap
	snapshotPingTasks = pingTasks
	snapshotAuxExpiresAt = time.Now().Add(snapshotAuxCacheTTL)
	snapshotAuxMu.Unlock()
	return nil
}

// snapshotAux 返回（hiddenMap, clientMap, pingTasks）的快照副本引用。
// 若缓存过期则同步刷新；刷新失败时返回过期数据（若有）并带 error，调用方可选择降级。
func snapshotAux() (hidden map[string]bool, clients_ map[string]models.Client, pingTasks []models.PingTask, err error) {
	snapshotAuxMu.RLock()
	fresh := snapshotHiddenMap != nil && time.Now().Before(snapshotAuxExpiresAt)
	if fresh {
		hidden, clients_, pingTasks = snapshotHiddenMap, snapshotClientMap, snapshotPingTasks
	}
	snapshotAuxMu.RUnlock()
	if fresh {
		return hidden, clients_, pingTasks, nil
	}
	refreshErr := refreshSnapshotAux()
	snapshotAuxMu.RLock()
	hidden, clients_, pingTasks = snapshotHiddenMap, snapshotClientMap, snapshotPingTasks
	snapshotAuxMu.RUnlock()
	return hidden, clients_, pingTasks, refreshErr
}

const apiKeyAdminUUID = "00000000-0000-0000-0000-000000000000"

var (
	resolveClientUUIDByToken = clients.GetClientUUIDByToken
	loadHiddenClientUUIDMap  = clients.GetHiddenClientUUIDMap
)

type pingStat struct {
	Name   string  `json:"name"`
	Latest int     `json:"latest"`
	Avg    int     `json:"avg"`
	Tail   float64 `json:"tail"` // (P99-P50)/P50
	Loss   float64 `json:"loss"` // 丢包率 %
	Min    int     `json:"min"`
	Max    int     `json:"max"`
}

func daysInMonth(year int, month time.Month) int {
	return time.Date(year, month+1, 0, 0, 0, 0, 0, models.GetAppLocation()).Day()
}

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

func trafficResetWindow(client models.Client, now time.Time) (time.Time, time.Time, bool) {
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

func subtractCounter(current, baseline int64) int64 {
	if current < 0 {
		return 0
	}
	if baseline < 0 || current < baseline {
		return current
	}
	return current - baseline
}

func cycleTrafficTotals(uuid string, client models.Client, rep *common.Report) (int64, int64) {
	if rep == nil {
		return 0, 0
	}
	currentUp := rep.Network.TotalUp
	currentDown := rep.Network.TotalDown
	start, end, ok := trafficResetWindow(client, rep.UpdatedAt)
	if !ok {
		return currentUp, currentDown
	}
	// Check micro-cache: key = uuid:resetWindowStartUnix
	cacheKey := fmt.Sprintf("%s:%d", uuid, start.Unix())
	if v, ok := cycleTrafficCache.Get(cacheKey); ok {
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
	cycleTrafficCache.Set(cacheKey, fmt.Sprintf("%d,%d", baseline.NetTotalUp, baseline.NetTotalDown), ttl)
	return cycleUp, cycleDown
}

func mapKeys[T any](input map[string]T) []string {
	keys := make([]string, 0, len(input))
	for key := range input {
		keys = append(keys, key)
	}
	return keys
}

// getPingStatsForNode 计算并缓存节点最近 1 小时 ping 统计
func getPingStatsForNode(uuid string, pingTasks []models.PingTask) map[string]pingStat {
	if uuid == "" {
		return map[string]pingStat{}
	}
	key := fmt.Sprintf("pingstats:%s", uuid)
	if v, ok := pingStatsCache.Get(key); ok {
		if m, ok2 := v.(map[string]pingStat); ok2 {
			return m
		}
	}
	// 筛选属于该节点的任务
	assigned := make([]models.PingTask, 0, 4)
	for _, t := range pingTasks {
		for _, c := range t.Clients {
			if c == uuid {
				assigned = append(assigned, t)
				break
			}
		}
	}
	if len(assigned) == 0 {
		empty := map[string]pingStat{}
		pingStatsCache.Set(key, empty, cache.DefaultExpiration)
		return empty
	}
	end := time.Now()
	start := end.Add(-1 * time.Hour)
	recs, err := tasks.GetPingRecords(uuid, -1, start, end)
	if err != nil || len(recs) == 0 {
		empty := map[string]pingStat{}
		pingStatsCache.Set(key, empty, cache.DefaultExpiration)
		return empty
	}
	grouped := make(map[uint][]models.PingRecord)
	for _, r := range recs {
		for _, t := range assigned {
			if r.TaskId == t.Id {
				grouped[r.TaskId] = append(grouped[r.TaskId], r)
				break
			}
		}
	}
	result := make(map[string]pingStat, len(grouped))
	for _, t := range assigned {
		records := grouped[t.Id]
		if len(records) == 0 {
			continue
		}
		latest := -1
		var latestTs time.Time
		values := make([]int, 0, len(records))
		sum := 0
		valid := 0
		total := 0
		lossCount := 0
		minLat := 0
		maxLat := 0
		for _, r := range records {
			total++
			if r.Value < 0 { // 丢包
				lossCount++
				continue
			}
			values = append(values, r.Value)
			sum += r.Value
			valid++
			if minLat == 0 || r.Value < minLat {
				minLat = r.Value
			}
			if r.Value > maxLat {
				maxLat = r.Value
			}
			ts := r.Time.ToTime()
			if latestTs.IsZero() || ts.After(latestTs) {
				latestTs = ts
				latest = r.Value
			}
		}
		avg := 0
		if valid > 0 {
			avg = sum / valid
		}
		p50, p99 := 0, 0
		if len(values) > 0 {
			sort.Ints(values)
			percentile := func(vals []int, pct float64) int {
				if len(vals) == 0 {
					return 0
				}
				if pct <= 0 {
					return vals[0]
				}
				if pct >= 1 {
					return vals[len(vals)-1]
				}
				pos := (float64(len(vals) - 1)) * pct
				lo := int(math.Floor(pos))
				hi := int(math.Ceil(pos))
				if lo == hi {
					return vals[lo]
				}
				frac := pos - float64(lo)
				v := float64(vals[lo]) + (float64(vals[hi])-float64(vals[lo]))*frac
				return int(math.Round(v))
			}
			p50 = percentile(values, 0.50)
			p99 = percentile(values, 0.99)
		}
		tail := 0.0
		if p50 > 0 && p99 >= p50 {
			tail = float64(p99-p50) / float64(p50)
		}
		lossRate := 0.0
		if total > 0 {
			lossRate = float64(lossCount) / float64(total) * 100
		}
		result[fmt.Sprintf("%d", t.Id)] = pingStat{
			Name:   t.Name,
			Latest: latest,
			Avg:    avg,
			Tail:   tail,
			Loss:   lossRate,
			Min:    minLat,
			Max:    maxLat,
		}
	}
	pingStatsCache.Set(key, result, cache.DefaultExpiration)
	return result
}

// getPingStatsForClients fetches ping stats for multiple clients in a single DB query.
// It checks pingStatsCache first for each uuid, then batch-queries only cache misses.
// It preserves the same semantics as getPingStatsForNode: if a task has no records,
// the task is still included in the result with empty/default stat values.
func getPingStatsForClients(uuids []string, pingTasks []models.PingTask) map[string]map[string]pingStat {
	if len(uuids) == 0 {
		return nil
	}

	// Separate cached vs uncached uuids
	cachedResult := make(map[string]map[string]pingStat)
	var uncached []string

	for _, uuid := range uuids {
		key := fmt.Sprintf("pingstats:%s", uuid)
		if v, ok := pingStatsCache.Get(key); ok {
			if m, ok2 := v.(map[string]pingStat); ok2 {
				cachedResult[uuid] = m
				continue
			}
		}
		uncached = append(uncached, uuid)
	}

	// Build task-id -> task lookup for quick assignment check
	taskMap := make(map[uint]models.PingTask)
	taskIdSet := make(map[uint]struct{})
	for _, t := range pingTasks {
		taskMap[t.Id] = t
		taskIdSet[t.Id] = struct{}{}
	}

	// Build uuid -> assigned task IDs lookup
	uuidTaskMap := make(map[string][]uint)
	for _, t := range pingTasks {
		for _, c := range t.Clients {
			found := false
			for _, u := range uncached {
				if c == u {
					found = true
					break
				}
			}
			if found {
				uuidTaskMap[c] = append(uuidTaskMap[c], t.Id)
			}
		}
	}

	// No uncached uuids — return only cached
	if len(uncached) == 0 {
		return cachedResult
	}

	end := time.Now()
	start := end.Add(-1 * time.Hour)

	// Single DB query for all uncached uuids
	recs, err := tasks.GetPingRecordsByClients(uncached, start, end)
	// Group by (client, taskId)
	type key struct {
		uuid   string
		taskId uint
	}
	grouped := make(map[key][]models.PingRecord)
	if err == nil && len(recs) > 0 {
		for _, r := range recs {
			if _, ok := taskIdSet[r.TaskId]; !ok {
				continue
			}
			k := key{uuid: r.Client, taskId: r.TaskId}
			grouped[k] = append(grouped[k], r)
		}
	}

	result := cachedResult // reuse the map we already populated
	if result == nil {
		result = make(map[string]map[string]pingStat, len(uuids))
	}

	for _, uuid := range uncached {
		assignedIds := uuidTaskMap[uuid]
		if len(assignedIds) == 0 {
			// No tasks assigned to this uuid — don't include it in result
			continue
		}
		stats := make(map[string]pingStat, len(assignedIds))
		for _, tid := range assignedIds {
			task, ok := taskMap[tid]
			if !ok {
				continue
			}
			records := grouped[key{uuid: uuid, taskId: tid}]
			if len(records) == 0 {
				// No records for this task → skip, matching old getPingStatsForNode behavior
				continue
			}
			stat := computePingStatFromRecords(task, records)
			stats[fmt.Sprintf("%d", tid)] = stat
		}
		result[uuid] = stats
		pingStatsCache.Set(fmt.Sprintf("pingstats:%s", uuid), stats, cache.DefaultExpiration)
	}

	return result
}

// contains returns true if s is in list.
func contains(list []string, s string) bool {
	for _, v := range list {
		if v == s {
			return true
		}
	}
	return false
}

// computePingStatFromRecords computes pingStat from a slice of PingRecord.
func computePingStatFromRecords(task models.PingTask, records []models.PingRecord) pingStat {
	if len(records) == 0 {
		return pingStat{Name: task.Name}
	}
	latest := -1
	var latestTs time.Time
	values := make([]int, 0, len(records))
	sum := 0
	valid := 0
	total := 0
	lossCount := 0
	minLat := 0
	maxLat := 0
	for _, r := range records {
		total++
		if r.Value < 0 {
			lossCount++
			continue
		}
		values = append(values, r.Value)
		sum += r.Value
		valid++
		if minLat == 0 || r.Value < minLat {
			minLat = r.Value
		}
		if r.Value > maxLat {
			maxLat = r.Value
		}
		ts := r.Time.ToTime()
		if latestTs.IsZero() || ts.After(latestTs) {
			latestTs = ts
			latest = r.Value
		}
	}
	avg := 0
	if valid > 0 {
		avg = sum / valid
	}
	p50, p99 := 0, 0
	if len(values) > 0 {
		sort.Ints(values)
		percentile := func(vals []int, pct float64) int {
			if len(vals) == 0 {
				return 0
			}
			if pct <= 0 {
				return vals[0]
			}
			if pct >= 1 {
				return vals[len(vals)-1]
			}
			pos := (float64(len(vals) - 1)) * pct
			lo := int(math.Floor(pos))
			hi := int(math.Ceil(pos))
			if lo == hi {
				return vals[lo]
			}
			frac := pos - float64(lo)
			v := float64(vals[lo]) + (float64(vals[hi])-float64(vals[lo]))*frac
			return int(math.Round(v))
		}
		p50 = percentile(values, 0.50)
		p99 = percentile(values, 0.99)
	}
	tail := 0.0
	if p50 > 0 && p99 >= p50 {
		tail = float64(p99-p50) / float64(p50)
	}
	lossRate := 0.0
	if total > 0 {
		lossRate = float64(lossCount) / float64(total) * 100
	}
	return pingStat{
		Name:   task.Name,
		Latest: latest,
		Avg:    avg,
		Tail:   tail,
		Loss:   lossRate,
		Min:    minLat,
		Max:    maxLat,
	}
}

func init() {
	RegisterWithGroupAndMeta("getNodes", "common",
		func(ctx context.Context, req *rpc.JsonRpcRequest) (any, *rpc.JsonRpcError) {
			return getNodes(ctx, req)
		},
		&rpc.MethodMeta{
			Name:    "getNodes",
			Summary: "Get all nodes",
			Params: []rpc.ParamMeta{
				{
					Name:        "uuid",
					Description: "Specify the UUID of the node",
					Required:    false,
					Type:        "string",
				},
			},
			Returns: "Client | { [uuid]: Client }",
		},
	)
	RegisterWithGroupAndMeta("getNodesLatestStatus", "common",
		func(ctx context.Context, req *rpc.JsonRpcRequest) (any, *rpc.JsonRpcError) {
			return getNodesLatestStatus(ctx, req)
		},
		&rpc.MethodMeta{
			Name:    "getNodesLatestStatus",
			Summary: "Get latest status reports (single node or map).",
			Params: []rpc.ParamMeta{
				{
					Name:        "uuid",
					Description: "Specify the UUID of the node (optional)",
					Required:    false,
					Type:        "string",
				},
				{
					Name:        "uuids",
					Description: "Specify multiple UUIDs (array) to get subset (ignored if uuid provided)",
					Required:    false,
					Type:        "string[]",
				},
			},
			Returns: "Record | { [uuid]: Record }",
		},
	)
	Register("getMe", func(ctx context.Context, req *rpc.JsonRpcRequest) (any, *rpc.JsonRpcError) {
		return getMe(ctx, req)
	})
	Register("getPublicInfo", getPublicInfo)
	Register("getVersion", getVersion)
	Register("getNodeRecentStatus", getNodeRecentStatus)
}

func getNodes(ctx context.Context, req *rpc.JsonRpcRequest) (any, *rpc.JsonRpcError) {
	var params struct {
		UUID string `json:"uuid"`
	}
	req.BindParams(&params)
	cinfo, err := clients.GetAllClientBasicInfoCached()
	if err != nil {
		return nil, rpc.MakeError(rpc.InternalError, "Failed to get client info", cinfo)
	}
	meta := rpc.MetaFromContext(ctx)

	SendIpAddrToGuest, _ := config.GetAs[bool](config.SendIpAddrToGuestKey)
	if meta.Permission != "admin" {
		// 过滤 Hidden 节点并隐藏敏感字段
		filtered := make([]models.Client, 0, len(cinfo))
		for _, node := range cinfo {
			if node.Hidden { // 非 admin 不显示隐藏节点
				continue
			}
			if SendIpAddrToGuest {
				if node.IPv4 != "" {
					node.IPv4 = strings.Split(node.IPv4, ".")[0] + ".*.*.*"
				}
				if node.IPv6 != "" {
					node.IPv6 = strings.Split(node.IPv6, ":")[0] + ":*:*:*:*:*:*:*"
				}
			} else {
				node.IPv4 = ""
				node.IPv6 = ""
			}

			node.Remark = ""
			node.Version = ""
			node.Token = ""
			filtered = append(filtered, node)
		}
		cinfo = filtered
	}
	if params.UUID != "" {
		for _, node := range cinfo {
			if node.UUID == params.UUID {
				return node, nil
			}
		}
		return nil, rpc.MakeError(rpc.InvalidParams, "Node not found", params.UUID)
	}

	nodesMap := make(map[string]models.Client, len(cinfo))
	for _, node := range cinfo {
		nodesMap[node.UUID] = node
	}
	return nodesMap, nil
}

func getPublicInfo(_ context.Context, _ *rpc.JsonRpcRequest) (any, *rpc.JsonRpcError) {
	info, err := database.GetPublicInfo()
	if err != nil {
		log.Printf("[jsonRpc] getPublicInfo failed: %v", err)
		return nil, rpc.MakeError(rpc.InternalError, "Failed to get public info", nil)
	}
	return info, nil
}

func getNodesLatestStatus(ctx context.Context, req *rpc.JsonRpcRequest) (any, *rpc.JsonRpcError) {
	var params struct {
		UUID  string   `json:"uuid"`
		UUIDs []string `json:"uuids"`
	}
	req.BindParams(&params)

	meta := rpc.MetaFromContext(ctx)
	snapshot, err := buildLatestStatusSnapshot(meta.Permission)
	if err != nil {
		return nil, err
	}

	// 如果指定 uuid 但找不到，直接返回 not found
	if params.UUID != "" {
		if _, ok := snapshot[params.UUID]; !ok {
			return nil, rpc.MakeError(rpc.InvalidParams, "Node not found", params.UUID)
		}
	}

	// 选择逻辑：单个 / 子集 / 全量
	if params.UUID != "" {
		return snapshot[params.UUID], nil
	}
	if len(params.UUIDs) > 0 {
		selected := make(map[string]bool, len(params.UUIDs))
		for _, id := range params.UUIDs {
			selected[id] = true
		}
		filtered := make(map[string]RecordLike, len(params.UUIDs))
		for uuid, rl := range snapshot {
			if selected[uuid] {
				filtered[uuid] = rl
			}
		}
		return filtered, nil
	}
	return snapshot, nil
}

// RecordLike 是单个节点最新状态的结构，getNodesLatestStatus RPC 与仪表盘推送共用。
// 提升为包级类型，便于广播器（broadcast.go）复用同一份序列化结构。
type RecordLike struct {
	Client         string              `json:"client"`
	Time           models.LocalTime    `json:"time"`
	Cpu            float32             `json:"cpu"`
	Gpu            float32             `json:"gpu"`
	Ram            int64               `json:"ram"`
	RamTotal       int64               `json:"ram_total"`
	Swap           int64               `json:"swap"`
	SwapTotal      int64               `json:"swap_total"`
	Load           float32             `json:"load"`
	Load5          float32             `json:"load5"`
	Load15         float32             `json:"load15"`
	Temp           float32             `json:"temp"`
	Disk           int64               `json:"disk"`
	DiskTotal      int64               `json:"disk_total"`
	NetIn          int64               `json:"net_in"`
	NetOut         int64               `json:"net_out"`
	NetTotalUp     int64               `json:"net_total_up"`
	NetTotalDown   int64               `json:"net_total_down"`
	NetCycleUp     int64               `json:"net_cycle_up"`
	NetCycleDown   int64               `json:"net_cycle_down"`
	Process        int                 `json:"process"`
	Connections    int                 `json:"connections"`
	ConnectionsUdp int                 `json:"connections_udp"`
	Online         bool                `json:"online"`
	Uptime         int64               `json:"uptime"`
	Ping           map[string]pingStat `json:"ping"`
}

// buildLatestStatusSnapshot 构造一份全量最新状态快照。
// permission != "admin" 时按隐藏节点过滤（guest/client 看不到 hidden 节点）。
// 被 getNodesLatestStatus RPC handler 与仪表盘推送广播器（broadcast.go）共用，
// 保证两条路径返回的数据形状与脱敏逻辑完全一致。
func buildLatestStatusSnapshot(permission string) (map[string]RecordLike, *rpc.JsonRpcError) {
	latest := ws.GetLatestReport() // map[string]*common.Report (copy)
	// 用 ReadOnly 版本（RLock，不 purge）——避免读快照路径升级为写锁，
	// 与 SetLatestReport 的写锁互斥阻塞上报（P-3）。过期 presence 由
	// GetOnlineUUIDsReadOnly 内部按 TTL 过滤（只读不删，M-1）。
	onlineUUIDs := ws.GetOnlineUUIDsReadOnly()
	onlineSet := make(map[string]bool, len(onlineUUIDs))
	for _, uuid := range onlineUUIDs {
		onlineSet[uuid] = true
	}

	// 复用 5s TTL 的辅助缓存（hidden map / clientMap / pingTasks），
	// 避免每帧都全表查 clients + ping_tasks（P-2）。
	hidden, clientByUUID, pingTasks, auxErr := snapshotAux()
	if auxErr != nil && permission != "admin" {
		// aux 获取失败时 hidden map 可能为 nil/过期，guest 过滤会 fail-open
		// 泄露隐藏节点。fail-closed：非 admin 直接报错——RPC 路径返回
		// InternalError，广播路径据此跳过 guest 帧（M-3）。admin 不需要
		// hidden map，降级为尽力而为，不受影响。
		return nil, rpc.MakeError(rpc.InternalError, "Failed to get client info", auxErr.Error())
	}

	// Hidden 过滤（仅非 admin）
	if permission != "admin" {
		for uuid := range latest {
			if hidden[uuid] {
				delete(latest, uuid)
			}
		}
	}

	respMap := make(map[string]RecordLike, len(latest))

	// 批量获取所有节点的 ping stats（一次 DB 查询）
	batchPingStats := getPingStatsForClients(mapKeys(latest), pingTasks)

	for uuid, rep := range latest {
		if rep == nil {
			continue
		}
		var stats map[string]pingStat
		if batch, ok := batchPingStats[uuid]; ok {
			stats = batch
		} else {
			stats = map[string]pingStat{}
		}
		cycleUp, cycleDown := cycleTrafficTotals(uuid, clientByUUID[uuid], rep)
		respMap[uuid] = RecordLike{
			Client:         uuid,
			Time:           models.FromTime(rep.UpdatedAt),
			Cpu:            float32(rep.CPU.Usage),
			Gpu:            0,
			Ram:            rep.Ram.Used,
			RamTotal:       rep.Ram.Total,
			Swap:           rep.Swap.Used,
			SwapTotal:      rep.Swap.Total,
			Load:           float32(rep.Load.Load1),
			Load5:          float32(rep.Load.Load5),
			Load15:         float32(rep.Load.Load15),
			Temp:           0,
			Disk:           rep.Disk.Used,
			DiskTotal:      rep.Disk.Total,
			NetIn:          rep.Network.Down,
			NetOut:         rep.Network.Up,
			NetTotalUp:     rep.Network.TotalUp,
			NetTotalDown:   rep.Network.TotalDown,
			NetCycleUp:     cycleUp,
			NetCycleDown:   cycleDown,
			Process:        rep.Process,
			Connections:    rep.Connections.TCP + rep.Connections.UDP,
			ConnectionsUdp: rep.Connections.UDP,
			Online:         onlineSet[uuid],
			Uptime:         rep.Uptime,
			Ping:           stats,
		}
	}
	// admin 在 aux 刷新失败时走到这里：降级为尽力而为的快照（过期数据或空值），
	// admin 无需 hidden 过滤，实时指标不受影响。
	return respMap, nil
}

func getMe(ctx context.Context, _ *rpc.JsonRpcRequest) (any, *rpc.JsonRpcError) {
	var resp struct {
		TwoFAEnabled bool   `json:"2fa_enabled"`
		LoggedIn     bool   `json:"logged_in"`
		SSOId        string `json:"sso_id"`
		SSOType      string `json:"sso_type"`
		Username     string `json:"username"`
		UUID         string `json:"uuid"`
	}

	meta := rpc.MetaFromContext(ctx)
	if meta == nil {
		meta = &rpc.ContextMeta{Permission: "guest"}
	}

	switch meta.Permission {
	case "admin":
		resp.LoggedIn = true
		if meta.User == nil {
			resp.SSOId = "api_key"
			resp.SSOType = "api_key"
			resp.Username = "api_key"
			resp.UUID = meta.UserUUID
			if resp.UUID == "" {
				resp.UUID = apiKeyAdminUUID
			}
			return resp, nil
		}
		resp.TwoFAEnabled = meta.User.TwoFactor != ""
		resp.SSOId = meta.User.SSOID
		resp.SSOType = meta.User.SSOType
		resp.Username = meta.User.Username
		resp.UUID = meta.User.UUID
		return resp, nil
	case "guest":
		resp.LoggedIn = false
		return resp, nil
	case "client":
		resp.LoggedIn = true
		resp.SSOId = "client"
		resp.SSOType = "client"
		resp.Username = "client"
		resp.UUID = meta.ClientUUID
		if resp.UUID == "" && meta.ClientToken != "" {
			clientUUID, err := resolveClientUUIDByToken(meta.ClientToken)
			if err == nil {
				resp.UUID = clientUUID
			}
		}
		return resp, nil
	default:
		return nil, rpc.MakeError(rpc.InvalidParams, "Invalid user role", meta.Permission)
	}
}

func getVersion(_ context.Context, _ *rpc.JsonRpcRequest) (any, *rpc.JsonRpcError) {
	return struct {
		Version string `json:"version"`
		Hash    string `json:"hash"`
	}{
		Version: utils.CurrentVersion,
		Hash:    utils.VersionHash,
	}, nil
}

func getNodeRecentStatus(ctx context.Context, req *rpc.JsonRpcRequest) (any, *rpc.JsonRpcError) {
	var params struct {
		UUID string `json:"uuid"`
	}
	req.BindParams(&params)
	if params.UUID == "" {
		return nil, rpc.MakeError(rpc.InvalidParams, "UUID is required", params)
	}
	meta := rpc.MetaFromContext(ctx)
	if meta == nil {
		meta = &rpc.ContextMeta{Permission: "guest"}
	}
	// 登录状态检查
	isLogin := meta.Permission == "admin"

	// 仅在未登录时需要 Hidden 信息做过滤
	hiddenMap := map[string]bool{}
	if !isLogin {
		var err error
		hiddenMap, err = loadHiddenClientUUIDMap()
		if err != nil {
			log.Printf("[jsonRpc] getHiddenClientInfo failed: %v", err)
			return nil, rpc.MakeError(rpc.InternalError, "Failed to get hidden client info", nil)
		}

		if hiddenMap[params.UUID] {
			return nil, rpc.MakeError(rpc.InvalidParams, "UUID is required", params) //防止未登录用户获取隐藏客户端数据
		}
	}

	raw, _ := api.Records.Get(params.UUID)
	reports, _ := raw.([]common.Report)

	// 扁平化为 { count, records: [] }
	type flatRecord struct {
		Client         string           `json:"client"`
		Time           models.LocalTime `json:"time"`
		Cpu            float32          `json:"cpu"`
		Gpu            float32          `json:"gpu"`
		Ram            int64            `json:"ram"`
		RamTotal       int64            `json:"ram_total"`
		Swap           int64            `json:"swap"`
		SwapTotal      int64            `json:"swap_total"`
		Load           float32          `json:"load"`
		Temp           float32          `json:"temp"`
		Disk           int64            `json:"disk"`
		DiskTotal      int64            `json:"disk_total"`
		NetIn          int64            `json:"net_in"`
		NetOut         int64            `json:"net_out"`
		NetTotalUp     int64            `json:"net_total_up"`
		NetTotalDown   int64            `json:"net_total_down"`
		Process        int              `json:"process"`
		Connections    int              `json:"connections"`
		ConnectionsUdp int              `json:"connections_udp"`
	}

	resp := struct {
		Count   int          `json:"count"`
		Records []flatRecord `json:"records"`
	}{
		Count:   0,
		Records: []flatRecord{},
	}

	if len(reports) == 0 {
		return resp, nil
	}

	resp.Records = make([]flatRecord, 0, len(reports))
	for _, r := range reports {
		fr := flatRecord{
			Client:         params.UUID,
			Time:           models.FromTime(r.UpdatedAt),
			Cpu:            float32(r.CPU.Usage),
			Gpu:            0,
			Ram:            r.Ram.Used,
			RamTotal:       r.Ram.Total,
			Swap:           r.Swap.Used,
			SwapTotal:      r.Swap.Total,
			Load:           float32(r.Load.Load1),
			Temp:           0,
			Disk:           r.Disk.Used,
			DiskTotal:      r.Disk.Total,
			NetIn:          r.Network.Down,
			NetOut:         r.Network.Up,
			NetTotalUp:     r.Network.TotalUp,
			NetTotalDown:   r.Network.TotalDown,
			Process:        r.Process,
			Connections:    r.Connections.TCP + r.Connections.UDP,
			ConnectionsUdp: r.Connections.UDP,
		}
		resp.Records = append(resp.Records, fr)
	}
	resp.Count = len(resp.Records)
	return resp, nil
}
