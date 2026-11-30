#!/usr/bin/env bash
set -euo pipefail

# shellcheck source=env.sh
source "$(dirname "$0")/env.sh"

GOOS_TARGET="${GOOS_TARGET:-$(go env GOOS)}"
GOARCH_TARGET="${GOARCH_TARGET:-$(go env GOARCH)}"
PKG_NAME="gezi-${GOOS_TARGET}-${GOARCH_TARGET}"
OUT_DIR="${GEZI_ROOT}/dist/${PKG_NAME}"

rm -rf "${OUT_DIR}"
mkdir -p "${OUT_DIR}"

echo "Building ${PKG_NAME} (pure Go stdlib, CGO_ENABLED=0)..."
(
  cd "${GEZI_ROOT}/src"
  CGO_ENABLED=0 GOOS="${GOOS_TARGET}" GOARCH="${GOARCH_TARGET}" \
    go build -trimpath -ldflags="-s -w" -o "${OUT_DIR}/gezi" ./cmd/gezi
)

cp "${GEZI_ROOT}/LICENSE" "${OUT_DIR}/LICENSE"
cp "${GEZI_ROOT}/NOTICE.md" "${OUT_DIR}/NOTICE.md"
cp "${GEZI_ROOT}/README.md" "${OUT_DIR}/README.md"

cat > "${OUT_DIR}/start.sh" <<'EOF'
#!/usr/bin/env bash
set -euo pipefail
DIR="$(cd "$(dirname "$0")" && pwd)"
exec "${DIR}/gezi" --data-dir "${DIR}/runtime" --open "$@"
EOF
chmod +x "${OUT_DIR}/start.sh"

(
  cd "${OUT_DIR}"
  shasum -a 256 gezi LICENSE NOTICE.md README.md start.sh > SHA256SUMS.txt
)

echo "Packaged: ${OUT_DIR}"
ls -lh "${OUT_DIR}"
