package jsonRpc

import (
	"context"
	"fmt"
	"log"
	"math"
	"net/http"
	"sort"
	"time"

	"github.com/wait/wait/database/clients"
	"github.com/wait/wait/database/models"
	recordsdb "github.com/wait/wait/database/records"
	"github.com/wait/wait/database/tasks"
	"github.com/wait/wait/utils/rpc"
)

const (
	// maxHoursDefault is the default time window limit for JSON-RPC record queries.
	// Setting a reasonable upper bound prevents accidental full-table scans.
	maxHoursDefault = 168 // 7 days
	// guestMaxHours limits anonymous history queries to one day. Authenticated
	// clients and administrators retain the existing seven-day window.
	guestMaxHours = 24
	// maxMaxCount is the maximum allowed value for maxCount parameter.
	// Non-positive values use defaultMaxCount; larger values are capped here.
	maxMaxCount = 20000
	// defaultMaxCount is the default maxCount when not specified.
	defaultMaxCount = 4000
	// historyQueryMaxConcurrent bounds expensive history reads across all HTTP and
	// WebSocket callers. The per-WebSocket in-flight limit alone does not provide
	// a process-wide bound when an attacker opens multiple connections.
	historyQueryMaxConcurrent = 4
)

var historyQuerySlots = make(chan struct{}, historyQueryMaxConcurrent)

func init() {
	Register("getRecords", getRecords)
}

