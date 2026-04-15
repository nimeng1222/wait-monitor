# Wait × Komari 差异分析 & 改造规划

> 生成日期：2026/04/14
> 状态：**进行中 — 阶段二进行中**

---

## 一、相似点诊断

### 1.1 项目结构（100% 相似）

| 层级 | Komari | Wait |
|---|---|---|
| 后端 | `komari-main` | `wait-main` |
| 前端 | `komari-web-radix` | `wait-web-radix` |
| Agent | `komari-agent-main` | `wait-agent-main` |
| 文档 | `komari-document-main` | `wait-document-main` |

内部目录结构完全一致：`api/`、`database/`、`monitoring/`、`components/`、`pages/admin/` 层级对应。

### 1.2 最高相似度区域

| 相似度 | 区域 |
|---|---|
| 95%+ | 组件库（DStatusCard、PriceTags、MiniPingChart 等）、14个Context、i18n结构、API路径、CSS变量体系 |
| 80~95% | 订阅管理UI、menuConfig.json、xterm.js终端、dnd-kit拖拽 |
| 50~80% | 整体色彩感受、文案语气、文档站结构 |

### 1.3 不易察觉的相似点

- `wait-theme.json` 变量 key 体系与 `komari-theme.json` 相同
- 默认端口 25774、service 名 `komari-agent`、数据路径 `./data/komari.db`
- favicon 和 logo 中的 "Komari" 文字
- 组件源码注释中的 "Komari" 字样

---

## 二、差异化改造方向

| 维度 | Komari 风格 | Wait 差异化方向 |
|---|---|---|
| 主色调 | 冷调深蓝 | Teal / Cyan 系列 |
| 卡片质感 | 硬朗边框 + flat | 柔和阴影 + 微圆角 + 玻璃态 |
| 状态色 | 纯红/绿/蓝 | 低饱和：珊瑚红、鼠尾草绿 |
| 字体 | 系统字体 | DM Sans / Geist |
| 产品定位 | 通用服务器监控 | **订阅成本管理 + 监控** 双核心 |
| 订阅视图 | admin菜单下的table | 首页可见模块 + 时间轴 + 成本预测 |
| 术语 | 节点、客户端、代理 | 服务器、接入、探针 |
| 文案语气 | 技术工具感 | 轻量 SaaS 服务感 |

---

## 三、分阶段实施计划

### 阶段一：品牌脱敏 & 视觉基调确立（P0 — 必须先行）

**目标**：消除所有 Komari 直接引用，建立 Wait 独立品牌感知

**改动范围**：
- 全局搜索替换 `komari` → `wait`（文件名、源码注释、变量名、数据库字段）
- 替换 logo、favicon、manifest PWA 配置
- 重写 `wait-theme.json` 色调方案（Teal/Cyan 替代蓝色）
- 调整 `global.css` CSS 变量：`--accent-*` 从蓝色系改为青绿色系
- 修改默认端口显示及品牌入口页
- `komari-agent` service 名改为 `wait-agent`，`data/komari.db` 改为 `data/wait.db`

| 项目 | 内容 |
|---|---|
| **优先级** | P0 |
| **预期收益** | 法律风险消除，视觉感知脱离 Komari |
| **潜在风险** | 数据库路径迁移需数据兼容；agent service 名影响已有部署 |
| **预估成本** | 低 |

**验收标准**：
- [ ] 源码中无 "komari" 字符串（除 LICENSE/NOTICE）
- [ ] PWA manifest 显示 Wait 品牌
- [ ] 启动日志无 komari 相关字样

---

### 阶段二：订阅管理功能深化（首页整合）（P1）

**目标**：让订阅管理成为 Wait 首页的核心可见模块

**改动范围**：
- `Index.tsx`（首页）：顶部增加续费概览模块（`RenewalAlertBanner`）
- 新增 `components/admin/RenewalAlert.tsx`（预警卡片）
- 新增 `components/admin/CostOverview.tsx`（成本统计）
- 重构 `subscription.tsx`：时间轴视图 + 绑定节点 + 成本预测
- 新增 `GET /api/admin/subscription/forecast` 接口
- `menuConfig.json`：提升"订阅续费"菜单权重

| 项目 | 内容 |
|---|---|
| **优先级** | P1 |
| **预期收益** | 订阅管理从功能点升级为产品主线特性 |
| **潜在风险** | 新 API 需向后兼容 |
| **预估成本** | 中 |

---

### 阶段三：UI 组件体系升级（P2）

**目标**：建立 Wait 自己的设计语言

**改动范围**：
- `DStatusCard` → `HealthCard`（重命名 + 玻璃态效果）
- `PriceTags` → `BillingBadge`（贴合订阅语境）
- 统一卡片圆角、阴影变量（`--card-radius`、`--card-shadow`）
- 引入 Google Fonts（DM Sans）
- Radix UI `--radius` 统一为 `0.5rem`

