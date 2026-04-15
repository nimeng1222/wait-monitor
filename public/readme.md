# public / defaultTheme

## 中文（默认）

### 项目介绍

该目录用于存放 wait-monitor 服务端提供的静态资源，尤其是默认前端主题文件（`defaultTheme`）。

### 部署教程

1. 在前端仓库构建产物：

```bash
cd /path/to/wait-web
npm install
npm run build
```

2. 将前端构建结果复制到后端：

```bash
cp -r dist /path/to/wait-main/public/defaultTheme
```

3. 确保 `public/defaultTheme/dist/index.html` 存在后，重启后端服务。

---

## English

### Project Introduction

This directory stores static assets served by wait-monitor, especially the default frontend theme (`defaultTheme`).

### Deployment Guide

1. Build frontend assets in the web repo:

```bash
cd /path/to/wait-web
npm install
npm run build
```

2. Copy the build output to backend:

```bash
cp -r dist /path/to/wait-main/public/defaultTheme
```

3. Ensure `public/defaultTheme/dist/index.html` exists, then restart the backend service.
