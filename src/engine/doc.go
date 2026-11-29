// GeZi-Web —— 多网盘高并发下载器
// Copyright (C) 2026  GeZi contributors
// SPDX-License-Identifier: AGPL-3.0-or-later

// Package engine 实现 GeZi-Web 高并发分片下载引擎、无锁随机写落盘、
// GZRESUME 1 断点续传、动态工作窃取规划器、MP4 尾部 moov 优先预取、
// 直链 300s 过期自愈以及多网盘独立连接预算的任务调度队列。
package engine
