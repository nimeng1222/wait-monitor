package public

import (
	"context"
	"errors"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/wait/wait/api"
	"github.com/wait/wait/database/models"
	records "github.com/wait/wait/database/records"
	"github.com/wait/wait/database/tasks"
)

const (
	// review-2026-12-10 M-M6: align anonymous guest history window to 24h while
	// preserving 168h (7 days) for administrators, and bound concurrent queries/rows.
	maxHoursPublic            = 24  // guest max window (hours)
	maxHoursAdmin             = 168 // admin max window (7 days)
	maxPublicLoadRows         = 10000
	publicHistoryMaxConc      = 4
	maxPingBatchHours         = 24
	maxPingBatchClients       = 50
)

var (
	// Test seams (nil in production -> uses context-aware bounded DB queries).
	getRecordsByClientAndTime    func(uuid string, start, end time.Time) ([]models.Record, error)
	getGPURecordsByClientAndTime func(uuid string, start, end time.Time) ([]models.GPURecord, error)

	publicHistoryQuerySlots = make(chan struct{}, publicHistoryMaxConc)
)

func maxRecordHoursForRequest(c *gin.Context) int {
	if api.GetRole(c) == api.RoleAdmin {
		return maxHoursAdmin
	}
	return maxHoursPublic
}

func tryAcquirePublicHistorySlot(ctx context.Context) bool {
	if ctx != nil && ctx.Err() != nil {
		return false
	}
	select {
	case publicHistoryQuerySlots <- struct{}{}:
		return true
	default:
		return false
	}
}

func releasePublicHistorySlot() {
	<-publicHistoryQuerySlots
}

func GetRecordsByUUID(c *gin.Context) {
	uuid := c.Query("uuid")
	loadType := c.Query("load_type")

	if uuid == "" {
		api.RespondError(c, 400, "UUID is required")
		return
	}

	hiddenMap, err := loadHiddenClientMapForRequest(c)
	if err != nil {
		api.RespondErrorInternal(c, 500, "Failed to retrieve hidden client information", err)
		return
	}
	if hiddenMap[uuid] {
		api.RespondError(c, 400, "UUID is required") // 防止未登录用户获取隐藏客户端数据
		return
	}

	hours := c.Query("hours")
	if hours == "" {
		hours = "4"
	}

	hoursInt, err := strconv.Atoi(hours)
	if err != nil {
		api.RespondError(c, 400, "Invalid hours parameter")
		return
	}
	if hoursInt <= 0 {
		hoursInt = 4
	}
	maxHours := maxRecordHoursForRequest(c)
	if hoursInt > maxHours {
		hoursInt = maxHours
	}

	// 验证 load_type 参数
	validLoadTypes := map[string]bool{
		"cpu": true, "ram": true, "swap": true,
		"load": true, "temp": true, "disk": true, "network": true,
		"process": true, "connections": true, "gpu": true, "all": true, "": true,
	}

	if !validLoadTypes[loadType] {
		api.RespondError(c, 400, "Invalid load_type parameter")
		return
	}

	if !tryAcquirePublicHistorySlot(c.Request.Context()) {
		api.RespondError(c, http.StatusTooManyRequests, "Too many concurrent history queries")
		return
	}
	defer releasePublicHistorySlot()

	endTime := time.Now()
	startTime := endTime.Add(-time.Duration(hoursInt) * time.Hour)
	var clientRecords []models.Record
	if getRecordsByClientAndTime != nil {
		clientRecords, err = getRecordsByClientAndTime(uuid, startTime, endTime)
	} else {
		clientRecords, err = records.GetRecordsByClientAndTimeWithContext(c.Request.Context(), uuid, startTime, endTime, maxPublicLoadRows)
	}
	if err != nil {
		api.RespondErrorInternal(c, 500, "Failed to fetch records", err)
		return
	}

	// 准备基本响应
	response := gin.H{
		"records": clientRecords,
		"count":   len(clientRecords),
	}

	// 如果有load_type过滤，应用过滤
	if loadType != "" && loadType != "all" {
		filteredRecords := filterRecordsByLoadType(clientRecords, loadType)
		response = gin.H{
			"records":   filteredRecords,
			"count":     len(filteredRecords),
			"load_type": loadType,
		}
	}

	// 自动检测是否有GPU数据并附加到响应中
	if loadType == "" || loadType == "all" || loadType == "gpu" {
		var gpuRecords []models.GPURecord
		if getGPURecordsByClientAndTime != nil {
			gpuRecords, err = getGPURecordsByClientAndTime(uuid, startTime, endTime)
		} else {
			gpuRecords, err = records.GetGPURecordsByClientAndTimeWithContext(c.Request.Context(), uuid, startTime, endTime, maxPublicLoadRows)
		}
		if err == nil && len(gpuRecords) > 0 {
			// 新 Agent 按稳定 ID 分组；旧 Agent 没有 ID 时兼容索引。
			gpuDevices := make(map[string]interface{})

			for _, record := range gpuRecords {
				deviceKey := record.DeviceID
				if deviceKey == "" {
					deviceKey = strconv.Itoa(record.DeviceIndex)
				}

				// 如果设备还没有初始化，创建设备信息
				if gpuDevices[deviceKey] == nil {
					gpuDevices[deviceKey] = gin.H{
						"device_id":    record.DeviceID,
						"device_index": record.DeviceIndex,
						"device_name":  record.DeviceName,
						"records":      []models.GPURecord{},
					}
				}

				// 添加记录到设备
				device := gpuDevices[deviceKey].(gin.H)
				records := device["records"].([]models.GPURecord)
				device["records"] = append(records, record)
				gpuDevices[deviceKey] = device
			}

			// 添加优化后的GPU数据结构到响应
			response["gpu_devices"] = gpuDevices
			response["has_gpu_data"] = true
		} else {
			response["has_gpu_data"] = false
		}
	}

	api.RespondSuccess(c, response)
}

