#!/usr/bin/env bash
set -euo pipefail

# shellcheck source=env.sh
source "$(dirname "$0")/env.sh"

OUT_DIR="${GEZI_DOCKER_OUT_DIR:-${GEZI_ROOT}/dist/gezi-synology-amd64}"
TAR_PATH="${OUT_DIR}/gezi-web-amd64.tar"

# 从 GEZI_VERSION 或 src/cmd/gezi/main.go 提取版本号（兜底 2.4.6）
DEFAULT_VERSION="$(sed -nE 's/^(var|const) Version = "([^"]*)"/\2/p' "${GEZI_ROOT}/src/cmd/gezi/main.go" | head -n 1)"
VERSION="${GEZI_VERSION:-${DEFAULT_VERSION:-2.4.6}}"
VERSION="${VERSION#v}"

# 定位宿主机系统根证书束（供 FROM scratch 容器严格校验证书）
CA_BUNDLE="${CA_BUNDLE_PATH:-}"
if [[ -z "${CA_BUNDLE}" ]]; then
  for candidate in /etc/ssl/cert.pem /etc/ssl/certs/ca-certificates.crt /etc/pki/tls/certs/ca-bundle.crt; do
    if [[ -r "${candidate}" && -s "${candidate}" ]]; then
      CA_BUNDLE="${candidate}"
      break
    fi
  done
fi
if [[ -z "${CA_BUNDLE}" || ! -r "${CA_BUNDLE}" ]]; then
  echo "ERROR: 未找到可用的 CA 根证书文件，可通过 CA_BUNDLE_PATH 指定" >&2
  exit 1
fi

STAGE_DIR="$(mktemp -d "${GOTMPDIR}/docker-stage.XXXXXX")"
trap 'rm -rf "${STAGE_DIR}"' EXIT

rm -rf "${OUT_DIR}"
mkdir -p "${OUT_DIR}"

echo "1/3 交叉编译 linux/amd64 静态二进制 (CGO_ENABLED=0, v${VERSION})..."
(
  cd "${GEZI_ROOT}/src"
  CGO_ENABLED=0 GOOS=linux GOARCH=amd64 \
    go build -trimpath -ldflags="-s -w -X main.Version=${VERSION}" -o "${STAGE_DIR}/gezi" ./cmd/gezi
)

echo "2/3 免守护进程打包标准 Docker 离线镜像 (${TAR_PATH})..."
python3 - "${STAGE_DIR}/gezi" "${CA_BUNDLE}" "${TAR_PATH}" "${VERSION}" <<'PYEOF'
import datetime
import hashlib
import io
import json
import os
import struct
import sys
import tarfile

bin_path, ca_path, tar_out, version = sys.argv[1:5]

with open(bin_path, "rb") as f:
    bin_bytes = f.read()

# 严格校验编译产物为 64 位小端 ELF x86_64 可执行文件
if len(bin_bytes) < 20 or bin_bytes[:4] != b"\x7fELF":
    raise SystemExit("ERROR: compiled binary is not a valid ELF file")
ei_class, ei_data = bin_bytes[4], bin_bytes[5]
e_machine = struct.unpack_from("<H", bin_bytes, 18)[0]
if ei_class != 2 or ei_data != 1 or e_machine != 0x3E:
    raise SystemExit(f"ERROR: unexpected ELF header class={ei_class} data={ei_data} machine={hex(e_machine)}")

with open(ca_path, "rb") as f:
    ca_bytes = f.read()
if b"-----BEGIN CERTIFICATE-----" not in ca_bytes:
    raise SystemExit(f"ERROR: CA bundle {ca_path} does not contain PEM certificates")

now_dt = datetime.datetime.now(datetime.timezone.utc).replace(microsecond=0)
created_iso = now_dt.strftime("%Y-%m-%dT%H:%M:%SZ")
mtime = int(now_dt.timestamp())

def add_dir(tf: tarfile.TarFile, name: str, mode: int) -> None:
    ti = tarfile.TarInfo(name=name)
    ti.type = tarfile.DIRTYPE
    ti.mode = mode
    ti.uid = 0
    ti.gid = 0
    ti.uname = "root"
    ti.gname = "root"
    ti.mtime = mtime
    tf.addfile(ti)

def add_file(tf: tarfile.TarFile, name: str, data: bytes, mode: int) -> None:
    ti = tarfile.TarInfo(name=name)
    ti.type = tarfile.REGTYPE
    ti.mode = mode
    ti.size = len(data)
    ti.uid = 0
    ti.gid = 0
    ti.uname = "root"
    ti.gname = "root"
    ti.mtime = mtime
    tf.addfile(ti, io.BytesIO(data))

# 生成单一未压缩文件系统层 layer.tar（标准 USTAR 格式）
layer_buf = io.BytesIO()
with tarfile.open(fileobj=layer_buf, mode="w", format=tarfile.USTAR_FORMAT) as ltf:
    add_file(ltf, "gezi", bin_bytes, 0o755)
    add_dir(ltf, "etc", 0o755)
    add_dir(ltf, "etc/ssl", 0o755)
    add_dir(ltf, "etc/ssl/certs", 0o755)
    add_file(ltf, "etc/ssl/certs/ca-certificates.crt", ca_bytes, 0o644)
    add_dir(ltf, "config", 0o777)
    add_dir(ltf, "downloads", 0o777)
    add_dir(ltf, "tmp", 0o1777)

layer_bytes = layer_buf.getvalue()
diff_id = hashlib.sha256(layer_bytes).hexdigest()

image_config_section = {
    "Env": [
        "PATH=/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin",
        "TZ=Asia/Shanghai",
        "GEZI_ADDR=0.0.0.0:8976",
        "GEZI_DATA_DIR=/config",
        "GEZI_DOWNLOAD_DIR=/downloads",
    ],
    "Entrypoint": ["/gezi"],
    "WorkingDir": "/",
    "ExposedPorts": {
        "8976/tcp": {},
    },
    "Volumes": {
        "/config": {},
        "/downloads": {},
    },
    "Labels": {
        "org.opencontainers.image.title": "GeZi-Web",
        "org.opencontainers.image.version": version,
        "org.opencontainers.image.licenses": "AGPL-3.0-or-later",
    },
}

config_obj = {
    "architecture": "amd64",
    "os": "linux",
    "created": created_iso,
    "config": image_config_section,
    "rootfs": {
        "type": "layers",
        "diff_ids": [f"sha256:{diff_id}"],
    },
    "history": [
        {
            "created": created_iso,
            "created_by": f"gezi-web offline packager v{version} (linux/amd64 scratch)",
        }
    ],
}

config_bytes = json.dumps(config_obj, separators=(",", ":")).encode("utf-8")
config_sha256 = hashlib.sha256(config_bytes).hexdigest()
config_filename = f"{config_sha256}.json"

# 兼容传统 Docker v1 层目录 ID
layer_id = hashlib.sha256(f"{diff_id}\n{config_sha256}".encode("utf-8")).hexdigest()

legacy_layer_json = json.dumps({
    "id": layer_id,
    "created": created_iso,
    "os": "linux",
    "architecture": "amd64",
    "config": image_config_section,
    "container_config": {
        "Hostname": "",
        "Domainname": "",
        "User": "",
        "AttachStdin": False,
        "AttachStdout": False,
        "AttachStderr": False,
        "Tty": False,
        "OpenStdin": False,
        "StdinOnce": False,
        "Env": None,
        "Cmd": None,
        "Image": "",
        "Volumes": None,
        "WorkingDir": "",
        "Entrypoint": None,
        "OnBuild": None,
        "Labels": None,
    },
}, separators=(",", ":")).encode("utf-8")

repo_tags = ["gezi-web:latest"]
if version and version != "latest":
    repo_tags.append(f"gezi-web:{version}")

manifest_bytes = json.dumps([
    {
        "Config": config_filename,
        "RepoTags": repo_tags,
        "Layers": [f"{layer_id}/layer.tar"],
    }
], separators=(",", ":")).encode("utf-8")

repo_map = {"latest": layer_id}
if version and version != "latest":
    repo_map[version] = layer_id
repositories_bytes = json.dumps({"gezi-web": repo_map}, separators=(",", ":")).encode("utf-8")

# 输出标准 docker save v1.2 归档
with tarfile.open(tar_out, mode="w", format=tarfile.USTAR_FORMAT) as otf:
    add_file(otf, config_filename, config_bytes, 0o644)
    add_dir(otf, layer_id, 0o755)
    add_file(otf, f"{layer_id}/VERSION", b"1.0", 0o644)
    add_file(otf, f"{layer_id}/json", legacy_layer_json, 0o644)
    add_file(otf, f"{layer_id}/layer.tar", layer_bytes, 0o644)
    add_file(otf, "manifest.json", manifest_bytes, 0o644)
    add_file(otf, "repositories", repositories_bytes, 0o644)

print(f"  Image tags : {', '.join(repo_tags)}")
print(f"  Config ID  : sha256:{config_sha256}")
print(f"  Layer Diff : sha256:{diff_id}")
print(f"  Binary size: {len(bin_bytes):,} bytes (linux/amd64 ELF)")
print(f"  CA bundle  : {ca_path} ({len(ca_bytes):,} bytes)")
PYEOF

echo "3/3 生成部署文档与 SHA-256 校验清单..."
cp "${GEZI_ROOT}/deploy/docker/docker-compose.yml" "${OUT_DIR}/docker-compose.yml"

cat > "${OUT_DIR}/README-DOCKER.md" <<EOF
# GeZi-Web 极简 Docker 部署指南（linux/amd64 · 群晖 NAS）

本离线镜像包（\`gezi-web-amd64.tar\`，\`gezi-web:latest\` / \`gezi-web:${VERSION}\`）基于 \`FROM scratch\` 与纯 Go 静态二进制打包，内置 IANA 时区数据与 CA 根证书，零外部依赖，支持通过局域网浏览器访问 WebUI 下载。

## 三步启动（群晖 Container Manager）

### 第一步：上传并导入镜像
1. 将 \`gezi-web-amd64.tar\` 上传至群晖任意共享文件夹（例如 \`/docker/gezi-web/\`）。
2. 打开 **Container Manager** → **映像** → **操作** → **导入** → **从文件添加**，选择 \`gezi-web-amd64.tar\` 完成导入。
   （若习惯 SSH，也可直接执行：\`docker load -i gezi-web-amd64.tar\`）

### 第二步：创建容器（二选一）

**方式 A：Container Manager 图形界面**
- 选中 \`gezi-web:latest\` 点击 **运行**；
- **端口设置**：本地端口 \`8976\` → 容器端口 \`8976\`（TCP）；
- **存储空间设置**：
  - 宿主机配置目录（如 \`/docker/gezi-web/config\`）→ 容器路径 \`/config\`（读写）
  - 宿主机下载目录（如 \`/downloads\`）→ 容器路径 \`/downloads\`（读写）
- 环境变量已内置默认值（\`TZ=Asia/Shanghai\`、\`GEZI_ADDR=0.0.0.0:8976\`、\`GEZI_DATA_DIR=/config\`、\`GEZI_DOWNLOAD_DIR=/downloads\`），无需额外填写即可启动。

**方式 B：Docker Compose / Container Manager 项目**
先提前创建宿主机挂载目录（群晖 NAS 上若挂载目录不存在，\`docker compose up\` 会报错或以 root 自动建出不可写目录），再修改同目录 \`docker-compose.yml\` 中的 \`/volume1/downloads\` 为你的实际共享文件夹路径并启动：
\`\`\`bash
mkdir -p /volume1/docker/gezi-web/config /volume1/downloads
docker compose up -d
\`\`\`

### 第三步：局域网访问 WebUI
在浏览器打开：
\`\`\`
http://<群晖局域网IP>:8976
\`\`\`
进入「账号管理」登录夸克（扫码/Cookie）、UC（Cookie）、阿里云盘（扫码/Token）或迅雷云盘（短信/密码/Token），即可解析四家网盘分享链接或浏览我的网盘并高速下载到 \`/downloads\`。

## 常用环境变量

| 变量名 | 容器内置默认值 | 说明 |
| --- | --- | --- |
| \`TZ\` | \`Asia/Shanghai\` | 时区（内置 \`time/tzdata\`，无需挂载宿主机时区） |
| \`GEZI_ADDR\` | \`0.0.0.0:8976\` | WebUI 监听地址与端口 |
| \`GEZI_DATA_DIR\` | \`/config\` | 配置、AES-256-GCM 加密凭据、断点快照与日志目录 |
| \`GEZI_DOWNLOAD_DIR\` | \`/downloads\` | 首次启动时的默认下载保存目录 |
EOF

(
  cd "${OUT_DIR}"
  if command -v shasum >/dev/null 2>&1; then
    shasum -a 256 gezi-web-amd64.tar docker-compose.yml README-DOCKER.md > SHA256SUMS.txt
  else
    sha256sum gezi-web-amd64.tar docker-compose.yml README-DOCKER.md > SHA256SUMS.txt
  fi
)

echo "Packaged Docker bundle: ${OUT_DIR}"
ls -lh "${OUT_DIR}"
