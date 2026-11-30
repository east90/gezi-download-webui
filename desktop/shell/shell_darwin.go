// GeZi-Web —— 多网盘高并发下载器
// Copyright (C) 2026  GeZi contributors
// SPDX-License-Identifier: AGPL-3.0-or-later

//go:build darwin && cgo

package shell

/*
#cgo CFLAGS: -x objective-c -fobjc-arc
#cgo LDFLAGS: -framework Cocoa -framework WebKit
#include <stdlib.h>
#include "shell_darwin.h"
*/
import "C"

import (
	"sync"
	"unsafe"

	"gezi/core/appstore"
)

var (
	activeShellMu sync.RWMutex
	activeShell   *darwinShell
)

type darwinShell struct {
	cb       Callbacks
	quitOnce sync.Once
}

// New 创建 macOS 原生 Cocoa + WebKit 桌面应用壳实例。
func New(cb Callbacks) (App, error) {
	sh := &darwinShell{cb: cb}
	activeShellMu.Lock()
	activeShell = sh
	activeShellMu.Unlock()
	return sh, nil
}

func currentShell() *darwinShell {
	activeShellMu.RLock()
	defer activeShellMu.RUnlock()
	return activeShell
}

func (s *darwinShell) Run() {
	var snap SettingsSnapshot
	if s.cb.GetSettings != nil {
		snap = s.cb.GetSettings()
	}
	cMain := C.CString(s.cb.MainURL)
	cMini := C.CString(s.cb.MiniURL)
	cWeb := C.CString(s.cb.WebURL)
	defer C.free(unsafe.Pointer(cMain))
	defer C.free(unsafe.Pointer(cMini))
	defer C.free(unsafe.Pointer(cWeb))

	hasPos := C.int(0)
	if snap.MiniPosSet {
		hasPos = 1
	}
	C.gezi_darwin_run(cMain, cMini, cWeb, hasPos, C.double(snap.MiniLeft), C.double(snap.MiniTop))
}

func (s *darwinShell) ShowMain() {
	C.gezi_darwin_show_main()
}

func (s *darwinShell) NotifyIfHidden(title, body string) {
	cTitle := C.CString(title)
	cBody := C.CString(body)
	defer C.free(unsafe.Pointer(cTitle))
	defer C.free(unsafe.Pointer(cBody))
	C.gezi_darwin_notify_if_hidden(cTitle, cBody)
}

func (s *darwinShell) RefreshTrayState() {
	C.gezi_darwin_refresh_tray()
}

func (s *darwinShell) Quit() {
	C.gezi_darwin_quit()
}

//export goDesktopGetCloseAction
func goDesktopGetCloseAction() C.int {
	sh := currentShell()
	if sh == nil || sh.cb.GetSettings == nil {
		return 0
	}
	switch sh.cb.GetSettings().OnCloseAction {
	case appstore.OnCloseMinimizeToTray:
		return 1
	case appstore.OnCloseExit:
		return 2
	default:
		return 0
	}
}

//export goDesktopSaveCloseAction
func goDesktopSaveCloseAction(code C.int) {
	sh := currentShell()
	if sh == nil || sh.cb.SaveCloseAction == nil {
		return
	}
	action := appstore.OnCloseAsk
	switch int(code) {
	case 1:
		action = appstore.OnCloseMinimizeToTray
	case 2:
		action = appstore.OnCloseExit
	}
	go sh.cb.SaveCloseAction(action)
}

//export goDesktopSaveMiniPos
func goDesktopSaveMiniPos(left C.double, top C.double) {
	sh := currentShell()
	if sh == nil || sh.cb.SaveMiniPos == nil {
		return
	}
	l, t := float64(left), float64(top)
	go sh.cb.SaveMiniPos(l, t)
}

//export goDesktopGetTaskSummary
func goDesktopGetTaskSummary(active *C.int, paused *C.int, total *C.int) {
	sh := currentShell()
	var sum TaskSummary
	if sh != nil && sh.cb.TaskSummary != nil {
		sum = sh.cb.TaskSummary()
	}
	if active != nil {
		*active = C.int(sum.Active)
	}
	if paused != nil {
		*paused = C.int(sum.Paused)
	}
	if total != nil {
		*total = C.int(sum.Total)
	}
}

//export goDesktopPauseAll
func goDesktopPauseAll() {
	sh := currentShell()
	if sh != nil && sh.cb.PauseAll != nil {
		go sh.cb.PauseAll()
	}
}

//export goDesktopResumeAll
func goDesktopResumeAll() {
	sh := currentShell()
	if sh != nil && sh.cb.ResumeAll != nil {
		go sh.cb.ResumeAll()
	}
}

//export goDesktopOpenBrowser
func goDesktopOpenBrowser(rawURL *C.char) {
	sh := currentShell()
	if sh == nil || sh.cb.OpenInBrowser == nil || rawURL == nil {
		return
	}
	u := C.GoString(rawURL)
	go sh.cb.OpenInBrowser(u)
}

//export goDesktopOnClipboardText
func goDesktopOnClipboardText(text *C.char) {
	sh := currentShell()
	if sh == nil || sh.cb.OnClipboardText == nil || text == nil {
		return
	}
	s := C.GoString(text)
	go sh.cb.OnClipboardText(s)
}

//export goDesktopOnQuit
func goDesktopOnQuit() {
	sh := currentShell()
	if sh == nil || sh.cb.OnQuit == nil {
		return
	}
	sh.quitOnce.Do(func() {
		sh.cb.OnQuit()
	})
}