func getRecords(ctx context.Context, req *rpc.JsonRpcRequest) (any, *rpc.JsonRpcError) {
	meta := rpc.MetaFromContext(ctx)
	permission := ""
	if meta != nil {
		permission = meta.Permission
	}
	var params struct {
		Type     string `json:"type"`      // "load" | "ping"; default "load"
		UUID     string `json:"uuid"`      // client uuid; empty = all clients
		Hours    int    `json:"hours"`     // time window in hours; default 1 if start/end not provided
		Start    string `json:"start"`     // RFC3339 start time (optional)
		End      string `json:"end"`       // RFC3339 end time (optional)
		LoadType string `json:"load_type"` // for type=load: cpu|gpu|ram|swap|load|temp|disk|network|process|connections|all
		TaskID   int    `json:"task_id"`   // for type=ping: optional task id; -1 or omitted means all
		MaxCount int    `json:"maxCount"`  // max number of points; non-positive uses default 4000
	}
	if err := req.BindParams(&params); err != nil {
		return nil, rpc.MakeError(rpc.InvalidParams, "Invalid parameters", nil)
	}

	// defaults
	if params.Type == "" {
		params.Type = "load"
	}
	if params.Type != "load" && params.Type != "ping" {
		return nil, rpc.MakeError(rpc.InvalidParams, "Invalid type, expected 'load' or 'ping'", params.Type)
	}

	startTime, endTime, timeErr := resolveRecordQueryWindowForPermission(time.Now(), params.Hours, params.Start, params.End, permission)
	if timeErr != nil {
		return nil, timeErr
	}

	maxCount := normalizeRecordMaxCountForPermission(params.MaxCount, permission)
	if !tryAcquireHistoryQuerySlot(ctx, historyQuerySlots) {
		return nil, rpc.MakeError(http.StatusTooManyRequests, "Too many concurrent history queries", nil)
	}
	defer releaseHistoryQuerySlot(historyQuerySlots)

	// Hidden filtering for non-admin
	isAdmin := permission == "admin"
	hidden := map[string]bool{}
	if !isAdmin {
		// review-2026-12-10: use cached hidden client set invalidated on client mutations.
		hiddenSet, err := clients.GetHiddenClientUUIDMapCached()
		if err != nil {
			log.Printf("[jsonRpc] getRecords get client info failed: %v", err)
			return nil, rpc.MakeError(rpc.InternalError, "Failed to get client info", nil)
		}
		hidden = make(map[string]bool, len(hiddenSet))
		for uuid := range hiddenSet {
			hidden[uuid] = true
		}
		if params.UUID != "" && hidden[params.UUID] {
			return nil, rpc.MakeError(rpc.InvalidParams, "UUID not found", params.UUID)
		}
	}

	switch params.Type {
	case "load":
		// fetch load records
		recs, err := getLoadRecordsCombined(ctx, params.UUID, startTime, endTime, maxCount)
		if err != nil {
			log.Printf("[jsonRpc] fetch records failed: %v", err)
			return nil, rpc.MakeError(rpc.InternalError, "Failed to fetch records", nil)
		}
		// hidden filter on non-admin
		if !isAdmin {
			filtered := recs[:0]
			for _, r := range recs {
				if hidden[r.Client] {
					continue
				}
				filtered = append(filtered, r)
			}
			recs = filtered
		}

		// resolve maxCount default for load
		// optional load_type filtering -> group by client
		if params.LoadType != "" && params.LoadType != "all" {
			items := filterRecordsByLoadType(recs, params.LoadType)
			grouped := make(map[string][]flatRecord)
			for _, it := range items {
				grouped[it.Client] = append(grouped[it.Client], it)
			}
			// sort and count
			total := 0
			groupsMeta := make([]struct {
				name   string
				length int
			}, 0, len(grouped))
			for name := range grouped {
				arr := grouped[name]
				sort.Slice(arr, func(i, j int) bool { return arr[i].Time.ToTime().Before(arr[j].Time.ToTime()) })
				grouped[name] = arr
				l := len(arr)
				total += l
				groupsMeta = append(groupsMeta, struct {
					name   string
					length int
				}{name: name, length: l})
			}
			// downsample across all clients proportionally
			if maxCount != -1 && total > maxCount {
				targets := allocateTargets(groupsMeta, maxCount)
				total = 0
				for name, k := range targets {
					grouped[name] = downsampleFlatRecords(grouped[name], k)
					total += len(grouped[name])
				}
			}
			return struct {
				Count    int                     `json:"count"`
				Records  map[string][]flatRecord `json:"records"`
				LoadType string                  `json:"load_type"`
				From     models.LocalTime        `json:"from"`
				To       models.LocalTime        `json:"to"`
			}{Count: total, Records: grouped, LoadType: params.LoadType, From: models.FromTime(startTime), To: models.FromTime(endTime)}, nil
		}
		// default: return full records, grouped by client
		grouped := make(map[string][]models.Record)
		for _, r := range recs {
			grouped[r.Client] = append(grouped[r.Client], r)
		}
		total := 0
		groupsMeta := make([]struct {
			name   string
			length int
		}, 0, len(grouped))
		for name := range grouped {
			arr := grouped[name]
			sort.Slice(arr, func(i, j int) bool { return arr[i].Time.ToTime().Before(arr[j].Time.ToTime()) })
			grouped[name] = arr
			l := len(arr)
			total += l
			groupsMeta = append(groupsMeta, struct {
				name   string
				length int
			}{name: name, length: l})
		}
		if total > maxCount {
			targets := allocateTargets(groupsMeta, maxCount)
			total = 0
			for name, k := range targets {
				grouped[name] = downsampleModelRecords(grouped[name], k)
				total += len(grouped[name])
			}
		}
		return struct {
			Count   int                        `json:"count"`
			Records map[string][]models.Record `json:"records"`
			From    models.LocalTime           `json:"from"`
			To      models.LocalTime           `json:"to"`
		}{Count: total, Records: grouped, From: models.FromTime(startTime), To: models.FromTime(endTime)}, nil

	case "ping":
		taskId := params.TaskID
		if taskId == 0 {
			taskId = -1
		}
		recs, err := tasks.GetPingRecordsLimited(ctx, params.UUID, taskId, startTime, endTime, maxCount)
		if err != nil {
			log.Printf("[jsonRpc] fetch ping records failed: %v", err)
			return nil, rpc.MakeError(rpc.InternalError, "Failed to fetch ping records", nil)
		}
		// hidden filter
		if !isAdmin {
			filtered := recs[:0]
			for _, r := range recs {
				if r.Client != "" && hidden[r.Client] {
					continue
				}
				filtered = append(filtered, r)
			}
			recs = filtered
		}

		type RecordsResp struct {
			TaskId uint             `json:"task_id,omitempty"`
			Time   models.LocalTime `json:"time"`
			Value  int              `json:"value"`
			Client string           `json:"client,omitempty"`
		}
		type ClientBasicInfo struct {
			Client string  `json:"client"`
			Loss   float64 `json:"loss"`
			Min    int     `json:"min"`
			Max    int     `json:"max"`
		}
		type Resp struct {
			Count     int               `json:"count"`
			BasicInfo []ClientBasicInfo `json:"basic_info,omitempty"`
			Records   []RecordsResp     `json:"records"`
			Tasks     []map[string]any  `json:"tasks"`
			From      models.LocalTime  `json:"from"`
			To        models.LocalTime  `json:"to"`
		}

		response := &Resp{Count: 0, Records: []RecordsResp{}, From: models.FromTime(startTime), To: models.FromTime(endTime)}

		// stats per client
		clientStats := make(map[string]struct {
			total int
			loss  int
			min   int
			max   int
		})

		for _, r := range recs {
			rr := RecordsResp{
				TaskId: r.TaskId,
				Time:   r.Time,
				Value:  r.Value,
				Client: r.Client,
			}
			st := clientStats[r.Client]
			st.total++
			if r.Value < 0 {
				st.loss++
			} else {
				if st.min == 0 || r.Value < st.min {
					st.min = r.Value
				}
				if r.Value > st.max {
					st.max = r.Value
				}
			}
			clientStats[r.Client] = st
			response.Records = append(response.Records, rr)
		}

		if len(clientStats) > 0 {
			response.BasicInfo = make([]ClientBasicInfo, 0, len(clientStats))
			for client, st := range clientStats {
				if client != "" && !isAdmin && hidden[client] {
					continue
				}
				loss := float64(0)
				if st.total > 0 {
					loss = float64(st.loss) / float64(st.total) * 100
				}
				response.BasicInfo = append(response.BasicInfo, ClientBasicInfo{
					Client: client,
					Loss:   loss,
					Min:    st.min,
					Max:    st.max,
				})
			}
		}

		// Single-pass aggregation: group records by (taskId, client) for task stats computation.
		// This avoids O(tasks * records) inner loops.
		taskClientGroups := make(map[uint]map[string][]models.PingRecord)
		for _, r := range recs {
			if _, ok := taskClientGroups[r.TaskId]; !ok {
				taskClientGroups[r.TaskId] = make(map[string][]models.PingRecord)
			}
			taskClientGroups[r.TaskId][r.Client] = append(taskClientGroups[r.TaskId][r.Client], r)
		}

		// tasks summary (always included for ping type; do not expose target field)
		pingTasks, err := tasks.GetAllPingTasks()
		if err != nil {
			log.Printf("[jsonRpc] fetch ping tasks failed: %v", err)
			return nil, rpc.MakeError(rpc.InternalError, "Failed to fetch ping tasks", nil)
		}
		toList := make([]map[string]any, 0, len(pingTasks))
		for _, t := range pingTasks {
			if taskId != -1 && t.Id != uint(taskId) {
				continue
			}
			if params.UUID != "" { // ensure task assigned to specific client when filtering by uuid
				assigned := false
				for _, c := range t.Clients {
					if c == params.UUID {
						assigned = true
						break
					}
				}
				if !assigned {
					continue
				}
			}
			// review-2026-12-10: hide ping tasks assigned exclusively to hidden nodes from non-admins.
			if !isAdmin && len(t.Clients) > 0 {
				hasVisible := false
				for _, clientUUID := range t.Clients {
					if !hidden[clientUUID] {
						hasVisible = true
						break
					}
				}
				if !hasVisible {
					continue
				}
			}
			// Single-pass: look up pre-grouped records instead of scanning all recs
			taskRecords := taskClientGroups[t.Id]
			if taskRecords == nil {
				taskRecords = make(map[string][]models.PingRecord)
			}
			clientsToScan := taskRecords
			if params.UUID != "" {
				clientsToScan = map[string][]models.PingRecord{params.UUID: taskRecords[params.UUID]}
			}

			total := 0
			lossCount := 0
			minLat := 0
			maxLat := 0
			sum := 0
			valid := 0
			latestVal := -1
			var latestTs time.Time
			// 收集该任务的所有有效(非丢包)延迟值以计算百分位
			latencies := make([]int, 0, 64)
			for _, clientRecs := range clientsToScan {
				for _, r := range clientRecs {
					total++
					if r.Value < 0 { // 丢包
						lossCount++
						continue
					}
					valid++
					sum += r.Value
					latencies = append(latencies, r.Value)
					if minLat == 0 || r.Value < minLat {
						minLat = r.Value
					}
					if r.Value > maxLat {
						maxLat = r.Value
					}
					// track latest non-negative value
					ts := r.Time.ToTime()
					if latestTs.IsZero() || ts.After(latestTs) {
						latestTs = ts
						latestVal = r.Value
					}
				}
			}

			// 计算 P50 / P99
			p50 := 0
			p99 := 0
			if len(latencies) > 0 {
				sort.Ints(latencies)
				getPercentileInt := func(values []int, percentile float64) int {
					if len(values) == 0 {
						return 0
					}
					if percentile <= 0 {
						return values[0]
					}
					if percentile >= 1 {
						return values[len(values)-1]
					}
					pos := (float64(len(values) - 1)) * percentile
					lo := int(math.Floor(pos))
					hi := int(math.Ceil(pos))
					if lo == hi {
						return values[lo]
					}
					frac := pos - float64(lo)
					v := float64(values[lo]) + (float64(values[hi])-float64(values[lo]))*frac
					return int(math.Round(v))
				}
				p50 = getPercentileInt(latencies, 0.50)
				p99 = getPercentileInt(latencies, 0.99)
			}
			ratio := 0.0
			if p50 > 0 && p99 >= p50 {
				jitterMs := float64(p99 - p50)
				adjustedBase := math.Max(math.Min(float64(p50), 50.0), 10.0)
				ratio = jitterMs / adjustedBase
			}
			lossRate := 0.0
			if total > 0 {
				lossRate = float64(lossCount) / float64(total) * 100
			}
			avg := 0
			if valid > 0 {
				avg = sum / valid
			}
			info := map[string]any{
				"id":            t.Id,
				"name":          t.Name,
				"type":          t.Type,
				"interval":      t.Interval,
				"loss":          lossRate,
				"min":           minLat,
				"max":           maxLat,
				"avg":           avg,
				"latest":        latestVal,
				"total":         total,
				"p50":           p50,
				"p99":           p99,
				"p99_p50_ratio": ratio,
			}
			if params.UUID == "" && taskId != -1 { // retain existing behavior of exposing clients only when filtering by task
				if isAdmin {
					info["clients"] = t.Clients
				} else {
					// review-2026-11-30 P2-3: filter hidden node UUIDs out of task client list for non-admin callers.
					visibleClients := make([]string, 0, len(t.Clients))
					for _, clientUUID := range t.Clients {
						if !hidden[clientUUID] {
							visibleClients = append(visibleClients, clientUUID)
						}
					}
					info["clients"] = visibleClients
				}
			}
			toList = append(toList, info)
		}
		response.Tasks = toList
		// apply maxCount for ping
		if len(response.Records) > maxCount {
			// group records by TaskId for proportional downsampling
			taskGroups := make(map[uint][]RecordsResp)
			for _, r := range response.Records {
				taskGroups[r.TaskId] = append(taskGroups[r.TaskId], r)
			}

			// sort each group by time
			for taskId := range taskGroups {
				sort.Slice(taskGroups[taskId], func(i, j int) bool {
					return taskGroups[taskId][i].Time.ToTime().Before(taskGroups[taskId][j].Time.ToTime())
				})
			}

			// calculate proportional allocation for each task
			type taskMeta struct {
				taskId uint
				length int
			}
			groupsMeta := make([]taskMeta, 0, len(taskGroups))
			for taskId, records := range taskGroups {
				groupsMeta = append(groupsMeta, taskMeta{
					taskId: taskId,
					length: len(records),
				})
			}

			// use existing allocateTargets function (create compatible struct)
			strTargets := allocateTargets(
				func() []struct {
					name   string
					length int
				} {
					result := make([]struct {
						name   string
						length int
					}, len(groupsMeta))
					for i, meta := range groupsMeta {
						result[i] = struct {
							name   string
							length int
						}{name: fmt.Sprintf("%d", meta.taskId), length: meta.length}
					}
					return result
				}(),
				maxCount,
			)

			// downsample each task group
			downsampledRecords := make([]RecordsResp, 0, maxCount)
			samplePingRecords := func(in []RecordsResp, k int) []RecordsResp {
				n := len(in)
				if k <= 0 || n == 0 {
					return []RecordsResp{}
				}
				if k >= n {
					return in
				}
				out := make([]RecordsResp, 0, k)
				if k == 1 {
					out = append(out, in[n-1])
					return out
				}
				for i := 0; i < k; i++ {
					idx := int(math.Round(float64(i) * float64(n-1) / float64(k-1)))
					if idx < 0 {
						idx = 0
					} else if idx >= n {
						idx = n - 1
					}
					out = append(out, in[idx])
				}
				return out
			}

			for taskId, records := range taskGroups {
				targetKey := fmt.Sprintf("%d", taskId)
				targetCount := strTargets[targetKey]
				sampled := samplePingRecords(records, targetCount)
				downsampledRecords = append(downsampledRecords, sampled...)
			}

			response.Records = downsampledRecords
		}
		response.Count = len(response.Records)
		// sort by time asc
		sort.Slice(response.Records, func(i, j int) bool {
			return response.Records[i].Time.ToTime().Before(response.Records[j].Time.ToTime())
		})
		return response, nil
	default:
		return nil, rpc.MakeError(rpc.InvalidParams, "Invalid type, expected 'load' or 'ping'", params.Type)
	}
}

