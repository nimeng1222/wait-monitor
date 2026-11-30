package notifier

import (
	"fmt"
	"log/slog"
	"math"
	"strings"
	"sync/atomic"
	"time"

	cache "github.com/patrickmn/go-cache"
	"github.com/wait/wait/config"
	"github.com/wait/wait/database/clients"
	"github.com/wait/wait/database/models"
	"github.com/wait/wait/database/trafficstate"
	"github.com/wait/wait/utils/messageSender"
	"github.com/wait/wait/ws"
)

// trafficCache 用于记录每个客户端已触发的阈值步进，避免重复提醒
// key: "traffic:"+clientUUID (or "traffic:"+clientUUID+":"+windowStartUnix), value: int 步进百分比（例如 80, 85, 90 ... 100）
var trafficCache = cache.New(30*24*time.Hour, time.Hour) // 30天缓存，1小时清理

// checkTrafficRunning prevents overlapping CheckTraffic invocations from
// issuing duplicate notifications. review-2026-11-30
var checkTrafficRunning atomic.Bool

func clearTrafficCacheForClient(clientUUID string) {
	baseKey := "traffic:" + clientUUID
	prefix := baseKey + ":"
	trafficCache.Delete(baseKey)
	for k := range trafficCache.Items() {
		if strings.HasPrefix(k, prefix) {
			trafficCache.Delete(k)
		}
	}
}

// 可测试接缝（项目约定：包级函数变量 + 测试替换后 t.Cleanup 还原）。
// review-2026-10-05
var (
	// trafficLimitPctFn 读取"流量告警起始百分比"配置。
	trafficLimitPctFn = func() (float64, error) {
		return config.GetAs[float64](config.TrafficLimitPercentageKey, 80.0)
	}
	// sendEventFn 发送事件通知。
	sendEventFn = messageSender.SendEvent
)

// CheckTraffic 检查各客户端流量使用情况，并在达到阈值和每+5%时提醒一次；100%时额外提醒一次
// 由外部协程每分钟调用一次
//
// 使用口径：流量月结状态上收 hub 后（review-2026-10-05），这里与仪表盘共用
// database/trafficstate 的同一套周期计算 —— 老版本直接用原始累计计数（未扣
// 基线、重启后清零重报），与 dashboard 显示的"当周期已用"不一致，属既有缺
// 陷，本次一并修正。
func CheckTraffic() {
	// review-2026-11-30: guard against overlapping scheduled runs.
	if !checkTrafficRunning.CompareAndSwap(false, true) {
		return
	}
	defer checkTrafficRunning.Store(false)

	// 获取最新上报与客户端配置
	reports := ws.GetLatestReport()
	if len(reports) == 0 {
		return
	}
	cfg, err := trafficLimitPctFn()
	if err != nil {
		slog.Error("failed to get traffic limit percentage", "error", err)
	}

	if cfg <= 0 {
		return
	}

	// 起始阈值：例如 80%，非5的倍数则从上取整到最近的5的倍数，例如 83->85
	startThreshold := cfg
	if startThreshold < 0 {
		startThreshold = 0
	}
	baseStep := int(math.Ceil(startThreshold/5.0) * 5.0)
	if baseStep > 100 {
		baseStep = 100
	}

	// review-2026-11-30: use the 30s TTL client cache instead of full-table scan every minute.
	allClients, err := clients.GetAllClientBasicInfoCached()
	if err != nil {
		return
	}

	for _, c := range allClients {
		if c.TrafficLimit <= 0 {
			continue
		}

		r, ok := reports[c.UUID]
		if !ok || r == nil {
			continue
		}

		// review-2026-11-30: scope trafficCache key by billing cycle window start so
		// cycle rollovers never suppress alerts at the same step.
		key := "traffic:" + c.UUID
		now := r.UpdatedAt
		if now.IsZero() {
			now = time.Now()
		}
		if start, _, hasWindow := trafficstate.ResetWindow(c, now); hasWindow {
			key = fmt.Sprintf("traffic:%s:%d", c.UUID, start.Unix())
		}

		// 计算不同类型的使用值：与 dashboard 一致的"当周期已用"口径。
		cycleUp, cycleDown := trafficstate.CycleUsage(c.UUID, c, r)
		used := computeUsedByType(strings.ToLower(c.TrafficLimitType), cycleUp, cycleDown)
		if used <= 0 {
			trafficCache.Delete(key)
			trafficCache.Delete("traffic:" + c.UUID)
			continue
		}

		pct := float64(used) / float64(c.TrafficLimit) * 100.0
		if pct < startThreshold {
			// review-2026-11-30: reset cached threshold step once usage drops below startThreshold.
			trafficCache.Delete(key)
			trafficCache.Delete("traffic:" + c.UUID)
			continue
		}

		// 当前所在阈值步进（5%的倍数）
		curStep := int(math.Floor(pct/5.0) * 5.0)
		if curStep < baseStep {
			curStep = baseStep
		}

		last, _ := trafficCache.Get(key)
		lastStep, _ := last.(int)

		// 修复：当检测到当前进度小于历史记录时，说明流量已重置，将基准归零
		if curStep < lastStep {
			lastStep = 0
		}

		if curStep > lastStep { // 只在进入新步进时提醒一次
			msg := fmt.Sprintf("used %d%% (%s / %s), type=%s", curStep, humanBytes(used), humanBytes(c.TrafficLimit), strings.ToLower(c.TrafficLimitType))
			// review-2026-11-30: update trafficCache ONLY after sendEventFn succeeds
			// so transient send failures are retried on the next check instead of lost.
			if err := sendEventFn(models.EventMessage{
				Event:     "Traffic",
				Clients:   []models.Client{c},
				Time:      time.Now(),
				Emoji:     "⚠️",
				Message:   msg,
				Source:    models.NotificationRouteSourceTraffic,
				DedupeKey: "traffic:" + c.UUID,
			}); err != nil {
				slog.Warn("failed to send traffic limit notification", "client_uuid", c.UUID, "step", curStep, "error", err)
				continue
			}
			trafficCache.SetDefault(key, curStep)
		}
	}
}

func computeUsedByType(t string, up, down int64) int64 {
	switch t {
	case "up":
		return up
	case "down":
		return down
	case "sum":
		return up + down
	case "min":
		if up < down {
			return up
		}
		return down
	case "max":
		fallthrough
	default:
		if up > down {
			return up
		}
		return down
	}
}

func humanBytes(b int64) string {
	const unit = 1024
	if b < unit {
		return fmt.Sprintf("%d B", b)
	}
	div, exp := int64(unit), 0
	for n := b / unit; n >= unit; n /= unit {
		div *= unit
		exp++
	}
	// KMGTPE
	prefixes := []string{"K", "M", "G", "T", "P", "E"}
	if exp >= len(prefixes) {
		exp = len(prefixes) - 1
	}
	return fmt.Sprintf("%.2f %sB", float64(b)/float64(div), prefixes[exp])
}
