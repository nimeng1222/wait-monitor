# Performance Optimization Progress

> Last updated: 2026-05-11
> Status: T9-T15 DONE
> Bug fix: P1 (SQLite deadlock in rolling batch), P2 (flaky cross-boundary test), P3 (GPU keyset WHERE 参数顺序错误)
> 注（2026-10-05）：本文为历史进度记录；文中出现的 `api/terminal` 包已随终端功能下线被整体删除
> （核对：`ls wait-main/api/terminal` 应报不存在），对应测试路径不再可运行。

---

## 2026-05-11 (T9) 前端轮询间隔优化

### 问题
- 首页 live data 每 2s 调用一次 `common:getNodesLatestStatus`，后端每次做全量 snapshot + DB 查询 + ping stats
- 节点基础信息每 5s 轮询一次
- agent 上报间隔约 10s，2s 轮询制造 5 倍无效请求

### 修改文件
- `wait-web-next/src/domains/home/hooks/useHomeNodes.ts`
  - `pollLiveData` 轮询: `2000ms → 10000ms`
  - `pollNodes` 轮询: `5000ms → 30000ms`

### 验收
- `npm run build` → 无编译错误
- 首页仍正常展示实时状态

---

## 2026-05-11 (T10) getNodesLatestStatus N+1 批量 ping stats

### 问题
- 每个节点单独调用 `getPingStatsForNode(uuid, ...)` → 一次首页请求如有 N 个节点变成 O(N) DB 查询
- `cycleTrafficTotals` 每个节点查一次 baseline

### 实现方案
- 新增 `getPingStatsForClients(uuids []string, pingTasks []models.PingTask)`，一次查询 `ping_records WHERE client IN ? AND time >= ?`
- 在内存中按 `(client, task_id)` 分组统计
- 流量周期 baseline 改用 micro-cache，key = `uuid + resetWindowStart`，TTL 到 reset window 结束

### 修改文件
- `api/jsonRpc/common.go`
  - 新增 `getPingStatsForClients` 批量函数
  - `getPingStatsForNode` 保留（单节点详情路径仍用）
  - `getNodesLatestStatus` 中调用 `getPingStatsForClients`
  - `cycleTrafficTotals` 增加 micro-cache

### 验收
- `npm run build` → ✓ built in 1.34s
- 首页仍正常展示实时状态

---

## 2026-05-11 (T10) getNodesLatestStatus N+1 批量 ping stats

### 问题
- 每个节点单独调用 `getPingStatsForNode(uuid, ...)` → 一次首页请求如有 N 个节点变成 O(N) DB 查询
- `cycleTrafficTotals` 每个节点查一次 baseline

### 实现方案
- 新增 `getPingStatsForClients(uuids []string, pingTasks []models.PingTask)`，一次查询 `ping_records WHERE client IN ? AND time >= ?`
- 在内存中按 `(client, task_id)` 分组统计
- 流量周期 baseline 改用 micro-cache，key = `uuid + resetWindowStart`，TTL 到 reset window 结束
- `database/tasks/ping.go` 新增 `GetPingRecordsByClients` 批量查询函数

### 修改文件
- `api/jsonRpc/common.go`
  - 新增 `getPingStatsForClients` 批量函数
  - 新增 `computePingStatFromRecords` 计算单节点 ping stats
  - `getPingStatsForNode` 保留（单节点详情路径仍用）
  - `getNodesLatestStatus` 中调用 `getPingStatsForClients`
  - `cycleTrafficTotals` 增加 micro-cache (`cycleTrafficCache`)
- `database/tasks/ping.go` 新增 `GetPingRecordsByClients`

### 验收
- `go test ./api/jsonRpc ./database/tasks ./database/records -count=1` → ok
- `go test ./... -count=1` → 27 packages, 全部 ok

---

## 2026-05-11 (T11A) 历史接口保护上限

### 问题
- JSON-RPC `getRecords` 没有时间窗口上限，客户端传 `hours=8760` 可强制全量扫描
- `maxCount=-1`（无限）允许返回大量数据

### 实现方案
- JSON-RPC (`common.record.go`):
  - `maxHoursDefault = 168`（7天），`hours > 168` 自动截断
  - `maxMaxCount = 20000`，`maxCount > 20000` 自动截断
  - `defaultMaxCount = 4000`
  - `hours <= 0` 时取默认值而非报错
