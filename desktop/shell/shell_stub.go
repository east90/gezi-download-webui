// GeZi-Web —— 多网盘高并发下载器
// Copyright (C) 2026  GeZi contributors
// SPDX-License-Identifier: AGPL-3.0-or-later

//go:build !darwin || !cgo

package shell

import "errors"

// ErrUnsupported 表示当前平台或编译配置尚未启用原生桌面壳（请改用纯 Go WebUI 服务）。
var ErrUnsupported = errors.New("desktop shell requires darwin with CGO_ENABLED=1 (future platforms will add shell_<os>.go)")

// New 在非支持平台返回明确错误，供后续 Windows / Linux 桌面壳按 build tag 接入。
func New(Callbacks) (App, error) {
	return nil, ErrUnsupported
}
