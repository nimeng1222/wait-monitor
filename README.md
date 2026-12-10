# wait-monitor

## License notice

This repository is distributed under the MIT License.

It may include both:
- code derived from upstream projects released under permissive open-source licenses, including MIT-licensed components; and
- original code, branding, packaging, release workflow changes, and other modifications added in this repository.

Copyright in upstream-derived portions remains with their respective upstream authors. Copyright in original additions and modifications made in this repository remains with their respective contributors.

When redistributing this project or derivative builds, keep the applicable copyright notices, license text, and attribution files such as `LICENSE` and `NOTICE`.

## 中文（默认）

### 项目介绍

wait-monitor 是一个轻量级、自托管的服务器监控系统，由服务端与 Agent 组成。你可以通过 Web 界面查看服务器状态、资源使用情况与在线状态。

### 功能特性

- **实时监控**：CPU、内存、磁盘、网络流量、在线状态，服务端主动推送，秒级刷新
- **告警通知**：离线、负载、到期续费提醒，可配置通知渠道
- **账单管理**：节点价格、计费周期、剩余价值与续费提醒
- **Ping 拨测**：ICMP / TCP / HTTP 任务与网络质量图表
- **API 模型监控**：监控 OpenAI 兼容中转站的模型可用率、延迟与故障状态，登录后可在前台查看
- **账户安全**：登录限流、2FA、OAuth SSO、审计日志
- **安装安全**：安装脚本对二进制做 SHA-256 + ECDSA 签名校验，校验失败拒绝安装

### 部署教程

#### 隐私与访问控制

公开模式仍可显示 CPU、系统/内核版本、负载等非隐藏节点信息；主机名、IP、私有备注和
节点凭据不在公开 DTO 中。私有站点只允许管理员或有效分享凭据读取仪表盘，Agent Token
仅用于节点上报与自身任务，不能解锁私有站点。

GeoIP 默认关闭，默认提供商为本地 MaxMind 数据库。使用 ipinfo.io / geojs.io 需另外开启
“允许向第三方 GeoIP 服务发送节点 IP”；升级前已配置远程提供商的实例也需要显式开启。
非公网地址不会发送给这些提供商，旧版明文 HTTP 的 ip-api 集成已停用。

浏览器外部汇率查询也默认关闭；节点原币种价格照常显示。需要人民币换算时，可在
“基础设置 → 归属地与外部查询”中单独开启，开启后汇率服务会看到访客出口 IP。
Agent 的外部 IP 发现有独立的默认关闭选项，详见 Agent README。

部署到公网时请通过 HTTPS 反向代理访问管理界面；页面通过 HTTP 登录会明文传输密码和会话。

#### 1) 一键脚本部署（推荐）

```bash
tmpdir="$(umask 077 && mktemp -d)"
curl --proto '=https' --proto-redir '=https' --tlsv1.2 -fsSL \
  https://raw.githubusercontent.com/nimeng1222/wait-release/v0.1.80/install-wait.sh \
  -o "${tmpdir}/install-wait.sh"
sudo bash "${tmpdir}/install-wait.sh"
rm -rf "${tmpdir}"
```

脚本提供交互菜单：安装 / 升级 / 卸载 / 查看状态与日志 / 重启 / 停止。

#### 2) Docker 部署（本地自建镜像）

> 说明：`wait-release` 统一发布流程目前仅分发已签名的 Linux 二进制，不自动发布公开的 `wait-monitor` 预构建镜像。如需容器运行，请下载对应架构二进制放到仓库目录后基于 `Dockerfile` 本地构建：

```bash
mkdir -p ./data
docker build -t wait-monitor:local .

docker run -d \
  -p 25774:25774 \
  -v $(pwd)/data:/app/data \
  --name wait \
  wait-monitor:local
```

查看默认账号密码：

```bash
docker logs wait
```

访问：`http://<your_server_ip>:25774`

#### 3) 二进制部署

1. 打开公开 Releases 页面下载对应系统二进制（并校验 `.sig` / `SHA256SUMS.txt`）：`https://github.com/nimeng1222/wait-release/releases`
2. 赋予可执行权限并启动：