- Public API (`public/record.go`):
  - `maxHoursPublic = 168`（7天）

### 修改文件
- `api/jsonRpc/common.record.go` — 常量 + hours/maxCount 上限
- `api/public/record.go` — hours 上限

### 验收
- `go test ./api/jsonRpc ./api/public -count=1` → ok
- 接口兼容：默认行为不变，只对超限请求做截断

---

## 2026-05-11 (T11B) ping 历史单 pass 聚合

### 问题
- 原代码每个 task 内部循环遍历全部 `recs` 两次：第一次筛选 `r.TaskId != t.Id`，第二次又在 if 内检查 uuid
- 100 tasks × 10000 records = O(1M) 扫描

### 实现方案
- 一次遍历建立 `map[uint]map[string][]models.PingRecord`（taskId → client → records）
- 每个 task 只访问自己相关的 `taskRecords[t.Id]`，无需再扫描全部 recs

### 修改文件
- `api/jsonRpc/common.record.go`（ping 分支 tasks summary 部分）

### 验收
- `go test ./api/jsonRpc -count=1` → ok
- 复杂度从 `O(tasks * records)` 降为 `O(records + tasks * relevant_records)`

---

## 2026-05-11 (T11C) load records 流式 downsample

### 问题
- `getLoadRecordsCombined` 用 `Find(&[]models.Record)` 全量加载 recent + long-term
- `maxCount` 是加载后的响应裁剪，非读取阶段裁剪

### 实现方案
- 新增 `getLoadRecordsCombinedStream(callerDB *gorm.DB, uuid, start, end time.Time, maxCount int, callback func([]models.Record) error)` 流式函数
- 使用 `Rows()` 分页扫描，避免全量 `Find`
- recent 部分做 15-min bucket 聚合（内存中 group by）
- long-term 部分直接流式回调，每 256 条 flush 一次
- `defer rows.Close()` 在所有循环外，确保 SQLite 单连接安全
- 添加 3 个测试覆盖：单 client、多 client、maxCount 边界

### 修改文件
- `database/records/records.go` — 新增流式方法
- `database/records/records_test.go` — 新增 3 个测试

### 验收
- `go test ./database/records -count=1` → ok（10 tests）
- `go test ./... -count=1` → 27 packages, 全部 ok

---

## 2026-05-11 (T12) Ping/GPU 复合索引补齐

### 问题
- `PingRecord` 只有单列索引，查询 `client IN ? AND time >= ? AND time <= ?` 无法命中复合索引
- `gpu_records` raw 表缺少与 compaction keyset 排序匹配的复合索引

### 实现方案
在 `dbcore/dbcore.go` 初始化阶段添加索引迁移：

```sql
CREATE INDEX IF NOT EXISTS idx_ping_records_client_time ON ping_records (client, time)
CREATE INDEX IF NOT EXISTS idx_ping_records_task_time ON ping_records (task_id, time)
CREATE INDEX IF NOT EXISTS idx_ping_records_client_task_time ON ping_records (client, task_id, time)
CREATE INDEX IF NOT EXISTS idx_gpu_records_client_device_time ON gpu_records (client, device_index, device_name, time)
```

### 修改文件
- `database/dbcore/dbcore.go`

### 验收
- `go test ./database/dbcore ./database/tasks ./database/records -count=1`
- 用 `EXPLAIN QUERY PLAN` 验证查询命中复合索引

---

## 2026-05-11 (T13) MJPEG 多观看者缓存

### 问题
- 每个 MJPEG 连接每 2 秒独立调用 `fetchNodeData` → `common:getNodes` + `common:getNodesLatestStatus`
- 图片渲染 + JPEG 编码在每个连接上都执行一遍
- 观看者数量增多时 CPU 压力线性增长

### 实现方案
- 新增 `frameCache` (`map[string]frameCacheEntry`) 缓存 JPEG bytes
- Cache key: `lang:tzOffset:fontReady`
- TTL: 2 秒（与 refreshInterval 一致）
- 每个 key 有独立的 `cacheRenderMutex`（sync.Mutex）防止同周期重复渲染
- `sendFrame` 先查缓存，命中直接写；未命中时加锁渲染后写缓存
- `jpegData` 用 `copy` 复制，防止缓存被后续修改污染
- 写响应失败时不污染缓存

