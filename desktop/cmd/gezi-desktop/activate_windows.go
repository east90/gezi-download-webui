// GeZi-Web —— 多网盘高并发下载器
// Copyright (C) 2026  GeZi contributors
// SPDX-License-Identifier: AGPL-3.0-or-later

//go:build windows

package main

import "syscall"

var (
	modUser32Activate       = syscall.NewLazyDLL("user32.dll")
	procAllowSetForegroundW = modUser32Activate.NewProc("AllowSetForegroundWindow")
)

// allowForegroundActivate 解除 Windows 前台锁定，使已运行的单实例主窗可顺利前置。
func allowForegroundActivate() {
	if procAllowSetForegroundW.Find() == nil {
		const asfwAny = ^uintptr(0) // (DWORD)-1
		_, _, _ = procAllowSetForegroundW.Call(asfwAny)
	}
}
