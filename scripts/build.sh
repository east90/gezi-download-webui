#!/usr/bin/env bash
set -euo pipefail

# shellcheck source=env.sh
source "$(dirname "$0")/env.sh"

mkdir -p "${GEZI_ROOT}/dist"

cd "${GEZI_ROOT}/src"
go build -trimpath -o "${GEZI_ROOT}/dist/gezi" ./cmd/gezi
echo "Built: ${GEZI_ROOT}/dist/gezi"
