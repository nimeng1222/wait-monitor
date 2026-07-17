package jsonRpc

import (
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
//   → 节流 goroutine 合并 250ms 内的多次触发 → 调用 buildLatestStatusSnapshot
//   → broadcastDashboardUpdate → 每个订阅者的 queuedRPCWriter.enqueue（非阻塞）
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

// broadcastOnceSafe 做一次快照并广播给所有订阅者。快照失败仅记日志（不阻塞后续）。
func broadcastOnceSafe() {
	// 为 admin 和 non-admin 各构建一份快照（脱敏不同）。
	adminSnapshot, err := buildLatestStatusSnapshot("admin")
	if err != nil {
		log.Printf("[broadcast] failed to build admin snapshot: %v", err)
		return
	}
	guestSnapshot, err := buildLatestStatusSnapshot("guest")
	if err != nil {
		// guest 快照失败不应阻断 admin 推送，但仍记录。
		log.Printf("[broadcast] failed to build guest snapshot: %v", err)
		guestSnapshot = map[string]RecordLike{}
	}

	subscribersMu.Lock()
	subs := make([]subscriberInfo, 0, len(subscribers))
	for _, s := range subscribers {
		subs = append(subs, s)
	}
	subscribersMu.Unlock()

	for _, s := range subs {
		snap := guestSnapshot
		if s.permission == "admin" {
			snap = adminSnapshot
		}
		payload := dashboardNotification(snap)
		// enqueue 非阻塞；缓冲满则丢帧（慢连接），不影响其它订阅者。
		// payload 是 map[string]any，由 queuedRPCWriter 的 WriteJSON 统一 marshal，
		// 这样 method/params 结构正确（若预先 marshal 成 RawMessage 再传入，
		// 二次序列化会把对象变成字符串，前端无法解析）。
		s.writer.enqueue(payload)
	}
}

// dashboardNotification 构造 JSON-RPC notification 帧（无 id）。
// 返回 map[string]any 而非预序列化的字节，保证 WriteJSON 只 marshal 一次。
// 前端 rpc2.ts 的 onMessage 识别到 method 字段后走 notification 分支。
func dashboardNotification(snapshot map[string]RecordLike) map[string]any {
	return map[string]any{
		"jsonrpc": "2.0",
		"method":  dashboardMethodName,
		"params":  snapshot,
	}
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
