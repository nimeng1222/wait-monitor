package notifier

import (
	"context"
	"fmt"
	"log"
	"math"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/wait/wait/database/clients"
	"github.com/wait/wait/database/dbcore"
	"github.com/wait/wait/database/models"
	messageevent "github.com/wait/wait/database/models/messageEvent"
	dmonitoring "github.com/wait/wait/database/monitoring"
	"github.com/wait/wait/utils/messageSender"
)

// allowedLoadMetrics enumerates the only metric names permitted for load rules.
// review-2026-12-10: replaces arbitrary reflect.FieldByName fallback.
var allowedLoadMetrics = map[string]struct{}{
	"cpu":             {},
	"ram":             {},
	"load":            {},
	"disk":            {},
	"net_in":          {},
	"net_out":         {},
	"swap":            {},
	"temp":            {},
	"process":         {},
	"connections":     {},
	"connections_udp": {},
}

// IsAllowedLoadMetric reports whether metric is in the explicit load alert allowlist.
// review-2026-12-10
func IsAllowedLoadMetric(metric string) bool {
	_, ok := allowedLoadMetrics[strings.ToLower(strings.TrimSpace(metric))]
	return ok
}

const maxConcurrentLoadExecutions = 16

// LoadNotificationService 管理定时器和任务
type LoadNotificationService struct {
	mu         sync.Mutex
	baseCtx    context.Context
	tickers    map[int]*time.Ticker
	tasks      map[int][]models.LoadNotification
	cancelFunc context.CancelFunc // 取消当前所有 Reload 启动的 goroutine（audit-H3：替换原 stopChan，避免泄漏与 close panic）
}

var LoadNotificationManager = &LoadNotificationService{
	tickers: make(map[int]*time.Ticker),
	tasks:   make(map[int][]models.LoadNotification),
}

var (
	loadGetClientsByUUIDs = clients.GetClientsByUUIDs
	// loadGetRecordsFn is a per-client test seam (nil in production -> uses batched query).
	loadGetRecordsFn      func(clientUUID string, start, end time.Time) ([]models.Record, error)
	loadGetRecordsBatchFn = getRecordsForClientsBatch
	loadRecordIncidentFn  = dmonitoring.RecordExternalIncident
	loadExecSlots         = make(chan struct{}, maxConcurrentLoadExecutions)
)

// SetBaseContext binds load scheduler reloads to the server shutdown context.
// review-2026-11-30
func (m *LoadNotificationService) SetBaseContext(ctx context.Context) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.baseCtx = ctx
}

// Stop cancels all active load notification timers and goroutines. review-2026-11-30
func (m *LoadNotificationService) Stop() {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, ticker := range m.tickers {
		ticker.Stop()
	}
	if m.cancelFunc != nil {
		m.cancelFunc()
		m.cancelFunc = nil
	}
	m.tickers = make(map[int]*time.Ticker)
	m.tasks = make(map[int][]models.LoadNotification)
}

// Reload 重载时间表
func (m *LoadNotificationService) Reload(loadNotifications []models.LoadNotification) error {
	m.mu.Lock()
	defer m.mu.Unlock()

	// 停止现有定时器并取消旧 goroutine（通过 cancelFunc），避免泄漏。
	for _, ticker := range m.tickers {
		ticker.Stop()
	}
	if m.cancelFunc != nil {
		m.cancelFunc()
		m.cancelFunc = nil
	}
	m.tickers = make(map[int]*time.Ticker)
	m.tasks = make(map[int][]models.LoadNotification)

	parent := m.baseCtx
	if parent == nil {
		parent = context.Background()
	}
	if parent.Err() != nil {
		return nil
	}

	// 按Interval分组任务
	taskGroups := make(map[int][]models.LoadNotification)
	for _, task := range loadNotifications {
		taskGroups[task.Interval] = append(taskGroups[task.Interval], task)
	}

	// 本轮所有 goroutine 共享同一个 ctx，下一次 Reload 或 Stop 或父 ctx 取消时退出。
	ctx, cancel := context.WithCancel(parent)
	m.cancelFunc = cancel

	// 为每个唯一的Interval创建定时器
	for interval, tasks := range taskGroups {
		// time.NewTicker 对 <=0 的间隔直接 panic，而 interval 来自数据库的
		// load_notifications.interval —— 历史数据或手工改库都可能留下 0/负数。
		// 这段代码跑在启动路径上，一条脏数据就能让整个进程起不来。
		// review-2026-07-26 P2
		if interval <= 0 {
			log.Printf("[notifier] skipping load notification group with non-positive interval %d (%d task(s)); "+
				"fix the interval column for these rows", interval, len(tasks))
			continue
		}
		ticker := time.NewTicker(time.Duration(interval) * time.Minute)
		m.tickers[interval] = ticker
		m.tasks[interval] = tasks

		go func(ticker *time.Ticker, tasks []models.LoadNotification) {
			for {
				select {
				case <-ctx.Done():
					return
				case <-ticker.C:
					for _, task := range tasks {
						select {
						case loadExecSlots <- struct{}{}:
							go func(t models.LoadNotification) {
								defer func() { <-loadExecSlots }()
								executeLoadNotificationTask(t)
							}(task)
						default:
							log.Printf("[notifier] load execution concurrency limit reached; skipping task %d", task.Id)
						}
					}
				}
			}
		}(ticker, tasks)
	}

	return nil
}