// ---------- helpers for load records ----------

// getLoadRecordsCombined fetches records for a client or all clients within a time range,
// combining recent short-term table and long-term table with 15-min grouping for recent part.
func getLoadRecordsCombined(ctx context.Context, uuid string, start, end time.Time, maxCount int) ([]models.Record, error) {
	// Single-client and all-client reads share the same bounded streaming path so
	// maxCount and the raw-row scan budget are enforced before records reach the API.
	var allRecords []models.Record
	err := recordsdb.GetLoadRecordsCombinedStreamContext(ctx, nil, uuid, start, end, maxCount, func(batch []models.Record) error {
		allRecords = append(allRecords, batch...)
		return nil
	})
	if err != nil {
		return nil, err
	}
	return allRecords, nil
}

func resolveRecordQueryWindow(now time.Time, hours int, startRaw, endRaw string) (time.Time, time.Time, *rpc.JsonRpcError) {
	return resolveRecordQueryWindowWithMaxHours(now, hours, startRaw, endRaw, maxHoursDefault)
}

func resolveRecordQueryWindowForPermission(now time.Time, hours int, startRaw, endRaw, permission string) (time.Time, time.Time, *rpc.JsonRpcError) {
	maxHours := maxHoursDefault
	if permission == "guest" {
		maxHours = guestMaxHours
	}
	return resolveRecordQueryWindowWithMaxHours(now, hours, startRaw, endRaw, maxHours)
}

