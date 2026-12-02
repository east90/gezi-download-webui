#!/usr/bin/env bash
# 一键打包 macOS 原生应用包 dist/GeZi.app（零第三方依赖：纯 Go + 原生 Cocoa/WebKit + 本机 ad-hoc 签名）
set -euo pipefail

source "$(cd "$(dirname "$0")" && pwd)/env.sh"

DEFAULT_VERSION="$(sed -nE 's/^(var|const) Version = "([^"]*)"/\2/p' "${GEZI_ROOT}/desktop/cmd/gezi-desktop/main.go" | head -n 1)"
VERSION="${GEZI_VERSION:-${DEFAULT_VERSION:-2.4.4}}"
VERSION="${VERSION#v}"
GOARCH_TARGET="${GOARCH_TARGET:-$(go env GOARCH)}"
case "${GOARCH_TARGET}" in
  amd64) CLANG_ARCH="x86_64" ;;
  arm64) CLANG_ARCH="arm64" ;;
  *)
    echo "错误：不支持的 macOS 目标架构 GOARCH_TARGET=${GOARCH_TARGET}" >&2
    exit 1
    ;;
esac

APP_BUNDLE="${GEZI_MACOS_APP_PATH:-${GEZI_ROOT}/dist/GeZi.app}"
ZIP_PATH="${GEZI_MACOS_ZIP_PATH:-}"
CONTENTS_DIR="${APP_BUNDLE}/Contents"
MACOS_DIR="${CONTENTS_DIR}/MacOS"
RES_DIR="${CONTENTS_DIR}/Resources"
BIN_PATH="${MACOS_DIR}/gezi-desktop"
LOGO_PNG="${GEZI_ROOT}/src/webui/assets/logo.png"

if [[ "$(uname -s)" != "Darwin" ]]; then
  echo "错误：scripts/package-macos-app.sh 仅可在 macOS 宿主机上运行。" >&2
  exit 1
fi

export CLANG_MODULE_CACHE_PATH="${GOTMPDIR}/clang-modcache"
mkdir -p "${CLANG_MODULE_CACHE_PATH}"

ICONSET_DIR="${GOTMPDIR}/AppIcon.iconset"
ICNS_PATH="${GOTMPDIR}/AppIcon.icns"
rm -rf "${ICONSET_DIR}" "${ICNS_PATH}" "${APP_BUNDLE}"
mkdir -p "${ICONSET_DIR}" "${MACOS_DIR}" "${RES_DIR}"

echo "1/4 生成多分辨率 macOS 应用图标 (AppIcon.icns)..."
for spec in \
  "16 icon_16x16.png" \
  "32 icon_16x16@2x.png" \
  "32 icon_32x32.png" \
  "64 icon_32x32@2x.png" \
  "128 icon_128x128.png" \
  "256 icon_128x128@2x.png" \
  "256 icon_256x256.png" \
  "512 icon_256x256@2x.png" \
  "512 icon_512x512.png" \
  "1024 icon_512x512@2x.png"; do
  px="${spec%% *}"
  fname="${spec#* }"
  sips -z "${px}" "${px}" "${LOGO_PNG}" --out "${ICONSET_DIR}/${fname}" >/dev/null
done
if ! iconutil -c icns "${ICONSET_DIR}" -o "${ICNS_PATH}" 2>/dev/null; then
  # 部分受限沙箱环境会阻断 iconutil 的 UTType 查表，回退为按 Apple ICNS 规范直装 sips 生成的多分辨率 PNG 块
  python3 - "${ICONSET_DIR}" "${ICNS_PATH}" <<'PY'
import os, struct, sys

