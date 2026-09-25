package utils

import (
	"sort"
	"strings"
	"time"

	"github.com/wait/wait/common"
	"github.com/wait/wait/database/models"
)

// AverageReport 根据 topPercentage 参数计算报告的平均值。
// 如果 topPercentage 为 0，则计算所有记录的平均值。
// 如果 topPercentage 大于 0 且小于等于 1，则计算从大到小排序后的前 topPercentage 记录的平均值。
func AverageReport(uuid string, time time.Time, records []common.Report, topPercentage float64) models.Record {
	count := len(records)
	if count == 0 {
		return models.Record{}
	}

	recordsToAverageCount := count
	if topPercentage > 0 && topPercentage <= 1 {
		recordsToAverageCount = int(float64(count) * topPercentage)
		if recordsToAverageCount == 0 && count > 0 {
			recordsToAverageCount = 1
		}
	}

	var sumCPU, sumLOAD, sumGPU float32
	var sumRAM, sumRAMTotal, sumSWAP, sumSWAPTotal, sumDISK, sumDISKTotal, sumNETIn, sumNETOut, sumNETTotalUp, sumNETTotalDown int64
	var sumPROCESS, sumConnections, sumConnectionsUDP int

	if topPercentage > 0 && topPercentage <= 1 {
		// top-k optimization: extract the field to []float64 or []int64, sort that,
		// sum top-k. This avoids cloning []common.Report (large struct) per field.
		sumCPU = float32(topkFloat32Sum(extractFloat32Field(records, func(r common.Report) float32 { return float32(r.CPU.Usage) }), recordsToAverageCount))
		sumLOAD = float32(topkFloat32Sum(extractFloat32Field(records, func(r common.Report) float32 { return float32(r.Load.Load1) }), recordsToAverageCount))
		sumGPU = float32(topkFloat32Sum(extractFloat32Field(records, func(r common.Report) float32 {
			if r.GPU != nil {
				return float32(r.GPU.AverageUsage)
			}
			return 0
		}), recordsToAverageCount))

		sumRAM = topkInt64Sum(extractInt64Field(records, func(r common.Report) int64 { return r.Ram.Used }), recordsToAverageCount)
		sumSWAP = topkInt64Sum(extractInt64Field(records, func(r common.Report) int64 { return r.Swap.Used }), recordsToAverageCount)
		sumDISK = topkInt64Sum(extractInt64Field(records, func(r common.Report) int64 { return r.Disk.Used }), recordsToAverageCount)
		sumNETIn = topkInt64Sum(extractInt64Field(records, func(r common.Report) int64 { return r.Network.Down }), recordsToAverageCount)
		sumNETOut = topkInt64Sum(extractInt64Field(records, func(r common.Report) int64 { return r.Network.Up }), recordsToAverageCount)
		sumNETTotalUp = topkInt64Sum(extractInt64Field(records, func(r common.Report) int64 { return r.Network.TotalUp }), recordsToAverageCount)
		sumNETTotalDown = topkInt64Sum(extractInt64Field(records, func(r common.Report) int64 { return r.Network.TotalDown }), recordsToAverageCount)

		sumPROCESS = int(topkInt64Sum(extractInt64Field(records, func(r common.Report) int64 { return int64(r.Process) }), recordsToAverageCount))
		sumConnections = int(topkInt64Sum(extractInt64Field(records, func(r common.Report) int64 { return int64(r.Connections.TCP) }), recordsToAverageCount))
		sumConnectionsUDP = int(topkInt64Sum(extractInt64Field(records, func(r common.Report) int64 { return int64(r.Connections.UDP) }), recordsToAverageCount))

	} else {
		for _, r := range records {
			sumCPU += float32(r.CPU.Usage)
			sumLOAD += float32(r.Load.Load1)
			if r.GPU != nil {
				sumGPU += float32(r.GPU.AverageUsage)
			}
			sumRAM += r.Ram.Used
			sumRAMTotal += r.Ram.Total
			sumSWAP += r.Swap.Used
			sumSWAPTotal += r.Swap.Total
			sumDISK += r.Disk.Used
			sumDISKTotal += r.Disk.Total
			sumNETIn += r.Network.Down
			sumNETOut += r.Network.Up
			sumNETTotalUp += r.Network.TotalUp
			sumNETTotalDown += r.Network.TotalDown
			sumPROCESS += r.Process
			sumConnections += r.Connections.TCP
			sumConnectionsUDP += r.Connections.UDP
		}
	}

	// Host temperature is averaged only over samples that actually contain a
	// valid reading. Missing/unsupported/error samples never contribute 0°C.
	tempValue, tempStatus := aggregateHostTemp(records, recordsToAverageCount, topPercentage)

	newRecord := models.Record{
		Client:         uuid,
		Time:           models.FromTime(time),
		Cpu:            sumCPU / float32(recordsToAverageCount),
		Gpu:            sumGPU / float32(recordsToAverageCount),
		Ram:            sumRAM / int64(recordsToAverageCount),
		RamTotal:       records[0].Ram.Total,
		Swap:           sumSWAP / int64(recordsToAverageCount),
		SwapTotal:      records[0].Swap.Total,
		Load:           sumLOAD / float32(recordsToAverageCount),
		Temp:           tempValue,
		TempStatus:     tempStatus,
		Disk:           sumDISK / int64(recordsToAverageCount),
		DiskTotal:      records[0].Disk.Total,
		NetIn:          sumNETIn / int64(recordsToAverageCount),
		NetOut:         sumNETOut / int64(recordsToAverageCount),
		NetTotalUp:     sumNETTotalUp / int64(recordsToAverageCount),
		NetTotalDown:   sumNETTotalDown / int64(recordsToAverageCount),
		Process:        sumPROCESS / recordsToAverageCount,
		Connections:    sumConnections / recordsToAverageCount,
		ConnectionsUdp: sumConnectionsUDP / recordsToAverageCount,
	}
	return newRecord
}

