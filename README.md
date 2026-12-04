# 鸽子下载（GeZi-Web）

> 一个跨平台的**四网盘高并发下载器** —— 夸克 / UC / 阿里云盘 / 迅雷云盘，
> 分享链接解析、免转存直链、高并发多连接下载、边下边播、多账号加密隔离、深色模式。
> 基于 **Go 1.27 标准库**（核心引擎零第三方依赖、零 `cgo`、零 `node_modules`、零外部 CDN）跨平台重写，
> 完整覆盖 **Windows 原生桌面**、**macOS 原生桌面**、**纯 Go WebUI** 与 **群晖 NAS / Linux Docker** 四种运行形态。

<p align="center">
  <img src="src/webui/assets/logo.png" width="120" alt="鸽子下载">
</p>
<p align="center">
  <a href="https://github.com/east90/gezi-download-webui/releases"><img src="https://img.shields.io/github/v/release/east90/gezi-download-webui?style=social" alt="Release"></a>
  <img src="https://img.shields.io/github/repo-size/east90/gezi-download-webui?style=social" alt="Repo Size">
  <img src="https://img.shields.io/github/license/east90/gezi-download-webui?style=social" alt="License">
  <img src="https://img.shields.io/github/stars/east90/gezi-download-webui?style=social" alt="Stars">
</p>

---

## 🖼️ 界面预览

| 原生桌面端（macOS / Windows） | 浏览器 WebUI（桌面共存 / NAS / Docker） |
| :---: | :---: |
| ![原生桌面端 - 下载页](docs/screenshots/01-download.png) | ![浏览器 WebUI](docs/screenshots/06-webui.png) |

| 任务监控与并发控制 | 四网盘多账号加密管理 |
| :---: | :---: |
| ![任务页](docs/screenshots/02-tasks.png) | ![登录页](docs/screenshots/03-login.png) |

| 性能档位、网盘并发与脱敏日志 | 关于、使用教程与开源协议 |
| :---: | :---: |
| ![设置页](docs/screenshots/04-settings.png) | ![关于页](docs/screenshots/05-about.png) |

---

## ✨ 功能特性

### 下载
- **无锁并发共写**：POSIX `pwrite` 多连接直写同一目标文件 + 首秒预分配全尺寸 + MP4 非 faststart 尾部 `moov` 优先预取
- **动态工作窃取与 64 车道可视化**：头部 1MB 变长分片 + 空闲连接对半窃取，任务页实时查看 64 段连接进度条
- **每网盘独立连接预算**：按各家服务端实测拐点独立配置并发，互不抢占
- **三档性能模式**：标准（512 路）/ 输出（1024 路）/ 超载（3000 路），一键切换并发上限
- **跨重启断点续传**：`GZRESUME 1` 快照集中存于 `<dataDir>/resume/`（下载目录零附属垃圾文件）；暂停、软件重启、直链过期（`401/403/410/412`）均可自动重新取链续传
- **自适应限速与看门狗**：慢连接中位数看门狗、`SpeedReconnectGovernor`、`RangeDowngradeGate`、`ConnectionClimber` 防抖保护
- **取消即清理**：取消任务立即清理本地残留（想保留进度请点「暂停」）；转存临时副本 `/GeZi` 支持终态自动清理

### 解析与登录
- **分享链接与口令识别**：粘贴四家网盘链接或口令即可按域名自动识别网盘与提取码，支持剪贴板静默预解析
- **免转存直链**：支持免转存直接取链下载，不占用个人网盘空间
- **二维码截图识别**：分享页只给二维码时，支持直接 `Ctrl+V` / `Cmd+V` 粘贴截图、拖拽或选图识别
- **多账号隔离与本地加密**：四家网盘按 `<dataDir>/accounts/<panKind>/` 物理隔离，凭据统一经 **AES-256-GCM + `0600`** 加密落盘；切换或删除某家账号互不影响其他三家
- **后量子 TLS 与安全防护**：原生 Go 1.27 后量子混合密钥交换（`X25519MLKEM768`），严格校验 TLS 证书；回环监听自动启用 DNS Rebinding Host 白名单、同源 CSRF 双校验与敏感日志自动脱敏

### 多网盘支持

| 网盘 | 登录方式 | 分享下载策略 | 默认单任务并发 | 状态 |
|---|---|---|---|---|
| **夸克网盘** | App 扫码 / Cookie / JSON | 智能（≤10MB 免转存 / 大文件转存 `/GeZi` 自动清理） | 256 路（预算上限 512） | ✅ 已上线 |
| **UC 网盘** | Cookie / JSON（`__pus` + `__puus`） | 免转存三入口择优直下（无 10MB 限制）/ 转存兜底 | 256 路 | ✅ 已上线 |
| **阿里云盘** | 官方网页扫码 / Token / JSON | 免转存优先，遇 410 自动降级转存 `/GeZi` 并清理 | 64 路 | ✅ 已上线 |
| **迅雷云盘** | 手机号短信 / 账号密码 / `xlrec:` / JSON | 转存 `/GeZi` + 10x 提速直链，终态自动清理 | 16 路（防单 IP 503） | ✅ 已上线 |