| 项目 | 内容 |
|---|---|
| **优先级** | P2 |
| **预期收益** | 视觉差异化显著 |
| **潜在风险** | 样式覆盖需回归测试 |
| **预估成本** | 中 |

---

### 阶段四：文案语气 & i18n 重构（P2）

**目标**：产品语言与视觉风格统一

**改动范围**：
- i18n key：`client` → `server`，`agent` → `probe`，`node` → `instance`
- 新增订阅专属文案 namespace：`subscription.*`
- UI 提示语优化，订阅场景用语

| 项目 | 内容 |
|---|---|
| **优先级** | P2 |
| **潜在风险** | i18n key 重命名需全量翻译更新 |
| **预估成本** | 低~中 |

---

### 阶段五：文档站差异化（P3）

**目标**：文档站与产品视觉统一

**改动范围**：
- VitePress 主题色覆盖为 Wait Teal 色系
- 首页 hero 文案替换
- 文档导航结构调整
- favicon / public 资源替换

| 项目 | 内容 |
|---|---|
| **优先级** | P3 |
| **预估成本** | 低 |

---

## 当前进度

```
[已完成] 阶段一：品牌脱敏 & 视觉基调确立
[已完成] 阶段二：订阅管理功能深化（首页整合）
[已完成] 阶段三：UI 组件体系升级（dstatus 风格重设计）
[待启动] 阶段四：文案语气 & i18n 重构
[待启动] 阶段五：文档站差异化
```

### 阶段一完成清单

**代码层面（已完成）：**
- [x] wait-main：所有 Go 源码 `komari` → `wait`（含 backup 文件名、2FA issuer、gorm logger 别名）
- [x] wait-main：workflow 文件二进制名 `komari` → `wait`（build/release/docker/deploy）
- [x] wait-main：`install-komari.sh` → `install-wait.sh`，脚本内路径/变量全部替换
- [x] wait-agent-main：`install.sh` 所有 komari 路径/变量 → wait
- [x] wait-agent-main：warn_windows.go 帮助 URL 更新
- [x] wait-web-radix：全部 src 源码无 `komari` 字符串
- [x] wait-document：agent-mikrotik.md RouterOS 脚本名全部替换
- [x] wait-main：README × 4 版本全部更新（图片 URL、docker name、binary name、文档链接）

**视觉层面（已完成）：**
- [x] global.css：accent `#3b82f6` → `#14b8a6`（--ring、--sidebar-ring、--sidebar-primary）
- [x] global.css：admin 面板 `--admin-accent` `#3b82f6` → `#14b8a6`，浅色背景同步调整
- [x] global.css：CPU 进度条 `#60a5fa` → `#2dd4bf`
- [x] global.css：chart-1 CPU 颜色 `#3b82f6` → `#14b8a6`
- [x] AdminPanelBar.tsx：品牌渐变 `#3b82f6→#6366f1` → `#14b8a6→#06b6d4`（teal→cyan）
- [x] AdminPanelBar.tsx：所有 `#3b82f6` 硬编码替换为 `#14b8a6`
- [x] NavBar.tsx：首页标题渐变 `blue→indigo` → `teal→cyan`
- [x] DStatusCard.tsx：箭头图标 `text-blue-500` → `text-teal-500`
- [x] Loading.css：`--loading-blue` → `--loading-teal`
- [x] UploadDialog.tsx：进度条渐变 `blue-500→blue-600` → `teal-500→teal-600`
- [x] index.html + public/manifest.json：PWA theme-color `#2563eb` → `#14b8a6`
- [x] vite.config.ts：PWA theme-color 更新

---

### 阶段二完成清单

- [x] 新增 `RenewalAlerts.tsx` 组件（首页续费预警横幅 + 成本概览卡）
- [x] `Index.tsx`：导入并插入 `<RenewalAlerts />`，位置在 Callouts 之后、统计卡片之前
- [x] `menuConfig.json`：订阅菜单提前至第二位（紧跟服务器节点）
- [x] 阶段二核心：首页可见订阅成本信息，无需登录 admin 即可感知产品主线

### 阶段三完成清单