// aggregateHostTemp averages valid host-temperature samples. Returns
// (0, "missing") when no sample in the window is a real reading so callers can
// tell "no data" apart from a legitimate 0°C.
func aggregateHostTemp(records []common.Report, avgCount int, topPercentage float64) (float32, string) {
	vals := make([]float64, 0, len(records))
	for _, r := range records {
		if c, ok := r.HostTemp.ValidHostTempCelsius(); ok {
			vals = append(vals, c)
		}
	}
	if len(vals) == 0 {
		// Propagate the first non-ok status when every sample is explicitly
		// unsupported/unavailable/error; otherwise report missing.
		for _, r := range records {
			if r.HostTemp != nil {
				return 0, common.HostTempStatusOrMissing(r.HostTemp)
			}
		}
		return 0, common.HostTempStatusMissing
	}
	use := len(vals)
	if topPercentage > 0 && topPercentage <= 1 {
		use = int(float64(len(vals)) * topPercentage)
		if use == 0 {
			use = 1
		}
	}
	// Mirror the hot-metric top-k average (hottest samples).
	sort.Slice(vals, func(i, j int) bool { return vals[i] > vals[j] })
	if use > len(vals) {
		use = len(vals)
	}
	var sum float64
	for i := 0; i < use; i++ {
		sum += vals[i]
	}
	_ = avgCount
	return float32(sum / float64(use)), common.HostTempStatusOK
}

// extractFloat32Field extracts a float32 field from records into a new []float32 slice.
func extractFloat32Field(records []common.Report, getter func(common.Report) float32) []float32 {
	vals := make([]float32, len(records))
	for i, r := range records {
		vals[i] = getter(r)
	}
	return vals
}

// extractInt64Field extracts an int64 field from records into a new []int64 slice.
func extractInt64Field(records []common.Report, getter func(common.Report) int64) []int64 {
	vals := make([]int64, len(records))
	for i, r := range records {
		vals[i] = getter(r)
	}
	return vals
}

// topkFloat32Sum sorts vals in descending order and sums the top k elements.
func topkFloat32Sum(vals []float32, k int) float32 {
	if k >= len(vals) {
		k = len(vals)
	}
	sort.Slice(vals, func(i, j int) bool { return vals[i] > vals[j] })
	var sum float32
	for i := 0; i < k; i++ {
		sum += vals[i]
	}
	return sum
}

// topkInt64Sum sorts vals in descending order and sums the top k elements.
func topkInt64Sum(vals []int64, k int) int64 {
	if k >= len(vals) {
		k = len(vals)
	}
	sort.Slice(vals, func(i, j int) bool { return vals[i] > vals[j] })
	var sum int64
	for i := 0; i < k; i++ {
		sum += vals[i]
	}
	return sum
}

type gpuAggregateKey struct {
	DeviceID    string
	LegacyIndex int
}

type gpuAggregateData struct {
	DeviceID    string
	DeviceIndex int
	DeviceName  string
	MemTotal    []int64
	MemUsed     []int64
	Utilization []float64
	Temperature []int
}