// filterRecordsByLoadType 根据 load_type 过滤记录，只返回相关字段
func filterRecordsByLoadType(records []models.Record, loadType string) []gin.H {
	filteredRecords := make([]gin.H, 0, len(records))

	for _, r := range records {
		record := gin.H{
			"client": r.Client,
			"time":   r.Time,
		}

		switch loadType {
		case "cpu":
			record["cpu"] = r.Cpu
		case "gpu":
			record["gpu"] = r.Gpu
		case "ram":
			record["ram"] = r.Ram
			record["ram_total"] = r.RamTotal
			if r.RamTotal > 0 {
				record["ram_percent"] = float32(r.Ram) / float32(r.RamTotal) * 100
			}
		case "swap":
			record["swap"] = r.Swap
			record["swap_total"] = r.SwapTotal
			if r.SwapTotal > 0 {
				record["swap_percent"] = float32(r.Swap) / float32(r.SwapTotal) * 100
			}
		case "load":
			record["load"] = r.Load
		case "temp":
			// Only surface real readings; omit missing/unsupported samples so
			// consumers never chart them as 0°C. review-2026-09-23 T3A
			if r.TempStatus == "ok" {
				record["temp"] = r.Temp
			}
			record["temp_status"] = r.TempStatus
		case "disk":
			record["disk"] = r.Disk
			record["disk_total"] = r.DiskTotal
			if r.DiskTotal > 0 {
				record["disk_percent"] = float32(r.Disk) / float32(r.DiskTotal) * 100
			}
		case "network":
			record["net_in"] = r.NetIn
			record["net_out"] = r.NetOut
			record["net_total_up"] = r.NetTotalUp
			record["net_total_down"] = r.NetTotalDown
		case "process":
			record["process"] = r.Process
		case "connections":
			record["connections"] = r.Connections
			record["connections_udp"] = r.ConnectionsUdp
			record["connections_tcp"] = r.Connections - r.ConnectionsUdp
		}

		filteredRecords = append(filteredRecords, record)
	}

	return filteredRecords
}

type pingTaskAggregate struct {
	LossRate   float64
	MinLatency int
	MaxLatency int
	AvgLatency int
	TotalCount int
}

type pingBatchRecord struct {
	TaskID uint   `json:"task_id"`
	Time   string `json:"time"`
	Value  int    `json:"value"`
}

type pingBatchTask struct {
	ID       uint    `json:"id"`
	Name     string  `json:"name"`
	Interval int     `json:"interval"`
	Loss     float64 `json:"loss"`
	Min      int     `json:"min"`
	Max      int     `json:"max"`
	Avg      int     `json:"avg"`
	Total    int     `json:"total"`
}

type pingBatchNode struct {
	Records []pingBatchRecord `json:"records"`
	Tasks   []pingBatchTask   `json:"tasks"`
}

func emptyPingBatchNode() pingBatchNode {
	return pingBatchNode{
		Records: []pingBatchRecord{},
		Tasks:   []pingBatchTask{},
	}
}