iconset_dir, out_path = sys.argv[1], sys.argv[2]
mapping = [
    (b"icp4", "icon_16x16.png"),
    (b"icp5", "icon_32x32.png"),
    (b"icp6", "icon_32x32@2x.png"),
    (b"ic07", "icon_128x128.png"),
    (b"ic08", "icon_256x256.png"),
    (b"ic09", "icon_512x512.png"),
    (b"ic10", "icon_512x512@2x.png"),
    (b"ic11", "icon_16x16@2x.png"),
    (b"ic12", "icon_32x32@2x.png"),
    (b"ic13", "icon_128x128@2x.png"),
    (b"ic14", "icon_256x256@2x.png"),
]
chunks = bytearray()
for tag, fname in mapping:
    with open(os.path.join(iconset_dir, fname), "rb") as f:
        data = f.read()
    chunks += tag + struct.pack(">I", 8 + len(data)) + data
with open(out_path, "wb") as out:
    out.write(b"icns" + struct.pack(">I", 8 + len(chunks)) + chunks)
PY
fi
sips -g format -g pixelWidth "${ICNS_PATH}" >/dev/null
cp "${ICNS_PATH}" "${RES_DIR}/AppIcon.icns"

echo "2/4 编译原生桌面壳 desktop/cmd/gezi-desktop (v${VERSION}, darwin/${GOARCH_TARGET}, CGO_ENABLED=1, Cocoa + WebKit)..."
(
  cd "${GEZI_ROOT}/desktop"
  CGO_ENABLED=1 GOOS=darwin GOARCH="${GOARCH_TARGET}" \
    CGO_CFLAGS="-arch ${CLANG_ARCH}" CGO_LDFLAGS="-arch ${CLANG_ARCH}" \
    go build -trimpath -ldflags="-s -w -X main.Version=${VERSION}" -o "${BIN_PATH}" ./cmd/gezi-desktop
)
chmod +x "${BIN_PATH}"

echo "3/4 写入 Info.plist..."
cat > "${CONTENTS_DIR}/Info.plist" <<EOF
<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0">
<dict>
  <key>CFBundleDevelopmentRegion</key>
  <string>zh_CN</string>
  <key>CFBundleDisplayName</key>
  <string>鸽子下载</string>
  <key>CFBundleExecutable</key>
  <string>gezi-desktop</string>
  <key>CFBundleIconFile</key>
  <string>AppIcon</string>
  <key>CFBundleIdentifier</key>
  <string>io.github.east90.gezi</string>
  <key>CFBundleInfoDictionaryVersion</key>
  <string>6.0</string>
  <key>CFBundleName</key>
  <string>鸽子下载</string>
  <key>CFBundlePackageType</key>
  <string>APPL</string>
  <key>CFBundleShortVersionString</key>
  <string>${VERSION}</string>
  <key>CFBundleVersion</key>
  <string>${VERSION}</string>
  <key>LSMinimumSystemVersion</key>
  <string>12.0</string>
  <key>NSHighResolutionCapable</key>
  <true/>
  <key>NSPrincipalClass</key>
  <string>NSApplication</string>
  <key>NSAppTransportSecurity</key>
  <dict>
    <key>NSAllowsLocalNetworking</key>
    <true/>
  </dict>
</dict>
</plist>
EOF

echo "4/4 执行 macOS 本机 ad-hoc 代码签名与校验 (${GOARCH_TARGET})..."
codesign --force --deep --sign - "${APP_BUNDLE}"
codesign --verify --deep --strict "${APP_BUNDLE}"

rm -rf "${ICONSET_DIR}" "${ICNS_PATH}"

if [[ -n "${ZIP_PATH}" ]]; then
  mkdir -p "$(dirname "${ZIP_PATH}")"
  rm -f "${ZIP_PATH}"
  ditto -c -k --sequesterRsrc --keepParent "${APP_BUNDLE}" "${ZIP_PATH}"
  echo "Packaged macOS Archive: ${ZIP_PATH}"
  ls -lh "${ZIP_PATH}"
fi

echo "Packaged macOS App: ${APP_BUNDLE}"
du -sh "${APP_BUNDLE}"
shasum -a 256 "${BIN_PATH}"