- [x] `DStatusCard.tsx` → `HealthCard.tsx`（新建，保留旧文件至所有引用迁移完成）
- [x] `HealthCard`：玻璃态卡片（`backdrop-filter: blur(12px)`、`color-mix` 透明度背景）
- [x] `HealthCard`：顶部 teal→cyan 渐变装饰细条，在线/离线状态变色
- [x] `HealthCard`：阴影体系升级为分层设计（在线/离线不同强度）
- [x] `PriceTags.tsx`：新增命名导出 `BillingBadge`（`export { PriceTags as BillingBadge }`）
- [x] `Node.tsx`：导入更新为 `HealthCard` + `BillingBadge`，JSX 使用处全部替换
- [x] `NodeTable.tsx`：导入更新为 `BillingBadge`，JSX 使用处替换
- [x] `admin/index.tsx`：导入更新为 `BillingBadge`，JSX 使用处替换
- [x] 删除旧的 `DStatusCard.tsx`
- [x] 全项目无 `DStatusCard` 残留引用
- [x] global.css：dstatus 暗色卡片 `#111d32`，亮色背景 `#f8fafc`，CSS 变量体系完善
- [x] global.css：新增 `--glass-blur`/`--glass-bg`/`--glass-border` 玻璃态变量，`--progress-bg-color` 进度条背景
- [x] global.css：添加 dstatus 动画 keyframes（slideDown / fadeIn / slideInRight）
- [x] global.css：`--radius: 0.5rem`（`rounded-xl`），边框收紧
- [x] HealthCard.tsx：顶部 teal→cyan 渐变状态条，使用 CSS 变量
- [x] HealthCard.tsx：离线遮罩改为圆角卡片 + 半透明模糊
- [x] HealthCard.tsx：状态圆点带 ring 效果（在线/离线）
- [x] NodeDisplay.css：重写，控制栏 dstatus 风格（卡片+阴影），搜索框聚焦态，`server-card-grid` 响应式网格
- [x] Node.tsx：NodeGrid 容器改用 `server-card-grid` class
- [x] Footer.tsx：dstatus 风格（居中、紧凑、单行）
- [x] RenewalAlerts.tsx：多币种 → 实时汇率折算人民币（¥CNY）统一显示
- [x] RenewalAlerts.tsx：`fetchRates()` frankfurter.app EUR→CNY 链式换算
- [x] RenewalAlerts.tsx：`toCNY()` 符号映射（$/€/£/₩/₽/₹ → ISO code），失败回退原值
- [x] RenewalAlerts.tsx：成本概览卡横向单卡（月/年/项），多币种底部 Badge 列表
- [x] RenewalAlerts.tsx：`CostDetailDialog` 全币种 CNY 明细 + 原始金额参考
- [x] Vite build 验证通过（4.97s，无新增错误）

### 阶段三补充（dstatus 风格参考）

参考 https://github.com/fev125/dstatus + https://demo.vps.mom/：
- 主色调：teal `#14b8a6`（已有），暗色卡片 `#111d32`
- 字体：系统字体栈（已有）
- 布局：固定 Header → Stats Bar → Filter Bar → Card Grid → Footer
- 组件：`rounded-lg`（0.5rem），`server-card-grid` 响应式 1→2→3→4 列
- 玻璃态：可选 `backdrop-filter: blur(12px)`
- Badge 三级：empty / normal / warning
- Toast 通知右上角，从右侧滑入

### 阶段四完成清单

- [x] `zh_CN.json`：统一"节点" → "服务器"，`admin.nodeTable.nodeList` = "服务器列表"
- [x] `zh_CN.json`：新增 `search.placeholder` = "搜索服务器名称、地区、系统..."
- [x] `zh_CN.json`：新增 `search.results/no_results/try_different` 搜索提示文案
- [x] `zh_CN.json`：新增 `nodes.title/total/empty` 首页服务器统计文案
- [x] `zh_CN.json`：新增 `view.mode` = "显示模式"
- [x] `zh_CN.json`：新增 `subscription.renewal_alert_expired/expiring/monthly_cost_label/yearly/items`
- [x] `zh_CN.json`：修复 `exec/ping/notification/sessions/logs` 标题文案
- [x] `en/ja_JP/id_ID/zh_TW` 同步更新所有新增 key
- [x] `RenewalAlerts.tsx` 使用 `t("subscription.*")` key，无硬编码中文
- [x] 5 个语言文件 JSON 全部验证通过

### 阶段五完成清单

- [x] `.vitepress/styles/custom.css` 新建：VitePress teal 品牌色（`#14b8a6`），暗色 `#111d32` 卡片背景，Navbar 玻璃态，Sidebar 样式，Hero 渐变文字，Feature 卡片 hover 效果，代码块/表格/dark mode 全面覆盖
- [x] `.vitepress/config.mts`：导入 `custom.css`，移除 Google AdSense scripts，新增 footer/description，GitHub 链接更新
- [x] `index.md`：首页 Hero 文案更新（"轻量级服务器监控 + 订阅续费管理"），Feature 扩展为 6 项，新增"订阅续费管理"和"实时告警"特性
- [x] 移除社区文档中冗余的 smtp_gmail.md 条目（已在 sidebar 中正确引用）
- [x] 文档站命名规范：统一 "节点" → "服务器"、"Agent" → "探针"（待后续内容页更新）

---

## 项目模块对应关系

| 模块 | 路径 | 当前状态 |
|---|---|---|
| 后端 | `/Users/ningmeng/Downloads/wait-main/` | 含订阅管理 CRUD API |
| 前端 | `/Users/ningmeng/Downloads/wait-web-radix/` | 含 subscription.tsx ~577行 |
| Agent | `/Users/ningmeng/Downloads/wait-agent-main/` | 探针，与 komari-agent 代码高度一致 |
| 文档 | `/Users/ningmeng/Downloads/wait-document-main/` | VitePress，与 komari-document 结构一致 |
