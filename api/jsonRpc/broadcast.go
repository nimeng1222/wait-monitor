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
//   - 每次广播 fresh 构建快照，不服务 TTL 字节缓存：事件触发的推送必须反映
//     最新状态，否则"离线"等终态可能被过期缓存盖住（M-2）；构建频率已由
//     coalesce 窗口（250ms）+ singleflight 限制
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
)

const incidentMethodName = "incident:changed"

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

	// snapshotBytesLatest 保存每个 permission 最近一次构建的预序列化帧，
	// 作为 singleflight 的结果共享槽：并发挂载到同一次构建的等待方在 <-wait 后
	// 从这里取走刚构建的帧。不作为 TTL 缓存使用——广播每次都 fresh 构建（M-2）。
	snapshotBytesMu      sync.Mutex
	snapshotBytesLatest  = make(map[string][]byte)
	snapshotBytesRefresh = make(map[string]chan struct{}) // 防刷新风暴：同一 permission 并发只构建一次
)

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
//  3. 每个 permission 的快照每次 fresh 构建（不走 TTL 缓存，M-2），
//     预 marshal 一次后广播给该 permission 的全部订阅者（P-4）。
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

	// 为每个需要的 permission fresh 构建预序列化帧；构建失败（如 guest 路径
	// aux 数据不可用，fail-closed）得到 nil，下面跳过该 permission 的本帧。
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
		if payload == nil {
			// 该 permission 的快照构建失败：跳过本帧，不推送可能未脱敏的数据（M-3）。
			continue
		}
		// 推送帧不消耗应答字节配额（review-2026-10-25 N03）：push 是持续单向流，
		// 计入"一问一答"预算会让节点数增长后面板周期性断连。enqueuePush 非阻塞，
		// 队列满丢帧，不影响其它订阅者。
		s.writer.enqueuePush(payload)
	}
}

// snapshotBytesFor 返回指定 permission 的预序列化 JSON-RPC notification 帧。
// 事件触发的广播必须反映最新状态，因此每次 fresh 构建、不服务 TTL 缓存（M-2）；
// 构建频率由 coalesce 窗口（250ms）限制，同一 permission 的并发构建经 singleflight 合并。
// 构建失败返回 nil（由调用方决定跳过本帧）。
func snapshotBytesFor(permission string) []byte {
	snapshotBytesMu.Lock()
	// 是否已有构建在进行？挂载到同一个 done channel，避免构建风暴。
	if wait, ok := snapshotBytesRefresh[permission]; ok {
		snapshotBytesMu.Unlock()
		<-wait // 等另一路构建完成后取其结果
		snapshotBytesMu.Lock()
		payload := snapshotBytesLatest[permission]
		snapshotBytesMu.Unlock()
		return payload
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

// buildAndCacheSnapshotBytes 构建一份快照并 marshal 成 notification 帧，
// 写入 snapshotBytesLatest 供 singleflight 等待方读取。
// 快照构建失败时返回 nil（guest 路径 aux 数据不可用时 fail-closed，M-3）。
func buildAndCacheSnapshotBytes(permission string) []byte {
	snapshot, jerr := buildLatestStatusSnapshot(permission)
	if jerr != nil {
		// review-2026-11-30 P2-7: clear stale cached bytes on fail-closed so
		// concurrent singleflight waiters never serve outdated frames.
		snapshotBytesMu.Lock()
		snapshotBytesLatest[permission] = nil
		snapshotBytesMu.Unlock()
		log.Printf("[broadcast] skip dashboard notification for %s: %v", permission, jerr)
		return nil
	}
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
	snapshotBytesLatest[permission] = raw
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

// NotifyIncidentChanged asks existing RPC2 subscribers to refetch the small
// incident summary/list payload. Keeping params empty avoids leaking details
// to guests while preserving the same websocket transport.
func NotifyIncidentChanged() {
	subs := snapshotSubscribers()
	if len(subs) == 0 {
		return
	}
	frame, err := json.Marshal(map[string]any{
		"jsonrpc": "2.0", "method": incidentMethodName, "params": map[string]bool{"changed": true},
	})
	if err != nil {
		return
	}
	for _, sub := range subs {
		// 服务端主动推送与 dashboard 快照同属 push 语义，不计入应答字节配额；
		// 走独立 1-slot latest-wins 通道，避免被 dashboard:update 覆盖或挤占 RPC 队列。
		// review-2026-11-30 P2-7
		sub.writer.enqueueIncidentPush(frame)
	}
}
