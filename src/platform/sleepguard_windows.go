// GeZi-Web —— 多网盘高并发下载器
// Copyright (C) 2026  GeZi contributors
// SPDX-License-Identifier: AGPL-3.0-or-later

//go:build windows

package platform

import (
	"runtime"
	"syscall"
	"unsafe"
)

const (
	winESContinuous     = 0x80000000
	winESSystemRequired = 0x00000001

	winPowerRequestContextVersion      = 0
	winPowerRequestContextSimpleString = 0x1
	winPowerRequestSystemRequired      = 1
	winPowerRequestExecutionRequired   = 3
)

var (
	procSetThreadExecutionState = modKernel32.NewProc("SetThreadExecutionState")
	procPowerCreateRequest      = modKernel32.NewProc("PowerCreateRequest")
	procPowerSetRequest         = modKernel32.NewProc("PowerSetRequest")
	procPowerClearRequest       = modKernel32.NewProc("PowerClearRequest")
	procCloseHandle             = modKernel32.NewProc("CloseHandle")
)

// powerRequestContext 对应 Win32 REASON_CONTEXT（保留完整 union 尺寸，兼容 32/64 位）。
type powerRequestContext struct {
	Version            uint32
	Flags              uint32
	SimpleReasonString *uint16
	_                  [2]uintptr
}

// ensureStartedLocked 在独占锁定的 OS 线程上同时启用 S3（SetThreadExecutionState）
// 与 S0ix Modern Standby（PowerSetRequest: SystemRequired + ExecutionRequired）防休眠保活，
// 确保置位与释放严格发生在同一 OS 线程，绝不遗留僵尸保活状态（对齐上游 SleepGuard.cs）。
func (g *SleepGuard) ensureStartedLocked() {
	if g.disabled || g.guarding || g.stopCh != nil {
		return
	}
	stopCh := make(chan struct{})
	doneCh := make(chan struct{})
	readyCh := make(chan bool, 1)

	g.stopCh = stopCh
	g.doneCh = doneCh

	go func() {
		runtime.LockOSThread()
		defer runtime.UnlockOSThread()
		defer close(doneCh)

		legacyOK := false
		if err := procSetThreadExecutionState.Find(); err == nil {
			prev, _, _ := procSetThreadExecutionState.Call(uintptr(winESContinuous | winESSystemRequired))
			legacyOK = prev != 0
		}

		var powerHandle uintptr
		modernOK := false
		if procPowerCreateRequest.Find() == nil && procPowerSetRequest.Find() == nil {
			if reason, err := syscall.UTF16PtrFromString("GeZi: 正在下载，需要保持系统运行"); err == nil {
				ctx := powerRequestContext{
					Version:            winPowerRequestContextVersion,
					Flags:              winPowerRequestContextSimpleString,
					SimpleReasonString: reason,
				}
				h, _, _ := procPowerCreateRequest.Call(uintptr(unsafe.Pointer(&ctx)))
				if h != 0 && h != ^uintptr(0) {
					powerHandle = h
					a, _, _ := procPowerSetRequest.Call(powerHandle, winPowerRequestSystemRequired)
					b, _, _ := procPowerSetRequest.Call(powerHandle, winPowerRequestExecutionRequired)
					modernOK = a != 0 || b != 0
				}
			}
		}

		ok := legacyOK || modernOK
		readyCh <- ok
		if !ok {
			if powerHandle != 0 {
				_, _, _ = procCloseHandle.Call(powerHandle)
			}
			return
		}

		<-stopCh

		// 严格在同一 OS 线程上释放 SetThreadExecutionState 与 PowerRequest
		if legacyOK {
			_, _, _ = procSetThreadExecutionState.Call(uintptr(winESContinuous))
		}
		if powerHandle != 0 {
			if procPowerClearRequest.Find() == nil {
				_, _, _ = procPowerClearRequest.Call(powerHandle, winPowerRequestExecutionRequired)
				_, _, _ = procPowerClearRequest.Call(powerHandle, winPowerRequestSystemRequired)
			}
			_, _, _ = procCloseHandle.Call(powerHandle)
		}
	}()

	g.mu.Unlock()
	ok := <-readyCh
	g.mu.Lock()

	// 若等待期间已被外部 stopLocked 取消，直接退出
	if g.stopCh != stopCh {
		return
	}
	if ok {
		g.guarding = true
	} else {
		g.stopCh = nil
		g.doneCh = nil
	}
}

func (g *SleepGuard) stopLocked() {
	if g.stopCh == nil {
		g.guarding = false
		return
	}
	stopCh := g.stopCh
	doneCh := g.doneCh
	g.stopCh = nil
	g.doneCh = nil
	g.guarding = false
	close(stopCh)
	if doneCh != nil {
		g.mu.Unlock()
		<-doneCh
		g.mu.Lock()
	}
}
