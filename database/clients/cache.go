package clients

import (
	"sync"
	"time"

	"github.com/wait/wait/database/models"
)

// client 表 TTL 缓存（review-P1 #9 / #13）。
//
// 历史上 dashboard 广播、 nezha ingestState、traffic/expire 检查、节点列表等
// 多处会调用 GetAllClientBasicInfo()，每次都 SELECT * FROM clients 全表扫描。
// 1000 节点 × 每秒合并 ~4 帧 = 每秒 4000 行全表扫描，是 SQLite 单写连接的
// 主要压力来源之一。client 静态字段（name、cpu、mem_total 等）变化频率是
// 「分钟级」（agent 每 InfoReportInterval=5min 才上报一次 basicInfo），用 30s
// TTL 缓存可以把全表扫描频率从「每秒数次」降到「每 30 秒一次」。
//
// 一致性权衡：增删改节点后，最多 30 秒后生效。对只读的展示场景可接受；
// 对写后立即需要读最新的场景（如 OrderWeight 后立刻刷新），调用方应直接用
// 不带缓存的 GetAllClientBasicInfo / ListClientBasicInfo。
//
// 失效策略：管理面写路径（CreateClient/CreateClientWithName/DeleteClient/
// SaveClient/EditClientName/EditClientToken/ResetClientToken、admin OrderWeight）
// 在写成功后主动调用 InvalidateClientCache，admin 的新增/编辑/删除/hidden 切换
// 立即生效。agent 自上报路径（SaveClientInfo、nezha_compat 的
// upsertClientFromHost/ReportGeoIP）有意不失效：它们只改 cpu/mem_total 等
// 分钟级静态字段，且调用频率高，逐条失效会让缓存形同虚设——30s staleness
// 正是本缓存的设计取舍。

const clientCacheTTL = 30 * time.Second

type clientCacheEntry struct {
	clients []models.Client
	err     error
	expiry  time.Time
}

var (
	clientCacheMu  sync.RWMutex
	clientCacheVal *clientCacheEntry
	// clientCacheFlight 串行化 miss 时的回源，避免缓存击穿（review-fix P-M5）：
	// 并发 miss 时只让一个 goroutine 查库，其余等待后复用其结果。
	clientCacheFlight sync.Mutex
)

// InvalidateClientCache 丢弃当前缓存，下次 GetAllClientBasicInfoCached 会重新查库。
// 写操作（增删改节点）后可调用以缩短一致性窗口；不调用也能在 TTL 后自然过期。
func InvalidateClientCache() {
	clientCacheMu.Lock()
	clientCacheVal = nil
	clientCacheMu.Unlock()
}

// GetAllClientBasicInfoCached 返回带 30s TTL 缓存的 client 列表。
// 缓存命中时零 DB 开销；过期或第一次调用走 GetAllClientBasicInfo。
// 错误也会被缓存 5 秒，避免 DB 短暂故障时每个调用方都重试打爆 DB。
func GetAllClientBasicInfoCached() ([]models.Client, error) {
	clientCacheMu.RLock()
	if clientCacheVal != nil && time.Now().Before(clientCacheVal.expiry) {
		// 快路径：缓存有效，直接返回。注意 clients 是切片，调用方应视为只读。
		c, e := clientCacheVal.clients, clientCacheVal.err
		clientCacheMu.RUnlock()
		return c, e
	}
	clientCacheMu.RUnlock()

	// 缓存击穿防护（review-fix P-M5）：只让一个 goroutine 回源，其余在此串行等待，
	// 拿到锁后先双检缓存（可能已被前一个 goroutine 填充），避免重复查库。
	clientCacheFlight.Lock()
	defer clientCacheFlight.Unlock()

	clientCacheMu.RLock()
	if clientCacheVal != nil && time.Now().Before(clientCacheVal.expiry) {
		c, e := clientCacheVal.clients, clientCacheVal.err
		clientCacheMu.RUnlock()
		return c, e
	}
	clientCacheMu.RUnlock()

	// 慢路径：重新查库。此时已持有 flight 锁，同一时刻只有一个查询在跑。
	all, err := GetAllClientBasicInfo()

	clientCacheMu.Lock()
	// 错误缓存短一点（5s），避免短暂 DB 故障被反复重试；成功缓存完整 TTL。
	ttl := clientCacheTTL
	if err != nil {
		ttl = 5 * time.Second
	}
	clientCacheVal = &clientCacheEntry{
		clients: all,
		err:     err,
		expiry:  time.Now().Add(ttl),
	}
	clientCacheMu.Unlock()

	return all, err
}