```bash
chmod +x wait
./wait server -l 0.0.0.0:25774
```

访问：`http://<your_server_ip>:25774`

### 环境变量

| 变量 | 说明 | 默认值 |
|------|------|--------|
| `WAIT_LISTEN` | 服务端监听地址 | `0.0.0.0:25774` |
| `WAIT_CORS_ALLOWLIST` | 允许跨域访问的 Origin 列表，逗号分隔，例如 `https://panel.example.com,https://ops.example.com`。仅在面板设置中开启 CORS 时生效。未设置时，所有跨域请求均被拒绝。 | 空（拒绝所有跨域） |
| `WAIT_WS_DISABLE_ORIGIN` | 设为 `true` 可禁用所有 WebSocket Origin 校验（仅限调试） | `false` |
| `WAIT_ENABLE_CLOUDFLARED` | 设为 `true` 随服务启动 Cloudflare Tunnel（需配合 `WAIT_CLOUDFLARED_TOKEN`） | `false` |
| `WAIT_CLOUDFLARED_TOKEN` | Cloudflare Tunnel 的 token，`WAIT_ENABLE_CLOUDFLARED=true` 时必填 | 空 |
| `WAIT_SECRET_ENCRYPTION_KEY` | 用于加密中转站 API Key 的 32 字节密钥（标准 Base64）；未设置时自动生成本地密钥文件 | 空 |
| `WAIT_SECRET_KEY_FILE` | 自动生成/读取密钥文件的路径 | SQLite 数据库目录下的 `.wait-secrets.key` |

下载备份和脱敏导出时，中转站 API Key 密文与本地加密密钥都会被排除；从备份恢复后需在“综合监控 → API 模型”中重新填写 API Key。

### Agent 心跳间隔兼容行为

Agent 上报数据时可携带 `heartbeat_interval` 字段（单位秒），服务端据此动态推导 liveness 超时：

- 公式：`readWait = clamp(heartbeat_interval × 3, 11s, 5min)`
- 旧 Agent 不发送此字段时，服务端 fallback 为 11s（与旧版行为一致）
- 旧服务端会忽略此字段，不受影响

### 混合版本部署兼容矩阵

| 组合 | 状态 | 说明 |
|------|------|------|
| 新服务端 + 新 Agent | 安全 | 所有新特性可用 |
| 新服务端 + 旧 Agent | 安全 | liveness fallback 11s，旧 agent 无 `heartbeat_interval`，行为与旧版一致 |
| 旧服务端 + 新 Agent | 安全 | 旧服务端忽略 `heartbeat_interval`，agent 行为不受影响 |
| 新服务端 + CORS 开启但未设 `WAIT_CORS_ALLOWLIST` | 有风险 | 所有跨域请求被拒绝。升级后需设置 `WAIT_CORS_ALLOWLIST` |

---

## English

### Project Introduction

wait-monitor is a lightweight, self-hosted server monitoring system composed of a server and agents. It provides a Web dashboard for status, resource usage, and availability.

### Features

- **Real-time monitoring** — CPU, memory, disk, network traffic and online status, pushed by the server with sub-second refresh
- **Alerting** — offline, load and renewal-due notifications with configurable channels
- **Billing** — node pricing, billing cycles, remaining value and renewal reminders
- **Ping probes** — ICMP / TCP / HTTP tasks with network-quality charts
- **API model monitoring** — availability, latency, and failure states for models exposed by OpenAI-compatible relays, with a signed-in status view
- **Account security** — login rate-limiting, 2FA, OAuth SSO, audit logs
- **Install security** — the installer verifies SHA-256 checksums and ECDSA signatures, refusing to install on mismatch

### Deployment Guide

#### 1) One-click install script (recommended)

```bash
tmpdir="$(umask 077 && mktemp -d)"
curl --proto '=https' --proto-redir '=https' --tlsv1.2 -fsSL \
  https://raw.githubusercontent.com/nimeng1222/wait-release/v0.1.80/install-wait.sh \
  -o "${tmpdir}/install-wait.sh"
sudo bash "${tmpdir}/install-wait.sh"
rm -rf "${tmpdir}"
```