func resolveRecordQueryWindowWithMaxHours(now time.Time, hours int, startRaw, endRaw string, maxHours int) (time.Time, time.Time, *rpc.JsonRpcError) {
	var start, end time.Time
	if startRaw != "" || endRaw != "" {
		end = now
		if endRaw != "" {
			parsed, err := time.Parse(time.RFC3339, endRaw)
			if err != nil {
				return time.Time{}, time.Time{}, rpc.MakeError(rpc.InvalidParams, "Invalid end time", endRaw)
			}
			end = parsed
		}
		start = end.Add(-time.Hour)
		if startRaw != "" {
			parsed, err := time.Parse(time.RFC3339, startRaw)
			if err != nil {
				return time.Time{}, time.Time{}, rpc.MakeError(rpc.InvalidParams, "Invalid start time", startRaw)
			}
			start = parsed
		}
	} else {
		if hours <= 0 {
			hours = 1
		}
		if hours > maxHours {
			hours = maxHours
		}
		end = now
		start = end.Add(-time.Duration(hours) * time.Hour)
	}

	if start.After(end) {
		return time.Time{}, time.Time{}, rpc.MakeError(rpc.InvalidParams, "Start time must not be after end time", nil)
	}
	maxWindow := time.Duration(maxHours) * time.Hour
	if end.Sub(start) > maxWindow {
		start = end.Add(-maxWindow)
	}
	return start, end, nil
}

