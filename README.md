# GeZi-Web（鸽子下载器 · 跨平台 Go + WebUI 版）

基于 Golang（零第三方依赖，仅标准库）与原生内嵌 WebUI 重构的多网盘高并发下载器，移植自 [GeZi-downloader](../GeZi-downloader)（AGPL-3.0）。

## 目录规范

- `src/`：纯生产源码（`module gezi`，严禁包含测试、产物或运行时数据）
- `tests/`：独立测试模块（`module gezi-tests`，通过 `replace gezi => ../src` 引用源码）
- `scripts/`：隔离工具链的构建、测试与运行脚本
- `dist/`：编译输出目录（gitignored）
- `runtime/`：运行时配置、密钥、日志与下载目录（gitignored）
- `.toolchain/`：本地隔离 Go 缓存（gitignored，绝不污染宿主机全局环境）

## 快速命令

```bash
./scripts/test.sh   # 运行全量测试
./scripts/build.sh  # 构建二进制至 dist/gezi
./scripts/run.sh    # 启动服务（默认数据目录 ./runtime）
```

## 许可证

本项目遵循 **GNU Affero General Public License v3.0 (AGPL-3.0)**，详见 [LICENSE](LICENSE)。
