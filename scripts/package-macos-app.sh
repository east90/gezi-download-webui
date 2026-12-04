#!/usr/bin/env bash
# 一键打包 macOS 原生应用包 dist/GeZi.app（零第三方依赖：纯 Go + 原生 Cocoa/WebKit + 本机 ad-hoc 签名）
set -euo pipefail

source "$(cd "$(dirname "$0")" && pwd)/env.sh"

DEFAULT_VERSION="$(sed -nE 's/^(var|const) Version = "([^"]*)"/\2/p' "${GEZI_ROOT}/desktop/cmd/gezi-desktop/main.go" | head -n 1)"
VERSION="${GEZI_VERSION:-${DEFAULT_VERSION:-2.4.6}}"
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

resolve_default_macos_min() {
  local go_ver minor
  go_ver="$(go env GOVERSION 2>/dev/null || true)"
  if [[ "${go_ver}" =~ ^go1\.([0-9]+) ]]; then
    minor="${BASH_REMATCH[1]}"
    if (( minor >= 27 )); then
      echo "13.0"
      return
    elif (( minor <= 24 )); then
      echo "11.0"
      return
    else
      echo "12.0"
      return
    fi
  fi
  echo "13.0"
}

MACOS_MIN_VERSION="${GEZI_MACOS_MIN_VERSION:-$(resolve_default_macos_min)}"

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

echo "2/4 编译原生桌面壳 desktop/cmd/gezi-desktop (v${VERSION}, darwin/${GOARCH_TARGET}, minOS macOS ${MACOS_MIN_VERSION}, CGO_ENABLED=1, Cocoa + WebKit)..."
(
  cd "${GEZI_ROOT}/desktop"
  export MACOSX_DEPLOYMENT_TARGET="${MACOS_MIN_VERSION}"
  export CGO_ENABLED=1
  export GOOS=darwin
  export GOARCH="${GOARCH_TARGET}"
  if [[ "${GOARCH_TARGET}" == "amd64" ]]; then
    export GOAMD64=v1
  fi
  export CGO_CFLAGS="-arch ${CLANG_ARCH} -mmacosx-version-min=${MACOS_MIN_VERSION}"
  export CGO_LDFLAGS="-arch ${CLANG_ARCH} -mmacosx-version-min=${MACOS_MIN_VERSION}"
  go build -trimpath -ldflags="-s -w -X main.Version=${VERSION}" -o "${BIN_PATH}" ./cmd/gezi-desktop
)
chmod +x "${BIN_PATH}"

BIN_FILE_INFO="$(file "${BIN_PATH}")"
if [[ "${BIN_FILE_INFO}" != *"Mach-O 64-bit executable ${CLANG_ARCH}"* ]]; then
  echo "错误：编译产物架构异常，期望 ${CLANG_ARCH}，实际为：${BIN_FILE_INFO}" >&2
  exit 1
fi
ACTUAL_MINOS="$(otool -l "${BIN_PATH}" | awk '
  /cmd LC_BUILD_VERSION/ { in_bv=1; next }
  in_bv && /minos / { print $2; exit }
  /cmd LC_VERSION_MIN_MACOSX/ { in_vm=1; next }
  in_vm && /version / { print $2; exit }
')"
if [[ -z "${ACTUAL_MINOS}" ]]; then
  echo "错误：无法从 Mach-O 头解析最低 macOS 版本 (minos)" >&2
  exit 1
fi
if [[ "${ACTUAL_MINOS}" != "${MACOS_MIN_VERSION}" && "${ACTUAL_MINOS}" != "${MACOS_MIN_VERSION}.0" ]]; then
  echo "错误：Mach-O minos=${ACTUAL_MINOS} 与预期最低 macOS 版本 ${MACOS_MIN_VERSION} 不一致" >&2
  exit 1
fi
echo "    校验通过: ${BIN_FILE_INFO} (minos=${ACTUAL_MINOS})"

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
  <string>${MACOS_MIN_VERSION}</string>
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