func normalizeRecordMaxCount(maxCount int) int {
	if maxCount <= 0 {
		return defaultMaxCount
	}
	if maxCount > maxMaxCount {
		return maxMaxCount
	}
	return maxCount
}

func normalizeRecordMaxCountForPermission(maxCount int, permission string) int {
	normalized := normalizeRecordMaxCount(maxCount)
	if permission == "guest" && normalized > defaultMaxCount {
		return defaultMaxCount
	}
	return normalized
}

func tryAcquireHistoryQuerySlot(ctx context.Context, slots chan struct{}) bool {
	if ctx == nil || ctx.Err() != nil {
		return false
	}
	select {
	case slots <- struct{}{}:
		return true
	case <-ctx.Done():
		return false
	default:
		return false
	}
}

func releaseHistoryQuerySlot(slots chan struct{}) {
	<-slots
}

// ---------- downsampling helpers ----------

// allocateTargets splits maxTotal across groups proportionally to their lengths.
func allocateTargets(groups []struct {
	name   string
	length int
}, maxTotal int) map[string]int {
	result := make(map[string]int, len(groups))
	if maxTotal < 0 {
		for _, g := range groups {
			result[g.name] = g.length
		}
		return result
	}
	total := 0
	for _, g := range groups {
		total += g.length
	}
	if total <= maxTotal {
		for _, g := range groups {
			result[g.name] = g.length
		}
		return result
	}
	// initial allocation based on proportion
	type rem struct {
		idx  int
		frac float64
	}
	remainders := make([]rem, 0, len(groups))
	sumTargets := 0
	for i, g := range groups {
		if g.length <= 0 {
			result[g.name] = 0
			continue
		}
		raw := float64(g.length) * float64(maxTotal) / float64(total)
		t := int(math.Floor(raw))
		if t > g.length {
			t = g.length
		}
		result[groups[i].name] = t
		sumTargets += t
		remainders = append(remainders, rem{i, raw - float64(t)})
	}
	// distribute remaining by largest fractional parts
	if sumTargets < maxTotal {
		need := maxTotal - sumTargets
		sort.Slice(remainders, func(i, j int) bool { return remainders[i].frac > remainders[j].frac })
		for _, r := range remainders {
			if need == 0 {
				break
			}
			g := groups[r.idx]
			cur := result[g.name]
			if cur < g.length {
				result[g.name] = cur + 1
				need--
			}
		}
		// if still left, second pass round-robin
		if need > 0 {
			for need > 0 {
				for _, g := range groups {
					if need == 0 {
						break
					}
					if result[g.name] < g.length {
						result[g.name]++
						need--
					}
				}
				if need > 0 {
					break
				}
			}
		}
	} else if sumTargets > maxTotal {
		over := sumTargets - maxTotal
		sort.Slice(remainders, func(i, j int) bool { return remainders[i].frac < remainders[j].frac })
		for _, r := range remainders {
			if over == 0 {
				break
			}
			g := groups[r.idx]
			if result[g.name] > 0 {
				result[g.name]--
				over--
			}
		}
		if over > 0 {
			for over > 0 {
				for _, g := range groups {
					if over == 0 {
						break
					}
					if result[g.name] > 0 {
						result[g.name]--
						over--
					}
				}
				if over > 0 {
					break
				}
			}
		}
	}
	return result
}

