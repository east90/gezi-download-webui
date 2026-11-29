// GeZi-Web —— 多网盘高并发下载器
// Copyright (C) 2026  GeZi contributors
// SPDX-License-Identifier: AGPL-3.0-or-later

package platform

import (
	"os"
	"os/exec"
	"runtime"
	"strconv"
	"sync"
)

// SleepGuard 在有活跃下载任务时阻止 macOS 系统空闲休眠。
//
// 采用 `/usr/bin/caffeinate -i -w <当前进程PID>`：
//   - `-i` 阻止系统空闲睡眠（不强行点亮屏幕）；
//   - `-w <pid>` 将 caffeinate 生命周期绑定到主进程 PID，即使主进程被 SIGKILL，
//     macOS 内核也会自动退出 caffeinate，100% 杜绝孤儿进程残留。
type SleepGuard struct {
	mu       sync.Mutex
	disabled bool
	active   int
	cmd      *exec.Cmd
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

// IsGuarding 返回当前是否正在持有防休眠子进程（或非零引用计数）。
func (g *SleepGuard) IsGuarding() bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.disabled {
		return g.active > 0
	}
	return g.cmd != nil
}

// Stop 强制停止防休眠并归零引用计数（进程优雅退机时调用）。
func (g *SleepGuard) Stop() {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.active = 0
	g.stopLocked()
}

func (g *SleepGuard) ensureStartedLocked() {
	if g.disabled || g.cmd != nil || runtime.GOOS != "darwin" {
		return
	}
	const bin = "/usr/bin/caffeinate"
	if _, err := os.Stat(bin); err != nil {
		return
	}
	cmd := exec.Command(bin, "-i", "-w", strconv.Itoa(os.Getpid()))
	if err := cmd.Start(); err != nil {
		return
	}
	done := make(chan struct{})
	g.cmd = cmd
	g.doneCh = done
	go func(c *exec.Cmd, ch chan struct{}) {
		_ = c.Wait()
		close(ch)
		g.mu.Lock()
		if g.cmd == c {
			g.cmd = nil
			g.doneCh = nil
		}
		g.mu.Unlock()
	}(cmd, done)
}

func (g *SleepGuard) stopLocked() {
	if g.cmd == nil {
		return
	}
	cmd := g.cmd
	done := g.doneCh
	g.cmd = nil
	g.doneCh = nil
	if cmd.Process != nil {
		_ = cmd.Process.Kill()
	}
	if done != nil {
		g.mu.Unlock()
		<-done
		g.mu.Lock()
	}
}