### 修改文件
- `api/public/mjpeg.go`
  - 新增 `frameCache`, `frameCacheMu sync.RWMutex`, `frameCacheTTLDuration = 2s`
  - 新增 `frameCacheEntry{data []byte, createdAt time.Time}`
  - 新增 `cacheRenderMutex` + `cacheRenderMu` map
  - 重写 `sendFrame` 增加缓存逻辑
  - 新增 `writeMJPEGFrame` 辅助函数
- `api/public/public_test.go` — 新增 5 个测试覆盖缓存 key、缓存命中、过期、并发、输出格式

### 验收
- `go test ./api/public -count=1` → PASS（9 tests）
- `go test ./... -count=1` → 27 packages, 全部 ok

### 残留风险
- 缓存 TTL 2s，字体状态变化时缓存会自然失效（fontReady 作为 key 一部分）
- 如果节点数据频繁变化，缓存收益降低（但仍比每个连接独立渲染好）

---

## 2026-05-11 (T14) WebSocket 单 UUID 请求不再复制全量 map

### 问题
- `api/ws.go` 处理 `get <uuid>` 时仍调用 `ws.GetAllOnlineUUIDs()`（Lock + 遍历两个 map）+ `ws.GetLatestReport()`（复制全量 map）
- `GetAllOnlineUUIDs` 每次都在写锁下 purge，read-only 路径不需要这个开销

### 实现方案
- `ws/existingConnection.go` 新增：
  - `GetOnlineUUIDsReadOnly()` — 仅 RLock，不 purge
  - `IsOnline(uuid string)` — 单 key 检查，TTL 内才算在线，RLock
  - `GetLatestReportByUUID(uuid string)` — 单 key 查找，无 map copy
- `api/ws.go` 路径优化：
  - `get <uuid>`: 用 `IsOnline` + `GetLatestReportByUUID`，无 map copy
  - `get` (全量): 用 `GetOnlineUUIDsReadOnly`（避免每次 purge）

### 修改文件
- `ws/existingConnection.go` — 新增 3 个方法
- `api/ws.go` — `GetClients` handler 按 uuid 路径分流
- `ws/existingConnection_test.go` — 新增 4 个测试覆盖 IsOnline/过期/GetLatestReportByUUID/GetOnlineUUIDsReadOnly

### 验收
- `go test ./ws ./api -count=1` → ok
- `go test ./... -count=1` → 27 packages, 全部 ok

### 残留风险
- `GetAllOnlineUUIDs`（含 purge）仍保留用于需要清理过期 presence 的场景
- `IsOnline` TTL 检查依赖 `time.Since`，时钟调整场景下可能有秒级误差

---

## 2026-05-11 (T15) SaveClientReportToDB 减少短时分配

### 问题
- 每轮 drain 多次 `time.Now()` 调用
- `records`/`gpuRecords` slice 多次 append 导致扩容
- 一次性 `Create` 大批量记录

### 实现方案
- 函数开头统一 `now := time.Now()`，后续 `AverageReport`/`AverageGPUReports` 使用同一时间戳
- 基于 `Records.Items()` 数量预分配 slice 容量
- `unique`/`gpuUnique` dedup map 预设容量
- 替换 `Create` 为 `CreateInBatches(..., 256)`

### 修改文件
- `api/Common.go` — 新增常量 `reportDrainWriteBatchSize = 256`，重写 `SaveClientReportToDB`

### 验收
- `go test ./api ./utils -count=1` → ok
- `go test ./... -count=1` → 27 packages, 全部 ok
- 行为兼容：空 filtered 删除 cache、平均聚合策略不变

### 残留风险
- GPU 多设备时 `len(items)` 只是保守起点，实际可能超过预分配容量（append 会自然扩容，影响极小）
- raw records 表仍保留 dedup 逻辑

---

## 2026-05-11 回修记录

### P3: GPU keyset WHERE 参数顺序错误

