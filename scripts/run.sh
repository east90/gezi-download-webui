#!/usr/bin/env bash
set -euo pipefail

# shellcheck source=env.sh
source "$(dirname "$0")/env.sh"

"${GEZI_ROOT}/scripts/build.sh"

mkdir -p "${GEZI_ROOT}/runtime"
echo "正在启动 GeZi-Web（默认地址：http://127.0.0.1:8976，传 --open 可自动打开浏览器）…"
exec "${GEZI_ROOT}/dist/gezi" --data-dir "${GEZI_ROOT}/runtime" "$@"
