package jsonRpc

import (
	"encoding/json"
	"log"
	"sync"
	"time"
)

// 仪表盘服务端推送（dashboard server push）
//
// 设计目标：把仪表盘从“每 2s 主动 RPC 轮询 common:getNodesLatestStatus”改成
// “后端在 agent 上报 / 上下线时合并节流后主动推送”。复用浏览器已有的 /api/rpc2
// 长连接，不新增第二条 socket。
//
// 数据流：
//   agent 上报 → ws.SetLatestReport / ws.SetPresence → 触发 dashboardUpdateCh
//   → 节流 goroutine 合并 250ms 内的多次触发 → buildSnapshotBytes
//   → broadcastDashboardUpdate → 每个订阅者的 queuedRPCWriter.enqueue（非阻塞）
//
// 性能优化（P-1 ~ P-4）：
//   - 空订阅者直接 return，不构建快照（避免无人看时烧 DB）
//   - 按订阅者实际 permission 按需构建（通常 admin/guest 只需一份）
//   - snapshot 字节级短 TTL 缓存（snapshotBytesCacheTTL）：高频广播命中同一份
//   - 预 marshal 成 []byte，让 admin/guest 各 marshal 一次、广播给任意多订阅者
//
// 慢消费者：queuedRPCWriter.enqueue 已是 drop-on-full（JsonRpc.go），慢连接自动丢帧，
// 不会阻塞广播 goroutine 或其它订阅者。

const (
	// dashboardUpdateQueueSize：dashboardUpdateCh 的缓冲。足够大以吸收短时突发
	// （例如多个 agent 同 tick 上报），生产者在缓冲满时丢弃信号——这没有副作用，
	// 因为信号只是“触发一次刷新”，丢了下一次仍会触发。
	dashboardUpdateQueueSize = 64
	// dashboardCoalesceWindow：合并窗口。窗口内到达的多次触发只产生一次推送。
	// 250ms 足以把同秒到达的多 agent 上报合并成一帧，同时仪表盘延迟仍 < 1s。
	dashboardCoalesceWindow = 250 * time.Millisecond
	// snapshotBytesCacheTTL：snapshot 字节级缓存 TTL。
	// 配合 dashboardCoalesceWindow(250ms)：稳态下每秒最多 4 帧广播，缓存 500ms
	// 让相邻几帧共享同一份 []byte，且 500ms 内 hidden/traffic 配置变更即可反映。
	snapshotBytesCacheTTL = 500 * time.Millisecond
)

// dashboardMethodName 是推送帧使用的 JSON-RPC method（notification，无 id）。
const dashboardMethodName = "dashboard:update"

// subscriberInfo 记录一个 RPC2 长连接订阅者。
// permission 决定它收到的快照是否脱敏（隐藏节点过滤），与 RPC handler 保持一致。
type subscriberInfo struct {
	writer     *queuedRPCWriter
	permission string // "admin" / "client" / "guest"
}

var (
	subscribersMu sync.Mutex
	subscribers   = make(map[*queuedRPCWriter]subscriberInfo)

	// dashboardUpdateCh 传递“需要刷新仪表盘”的信号。任何 agent 上报或上下线变化都
	// 向它非阻塞地发一个 struct{}{}。
	dashboardUpdateCh chan struct{}

	// broadcastOnce guards 启动节流广播 goroutine（进程级，只需启动一次）。
	broadcastOnce sync.Once

	// snapshotBytes 缓存：permission → 预序列化的 JSON-RPC notification 帧。
	// 高频广播下让多个订阅者 + 相邻几帧共享同一份 []byte，避免重复 marshal（P-4）。
	snapshotBytesMu       sync.Mutex
	snapshotBytesCache    = make(map[string]snapshotBytesEntry)
	snapshotBytesRefresh  = make(map[string]chan struct{}) // 防刷新风暴：同一 permission 并发只刷新一次
)

type snapshotBytesEntry struct {
	payload    []byte // 完整 JSON-RPC notification 帧（已 marshal）
	expiresAt  time.Time
}

// startBroadcaster 启动合并节流 goroutine。幂等，多次调用安全。
func startBroadcaster() {
	broadcastOnce.Do(func() {
		dashboardUpdateCh = make(chan struct{}, dashboardUpdateQueueSize)
		go coalesceAndBroadcast()
	})
}

// coalesceAndBroadcast 是单消费者：收到第一个信号后等待 dashboardCoalesceWindow
// 收集更多信号，然后做一次快照 + 广播，循环往复。
func coalesceAndBroadcast() {
	for range dashboardUpdateCh {
		// 窗口内的后续信号被合并：等待窗口结束，期间到达的信号会被 drain 掉，
		// 下一轮 range 自然处理。
		time.Sleep(dashboardCoalesceWindow)
		// drain 窗口内累积的额外信号，避免连续两次广播。
		for {
			select {
			case <-dashboardUpdateCh:
				continue
			default:
			}
			break
		}
		broadcastOnceSafe()
	}
}

// snapshotSubscribers 返回当前订阅者列表的浅拷贝（持锁复制，快速释放）。
func snapshotSubscribers() []subscriberInfo {
	subscribersMu.Lock()
	defer subscribersMu.Unlock()
	subs := make([]subscriberInfo, 0, len(subscribers))
	for _, s := range subscribers {
		subs = append(subs, s)
	}
	return subs
}