func downsampleModelRecords(in []models.Record, k int) []models.Record {
	n := len(in)
	if k <= 0 || n == 0 {
		return []models.Record{}
	}
	if k >= n {
		return in
	}
	out := make([]models.Record, 0, k)
	if k == 1 {
		out = append(out, in[n-1])
		return out
	}
	for i := 0; i < k; i++ {
		idx := int(math.Round(float64(i) * float64(n-1) / float64(k-1)))
		if idx < 0 {
			idx = 0
		} else if idx >= n {
			idx = n - 1
		}
		out = append(out, in[idx])
	}
	return out
}

func downsampleFlatRecords(in []flatRecord, k int) []flatRecord {
	n := len(in)
	if k <= 0 || n == 0 {
		return []flatRecord{}
	}
	if k >= n {
		return in
	}
	out := make([]flatRecord, 0, k)
	if k == 1 {
		out = append(out, in[n-1])
		return out
	}
	for i := 0; i < k; i++ {
		idx := int(math.Round(float64(i) * float64(n-1) / float64(k-1)))
		if idx < 0 {
			idx = 0
		} else if idx >= n {
			idx = n - 1
		}
		out = append(out, in[idx])
	}
	return out
}

// flatRecord is a projection used when load_type is specified.
type flatRecord struct {
	Client         string           `json:"client"`
	Time           models.LocalTime `json:"time"`
	Cpu            *float32         `json:"cpu,omitempty"`
	Gpu            *float32         `json:"gpu,omitempty"`
	Ram            *int64           `json:"ram,omitempty"`
	RamTotal       *int64           `json:"ram_total,omitempty"`
	Swap           *int64           `json:"swap,omitempty"`
	SwapTotal      *int64           `json:"swap_total,omitempty"`
	Load           *float32         `json:"load,omitempty"`
	Temp           *float32         `json:"temp,omitempty"`
	TempStatus     string           `json:"temp_status,omitempty"`
	Disk           *int64           `json:"disk,omitempty"`
	DiskTotal      *int64           `json:"disk_total,omitempty"`
	NetIn          *int64           `json:"net_in,omitempty"`
	NetOut         *int64           `json:"net_out,omitempty"`
	NetTotalUp     *int64           `json:"net_total_up,omitempty"`
	NetTotalDown   *int64           `json:"net_total_down,omitempty"`
	Process        *int             `json:"process,omitempty"`
	Connections    *int             `json:"connections,omitempty"`
	ConnectionsUdp *int             `json:"connections_udp,omitempty"`
	Uptime         *int64           `json:"uptime,omitempty"`
}