// executeLoadNotificationTask 执行单个LoadNotificationTask
func executeLoadNotificationTask(task models.LoadNotification) {
	now := time.Now()
	// Reload groups hold configuration snapshots. Refresh the persisted delivery
	// timestamp so cooldown remains effective after a successful send.
	var persisted struct {
		LastNotified models.LocalTime
	}
	if err := dbcore.GetDBInstance().Model(&models.LoadNotification{}).Select("last_notified").First(&persisted, task.Id).Error; err == nil {
		task.LastNotified = persisted.LastNotified
	} else {
		log.Printf("Failed to refresh load notification cooldown for task %d: %v", task.Id, err)
	}
	windowStart := now.Add(-time.Duration(task.Interval) * time.Minute)
	clientInfo := loadClientInfoMap(task.Clients)
	overloadClients := make([]string, 0)
	erroredClients := make(map[string]struct{})

	// review-2026-12-10: batch records query per load rule using client IN ? on read pool.
	// When unit tests override loadGetRecordsFn, honor the per-client seam cleanly.
	if perClientFn := loadGetRecordsFn; perClientFn != nil {
		for _, clientUUID := range task.Clients {
			recs, err := perClientFn(clientUUID, windowStart, now)
			if err != nil {
				erroredClients[clientUUID] = struct{}{}
				continue
			}
			if checkMetricThreshold(recs, task, clientInfo[clientUUID]) {
				overloadClients = append(overloadClients, clientUUID)
			}
		}
	} else {
		recordsByClient, err := loadGetRecordsBatchFn(task.Clients, windowStart, now)
		if err != nil {
			log.Printf("Failed to batch-load records for load task %d: %v", task.Id, err)
			for _, clientUUID := range task.Clients {
				erroredClients[clientUUID] = struct{}{}
			}
		} else {
			for _, clientUUID := range task.Clients {
				if checkMetricThreshold(recordsByClient[clientUUID], task, clientInfo[clientUUID]) {
					overloadClients = append(overloadClients, clientUUID)
				}
			}
		}
	}
	sendLoadNotification(overloadClients, erroredClients, task, clientInfo, !shouldSkipNotification(task))
}

// shouldSkipNotification 检查是否应该跳过通知（冷却期检查）
func shouldSkipNotification(task models.LoadNotification) bool {
	if task.LastNotified.ToTime().IsZero() {
		return false
	}

	// 计算冷却期（使用 interval 作为冷却期）
	cooldownPeriod := time.Duration(task.Interval) * time.Minute
	timeSinceLastNotified := time.Since(task.LastNotified.ToTime())

	return timeSinceLastNotified < cooldownPeriod
}

