// GeZi-Web —— 多网盘高并发下载器
// Copyright (C) 2026  GeZi contributors
// SPDX-License-Identifier: AGPL-3.0-or-later

// Package platform 提供跨平台本机系统集成（适配 macOS / Windows / Linux）：
// 文件管理器定位与目录打开、VLC 边下边播探测与拉起、防休眠守卫
// （macOS 基于 caffeinate -i -w <pid>，Windows 基于 PowerSetRequest + SetThreadExecutionState），
// 以及默认浏览器打开能力。无头 Linux / Docker 与其他平台均优雅降级，绝不 panic。
package platform
