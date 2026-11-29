// GeZi-Web —— 多网盘高并发下载器
// Copyright (C) 2026  GeZi contributors
// SPDX-License-Identifier: AGPL-3.0-or-later

// Package platform 提供跨平台本机系统集成（主力适配 macOS）：
// Finder 定位与目录打开、VLC 边下边播探测与拉起、基于 caffeinate -i -w <pid> 的
// 零孤儿进程防休眠守卫，以及默认浏览器打开能力。非 macOS 平台均优雅降级，绝不 panic。
package platform