### 跨平台体验
- **Windows 原生桌面版（`GeZi.exe`）**：纯 Go 零 CGO + 原生 Win32 无边框主窗 / 250px 置顶迷你小窗 + 直连系统 Edge WebView2（缺失时自动回退浏览器模式并保留托盘驻留）；支持系统托盘单击小窗 / 双击主窗 / 右键菜单、单实例前置唤醒、`WM_CLIPBOARDUPDATE` 零轮询剪贴板监听、资源管理器高亮定位与 `PowerSetRequest` 防休眠
- **macOS 原生桌面版（`GeZi.app`）**：原生 Cocoa + WebKit 窗口与顶部菜单栏驻留（左键单击小窗 / 双击主窗 / 右键菜单）、单实例重复打开自动唤醒、后台 6 秒非抢占轻通知、Finder 高亮定位与 `caffeinate` 零孤儿防休眠守卫
- **桌面与浏览器双端实时共存**：运行桌面版的同时可在任意浏览器访问 `http://127.0.0.1:8976` 同步操控
- **实用细节**：VLC 边下边播、亮色 / 深色 / 跟随系统主题、导出直链 / `curl` / `aria2c` / Motrix、NAS 无头环境自动隐藏桌面专属入口

---

## 🖥 系统要求

| 平台 / 形态 | 系统要求 | 架构支持 | 额外依赖 |
|---|---|---|---|
| **Windows 原生桌面版** | **Windows 10 / Windows 11** | `x64`（amd64）/ `ARM64` | 无（可选系统 Edge WebView2，缺失自动回退浏览器） |
| **macOS 原生桌面版** | **macOS 13 (Ventura) 及以上** | Apple Silicon（`arm64`）/ Intel（`x64`） | 无（直连系统原生 Cocoa + WebKit） |
| **群晖 NAS / Linux Docker** | 支持 Docker 的 Linux / 群晖 DSM | `linux/amd64` / `linux/arm64` | 无（极简 `FROM scratch` 镜像，0 字节 GUI 代码） |
| **纯 Go WebUI / 命令行版** | Windows 10+ / macOS 13+ / Linux | `amd64` / `arm64` | 无（单二进制静态运行） |
| **播放器（可选）** | 任意桌面系统 | — | **VLC** —— 仅「边下边播」功能需要 |

---

## 🚀 下载与使用

### 方式一：下载 GitHub 发行版（推荐）

