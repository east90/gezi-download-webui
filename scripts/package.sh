#!/usr/bin/env bash
set -euo pipefail

# shellcheck source=env.sh
source "$(dirname "$0")/env.sh"

DEFAULT_VERSION="$(sed -nE 's/^(var|const) Version = "([^"]*)"/\2/p' "${GEZI_ROOT}/src/cmd/gezi/main.go" | head -n 1)"
VERSION="${GEZI_VERSION:-${DEFAULT_VERSION:-2.4.6}}"
VERSION="${VERSION#v}"
GOOS_TARGET="${GOOS_TARGET:-$(go env GOOS)}"
GOARCH_TARGET="${GOARCH_TARGET:-$(go env GOARCH)}"
PKG_NAME="gezi-${GOOS_TARGET}-${GOARCH_TARGET}"
OUT_DIR="${GEZI_PKG_OUT_DIR:-${GEZI_ROOT}/dist/${PKG_NAME}}"

BIN_NAME="gezi"
if [[ "${GOOS_TARGET}" == "windows" ]]; then
  BIN_NAME="gezi.exe"
fi

rm -rf "${OUT_DIR}"
mkdir -p "${OUT_DIR}"

echo "Building ${PKG_NAME} v${VERSION} (pure Go stdlib, CGO_ENABLED=0)..."
(
  cd "${GEZI_ROOT}/src"
  export CGO_ENABLED=0
  export GOOS="${GOOS_TARGET}"
  export GOARCH="${GOARCH_TARGET}"
  if [[ "${GOARCH_TARGET}" == "amd64" ]]; then
    export GOAMD64=v1
  fi
  go build -trimpath -ldflags="-s -w -X main.Version=${VERSION}" -o "${OUT_DIR}/${BIN_NAME}" ./cmd/gezi
)

cp "${GEZI_ROOT}/LICENSE" "${OUT_DIR}/LICENSE"
cp "${GEZI_ROOT}/NOTICE.md" "${OUT_DIR}/NOTICE.md"
cp "${GEZI_ROOT}/README.md" "${OUT_DIR}/README.md"

if [[ "${GOOS_TARGET}" == "windows" ]]; then
  START_SCRIPT="start.bat"
  printf '@echo off\r\nchcp 65001 >nul\r\nsetlocal\r\nset "DIR=%%~dp0"\r\n"%%DIR%%gezi.exe" --data-dir "%%DIR%%runtime" --open %%*\r\n' > "${OUT_DIR}/${START_SCRIPT}"
else
  START_SCRIPT="start.sh"
  cat > "${OUT_DIR}/${START_SCRIPT}" <<'EOF'
#!/usr/bin/env bash
set -euo pipefail
DIR="$(cd "$(dirname "$0")" && pwd)"
exec "${DIR}/gezi" --data-dir "${DIR}/runtime" --open "$@"
EOF
  chmod +x "${OUT_DIR}/${START_SCRIPT}"
fi

(
  cd "${OUT_DIR}"
  if command -v shasum >/dev/null 2>&1; then
    shasum -a 256 "${BIN_NAME}" LICENSE NOTICE.md README.md "${START_SCRIPT}" > SHA256SUMS.txt
  else
    sha256sum "${BIN_NAME}" LICENSE NOTICE.md README.md "${START_SCRIPT}" > SHA256SUMS.txt
  fi
)

echo "Packaged: ${OUT_DIR}"
ls -lh "${OUT_DIR}"
