// GeZi-Web —— 多网盘高并发下载器
// Copyright (C) 2026  GeZi contributors
// SPDX-License-Identifier: AGPL-3.0-or-later

//go:build darwin

package platform

import (
	"os"
	"os/exec"
	"strconv"
)

func (g *SleepGuard) ensureStartedLocked() {
	if g.disabled || g.cmd != nil {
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
