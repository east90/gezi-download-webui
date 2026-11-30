#!/usr/bin/env bash
# 本地工具链隔离环境：将所有 Go 缓存与配置锁死在项目 .toolchain/ 下，绝不污染全局环境。

_gezi_script_dir="$(cd "$(dirname "${BASH_SOURCE[0]:-$0}")" && pwd)"
export GEZI_ROOT="$(cd "${_gezi_script_dir}/.." && pwd)"

export PATH="${PATH}:/opt/homebrew/bin:/usr/local/bin"
export GOPATH="${GEZI_ROOT}/.toolchain/gopath"
export GOMODCACHE="${GEZI_ROOT}/.toolchain/gopath/pkg/mod"
export GOCACHE="${GEZI_ROOT}/.toolchain/gocache"
export GOTMPDIR="${GEZI_ROOT}/.toolchain/gotmp"
export GOENV="${GEZI_ROOT}/.toolchain/goenv"
export GOTOOLCHAIN="local"
export GOTELEMETRY="off"

mkdir -p "${GOPATH}" "${GOMODCACHE}" "${GOCACHE}" "${GOTMPDIR}"