func parsePingBatchUUIDs(raw string) ([]string, string) {
	if raw == "" {
		return nil, "UUIDs are required"
	}

	seen := make(map[string]struct{})
	uuids := make([]string, 0, maxPingBatchClients)
	for _, value := range strings.Split(raw, ",") {
		uuid := strings.TrimSpace(value)
		if uuid == "" {
			continue
		}
		if len(uuid) > 64 {
			return nil, "Invalid UUID parameter"
		}
		if _, exists := seen[uuid]; exists {
			continue
		}
		if len(uuids) >= maxPingBatchClients {
			return nil, "Too many UUIDs"
		}
		seen[uuid] = struct{}{}
		uuids = append(uuids, uuid)
	}
	if len(uuids) == 0 {
		return nil, "UUIDs are required"
	}
	return uuids, ""
}

// review-2026-09-20 performance/R12: aggregate once without copying full DB models.
type pingAccumulator struct {
	total, lost, valid, sum, min, max int
}

func (a *pingAccumulator) add(value int) {
	a.total++
	if value < 0 {
		a.lost++
		return
	}
	a.valid++
	a.sum += value
	if a.valid == 1 || value < a.min {
		a.min = value
	}
	if value > a.max {
		a.max = value
	}
}
func (a *pingAccumulator) summary() pingTaskAggregate {
	result := pingTaskAggregate{TotalCount: a.total, MinLatency: a.min, MaxLatency: a.max}
	if a.total > 0 {
		result.LossRate = float64(a.lost) / float64(a.total) * 100
	}
	if a.valid > 0 {
		result.AvgLatency = a.sum / a.valid
	}
	return result
}
func buildPingBatchNode(uuid string, records []models.PingRecord, pingTasks []models.PingTask) pingBatchNode {
	return buildPingBatchNodes([]string{uuid}, records, pingTasks)[uuid]
}
func buildPingBatchNodes(uuids []string, records []models.PingRecord, pingTasks []models.PingTask) map[string]pingBatchNode {
	nodes := make(map[string]pingBatchNode, len(uuids))
	aggregates := make(map[string]map[uint]*pingAccumulator, len(uuids))
	for _, uuid := range uuids {
		nodes[uuid] = emptyPingBatchNode()
		aggregates[uuid] = make(map[uint]*pingAccumulator)
	}
	for i := range records {
		record := &records[i]
		node, ok := nodes[record.Client]
		if !ok {
			continue
		}
		node.Records = append(node.Records, pingBatchRecord{TaskID: record.TaskId, Time: record.Time.ToTime().Format(time.RFC3339), Value: record.Value})
		nodes[record.Client] = node
		accumulator := aggregates[record.Client][record.TaskId]
		if accumulator == nil {
			accumulator = &pingAccumulator{}
			aggregates[record.Client][record.TaskId] = accumulator
		}
		accumulator.add(record.Value)
	}
	for _, task := range pingTasks {
		seen := make(map[string]bool)
		for _, uuid := range task.Clients {
			node, ok := nodes[uuid]
			if !ok || seen[uuid] {
				continue
			}
			seen[uuid] = true
			accumulator := aggregates[uuid][task.Id]
			aggregate := pingTaskAggregate{}
			if accumulator != nil {
				aggregate = accumulator.summary()
			}
			node.Tasks = append(node.Tasks, pingBatchTask{ID: task.Id, Name: task.Name, Interval: task.Interval, Loss: aggregate.LossRate, Min: aggregate.MinLatency, Max: aggregate.MaxLatency, Avg: aggregate.AvgLatency, Total: aggregate.TotalCount})
			nodes[uuid] = node
		}
	}
	return nodes
}
func summarizePingTaskRecords(records []models.PingRecord, taskID uint, uuid string, hiddenMap map[string]bool) pingTaskAggregate {
	accumulator := pingAccumulator{}
	for i := range records {
		r := &records[i]
		if r.TaskId != taskID || (uuid != "" && r.Client != uuid) || hiddenMap[r.Client] {
			continue
		}
		accumulator.add(r.Value)
	}
	return accumulator.summary()
}