前往 [Releases](https://github.com/east90/gezi-download-webui/releases) 按系统与架构下载对应安装包：

| 平台 / 形态 | 安装包文件名 | 使用方式 |
|---|---|---|
| **Windows 10/11 (x64)** | `GeZi-v2.4.6-win-x64.zip` | 解压后双击 `GeZi.exe` 运行 |
| **Windows 11 (ARM64)** | `GeZi-v2.4.6-win-arm64.zip` | 解压后双击 `GeZi.exe` 运行 |
| **macOS Apple Silicon (M 系列)** | `GeZi-v2.4.6-macos-arm64.zip` | 解压后将 `GeZi.app` 拖入「应用程序」打开 |
| **macOS Intel (x64)** | `GeZi-v2.4.6-macos-x64.zip` | 解压后将 `GeZi.app` 拖入「应用程序」打开 |
| **群晖 NAS / Docker 离线包** | `gezi-synology-v2.4.6-linux-amd64.tar.gz` | 内含离线镜像 `gezi-web-amd64.tar` 与 `docker-compose.yml` |
| **纯 Go 命令行 / WebUI 版** | `gezi-webui-v2.4.6-<os>-<arch>.*` | 解压后运行 `start.sh` / `start.bat` |

> **默认数据目录**：macOS 桌面版默认将数据保存在 `~/Library/Application Support/GeZi`（下载目录默认在其下的 `downloads/`），Windows 桌面版保存在 `%AppData%\GeZi`，均可在「设置」页随时修改，或通过 `GEZI_DATA_DIR` / `--data-dir` 覆盖。

#### 🔐 首次运行与代码签名提示（重要）

本项目为免费开源社区版，**未购买 Apple 开发者公证（99 美元/年）及 Windows 商业 EV 代码签名证书**，从 GitHub 浏览器下载的发行包在首次打开时会被系统安全机制拦截（自行从源码本地编译的版本不带网络隔离标记，不会触发此提示）。

- **macOS 首次打开提示「未打开“GeZi” —— Apple 无法验证“GeZi”是否包含可能危害 Mac 安全或泄漏隐私的恶意软件」或「无法验证开发者 / 已损坏」**

  原因是浏览器下载的文件会被 macOS 自动打上 `com.apple.quarantine` 网络隔离属性，而本应用使用的是本机 ad-hoc 签名。任选以下**一种**方式放行即可（操作一次，后续永久正常打开）：

  1. **系统设置放行（免敲命令）**：点击弹窗中的 **「完成」** → 打开 **系统设置 → 隐私与安全性** → 滚到页面最底部「安全性」区域 → 点击 **「仍要打开」** 并输入密码 / 指纹确认。
  2. **终端一键清除隔离标记**：将 `GeZi.app` 拖入「应用程序」后，在终端执行：
     ```bash
     xattr -cr /Applications/GeZi.app
     ```

- **Windows 首次运行提示「Windows 已保护你的电脑」（Defender SmartScreen）**

  点击弹窗中的 **「更多信息」** → **「仍要运行」** 即可。

- **完整性校验**

  每次 Release 均附带统一 `SHA256SUMS.txt`，可在解压前自行比对安装包哈希值（macOS / Linux：`shasum -a 256 <文件>`；Windows PowerShell：`Get-FileHash <文件> -Algorithm SHA256`）。

---

### 方式二：群晖 NAS / Docker 部署

- **在线拉取 GHCR 多架构镜像**（支持 `linux/amd64`、`linux/arm64`）：
  ```bash
  docker pull ghcr.io/east90/gezi-web:latest
  ```
- **离线导入镜像**（无外网或群晖 Container Manager 图形导入）：下载 Release 中的 `gezi-synology-v2.4.6-linux-amd64.tar.gz`，完整挂载目录预创建、UID/GID 权限与 `docker-compose.yml` 配置请参阅 **[deploy/docker/README.md](deploy/docker/README.md)**。

---

### 方式三：纯 Go WebUI / 命令行参数

适合服务器、软路由、NAS 裸跑或自定义端口运行：

| 参数 | 环境变量 | 默认值 | 说明 |
|---|---|---|---|
| `--addr` | `GEZI_ADDR` | `127.0.0.1:8976`（容器内 `0.0.0.0:8976`） | WebUI 监听地址；回环地址自动启用 DNS Rebinding 防护 |
| `--data-dir` | `GEZI_DATA_DIR` | `./runtime`（容器内 `/config`） | 配置、加密账号、断点快照与日志存储目录 |
| — | `GEZI_DOWNLOAD_DIR` | `<dataDir>/downloads`（容器内 `/downloads`） | 首次启动时的默认下载目录 |
| `--open` | — | `false` | 启动后自动在系统默认浏览器打开 WebUI |
| `--version` | — | `false` | 打印版本号（`gezi-web 2.4.6`） |

---

### 方式四：从源码构建、测试与自动发包

仓库内置 `.toolchain/` 隔离脚本，所有 Go 缓存锁死在项目目录内，不污染宿主机全局环境（需 **Go 1.27+**）：

```bash
# 1. 运行全量测试（含 -race 并发竞态检测）
./scripts/test.sh -race

# 2. 打包 macOS 原生桌面版至 dist/GeZi.app（原生 Cocoa + WebKit，自动校验架构与 minOS 13.0 并签名）
./scripts/package-macos-app.sh

# 3. 打包 Windows 原生桌面版至 dist/GeZi-v2.4.6-win-x64.zip（纯 Go 零 CGO，可在 macOS / Linux 直接交叉打包）
./scripts/package-windows-app.sh

# 4. 构建本机纯 Go WebUI 单二进制并启动
./scripts/build.sh
./scripts/run.sh --open

# 5. 打包当前平台纯 Go WebUI 离线包（含 SHA256SUMS.txt）
./scripts/package.sh

# 6. 打包极简 linux/amd64 Docker 离线镜像（免本地 Docker 守护进程，0 字节 GUI 代码）
./scripts/package-docker.sh
```

**GitHub Actions 自动发包**：仓库已内置 [`.github/workflows/ci.yml`](.github/workflows/ci.yml) 与 [`.github/workflows/release.yml`](.github/workflows/release.yml)，推送语义化版本标签（`git tag v2.x.y && git push origin v2.x.y`）或在仓库 **Actions → Release → Run workflow** 手动触发，即可在通过 `gofmt`、`src/` 纯洁性检查、多平台 `go vet` 与 `-race` 测试后，自动产出并发布 Windows / macOS（Apple Silicon + Intel）/ Linux / Docker 全套产物与 `SHA256SUMS.txt`。

---

## 🧱 项目结构

```text
gezi-web/
├── src/                           # 纯 Go 1.27 核心引擎与内嵌 WebUI（零第三方依赖、零 GUI、零 CGO）
│   ├── cmd/gezi/                  # 纯 Go WebUI / 命令行入口
│   ├── core/                      # 账号加密存储、配置、预算、PQ-TLS 传输层、路径校验、日志脱敏
│   ├── engine/                    # 高并发分片调度器、工作窃取、断点快照、看门狗
│   ├── platform/                  # 按 Build Tags 编译期隔离的系统集成（Finder/Explorer/VLC/防休眠）
│   ├── provider/                  # 夸克 / UC / 阿里云盘 / 迅雷云盘四网盘协议与二维码登录桥接
│   ├── server/                    # HTTP / SSE 服务、Host 白名单与同源 CSRF 中间件
│   └── webui/                     # 零构建、零 CDN 离线内嵌 HTML/CSS/ES6 前端
├── desktop/                       # 独立原生桌面壳模块（与 src/ 物理隔离，Docker 镜像 0 字节 GUI）
│   ├── cmd/gezi-desktop/          # 原生桌面应用入口与单实例唤醒
│   └── shell/                     # macOS (Cocoa + WebKit) 与 Windows (Win32 + WebView2) 原生壳
├── tests/                         # 独立测试模块（覆盖引擎、四网盘协议、安全脱敏、PE/Docker 打包校验）
├── deploy/docker/                 # FROM scratch Dockerfile、docker-compose.yml 与群晖部署文档
├── scripts/                       # 隔离工具链的构建、测试、运行与多端打包脚本
├── docs/screenshots/              # README 界面预览截图
├── .github/workflows/             # CI 门禁与多平台自动 Release 工作流
├── LICENSE                        # GNU AGPL-3.0
└── NOTICE.md                      # 上游版权归属、变更记录与零第三方依赖声明
```

---

## 📜 许可证

本项目以 **GNU Affero General Public License v3.0（AGPL-3.0）** 发布，详见 [LICENSE](LICENSE) 与 [NOTICE.md](NOTICE.md)。

```text
Copyright (C) 2026  Yi Yuan (upstream GeZi-downloader)
Copyright (C) 2026  GeZi-Web contributors

This program is free software: you can redistribute it and/or modify
it under the terms of the GNU Affero General Public License as published by
the Free Software Foundation, either version 3 of the License, or
(at your option) any later version.

This program is distributed in the hope that it will be useful,
but WITHOUT ANY WARRANTY; without even the implied warranty of
MERCHANTABILITY or FITNESS FOR A PARTICULAR PURPOSE.  See the
GNU Affero General Public License for more details.
```

这意味着：你可以自由使用、修改、分发本软件，但**任何分发（含修改版）都必须同样以 AGPL-3.0 开源**并提供完整源代码。

> ⚠️ AGPL-3.0 比 GPL-3.0 多一条：**如果你把修改版部署成网络服务供他人使用，也必须向这些使用者提供完整源代码**（第 13 条）。个人本地桌面或自用 NAS 部署通常不触发该条款，但公开部署的在线解析/下载服务会触发。

### 依赖说明

- **Go 依赖**：零第三方 Go 模块（`src/go.mod` 与 `desktop/go.mod` 无任何外部 `require`）。
- **前端依赖**：零 `node_modules`、零外部 CDN、零第三方前端框架。
- **二进制依赖**：无外置 OpenSSL、aria2 或第三方动态库。

---

## ⚠️ 免责声明

1. 本项目**仅供个人学习、技术研究与个人合法网盘数据高速备份**使用。
2. 本项目通过调用**网盘的非公开接口**实现功能，可能随服务端接口策略变更而失效。
3. 请勿将本软件用于**商业用途**，或用于**侵犯他人版权 / 违反网盘服务条款**及当地法律法规的行为。
4. 使用者应自行承担因使用本软件产生的一切后果，作者与贡献者不承担任何责任。
5. 下载的内容版权归原权利人所有，请尊重知识产权并遵守相关法律法规。

---

## 🙏 致谢

- 本项目协议与功能基线完整对标并跨平台移植重构自上游开源项目 **[GeZi-downloader](https://github.com/huaotem-bot/GeZi-downloader)**（`v2.4.4`，`Copyright (C) 2026 Yi Yuan`，GNU AGPL-3.0），完整版权归属与修改说明详见 [NOTICE.md](NOTICE.md)。
- 感谢所有开源社区与上游网盘协议研究者的公开分享。
