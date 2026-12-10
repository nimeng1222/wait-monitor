# wait-monitor

## 中文（默认）

### 项目介绍

wait-monitor 是一个轻量级、自托管的服务器监控系统，由服务端与 Agent 组成。你可以通过 Web 界面查看服务器状态、资源使用情况与在线状态。

### 部署教程

#### 1) 一键脚本部署（原版）

```bash
tmpdir="$(umask 077 && mktemp -d)"
curl --proto '=https' --proto-redir '=https' --tlsv1.2 -fsSL \
  https://raw.githubusercontent.com/nimeng1222/wait-release/v0.1.80/install-wait.sh \
  -o "${tmpdir}/install-wait.sh"
sudo bash "${tmpdir}/install-wait.sh"
rm -rf "${tmpdir}"
```

#### 2) Docker 部署（本地自建镜像）

> 说明：`wait-release` 目前仅发布已签名的 Linux 二进制，不提供预构建的公开 `wait-monitor` 容器镜像；如需容器部署，请基于仓库 `Dockerfile` 本地构建。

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

1. 打开公开 Releases 页面下载对应系统二进制：`https://github.com/nimeng1222/wait-release/releases`
2. 赋予可执行权限并启动：

```bash
chmod +x wait
./wait server -l 0.0.0.0:25774
```

访问：`http://<your_server_ip>:25774`

---

## English

### Project Introduction

wait-monitor is a lightweight, self-hosted server monitoring system composed of a server and agents. It provides a Web dashboard for status, resource usage, and availability.

### Deployment Guide

#### 1) One-click install script (original)

```bash
tmpdir="$(umask 077 && mktemp -d)"
curl --proto '=https' --proto-redir '=https' --tlsv1.2 -fsSL \
  https://raw.githubusercontent.com/nimeng1222/wait-release/v0.1.80/install-wait.sh \
  -o "${tmpdir}/install-wait.sh"
sudo bash "${tmpdir}/install-wait.sh"
rm -rf "${tmpdir}"
```

#### 2) Docker deployment (local build)

> Note: `wait-release` publishes signed Linux binaries and does not publish a prebuilt public `wait-monitor` container image. Build locally from the repository `Dockerfile` if you need Docker.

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

1. Download your OS binary from the public Releases page: `https://github.com/nimeng1222/wait-release/releases`
2. Make it executable and run:

```bash
chmod +x wait
./wait server -l 0.0.0.0:25774
```

Open: `http://<your_server_ip>:25774`