The script opens an interactive menu: install / upgrade / uninstall / status & logs / restart / stop.

#### 2) Docker deployment (local build)

> Note: the `wait-release` unified pipeline publishes signed Linux binaries and does not publish a prebuilt public `wait-monitor` container image. To run in Docker, place the release binary alongside `Dockerfile` and build locally:

```bash
mkdir -p ./data
docker build -t wait-monitor:local .

docker run -d \
  -p 25774:25774 \
  -v $(pwd)/data:/app/data \
  --name wait \
  wait-monitor:local
```

Check default credentials:

```bash
docker logs wait
```

Open: `http://<your_server_ip>:25774`

#### 3) Binary deployment

1. Download your OS binary from the public Releases page (and verify `.sig` / `SHA256SUMS.txt`): `https://github.com/nimeng1222/wait-release/releases`
2. Make it executable and run:

```bash
chmod +x wait
./wait server -l 0.0.0.0:25774
```

Open: `http://<your_server_ip>:25774`

### Environment Variables

| Variable | Description | Default |
|----------|-------------|---------|
| `WAIT_LISTEN` | Server listen address | `0.0.0.0:25774` |
| `WAIT_CORS_ALLOWLIST` | Comma-separated allowed origins for cross-origin browser access, e.g. `https://panel.example.com,https://ops.example.com`. Only effective when CORS is enabled in panel settings. When unset, all cross-origin requests are rejected. | empty (reject all cross-origin) |
| `WAIT_WS_DISABLE_ORIGIN` | Set to `true` to disable all WebSocket Origin validation (debug only) | `false` |
| `WAIT_ENABLE_CLOUDFLARED` | Set to `true` to start a Cloudflare Tunnel alongside the server (requires `WAIT_CLOUDFLARED_TOKEN`) | `false` |
| `WAIT_CLOUDFLARED_TOKEN` | Cloudflare Tunnel token, required when `WAIT_ENABLE_CLOUDFLARED=true` | empty |
| `WAIT_SECRET_ENCRYPTION_KEY` | Standard-Base64 32-byte key used to encrypt relay API keys; when unset, a local key file is generated | empty |
| `WAIT_SECRET_KEY_FILE` | Path used to generate/read the local encryption key | `.wait-secrets.key` beside the SQLite database |

Downloaded backups and sanitized exports exclude both relay API-key ciphertext and the local encryption key. Re-enter relay API keys under **Service Monitoring → API Models** after restoring a backup.

### Agent Heartbeat Interval Compatibility

Agents may include a `heartbeat_interval` field (in seconds) when reporting. The server uses it to compute liveness timeout dynamically:

- Formula: `readWait = clamp(heartbeat_interval × 3, 11s, 5min)`
- When old agents omit this field, the server falls back to 11s (same as legacy behavior)
- Old servers ignore the field — no impact

### Agent CLI Flags

| Flag | Description | Default |
|------|-------------|---------|
| `--ws-max-retries` / `-r` | Max WebSocket reconnect attempts. `-1` for unlimited. | `-1` |
| `--task-result-max-retries` | Max task result upload retry attempts (negative values use the safe default; capped at `20`). | `5` |
| `--reconnect-interval` / `-c` | Reconnect backoff interval in seconds | `5` |
| `--interval` / `-i` | Data collection interval in seconds | `1.0` |

### Mixed-version Deployment Compatibility

| Combination | Status | Notes |
|-------------|--------|-------|
| New server + New agent | Safe | All new features available |
| New server + Old agent | Safe | Liveness falls back to 11s; old agent has no `heartbeat_interval` |
| Old server + New agent | Safe | Old server ignores `heartbeat_interval`; agent behavior unchanged |
| New server + CORS enabled without `WAIT_CORS_ALLOWLIST` | Risk | All cross-origin requests rejected. Set `WAIT_CORS_ALLOWLIST` after upgrade |