// GetPingRecordsBatch serves the latency cards through one bounded query. It
// intentionally stays outside api.Auth.go publicPaths, matching the existing
// single-node records endpoint in private-site mode. review-2026-08-08
func GetPingRecordsBatch(c *gin.Context) {
	uuids, validationMessage := parsePingBatchUUIDs(c.Query("uuids"))
	if validationMessage != "" {
		api.RespondError(c, 400, validationMessage)
		return
	}

	hoursInt := 1
	if rawHours := c.Query("hours"); rawHours != "" {
		parsed, err := strconv.Atoi(rawHours)
		if err != nil {
			api.RespondError(c, 400, "Invalid hours parameter")
			return
		}
		hoursInt = parsed
	}
	if hoursInt <= 0 {
		hoursInt = 1
	}
	if hoursInt > maxPingBatchHours {
		hoursInt = maxPingBatchHours
	}

	hiddenMap, err := loadHiddenClientMapForRequest(c)
	if err != nil {
		api.RespondErrorInternal(c, 500, "Failed to retrieve hidden client information", err)
		return
	}

	visibleUUIDs := make([]string, 0, len(uuids))
	nodes := make(map[string]pingBatchNode, len(uuids))
	for _, uuid := range uuids {
		nodes[uuid] = emptyPingBatchNode()
		if !hiddenMap[uuid] {
			visibleUUIDs = append(visibleUUIDs, uuid)
		}
	}
	if len(visibleUUIDs) == 0 {
		api.RespondSuccess(c, gin.H{"nodes": nodes})
		return
	}

	endTime := time.Now()
	records, err := tasks.PublicPingRecords(
		c.Request.Context(), visibleUUIDs, -1,
		endTime.Add(-time.Duration(hoursInt)*time.Hour),
		endTime,
	)
	if errors.Is(err, tasks.ErrPingHistoryTooLarge) {
		api.RespondError(c, 422, err.Error())
		return
	}
	if err != nil {
		api.RespondErrorInternal(c, 500, "Failed to fetch ping records", err)
		return
	}
	pingTasks, err := tasks.GetAllPingTasks()
	if err != nil {
		api.RespondErrorInternal(c, 500, "Failed to fetch ping tasks", err)
		return
	}

	for uuid, node := range buildPingBatchNodes(visibleUUIDs, records, pingTasks) {
		nodes[uuid] = node
	}
	api.RespondSuccess(c, gin.H{"nodes": nodes})
}

