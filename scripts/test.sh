#!/usr/bin/env bash
set -euo pipefail

# shellcheck source=env.sh
source "$(dirname "$0")/env.sh"

cd "${GEZI_ROOT}/tests"
go test -v -count=1 "$@" ./...
