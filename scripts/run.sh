#!/usr/bin/env bash
set -euo pipefail

# shellcheck source=env.sh
source "$(dirname "$0")/env.sh"

if [[ ! -x "${GEZI_ROOT}/dist/gezi" ]]; then
  "${GEZI_ROOT}/scripts/build.sh"
fi

mkdir -p "${GEZI_ROOT}/runtime"
exec "${GEZI_ROOT}/dist/gezi" --data-dir "${GEZI_ROOT}/runtime" "$@"