// GET query: uuid string, task_id int, hours int
// 支持三种查询模式：
// 1. 仅 uuid - 获取该客户端的所有 ping 任务记录
// 2. 仅 task_id - 获取该任务的所有客户端记录
// 3. uuid + task_id - 获取特定客户端在特定任务的记录
func GetPingRecords(c *gin.Context) {
	uuid := c.Query("uuid")
	taskIdStr := c.Query("task_id")

	// 必须提供 uuid 或 task_id 其中至少一个
	if uuid == "" && taskIdStr == "" {
		api.RespondError(c, 400, "UUID or task_id is required")
		return
	}

	type RecordsResp struct {
		TaskId uint   `json:"task_id,omitempty"`
		Time   string `json:"time"`
		Value  int    `json:"value"`
		Client string `json:"client,omitempty"`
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
		Tasks     []gin.H           `json:"tasks,omitempty"`
	}
	var records []models.PingRecord
	response := &Resp{
		Count:   0,
		Records: []RecordsResp{},
	}

	hiddenMap, err := loadHiddenClientMapForRequest(c)
	if err != nil {
		api.RespondErrorInternal(c, 500, "Failed to retrieve hidden client information", err)
		return
	}
	if uuid != "" && hiddenMap[uuid] {
		api.RespondSuccess(c, response) // 对于尝试获取隐藏 uuid 一键哈气
		return
	}

	hours := c.Query("hours")

	if hours == "" {
		hours = "4"
	}

	hoursInt, err := strconv.Atoi(hours)
	if err != nil {
		hoursInt = 4
	}
	if hoursInt <= 0 {
		hoursInt = 4
	}
	maxHours := maxRecordHoursForRequest(c)
	if hoursInt > maxHours {
		hoursInt = maxHours
	}

	endTime := time.Now()
	startTime := endTime.Add(-time.Duration(hoursInt) * time.Hour)

	// 解析 task_id，支持同时传入 uuid 和 task_id
	taskId := -1
	if taskIdStr != "" {
		taskId, err = strconv.Atoi(taskIdStr)
		if err != nil || taskId <= 0 {
			api.RespondError(c, 400, "Invalid task_id parameter")
			return
		}
	}

	// 查询记录，现在支持 uuid + task_id 组合查询
	var queryUUIDs []string
	if uuid != "" {
		queryUUIDs = []string{uuid}
	}
	records, err = tasks.PublicPingRecords(c.Request.Context(), queryUUIDs, taskId, startTime, endTime)
	if errors.Is(err, tasks.ErrPingHistoryTooLarge) {
		api.RespondError(c, 422, err.Error())
		return
	}
	if err != nil {
		api.RespondErrorInternal(c, 500, "Failed to fetch ping records", err)
		return
	}

	// 用于统计每个客户端的信息（按 task_id 查询时使用）
	clientStats := make(map[string]struct {
		total int
		loss  int
		min   int
		max   int
	})
	// review-2026-12-10: accumulate per-task stats in a single pass over records
	// instead of O(T * R) rescanning per ping task.
	taskAccumulators := make(map[uint]*pingAccumulator)

	for _, r := range records {
		if hiddenMap[r.Client] {
			continue // 跳过隐藏的节点
		}
		if uuid == "" || r.Client == uuid {
			acc := taskAccumulators[r.TaskId]
			if acc == nil {
				acc = &pingAccumulator{}
				taskAccumulators[r.TaskId] = acc
			}
			acc.add(r.Value)
		}
		toTime := r.Time.ToTime()
		rec := RecordsResp{
			Time:  toTime.Format(time.RFC3339),
			Value: r.Value,
		}
		rec.Client = r.Client
		stats := clientStats[r.Client]
		stats.total++

		if r.Value < 0 {
			stats.loss++
		} else {
			if stats.total-stats.loss == 1 || r.Value < stats.min {
				stats.min = r.Value
			}
			if r.Value > stats.max {
				stats.max = r.Value
			}
		}
		clientStats[r.Client] = stats
		rec.TaskId = r.TaskId

		response.Records = append(response.Records, rec)
	}

	// 返回 BasicInfo - 按客户端分组的统计信息
	// 在以下情况下特别有用：
	// 1. 仅 task_id 查询 - 查看该任务下所有客户端的表现
	// 2. uuid + task_id 查询 - 查看特定客户端在特定任务的表现
	if len(clientStats) > 0 {
		response.BasicInfo = make([]ClientBasicInfo, 0, len(clientStats))
		for client, stats := range clientStats {
			if hiddenMap[client] {
				continue // 跳过隐藏的节点
			}
			loss := float64(0)
			if stats.total > 0 {
				loss = float64(stats.loss) / float64(stats.total) * 100
			}
			response.BasicInfo = append(response.BasicInfo, ClientBasicInfo{
				Client: client,
				Loss:   loss,
				Min:    stats.min,
				Max:    stats.max,
			})
		}

		// 如果同时指定了 uuid 和 task_id，BasicInfo 应该只有一条记录
		// 这种情况下可以在响应中标记查询模式
		if uuid != "" && taskId != -1 && len(response.BasicInfo) == 1 {
			// 这是精确查询模式
		}
	}

	// 优化后的任务信息返回逻辑
	// 1. uuid != "" - 返回该客户端参与的所有任务信息
	// 2. uuid != "" && taskId != -1 - 返回该客户端在指定任务的信息
	// 3. taskId != -1 && uuid == "" - 返回该任务的所有客户端统计（通过 BasicInfo）
	if uuid != "" || taskId != -1 {
		// 获取所有 pingTasks
		pingTasks, err := tasks.GetAllPingTasks()
		if err != nil {
			api.RespondErrorInternal(c, 500, "Failed to fetch ping tasks", err)
			return
		}

		tasksList := make([]gin.H, 0, len(pingTasks))
		for _, t := range pingTasks {
			// 如果指定了 taskId，只处理该任务
			if taskId != -1 {
				if t.Id != uint(taskId) {
					continue
				}
			}

			// 如果指定了 uuid，检查任务是否分配给该客户端
			if uuid != "" {
				found := slices.Contains(t.Clients, uuid)
				if !found {
					continue
				}
			}

			var aggregate pingTaskAggregate
			if acc := taskAccumulators[t.Id]; acc != nil {
				aggregate = acc.summary()
			}

			taskInfo := gin.H{
				"id":       t.Id,
				"name":     t.Name,
				"type":     t.Type,
				"interval": t.Interval,
				"loss":     aggregate.LossRate,
				"min":      aggregate.MinLatency,
				"max":      aggregate.MaxLatency,
				"avg":      aggregate.AvgLatency,
				"total":    aggregate.TotalCount,
			}

			// 如果是仅 task_id 查询，添加客户端列表信息
			if uuid == "" && taskId != -1 {
				taskInfo["clients"] = filterVisibleClientIDs(t.Clients, hiddenMap)
			}

			tasksList = append(tasksList, taskInfo)
		}
		response.Tasks = tasksList
	}

	response.Count = len(response.Records) // 计算最后结果保持计数一致
	api.RespondSuccess(c, response)
}
