// GeZi-Web —— 多网盘高并发下载器
// Copyright (C) 2026  GeZi contributors
// SPDX-License-Identifier: AGPL-3.0-or-later

package platform

import (
	"os/exec"
	"sync"
)

// SleepGuard 在有活跃下载任务时阻止宿主机系统空闲休眠（macOS 下使用 caffeinate，Windows 下使用 PowerSetRequest + SetThreadExecutionState，其他平台无副作用）。
type SleepGuard struct {
	mu       sync.Mutex
	disabled bool
	active   int
	guarding bool
	cmd      *exec.Cmd
	stopCh   chan struct{}
	doneCh   chan struct{}
}

// NewSleepGuard 创建防休眠守卫。disabled=true 可在测试中关闭真实系统进程拉起。
func NewSleepGuard(disabled bool) *SleepGuard {
	return &SleepGuard{disabled: disabled}
}

// SetActiveCount 按当前活跃下载数同步防休眠状态（>0 开启，<=0 立即停止）。
func (g *SleepGuard) SetActiveCount(n int) {
	if n < 0 {
		n = 0
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	g.active = n
	if g.active > 0 {
		g.ensureStartedLocked()
	} else {
		g.stopLocked()
	}
}

// Acquire 引用计数 +1，从 0 变 1 时启动防休眠。
func (g *SleepGuard) Acquire() {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.active++
	if g.active == 1 {
		g.ensureStartedLocked()
	}
}

// Release 引用计数 -1，归零时停止防休眠。
func (g *SleepGuard) Release() {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.active > 0 {
		g.active--
	}
	if g.active == 0 {
		g.stopLocked()
	}
}

// IsGuarding 返回当前是否正在持有防休眠保活状态（或非零引用计数）。
func (g *SleepGuard) IsGuarding() bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.disabled {
		return g.active > 0
	}
	return g.guarding || g.cmd != nil
}

// Stop 强制停止防休眠并归零引用计数（进程优雅退机时调用）。
func (g *SleepGuard) Stop() {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.active = 0
	g.stopLocked()
}