// broadcastOnceSafe 做一次快照并广播给所有订阅者。
//
// 优化要点：
//  1. 先取订阅者；空则直接 return，不构建任何快照（P-1）。
//  2. 按订阅者实际存在的 permission 集合按需构建（通常只有 admin 或只有 guest）。
//  3. 每个 permission 的快照走 snapshotBytes 字节级短缓存（P-4），命中则不重新 marshal。
func broadcastOnceSafe() {
	subs := snapshotSubscribers()
	if len(subs) == 0 {
		// 无人订阅：连快照都不必构建。这是本次优化最关键的一行（P-1）。
		return
	}

	// 统计实际需要哪些 permission 的快照，按需构建。
	needAdmin, needGuest := false, false
	for _, s := range subs {
		if s.permission == "admin" {
			needAdmin = true
		} else {
			needGuest = true
		}
		if needAdmin && needGuest {
			break
		}
	}

	// 为每个需要的 permission 取（带缓存的）预序列化帧。
	payloadByPerm := make(map[string][]byte, 2)
	if needAdmin {
		payloadByPerm["admin"] = snapshotBytesFor("admin")
	}
	if needGuest {
		payloadByPerm["guest"] = snapshotBytesFor("guest")
	}

	for _, s := range subs {
		payload := payloadByPerm["admin"]
		if s.permission != "admin" {
			payload = payloadByPerm["guest"]
		}
		// enqueue 非阻塞（queuedRPCWriter 识别 []byte 走 WriteMessage，跳过二次 marshal）；
		// 缓冲满则丢帧（慢连接），不影响其它订阅者。
		s.writer.enqueue(payload)
	}
}

// snapshotBytesFor 返回指定 permission 的预序列化 JSON-RPC notification 帧。
// 带短 TTL 字节级缓存（P-4）；缓存未命中时构建 + marshal 一次，
// 同一 permission 的并发刷新通过 singleflight 合并为一次。
func snapshotBytesFor(permission string) []byte {
	now := time.Now()

	snapshotBytesMu.Lock()
	if entry, ok := snapshotBytesCache[permission]; ok && now.Before(entry.expiresAt) {
		payload := entry.payload
		snapshotBytesMu.Unlock()
		return payload
	}
	// 是否已有刷新在进行？挂载到同一个 done channel，避免刷新风暴。
	if wait, ok := snapshotBytesRefresh[permission]; ok {
		snapshotBytesMu.Unlock()
		<-wait // 等另一路刷新完成后读缓存
		snapshotBytesMu.Lock()
		if entry, ok := snapshotBytesCache[permission]; ok {
			payload := entry.payload
			snapshotBytesMu.Unlock()
			return payload
		}
		snapshotBytesMu.Unlock()
		// 极端：等待后仍无缓存（对方刷新失败），回退到直接构建。
		return buildAndCacheSnapshotBytes(permission)
	}
	done := make(chan struct{})
	snapshotBytesRefresh[permission] = done
	snapshotBytesMu.Unlock()

	payload := buildAndCacheSnapshotBytes(permission)

	snapshotBytesMu.Lock()
	delete(snapshotBytesRefresh, permission)
	close(done)
	snapshotBytesMu.Unlock()
	return payload
}

// buildAndCacheSnapshotBytes 构建一份快照并 marshal 成 notification 帧，写入缓存。
func buildAndCacheSnapshotBytes(permission string) []byte {
	snapshot, _ := buildLatestStatusSnapshot(permission)
	frame := map[string]any{
		"jsonrpc": "2.0",
		"method":  dashboardMethodName,
		"params":  snapshot,
	}
	raw, err := json.Marshal(frame)
	if err != nil {
		log.Printf("[broadcast] failed to marshal dashboard notification: %v", err)
		// 返回一个最小错误帧，避免订阅者收到空数据。
		raw, _ = json.Marshal(map[string]any{
			"jsonrpc": "2.0",
			"method":  dashboardMethodName,
			"params":  map[string]RecordLike{},
		})
	}
	snapshotBytesMu.Lock()
	snapshotBytesCache[permission] = snapshotBytesEntry{payload: raw, expiresAt: time.Now().Add(snapshotBytesCacheTTL)}
	snapshotBytesMu.Unlock()
	return raw
}

// RegisterSubscriber 把一个活跃 RPC2 连接加入仪表盘推送订阅。
// 在 OnRpcRequest 的 WS 分支、newQueuedRPCWriter 之后调用。
func RegisterSubscriber(w *queuedRPCWriter, permission string) {
	subscribersMu.Lock()
	defer subscribersMu.Unlock()
	subscribers[w] = subscriberInfo{writer: w, permission: permission}
}

// UnregisterSubscriber 在连接关闭时移除订阅。幂等。
func UnregisterSubscriber(w *queuedRPCWriter) {
	subscribersMu.Lock()
	defer subscribersMu.Unlock()
	delete(subscribers, w)
}

// NotifyDashboardUpdate 非阻塞地触发一次仪表盘刷新。
// 由 ws 包在 agent 上报 / 上下线变化时通过钩子回调（见 ws.SetReportUpdateHook）。
// 丢弃信号安全：刷新是幂等的，下一次触发仍会推送。
func NotifyDashboardUpdate() {
	startBroadcaster()
	select {
	case dashboardUpdateCh <- struct{}{}:
	default:
		// 缓冲满：一次合并窗口已经在排队，丢弃即可。
	}
}