func filterRecordsByLoadType(recs []models.Record, loadType string) []flatRecord {
	out := make([]flatRecord, 0, len(recs))
	for _, r := range recs {
		fr := flatRecord{Client: r.Client, Time: r.Time}
		// always include uptime when present
		//if r.Uptime != 0 {
		//	v := r.Uptime
		//	fr.Uptime = &v
		//}
		switch loadType {
		case "cpu":
			v := r.Cpu
			fr.Cpu = &v
		case "gpu":
			v := r.Gpu
			fr.Gpu = &v
		case "ram":
			v := r.Ram
			fr.Ram = &v
			vt := r.RamTotal
			fr.RamTotal = &vt
		case "swap":
			v := r.Swap
			fr.Swap = &v
			vt := r.SwapTotal
			fr.SwapTotal = &vt
		case "load":
			v := r.Load
			fr.Load = &v
		case "temp":
			// Only emit a point when the sample is a real reading. Missing /
			// unsupported / error rows are omitted entirely so charts and
			// aggregators never treat them as 0°C. ok points carry
			// temp_status:"ok" alongside temp (design §6). review-2026-09-23 T3A
			if r.TempStatus == "ok" {
				v := r.Temp
				fr.Temp = &v
				fr.TempStatus = "ok"
			}
		case "disk":
			v := r.Disk
			fr.Disk = &v
			vt := r.DiskTotal
			fr.DiskTotal = &vt
		case "network":
			vi := r.NetIn
			vo := r.NetOut
			vtu := r.NetTotalUp
			vtd := r.NetTotalDown
			fr.NetIn = &vi
			fr.NetOut = &vo
			fr.NetTotalUp = &vtu
			fr.NetTotalDown = &vtd
		case "process":
			v := r.Process
			fr.Process = &v
		case "connections":
			v := r.Connections
			fr.Connections = &v
			vu := r.ConnectionsUdp
			fr.ConnectionsUdp = &vu
		default:
			// unknown type: fallback to all fields as a full record would be returned elsewhere
			v := r.Cpu
			fr.Cpu = &v
		}
		out = append(out, fr)
	}
	return out
}