// AverageGPUReports 使用与 AverageReport 相同的聚合逻辑处理GPU数据。
// 新 Agent 按稳定 device_id 聚合；旧 Agent 缺少 ID 时继续按数组索引兼容。
// review-2026-08-16 P2-14
func AverageGPUReports(uuid string, time time.Time, reports []common.Report, topPercentage float64) []models.GPURecord {
	if len(reports) == 0 {
		return []models.GPURecord{}
	}

	// 收集所有GPU设备数据
	deviceData := make(map[gpuAggregateKey]gpuAggregateData)

	for _, report := range reports {
		if report.GPU != nil && len(report.GPU.DetailedInfo) > 0 {
			for idx, gpu := range report.GPU.DetailedInfo {
				key := gpuAggregateKey{DeviceID: gpu.DeviceID}
				if gpu.DeviceID == "" {
					key.LegacyIndex = idx
				}
				if _, exists := deviceData[key]; !exists {
					deviceData[key] = gpuAggregateData{
						DeviceID:    gpu.DeviceID,
						DeviceIndex: idx,
						DeviceName:  gpu.Name,
					}
				}
				data := deviceData[key]
				// Prefer the latest non-empty display name without changing identity.
				if gpu.Name != "" {
					data.DeviceName = gpu.Name
				}
				data.MemTotal = append(data.MemTotal, gpu.MemoryTotal)
				data.MemUsed = append(data.MemUsed, gpu.MemoryUsed)
				data.Utilization = append(data.Utilization, gpu.Utilization)
				data.Temperature = append(data.Temperature, gpu.Temperature)
				deviceData[key] = data
			}
		}
	}

	// 复用现有的聚合逻辑
	sumAndSort := func(values []float64, topPerc float64) float64 {
		if len(values) == 0 {
			return 0
		}
		count := len(values)
		recordsToAverageCount := count
		if topPerc > 0 && topPerc <= 1 {
			recordsToAverageCount = int(float64(count) * topPerc)
			if recordsToAverageCount == 0 && count > 0 {
				recordsToAverageCount = 1
			}
		}

		if topPerc > 0 && topPerc <= 1 {
			sort.Float64s(values)
			// 取最高的值
			var sum float64
			for i := count - recordsToAverageCount; i < count; i++ {
				sum += values[i]
			}
			return sum / float64(recordsToAverageCount)
		} else {
			var sum float64
			for _, val := range values {
				sum += val
			}
			return sum / float64(count)
		}
	}

	sumAndSortInt64 := func(values []int64, topPerc float64) int64 {
		if len(values) == 0 {
			return 0
		}
		count := len(values)
		recordsToAverageCount := count
		if topPerc > 0 && topPerc <= 1 {
			recordsToAverageCount = int(float64(count) * topPerc)
			if recordsToAverageCount == 0 && count > 0 {
				recordsToAverageCount = 1
			}
		}

		if topPerc > 0 && topPerc <= 1 {
			sort.Slice(values, func(i, j int) bool { return values[i] > values[j] })
			var sum int64
			for i := 0; i < recordsToAverageCount; i++ {
				sum += values[i]
			}
			return sum / int64(recordsToAverageCount)
		} else {
			var sum int64
			for _, val := range values {
				sum += val
			}
			return sum / int64(count)
		}
	}

	sumAndSortInt := func(values []int, topPerc float64) int {
		if len(values) == 0 {
			return 0
		}
		int64Values := make([]int64, len(values))
		for i, v := range values {
			int64Values[i] = int64(v)
		}
		return int(sumAndSortInt64(int64Values, topPerc))
	}

	// 生成每个设备的聚合记录
	var result []models.GPURecord
	for _, data := range deviceData {
		if len(data.MemTotal) > 0 {
			record := models.GPURecord{
				Client:      uuid,
				Time:        models.FromTime(time),
				DeviceID:    data.DeviceID,
				DeviceIndex: data.DeviceIndex,
				DeviceName:  data.DeviceName,
				MemTotal:    sumAndSortInt64(data.MemTotal, topPercentage),
				MemUsed:     sumAndSortInt64(data.MemUsed, topPercentage),
				Utilization: float32(sumAndSort(data.Utilization, topPercentage)),
				Temperature: sumAndSortInt(data.Temperature, topPercentage),
			}
			result = append(result, record)
		}
	}
	sort.Slice(result, func(i, j int) bool {
		if result[i].DeviceID != result[j].DeviceID {
			return result[i].DeviceID < result[j].DeviceID
		}
		return result[i].DeviceIndex < result[j].DeviceIndex
	})

	return result
}