- **发现时间**: 2026-05-11
- **涉及函数**: `migrateGPURecords`
- **问题**: WHERE 子句有 10 个 `?`，但参数顺序错了：
  - 原本：`lastClient, lastClient, lastDeviceIndex, lastClient, ...` — `client = ?` 被传入了 `lastClient` 两次，`device_index > ?` 被传入了 `lastClient`
  - 导致第二页翻页时条件错误，同 client + 同 device_index 下按 device_name 翻页时可能漏迁
- **修复**: 更正参数顺序：
  ```go
  // clause 1: client = ?
  lastClient,
  // clause 2: client = ? AND device_index > ?
  lastClient, lastDeviceIndex,
  // clause 3: client = ? AND device_index = ? AND device_name > ?
  lastClient, lastDeviceIndex, lastDeviceName,
  // clause 4: client = ? AND device_index = ? AND device_name = ? AND time > ?
  lastClient, lastDeviceIndex, lastDeviceName, lastTime,
  ```
- **修改文件**: `database/records/records.go` (keyset WHERE 参数顺序)
- **新增测试**: `TestMigrateGPURecordsKeysetPaginatesByDeviceName` — 构造 4106 个同 client + 同 device_index + 不同 device_name 的 GPU 旧记录，验证跨页全部迁移
- **验证**: `go test ./database/records -count=1` → PASS (7 tests)

### P4: cycleTrafficCache TTL 边界不明确

- **发现时间**: 2026-05-11
- **涉及函数**: `cycleTrafficTotals`
- **问题**: `time.Until(end)` 当 reset window 已过或非常接近当前时间时返回 0 或负数，`go-cache` 对 <=0 TTL 行为不明确（可能变成默认过期或永不过期）
- **修复**: TTL <= 1 秒时不写入缓存，直接返回计算结果：
  ```go
  ttl := time.Until(end)
  if ttl <= time.Second {
      return cycleUp, cycleDown  // 不缓存，避免残留
  }
  cycleTrafficCache.Set(cacheKey, ..., ttl)
  ```
- **修改文件**: `api/jsonRpc/common.go`
- **新增测试**: 覆盖 nil report、unknown reset type、TTL > 1s 正常缓存、window TTL 计算
- **验证**: `go test ./api/jsonRpc -count=1` → ok

### P1: SQLite 单连接下 rolling batch 死锁（critical）

- **发现时间**: 2026-05-11
- **涉及函数**: `migrateOldRecords`, `migrateGPURecords`
- **问题**: 上一轮 rolling batch 在 `flushGroup()` 内部检测 batch 满 256 时调用 `flushBatch()` 写 DB，但此时 rows 尚未关闭（还在 `rows.Next()` 循环内）。SQLite 单连接 (`SetMaxOpenConns(1)`) 下，读游标未关闭时写 DB 会抢同一个连接导致死锁。
- **修复方案**:
  - 改为 keyset pagination 分页读取，每页 `recordCompactionReadPageSize=4096` 条原始记录
  - 每页读取完成后 `rows.Close()` 再 `flushBatch()` 写 DB
  - 用 `pendingClient/pendingSlot/pendingGroup` 跨页携带未完成的 group
  - 组只在其边界被检测到时才 emit（完整组才写入 batch）
  - DB 写操作永远不会在 rows 未关闭时执行
- **修改文件**: `database/records/records.go` (重写两个迁移函数)
- **新增测试**:
  - `TestMigrateOldRecordsBatchFlushDoesNotDeadlockWithSingleSQLiteConnection` — 插入 `batchSize+5` 个不同 client 的旧记录，验证 batch flush 不死锁
  - `TestMigrateGPURecordsBatchFlushDoesNotDeadlockWithSingleSQLiteConnection` — 同上针对 GPU 迁移
- **验证**: `go test ./database/records -count=1` → PASS (6 tests)

### P2: TestMigrateOldRecordsCrossBoundary 时间相关 flaky

- **问题**: 原测试用 `slot.Add(10 * time.Minute)` 在某些分钟下会晚于 `deleteBefore=now-5h`，导致本应删除的记录未被删除
- **修复**: 将旧 slot 从 `now-5h` 改为 `now-6h`（按 15min 取整），所有 `slot.Add(1..13)` 的记录严格早于 `now-5h`，消除边缘情况
- **修改文件**: `database/records/records_test.go`

---

## 2026-05-10 原始优化记录

### Task 1: SaveClientReportToDB 空缓存清理

