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

### 部署教程

#### 1) 一键脚本部署（原版）

```bash
curl -fsSL https://raw.githubusercontent.com/nimeng1222/wait-monitor/main/install-wait.sh -o install-wait.sh
chmod +x install-wait.sh
sudo ./install-wait.sh
```

#### 2) Docker 部署（原版）

```bash
mkdir -p ./data

docker run -d \
  -p 25774:25774 \
  -v $(pwd)/data:/app/data \
  --name wait \
  ghcr.io/wait/wait:latest
```

查看默认账号密码：

```bash
docker logs wait
```

访问：`http://<your_server_ip>:25774`

#### 3) 二进制部署（原版）

1. 打开 Releases 页面下载对应系统二进制：`https://github.com/nimeng1222/wait-monitor/releases`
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
curl -fsSL https://raw.githubusercontent.com/nimeng1222/wait-monitor/main/install-wait.sh -o install-wait.sh
chmod +x install-wait.sh
sudo ./install-wait.sh
```

#### 2) Docker deployment (original)

```bash
mkdir -p ./data

docker run -d \
  -p 25774:25774 \
  -v $(pwd)/data:/app/data \
  --name wait \
  ghcr.io/wait/wait:latest
```

Check default credentials:

```bash
docker logs wait
```

Open: `http://<your_server_ip>:25774`

#### 3) Binary deployment (original)

1. Download your OS binary from Releases: `https://github.com/nimeng1222/wait-monitor/releases`
2. Make it executable and run:

```bash
chmod +x wait
./wait server -l 0.0.0.0:25774
```

Open: `http://<your_server_ip>:25774`