// getRecordsForClientsBatch fetches records for all clients in a load rule
// with O(1) batched `client IN ?` queries on the read-only SQLite pool.
// review-2026-12-10
func getRecordsForClientsBatch(clientUUIDs []string, start, end time.Time) (map[string][]models.Record, error) {
	result := make(map[string][]models.Record, len(clientUUIDs))
	if len(clientUUIDs) == 0 {
		return result, nil
	}
	seen := make(map[string]struct{}, len(clientUUIDs))
	unique := make([]string, 0, len(clientUUIDs))
	for _, id := range clientUUIDs {
		id = strings.TrimSpace(id)
		if id == "" {
			continue
		}
		if _, dup := seen[id]; dup {
			continue
		}
		seen[id] = struct{}{}
		unique = append(unique, id)
	}
	if len(unique) == 0 {
		return result, nil
	}

	db := dbcore.GetReadDB()
	startParam := models.FromTime(start)
	endParam := models.FromTime(end)
	fourHoursAgo := time.Now().Add(-4*time.Hour - time.Minute)

	const batchChunkSize = 500
	for i := 0; i < len(unique); i += batchChunkSize {
		endIdx := i + batchChunkSize
		if endIdx > len(unique) {
			endIdx = len(unique)
		}
		chunk := unique[i:endIdx]

		if end.After(fourHoursAgo) {
			recentStart := start
			if recentStart.Before(fourHoursAgo) {
				recentStart = fourHoursAgo
			}
			var recent []models.Record
			if err := db.Where("client IN ? AND time >= ? AND time <= ?", chunk, models.FromTime(recentStart), endParam).
				Order("time ASC").Find(&recent).Error; err != nil {
				return nil, err
			}
			for _, rec := range recent {
				result[rec.Client] = append(result[rec.Client], rec)
			}
		}

		if start.Before(fourHoursAgo) {
			var longTerm []models.Record
			if err := db.Table("records_long_term").
				Where("client IN ? AND time >= ? AND time <= ?", chunk, startParam, endParam).
				Order("time ASC").Find(&longTerm).Error; err != nil {
				return nil, err
			}
			for _, rec := range longTerm {
				result[rec.Client] = append(result[rec.Client], rec)
			}
		}
	}
	return result, nil
}

// checkMetricThreshold 检查指标是否达到阈值
func checkMetricThreshold(records []models.Record, task models.LoadNotification, client models.Client) bool {
	if len(records) == 0 {
		return false
	}
	if math.IsNaN(float64(task.Threshold)) || math.IsInf(float64(task.Threshold), 0) ||
		math.IsNaN(float64(task.Ratio)) || math.IsInf(float64(task.Ratio), 0) {
		return false
	}

	// 计算需要达标的最小记录数（只统计该指标有有效读数的记录；缺失温度不得
	// 被当成 0°C 参与判定，否则会伪造“未超标”或在低阈值下误报）。
	evaluable := make([]models.Record, 0, len(records))
	for _, record := range records {
		if metricSampleAvailable(record, task.Metric) {
			evaluable = append(evaluable, record)
		}
	}
	if len(evaluable) == 0 {
		// 窗口内没有任何有效样本（全缺失/不支持/失败）→ 不告警。
		return false
	}

	exceededCount := 0

	for _, record := range evaluable {
		metricValue := getMetricValue(record, task.Metric, client)
		if metricValue >= task.Threshold {
			exceededCount++
		}
	}

	// Compare proportions in the same float32 domain as Ratio: truncating a
	// required count admits too few samples, while float64+Ceil makes 4/5 fail
	// for the stored float32 value of 0.8. Require at least one exceeded sample
	// for legacy zero-ratio rows. review-2026-10-23 R07
	return exceededCount > 0 && float32(exceededCount)/float32(len(evaluable)) >= task.Ratio
}

// metricSampleAvailable reports whether a record carries a usable value for
// the alert metric. Host temperature is only available when temp_status == ok
// (a valid 0°C sample is available; missing/unsupported/error is not).
func metricSampleAvailable(record models.Record, metric string) bool {
	if metric == "temp" {
		return record.TempStatus == "ok"
	}
	return true
}

// getMetricValue 根据指标名称获取记录中的对应值（显式白名单，移除任意 reflect.FieldByName）。
// review-2026-12-10
func getMetricValue(record models.Record, metric string, client models.Client) float32 {
	switch strings.ToLower(strings.TrimSpace(metric)) {
	case "cpu":
		return record.Cpu
	case "gpu":
		return record.Gpu
	case "net_in", "netin":
		return bytesPerSecondToMbps(record.NetIn)
	case "net_out", "netout":
		return bytesPerSecondToMbps(record.NetOut)
	case "ram":
		if client.MemTotal > 0 {
			return float32(record.Ram) / float32(client.MemTotal) * 100
		}
		return 0
	case "swap":
		if client.SwapTotal > 0 {
			return float32(record.Swap) / float32(client.SwapTotal) * 100
		}
		return 0
	case "load":
		return record.Load
	case "temp":
		return record.Temp
	case "disk":
		if client.DiskTotal > 0 {
			return float32(record.Disk) / float32(client.DiskTotal) * 100
		}
		return 0
	case "process":
		return float32(record.Process)
	case "connections":
		return float32(record.Connections)
	case "connections_udp":
		return float32(record.ConnectionsUdp)
	default:
		return 0
	}
}

