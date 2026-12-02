# GeZi-Web v2.4.4（鸽子下载器 · 跨平台四网盘 Go + WebUI 版）

基于 **Go 1.27 标准库（核心引擎零第三方依赖、零 `cgo`、零 `node_modules`、零外部 CDN）** 与 1:1 复刻上游视觉交互的离线内嵌 WebUI 构建的跨平台多网盘高并发下载器，协议与功能基线完整对标上游开源项目 [GeZi-downloader](https://github.com/huaotem-bot/GeZi-downloader) **v2.4.4**（`Copyright (C) 2026 Yi Yuan`，GNU AGPL-3.0），支持 **Windows 原生桌面与托盘驻留版（`GeZi.exe`）**、**macOS 原生桌面与菜单栏驻留版（`GeZi.app`）**、**跨平台纯 Go WebUI 版** 与 **Linux / 群晖 NAS 极简 `FROM scratch` Docker** 四形态部署。

## 四网盘能力矩阵（v2.4.4 全量打通）

| 网盘       | 登录方式                                             | 分享下载策略                                     | 协议核心特性                                                                                | 默认并发预算          |
| -------- | ------------------------------------------------ | ------------------------------------------ | ------------------------------------------------------------------------------------- | --------------- |
| **夸克网盘** | App 扫码（内联 SVG）/ Cookie / Cookie-Editor JSON      | 智能（≤10MB 免转存 / 大文件转存 `/GeZi` 自动清理）         | 原生后量子 TLS (`X25519MLKEM768`)、`__puus` 单飞静默续期                                          | 256 路（可调至档位上限）  |
| **UC网盘** | Cookie / Cookie-Editor JSON（`__pus` + `__puus`）  | 免转存三入口择优直下（无 10MB 限制）/ 转存兜底                | 双域名策略（`pc-api.uc.cn` + `drive.uc.cn` WebUA）、`x-csrf-token`、`POST v2/detail`           | 256 路           |
| **阿里云盘** | 官方网页扫码（`passport.aliyundrive.com`）/ Token / JSON | 免转存优先，遇 410 自动降级转存 `/GeZi` 并清理             | 纯 Go RFC 6979 `secp256k1` 设备会话签名、OAuth 单飞令牌轮换、资源库/备份盘切换、`alipan.com` Referer          | 64 路            |
| **迅雷云盘** | 手机号短信两步登录 / 账号密码 / `xlrec:` / DevTools JSON      | 转存 `/GeZi`（`share/restore`）+ 10x 提速直链，终态清理 | 71 位 `device_sign` + 10 轮 `captcha_sign`、App/Web 双通道 `refresh_token` 续期、零 `Sec-Ch-Ua` | 16 路（防单 IP 503） |

## 核心架构特性

- **零依赖后量子安全传输与多网盘隔离**：
  - 纯 Go 标准库直连，支持 `X25519MLKEM768` 后量子混合密钥交换，严格校验 TLS 证书（禁用 `InsecureSkipVerify`）；
  - 本机回环监听自动启用 **Host 白名单（DNS Rebinding 防护）** + 同源 CSRF 双校验 + 定位路径防越权收敛；
  - 四家网盘账号按 `<dataDir>/accounts/<panKind>/` 物理目录严格隔离，所有 Cookie、OAuth Token、设备私钥统一经 **AES-256-GCM + `0600`** 加密落盘，切换或删除某家账号互不影响其他三家；
  - 统一日志与错误响应自动脱敏（Cookie、`__puus`、`access_token`、`refresh_token`、`captcha_token`、`pass_code_token`、`client_secret`、JWT 等永不明文落盘）。
- **高并发分片下载引擎**：
  - POSIX `pwrite` 无锁并发共写 + 首秒预分配全尺寸 + MP4 非 faststart 尾部 `moov` 优先预取；
  - 头部 1MB 变长分片 + 空闲连接动态对半工作窃取 + 64 段连接车道条实时可视化；
  - `GZRESUME 1` 断点快照集中存于 `<dataDir>/resume/`（`downloads/` 目录零附属文件），暂停留进度、取消即清理；
  - 直链过期（`401/403/410/412` / 错误页长度不符）按所属网盘自动重新取链无缝续传；
  - 慢连接中位数看门狗、`SpeedReconnectGovernor`、`RangeDowngradeGate`、`ConnectionClimber` 防抖保护。
- **跨平台桌面与 NAS 自适应体验**：
  - **Windows 原生桌面版（`GeZi.exe`）**：纯 Go `CGO_ENABLED=0`（支持在 macOS / Linux 直接交叉打包）+ 原生 Win32 无边框主窗 / 250px 置顶迷你小窗 + 直连系统 Edge WebView2 Runtime（零外置 DLL，缺失 WebView2 时优雅回退浏览器模式并保留托盘驻留）；支持系统托盘单击小窗 / 双击主窗 / 右键动态菜单 / `TaskbarCreated` 自动恢复、单实例自动前置唤醒、`WM_CLIPBOARDUPDATE` 剪贴板零轮询静默预解析、原生 `TaskDialogIndirect` 关闭策略与右下角轻通知、资源管理器 `SHOpenFolderAndSelectItems` 精准选中文件、VLC 边下边播与 `PowerSetRequest`（S0ix Modern Standby）+ `SetThreadExecutionState`（S3）双通道防休眠；
  - **macOS 原生桌面版（`GeZi.app`）**：同进程内嵌原生 Cocoa + WebKit 窗口与浏览器 WebUI 双 UI 实时共存；支持顶部菜单栏驻留（左键单击切换 250px 置顶迷你小窗、左键双击唤醒主窗、右键动态控制菜单）、单实例重复打开自动唤醒、剪贴板复制四网盘分享链接静默预解析、主窗隐藏时右下角 6 秒非抢占轻通知、Finder 高亮定位、VLC 边下边播与 `caffeinate -i -w <pid>` 零孤儿防休眠守卫；
  - **Docker / 群晖 NAS**：`desktop/` 与 `src/` 严格物理隔离，`src/platform/` 按 Go Build Tags 编译期裁剪，Linux `FROM scratch` Docker 镜像保持 **0 字节 GUI 代码**，自动探测无头环境隐藏桌面专属入口，内置 `time/tzdata` 时区数据与 CA 根证书。

## 目录结构

- `src/`：纯 Go 标准库生产源码（`module gezi`，`CGO_ENABLED=0`，零 GUI 代码、零测试与运行产物）
- `desktop/`：独立原生桌面壳模块（`module gezi-desktop`，通过 `replace gezi => ../src` 复用核心引擎，基于系统原生 Cocoa/WebKit 与 Win32/WebView2 零第三方 Go 依赖，与 Docker 镜像物理隔离）
- `tests/`：独立测试模块（`module gezi-tests`，通过 `replace gezi => ../src` 引用源码）
- `deploy/docker/`：参考 `Dockerfile`、`docker-compose.yml` 与 [群晖 NAS / Docker 部署指南](deploy/docker/README.md)
- `scripts/`：隔离工具链的构建、测试、运行与三端打包脚本
- `dist/`：编译产物、`GeZi.app`、macOS 离线包与群晖 Docker 离线镜像输出目录（gitignored）
- `runtime/`：运行时配置、密钥、账号、断点快照、日志与默认下载目录（gitignored）
- `.toolchain/`：本地隔离 Go 缓存（gitignored，不污染宿主机全局环境）

## 快速上手

```bash
# 运行全量测试（支持 -race 并发竞态检测）
./scripts/test.sh -race

# 打包 Windows 原生桌面与托盘驻留版至 dist/gezi-windows-amd64/GeZi.exe 与 dist/GeZi-v2.4.4-win-x64.zip（纯 Go 零 CGO，可在 macOS/Linux 直接交叉打包）
./scripts/package-windows-app.sh

# 打包 macOS 原生桌面与菜单栏驻留版至 dist/GeZi.app（原生 Cocoa + WebKit，自动生成图标并签名）
./scripts/package-macos-app.sh

# 构建本机纯 Go WebUI 单二进制至 dist/gezi
./scripts/build.sh

# 启动 WebUI 服务（默认监听 http://127.0.0.1:8976，传 --open 自动打开浏览器）
./scripts/run.sh --open

# 打包 macOS 纯 Go WebUI 离线发布包至 dist/gezi-darwin-arm64/（含 SHA256SUMS.txt）
./scripts/package.sh

# 打包极简 linux/amd64 Docker 离线镜像至 dist/gezi-synology-amd64/（免本地 Docker 守护进程，0 字节 GUI 代码）
./scripts/package-docker.sh
```

> **macOS 双击运行说明**：打包完成后可直接双击打开 `dist/GeZi.app`（或拖入 `/Applications`）。原生桌面版默认将数据目录存于 `~/Library/Application Support/GeZi`（下载目录默认在其下的 `downloads/`，可在「设置」页自由修改，或通过 `GEZI_DATA_DIR` / `--data-dir` 覆盖）；运行期间同时可在任意浏览器访问 `http://127.0.0.1:8976` 实时同步操控。
>
> **群晖 NAS / Docker 部署**：完整部署步骤、宿主机挂载目录预创建指引与 UID/GID 权限说明，请参阅 **[deploy/docker/README.md](deploy/docker/README.md)**。

常用启动参数与环境变量：
- `--addr` / `GEZI_ADDR`：WebUI 监听地址（默认 `127.0.0.1:8976`，容器内默认 `0.0.0.0:8976`；绑定回环地址时自动开启 DNS Rebinding Host 白名单保护）
- `--data-dir` / `GEZI_DATA_DIR`：数据目录（默认 `./runtime`，容器内默认 `/config`）
- `GEZI_DOWNLOAD_DIR`：首次启动时的默认下载目录（容器内默认 `/downloads`）
- `--open`：启动后自动在系统默认浏览器打开 WebUI
- `--version`：打印版本号（`gezi-web 2.4.4`）

## GitHub Actions 自动发包（Release）

仓库已内置 [`.github/workflows/ci.yml`](.github/workflows/ci.yml) 与 [`.github/workflows/release.yml`](.github/workflows/release.yml)，支持一键自动打包并发布全平台 Release 产物（含统一 `SHA256SUMS.txt` 与可选 GHCR 多架构 Docker 镜像）：

- **方式一：推送语义化版本标签自动发包（推荐）**
  ```bash
  git tag v2.4.5
  git push origin v2.4.5
  ```
- **方式二：手动触发发包**
  在 GitHub 仓库页面进入 **Actions → Release → Run workflow**，填入标签名（如 `v2.4.5`，留空则自动读取代码默认版本），可勾选是否以 Draft / Pre-release 发布。

每次自动发包在通过 `gofmt`、`src/` 纯洁性检查、多平台 `go vet` 与 `-race` 竞态全量测试后，自动产出并上传：
- Windows 原生桌面版：`GeZi-v<ver>-win-x64.zip`、`GeZi-v<ver>-win-arm64.zip`
- macOS 原生桌面版：`GeZi-v<ver>-macos-arm64.zip`、`GeZi-v<ver>-macos-x64.zip`
- 跨平台纯 Go WebUI 版：`gezi-webui-v<ver>-{windows,darwin,linux}-{amd64,arm64}.*`
- 群晖 NAS / Linux Docker 离线包：`gezi-synology-v<ver>-linux-amd64.tar.gz`
- 校验清单：`SHA256SUMS.txt`

## 开源协议与致谢

- 本项目仓库：**[https://github.com/east90/gezi-download-webui](https://github.com/east90/gezi-download-webui)**
- 本项目遵循 **GNU Affero General Public License v3.0 (AGPL-3.0)** 许可协议发布，详见 [LICENSE](LICENSE)。
- 本项目协议与功能基线完整对标并移植重构自上游开源项目 **[GeZi-downloader](https://github.com/huaotem-bot/GeZi-downloader)**（`v2.4.4`，`Copyright (C) 2026 Yi Yuan`），完整版权归属、变更记录与第三方依赖声明详见 [NOTICE.md](NOTICE.md)。

## 免责声明

本项目按“现状”提供，不附带任何明示或暗示的担保。本工具**仅供个人学习、技术研究与个人合法网盘数据备份使用**，使用者应严格遵守各网盘服务商的使用条款及所在地区法律法规，严禁将本项目用于商业用途或任何违法违规行为。