- **ID**: T1
- **状态**: done
- **修改文件**: `api/Common.go:100-103`
- **事实依据**: 当 filtered 为空时（无最近1分钟报告），原代码执行 `Records.Set(uuid, filtered, ...)` 会把空 slice 续期，导致离线客户端长期参与全量遍历
- **实现内容**: `if len(filtered) == 0 { Records.Delete(uuid); continue }` — 无最近数据时删除缓存 entry
- **测试结果**: `go test ./api/... -count=1` → ok

---

### Task 2: compaction 无界 compacted slice → 内存峰值 + SQLite 死锁

- **ID**: T2
- **状态**: done (已回修)
- **修改文件**:
  - `database/records/records.go` (migrateOldRecords, migrateGPURecords 完全重写为分页)
  - `database/records/records_test.go` (原有 2 测试 + 新增 2 batch flush 测试)
- **最终实现内容**:
  - `recordCompactionReadPageSize = 4096` 分页读取 raw records
  - keyset pagination: 游标 = `(lastClient, lastTime)`，避免 offset 大表扫描
  - 每页 `rows.Close()` 后才 `flushBatch()` 写 DB（保证 SQLite 单连接不死锁）
  - `pendingClient/pendingSlot/pendingGroup` 跨页携带未完成 group
  - 组在边界检测后才 emit（完整组才进 batch）
  - `compactedBatch` 有上界（每批 256 条后 flush），内存有界
- **测试结果**: `go test ./database/records -count=1` → PASS (6 tests)
  - `TestCompactRecord` → PASS
  - `TestMigrateOldRecordsDoesNotDeadlockWithSingleSQLiteConnection` → PASS
  - `TestMigrateOldRecordsBatchFlushDoesNotDeadlockWithSingleSQLiteConnection` → PASS (新增)
  - `TestMigrateGPURecordsBatchFlushDoesNotDeadlockWithSingleSQLiteConnection` → PASS (新增)
  - `TestMigrateOldRecordsCrossBoundary` → PASS (flaky 修复)
  - `TestMigrateGPURecordsGroupsByDevice` → PASS

---

### Task 3: AverageReport / AverageGPUReports 重复排序

- **ID**: T3
- **状态**: done
- **修改文件**: `utils/utils.go` (AverageReport 重写 + 新增辅助函数)
- **实现内容**: 提取字段到 `[]float32`/`[]int64` 后排序求 top-k，13 个字段各只分配一次小类型 slice
- **测试结果**: `go test ./utils -count=1` → PASS

---

### Task 5: WebSocket keepalive/read deadline

- **ID**: T5
- **状态**: done (部分)
- **修改文件**: `api/ws.go:126-136`
- **实现内容**: 读循环加 60s read deadline，stale 连接自动断开
- **测试结果**: `go test ./api/... -count=1` → ok

---

### Task 7: 单 key getter 减少 map copy

- **ID**: T7
- **状态**: done
- **修改文件**: `ws/existingConnection.go` + 3 个 caller
- **实现内容**: 新增 `GetConnectedClient(uuid)`，替换 3 处单 key 查找
- **测试结果**: `go test ./ws ./api/client ./api/terminal ./utils/renewal -count=1` → ok

---

### Task 8: DataMasking Levenshtein early exit

- **ID**: T8
- **状态**: done
- **修改文件**: `utils/utils.go` (重写 similarity + 新增 levenshteinEarlyExit)
- **测试结果**: `go test ./utils -count=1` → PASS

---

### 核对结论（跳过/待定项）

| ID | 核对结论 |
|----|----------|
| T4 GetAllOnlineUUIDs 锁粒度 | skip：RLock+条件升级方案存在 data race，正确实现过于复杂 |
| T6 cloneHiddenClientMap | skip：第二次 clone 有隔离意义，不能删 |
| postPresenceStates timer | skip：原清单描述有误，代码已有 generation 防竞态，无 timer 泄漏 |

---

### 全量测试结果

```
cd /Users/ningmeng/Desktop/test/wait-main
go test ./database/records -count=1   # 7 tests, 全部 PASS
go test ./utils -count=1               # PASS
go test ./ws -count=1                 # PASS
go test ./... -count=1                 # 27 packages, 全部 ok
```