// GeZi-Web —— 多网盘高并发下载器
// Copyright (C) 2026  GeZi contributors
// SPDX-License-Identifier: AGPL-3.0-or-later

//go:build !darwin && !windows

package platform

func (g *SleepGuard) ensureStartedLocked() {}

func (g *SleepGuard) stopLocked() {}
