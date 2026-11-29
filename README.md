# GeZi-Web（鸽子下载器 · 跨平台 Go + WebUI 版）

基于 **Go 1.27 标准库（零第三方依赖、零 `cgo`、零 `node_modules`、零外部 CDN）** 与原生内嵌 WebUI 构建的跨平台高并发网盘下载器，完整移植自 [GeZi-downloader](https://github.com/huaotem-bot/GeZi-downloader)（AGPL-3.0）。

## 核心特性

- **原生后量子混合 TLS (`X25519MLKEM768`)**：纯 Go 标准库直连 `pan.quark.cn` / `drive-pc.quark.cn`，无需 OpenSSL 动态库。
- **夸克全链路闭环 + 多网盘隔离架构**：
  - 夸克 App 扫码登录（内联零依赖矢量 SVG 二维码）与手动粘贴 Cookie（兼容 Cookie-Editor JSON）；
  - 单飞 `__puus` 静默续期与后台保活；
  - 分享文案自动提取链接与提取码、支持拖拽/粘贴二维码图片识图；
  - 文件夹递归展开保留子目录结构，支持智能模式（≤10MB 免转存 / 大文件转存 `/GeZi` 下载并在终态自动删文件 + 清回收站）；
  - 账号按 `<dataDir>/accounts/<panKind>/` 物理隔离，AES-256-GCM + `0600` 加密存储，UC / 阿里 / 迅雷能力底座与连接预算已预留。
- **高并发分片下载引擎**：
  - POSIX `pwrite` 无锁并发共写 + 首秒预分配全尺寸 + MP4 非 faststart 尾部 `moov` 优先预取；
  - 头部 1MB 变长分片 + 空闲连接动态对半工作窃取 + 64 段连接车道条实时可视化；
  - `GZRESUME 1` 断点快照集中存于 `<dataDir>/resume/`（`downloads/` 目录零附属文件），暂停留进度、取消即清理；
  - 300s 直链过期（`401/403/410/412` / 错误页长度不符）自动重新取链无缝续传；
  - 慢连接中位数看门狗、`SpeedReconnectGovernor`、`RangeDowngradeGate`、`ConnectionClimber` 防抖保护。
- **macOS 原生桌面体验**：Finder 高亮定位、一键拉起本机 VLC 边下边播、基于 `caffeinate -i -w <pid>` 的零孤儿进程防休眠守卫。

## 目录结构

- `src/`：纯生产源码（`module gezi`，严禁包含测试、产物或运行时数据）
- `tests/`：独立测试模块（`module gezi-tests`，通过 `replace gezi => ../src` 引用源码）
- `scripts/`：隔离工具链的构建、测试、运行与打包脚本
- `dist/`：编译与发布包输出目录（gitignored）
- `runtime/`：运行时配置、密钥、账号、断点快照、日志与默认下载目录（gitignored）
- `.toolchain/`：本地隔离 Go 缓存（gitignored，绝不污染宿主机全局环境）

## 快速上手

```bash
# 运行全量测试（支持 -race 并发竞态检测）
./scripts/test.sh -race

# 构建单二进制至 dist/gezi
./scripts/build.sh

# 启动服务（默认监听 http://127.0.0.1:8976，传 --open 自动打开浏览器）
./scripts/run.sh --open

# 打包离线发布包至 dist/gezi-darwin-arm64/（含 SHA256SUMS.txt）
./scripts/package.sh
```

常用启动参数：
- `--addr 127.0.0.1:8976`：监听地址（默认仅绑定本机回环，并启用同源 CSRF 防护）
- `--data-dir ./runtime`：数据目录
- `--open`：启动后自动在系统默认浏览器打开 WebUI
- `--version`：打印版本号

## 许可证

本项目遵循 **GNU Affero General Public License v3.0 (AGPL-3.0)**，详见 [LICENSE](LICENSE)。
