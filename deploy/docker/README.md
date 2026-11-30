# GeZi-Web Docker / 群晖 NAS 部署指南（`linux/amd64` · `FROM scratch`）

GeZi-Web 提供基于 `FROM scratch` 的极简静态单二进制 Docker 镜像（约 9.4 MB），内置 IANA 时区数据（`time/tzdata`）与系统 CA 根证书束，零运行时依赖，自动识别无头 Linux 环境并隐藏桌面端专属按钮。

---

## 一、获取或构建镜像

### 方式 1：免本地 Docker 守护进程生成离线镜像包（推荐 macOS 交叉打包）

在仓库根目录执行：

```bash
./scripts/package-docker.sh
```

产物将输出至 `dist/gezi-synology-amd64/`：
- `gezi-web-amd64.tar`（包含 `gezi-web:latest` 与 `gezi-web:<version>` 标签）
- `docker-compose.yml`
- `README-DOCKER.md`
- `SHA256SUMS.txt`

### 方式 2：使用标准 Dockerfile 本地构建

在仓库根目录执行：

```bash
docker build -f deploy/docker/Dockerfile -t gezi-web:latest .
```

---

## 二、群晖 NAS（Synology Container Manager）部署步骤

### 第一步：提前创建宿主机挂载目录（重要！）

> **防坑提示**：在群晖 DSM 上，若 `docker-compose.yml` 或 Container Manager 指定的宿主机绑定路径不存在，容器启动会直接报错 `Bind mount failed: ... does not exist`（或以 `root` 自动创建导致普通用户无法写入）。

请先在群晖 **File Station** 中新建对应文件夹，或通过 SSH 提前创建：

```bash
mkdir -p /volume1/docker/gezi/config /volume1/downloads
```

### 第二步：导入离线镜像（如使用离线包）

1. 将 `gezi-web-amd64.tar` 上传至群晖共享文件夹（如 `/volume1/docker/gezi/`）；
2. 打开 **Container Manager** → **映像** → **操作** → **导入** → **从文件添加**，选择 `gezi-web-amd64.tar`；
   - 若通过 SSH 导入：`docker load -i /volume1/docker/gezi/gezi-web-amd64.tar`

### 第三步：启动容器（二选一）

#### 方式 A：Docker Compose / Container Manager 项目（推荐）

复制 [`docker-compose.yml`](docker-compose.yml) 到 `/volume1/docker/gezi/`，确认挂载路径后启动：

```bash
cd /volume1/docker/gezi
docker compose up -d
```

#### 方式 B：Container Manager 图形界面创建

- 映像选择 `gezi-web:latest`，点击 **运行**；
- **端口设置**：本地端口 `8976` → 容器端口 `8976`（TCP）；
- **存储空间设置**：
  - `/volume1/docker/gezi/config` → `/config`（读写）
  - `/volume1/downloads` → `/downloads`（读写）
- 环境变量已内置安全默认值（`TZ=Asia/Shanghai`、`GEZI_ADDR=0.0.0.0:8976`、`GEZI_DATA_DIR=/config`、`GEZI_DOWNLOAD_DIR=/downloads`），无需额外配置即可启动。

---

## 三、文件归属权限（`user: "1026:100"`）说明

默认容器进程以 `root` 运行。若希望下载到 `/volume1/downloads` 的文件直接归属你的群晖普通用户（避免 SMB/File Station 删除受限）：

1. 在群晖 SSH 中查询目标用户的 `uid` 与 `gid`：
   ```bash
   id <你的群晖用户名>
   # 群晖首位管理员通常为 uid=1026 gid=100(users)
   ```
2. 确保两个宿主机挂载目录归属该用户并可写：
   ```bash
   chown -R 1026:100 /volume1/docker/gezi/config /volume1/downloads
   ```
3. 取消 `docker-compose.yml` 中 `user: "1026:100"` 的注释并重启容器：
   ```bash
   docker compose up -d
   ```

---

## 四、访问与网络安全建议

- 在同一局域网浏览器访问：`http://<群晖局域网IP>:8976`
- 环境变量 `GEZI_ADDR=0.0.0.0:8976` 绑定全网卡，自动兼容局域网 IP 访问与群晖内置反向代理（同时仍保留同源 CSRF 与 `X-GeZi-Client: webui` 防护）。
- **切勿直接将未鉴权的 `8976` 端口裸露到公网**；如需远程访问，请通过 VPN（如 Tailscale / WireGuard）或启用强身份验证的反向代理访问。

## 五、常用环境变量一览

| 变量名 | 容器内置默认值 | 说明 |
| --- | --- | --- |
| `TZ` | `Asia/Shanghai` | 时区（二进制已内嵌 `time/tzdata`，无需挂载宿主机 `/etc/localtime`） |
| `GEZI_ADDR` | `0.0.0.0:8976` | HTTP/WebUI 监听地址与端口 |
| `GEZI_DATA_DIR` | `/config` | 配置、AES-256-GCM 加密凭据（`0600`）、断点快照与脱敏日志目录 |
| `GEZI_DOWNLOAD_DIR` | `/downloads` | 首次启动时的默认下载保存目录 |