func DataMasking(str string, private []string) string {
	if str == "" || len(private) == 0 {
		return str
	}
	mask := "********"

	// 相似度阈值，可根据需要调节（0~1，越大越严格）
	const threshold = 0.8

	runes := []rune(str)
	n := len(runes)
	toMask := make([]bool, n)

	// 预处理 private 中的词，去掉空、重复
	uniq := make(map[string]struct{})
	var words []string
	for _, w := range private {
		w = strings.TrimSpace(w)
		if w == "" {
			continue
		}
		if _, ok := uniq[w]; ok {
			continue
		}
		uniq[w] = struct{}{}
		words = append(words, w)
	}
	if len(words) == 0 {
		return str
	}

	// 逐词进行滑动窗口匹配 + 模糊匹配（Levenshtein 相似度）
	for _, w := range words {
		wRunes := []rune(w)
		wl := len(wRunes)
		if wl == 0 || wl > n {
			continue
		}

		// 滑动窗口大小采用敏感词长度
		for i := 0; i <= n-wl; i++ {
			if allMasked(toMask[i : i+wl]) { // 已全被标记则跳过
				continue
			}
			sub := string(runes[i : i+wl])
			sim := similarity(sub, w)
			if sim >= threshold {
				for k := 0; k < wl; k++ {
					toMask[i+k] = true
				}
			}
		}
	}

	// 构造输出：连续的掩码段只输出一次；如果原始被遮蔽长度>5，展示首尾字符
	var b strings.Builder
	i := 0
	for i < n {
		if toMask[i] {
			start := i
			for i < n && toMask[i] {
				i++
			}
			end := i // 不包含
			segLen := end - start
			if segLen > 5 {
				b.WriteRune(runes[start])
				b.WriteString(mask)
				b.WriteRune(runes[end-1])
			} else {
				b.WriteString(mask)
			}
		} else {
			b.WriteRune(runes[i])
			i++
		}
	}
	return b.String()
}

// allMasked 判断一个区间是否全部已经被标记
func allMasked(bools []bool) bool {
	for _, v := range bools {
		if !v {
			return false
		}
	}
	return true
}

// similarity 返回两个字符串的相似度 (0~1)，基于 Levenshtein 距离。
// 当编辑距离已超过 maxLen*(1-threshold) 时提前返回，不再继续计算。
func similarity(a, b string) float64 {
	if a == b {
		return 1
	}
	ar := []rune(a)
	br := []rune(b)
	maxLen := len(ar)
	if len(br) > maxLen {
		maxLen = len(br)
	}
	if maxLen == 0 {
		return 1
	}
	// Budget: max allowed edit distance to potentially reach threshold.
	// threshold=0.8 means dist must be < maxLen*0.2 = maxLen/5 for sim >= 0.8.
	budget := int(float64(maxLen) * (1 - 0.8))
	dist := levenshteinEarlyExit(ar, br, budget)
	return 1 - float64(dist)/float64(maxLen)
}

// levenshteinEarlyExit 计算编辑距离，但当 dist 超过 budget 时提前返回 budget+1。
// 这避免了 O(n*m) 的完整计算——只需要知道 dist 是否超过阈值。
func levenshteinEarlyExit(a, b []rune, budget int) int {
	la, lb := len(a), len(b)
	if la == 0 {
		return lb
	}
	if lb == 0 {
		return la
	}
	// 提前退出：若长度差本身就超过 budget，直接返回
	if abs(la-lb) > budget {
		return budget + 1
	}
	prev := make([]int, lb+1)
	curr := make([]int, lb+1)
	for j := 0; j <= lb; j++ {
		prev[j] = j
	}
	for i := 1; i <= la; i++ {
		curr[0] = i
		minInRow := i // 跟踪当前行最小值，用于提前退出
		for j := 1; j <= lb; j++ {
			cost := 0
			if a[i-1] != b[j-1] {
				cost = 1
			}
			del := prev[j] + 1
			ins := curr[j-1] + 1
			sub := prev[j-1] + cost
			curr[j] = minInt(del, ins, sub)
			if curr[j] < minInRow {
				minInRow = curr[j]
			}
		}
		// 行级提前退出：若最小值已超过 budget，停止计算
		if minInRow > budget {
			return budget + 1
		}
		prev, curr = curr, prev
	}
	return prev[lb]
}

func abs(x int) int {
	if x < 0 {
		return -x
	}
	return x
}

func minInt(vals ...int) int {
	m := vals[0]
	for _, v := range vals[1:] {
		if v < m {
			m = v
		}
	}
	return m
}