func bytesPerSecondToMbps(bytesPerSecond int64) float32 {
	if bytesPerSecond <= 0 {
		return 0
	}

	// 采用十进制 Mbps：1 Mbps = 1,000,000 bit/s
	return float32(float64(bytesPerSecond) * 8 / 1_000_000)
}

func loadClientInfoMap(clientUUIDs []string) map[string]models.Client {
	clientList, err := loadGetClientsByUUIDs(clientUUIDs)
	if err != nil {
		log.Printf("Failed to preload client info for load notifications: %v", err)
		return map[string]models.Client{}
	}
	clientMap := make(map[string]models.Client, len(clientList))
	for _, client := range clientList {
		clientMap[client.UUID] = client
	}
	return clientMap
}

// sendLoadNotification 发送负载通知
func sendLoadNotification(clientUUIDs []string, erroredClients map[string]struct{}, task models.LoadNotification, clientInfo map[string]models.Client, notificationAllowed bool) {
	ex_clients := []models.Client{}
	incidentIDs := make([]uint, 0, len(clientUUIDs))
	overloaded := make(map[string]struct{}, len(clientUUIDs))
	for _, clientUUID := range clientUUIDs {
		overloaded[clientUUID] = struct{}{}
	}
	for _, clientUUID := range task.Clients {
		if _, failed := erroredClients[clientUUID]; failed {
			continue
		}
		client, ok := clientInfo[clientUUID]
		if !ok {
			continue
		}
		_, active := overloaded[clientUUID]
		fingerprint := fmt.Sprintf("load:%d:%s", task.Id, clientUUID)
		message := task.Name
		transition, err := loadRecordIncidentFn(fingerprint, "load", fmt.Sprintf("%d", task.Id), clientUUID,
			task.Name+" on "+client.Name, message, "warning", active, time.Now())
		if err != nil {
			log.Printf("Failed to update load incident %s: %v", fingerprint, err)
			continue
		}
		if active && notificationAllowed && !transition.Suppressed {
			ex_clients = append(ex_clients, client)
			incidentIDs = append(incidentIDs, transition.IncidentID)
		}
	}
	if len(ex_clients) == 0 {
		return
	}
	go func() {
		// RuleID = load 任务 id：具体规则可以覆盖来源默认渠道链。
		// R5: 只有真实送达才记录通知计数与冷却。
		status, err := messageSender.SendEventDetailed(models.EventMessage{
			Event:      messageevent.Alert,
			Clients:    ex_clients,
			Time:       time.Now(),
			Emoji:      "⚠️",
			Message:    task.Name,
			RuleID:     strconv.FormatUint(uint64(task.Id), 10),
			IncidentID: firstIncidentID(incidentIDs),
			DedupeKey:  fmt.Sprintf("load:%d", task.Id),
		})
		if err != nil {
			log.Printf("Failed to send load notification %d: %v", task.Id, err)
			return
		}
		if status != messageSender.DeliveryDelivered {
			return
		}
		for _, incidentID := range incidentIDs {
			if err := dmonitoring.RecordIncidentNotification(incidentID, task.Name, time.Now()); err != nil {
				log.Printf("Failed to record load incident notification %d: %v", incidentID, err)
			}
		}
		updateLastNotified(task.Id, time.Now())
	}()
}

// updateLastNotified 更新最后通知时间
func updateLastNotified(taskId uint, notifyTime time.Time) {
	db := dbcore.GetDBInstance()
	// review-2026-11-30 P1-8: bind LocalTime instead of raw time.Time.
	if err := db.Model(&models.LoadNotification{}).Where("id = ?", taskId).Update("last_notified", models.FromTime(notifyTime)).Error; err != nil {
		log.Printf("Failed to update last_notified for task %d: %v", taskId, err)
	}
}

// firstIncidentID picks the incident to attach to a multi-client alert so the
// escalation chain has an incident to age against. Zero when none is available.
func firstIncidentID(ids []uint) uint {
	if len(ids) == 0 {
		return 0
	}
	return ids[0]
}

// ReloadLoadNotificationSchedule 加载或重载时间表
func ReloadLoadNotificationSchedule(loadNotifications []models.LoadNotification) error {
	return LoadNotificationManager.Reload(loadNotifications)
}

// SetLoadNotificationContext binds load notification reloads to the shutdown context.
// review-2026-11-30
func SetLoadNotificationContext(ctx context.Context) {
	LoadNotificationManager.SetBaseContext(ctx)
}

// StopLoadNotificationSchedule stops all running load notification goroutines.
// review-2026-11-30
func StopLoadNotificationSchedule() {
	LoadNotificationManager.Stop()
}
