// GeZi-Web —— 多网盘高并发下载器
// Copyright (C) 2026  GeZi contributors
// SPDX-License-Identifier: AGPL-3.0-or-later

//go:build windows

package shell

import (
	"fmt"
	"runtime"
	"strings"
	"sync"
	"syscall"
	"unsafe"

	"gezi/core/appstore"
)

const (
	winMainDefaultW = 1240
	winMainDefaultH = 780
	winMainMinW     = 900
	winMainMinH     = 640
	winMiniWidth    = 250
	winMiniHeight   = 152

	trayIconID       = 1
	trayClickTimerID = 101

	menuIDShowMain   = 2001
	menuIDToggleMini = 2002
	menuIDPauseAll   = 2003
	menuIDResumeAll  = 2004
	menuIDOpenWebUI  = 2005
	menuIDQuit       = 2006
)

type toastPayload struct {
	title string
	body  string
}

var (
	winActiveShellMu sync.RWMutex
	winActiveShell   *windowsShell
)

type windowsShell struct {
	cb       Callbacks
	quitOnce sync.Once

	hInst         uintptr
	appIcon       uintptr
	trayIcon      uintptr
	ownedTrayIcon bool

	mainHwnd uintptr
	miniHwnd uintptr

	wv2Env   *iCoreWebView2Environment
	mainView *wv2View
	miniView *wv2View

	hasMiniPos bool
	miniLeft   float64
	miniTop    float64

	taskbarCreatedMsg uint32
	trayAdded         bool
	trayTimerActive   bool

	clipboardRegistered bool
	lastClipboardText   string

	hasShownFirstMinToast bool
	browserFallback       bool
	quitting              bool

	toastMu    sync.Mutex
	toastQueue []toastPayload
}

// New 创建 Windows 原生 Win32 + WebView2 桌面应用壳实例（纯 Go，零 CGO）。
func New(cb Callbacks) (App, error) {
	sh := &windowsShell{cb: cb}
	winActiveShellMu.Lock()
	winActiveShell = sh
	winActiveShellMu.Unlock()
	return sh, nil
}

func currentWinShell() *windowsShell {
	winActiveShellMu.RLock()
	defer winActiveShellMu.RUnlock()
	return winActiveShell
}

func (s *windowsShell) Run() {
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()

	// 1. Per-Monitor V2 DPI 感知（需在创建任意窗口前调用）
	if procSetProcessDpiCtx.Find() == nil {
		_, _, _ = procSetProcessDpiCtx.Call(dpiAwarenessContextPerMonitorAwareV2)
	}

	// 2. 初始化 COM STA（WebView2 与 Shell 均要求 STA）
	coHr, _, _ := procCoInitializeEx.Call(0, coInitApartmentThreaded|coInitDisableOle1Dde)
	if int32(coHr) >= 0 {
		defer procCoUninitialize.Call()
	}

	if s.cb.GetSettings != nil {
		snap := s.cb.GetSettings()
		s.hasMiniPos = snap.MiniPosSet
		s.miniLeft = snap.MiniLeft
		s.miniTop = snap.MiniTop
	}

	s.hInst, _, _ = procGetModuleHandleW.Call(0)
	s.appIcon = loadEmbeddedAppIcon(s.hInst)
	if s.appIcon == 0 {
		s.appIcon, _, _ = procLoadIconW.Call(0, idiApplication)
	}

	// 托盘图标优先绘制 crisp 下载箭头，失败时回落应用图标
	smIconPx, _, _ := procGetSystemMetrics.Call(smCxSmIcon)
	if smIconPx < 16 {
		smIconPx = 16
	}
	if arrowIcon := createDownloadArrowIcon(int(smIconPx)); arrowIcon != 0 {
		s.trayIcon = arrowIcon
		s.ownedTrayIcon = true
	} else {
		s.trayIcon = s.appIcon
	}

	// 监听 explorer.exe 重启广播以便自动恢复托盘图标
	tbMsg, _, _ := procRegisterWindowMessageW.Call(uintptr(unsafe.Pointer(utf16Ptr("TaskbarCreated"))))
	s.taskbarCreatedMsg = uint32(tbMsg)

	s.setupMainWindow()
	s.setupMiniWindow()
	s.setupTrayIcon()
	s.startClipboardListener()
	s.initWebView2()

	if !s.browserFallback && s.mainHwnd != 0 {
		s.showMainWindow()
	}

	var msg winMsg
	for {
		ret, _, _ := procGetMessageW.Call(uintptr(unsafe.Pointer(&msg)), 0, 0, 0)
		if int32(ret) <= 0 {
			break
		}
		_, _, _ = procTranslateMessage.Call(uintptr(unsafe.Pointer(&msg)))
		_, _, _ = procDispatchMessageW.Call(uintptr(unsafe.Pointer(&msg)))
	}

	s.cleanupResources()
}

func (s *windowsShell) ShowMain() {
	if s.mainHwnd != 0 {
		_, _, _ = procPostMessageW.Call(s.mainHwnd, wmGeZiShowMain, 0, 0)
	}
}

func (s *windowsShell) NotifyIfHidden(title, body string) {
	if s.mainHwnd == 0 {
		return
	}
	s.toastMu.Lock()
	s.toastQueue = append(s.toastQueue, toastPayload{title: title, body: body})
	s.toastMu.Unlock()
	_, _, _ = procPostMessageW.Call(s.mainHwnd, wmGeZiNotify, 0, 0)
}

func (s *windowsShell) RefreshTrayState() {
	if s.mainHwnd != 0 {
		_, _, _ = procPostMessageW.Call(s.mainHwnd, wmGeZiRefreshTray, 0, 0)
	}
}

func (s *windowsShell) Quit() {
	if s.mainHwnd != 0 {
		_, _, _ = procPostMessageW.Call(s.mainHwnd, wmGeZiQuit, 0, 0)
	}
}

// -------------------- 窗口创建（主窗 + 250px 置顶迷你小窗） --------------------

func (s *windowsShell) setupMainWindow() {
	className := utf16Ptr("GeZiDesktopMainWindow")
	hCursor, _, _ := procLoadCursorW.Call(0, idcArrow)
	wc := wndClassExW{
		cbSize:        uint32(unsafe.Sizeof(wndClassExW{})),
		style:         csHRedraw | csVRedraw,
		lpfnWndProc:   syscall.NewCallback(winMainWndProc),
		hInstance:     s.hInst,
		hIcon:         s.appIcon,
		hCursor:       hCursor,
		lpszClassName: className,
		hIconSm:       s.trayIcon,
	}
	_, _, _ = procRegisterClassExW.Call(uintptr(unsafe.Pointer(&wc)))

	wa := getPrimaryWorkArea()
	w := int32(winMainDefaultW)
	h := int32(winMainDefaultH)
	waW := wa.Right - wa.Left
	waH := wa.Bottom - wa.Top
	if w > waW-40 {
		w = waW - 40
	}
	if h > waH-40 {
		h = waH - 40
	}
	x := wa.Left + (waW-w)/2
	y := wa.Top + (waH-h)/2

	style := uintptr(wsPopup | wsThickFrame | wsMinimizeBox | wsMaximizeBox | wsSysMenu | wsClipChild)
	hwnd, _, _ := procCreateWindowExW.Call(
		wsExAppWindow,
		uintptr(unsafe.Pointer(className)),
		uintptr(unsafe.Pointer(utf16Ptr("鸽子下载"))),
		style,
		uintptr(x), uintptr(y), uintptr(w), uintptr(h),
		0, 0, s.hInst, 0,
	)
	s.mainHwnd = hwnd
	if hwnd != 0 {
		// 根据真实窗口 DPI 调整初始尺寸并重新居中
		dpi := getWindowDPI(hwnd)
		sw := scaleDPI(winMainDefaultW, dpi)
		sh := scaleDPI(winMainDefaultH, dpi)
		if sw > waW-40 {
			sw = waW - 40
		}
		if sh > waH-40 {
			sh = waH - 40
		}
		sx := wa.Left + (waW-sw)/2
		sy := wa.Top + (waH-sh)/2
		_, _, _ = procSetWindowPos.Call(hwnd, 0, uintptr(sx), uintptr(sy), uintptr(sw), uintptr(sh), swpNoZOrder|swpNoActivate|swpFrameChanged)

		isDark := s.cb.GetSettings != nil && s.cb.GetSettings().Theme == "dark"
		applyWindowDWM(hwnd, isDark)
	}
}

func (s *windowsShell) setupMiniWindow() {
	className := utf16Ptr("GeZiDesktopMiniWindow")
	hCursor, _, _ := procLoadCursorW.Call(0, idcArrow)
	wc := wndClassExW{
		cbSize:        uint32(unsafe.Sizeof(wndClassExW{})),
		style:         csHRedraw | csVRedraw,
		lpfnWndProc:   syscall.NewCallback(winMiniWndProc),
		hInstance:     s.hInst,
		hIcon:         s.appIcon,
		hCursor:       hCursor,
		lpszClassName: className,
		hIconSm:       s.trayIcon,
	}
	_, _, _ = procRegisterClassExW.Call(uintptr(unsafe.Pointer(&wc)))

	dpi := getWindowDPI(s.mainHwnd)
	w := scaleDPI(winMiniWidth, dpi)
	h := scaleDPI(winMiniHeight, dpi)
	x, y := s.resolveMiniOrigin(w, h)

	hwnd, _, _ := procCreateWindowExW.Call(
		wsExTopMost|wsExToolWindow,
		uintptr(unsafe.Pointer(className)),
		uintptr(unsafe.Pointer(utf16Ptr("鸽子下载 · 小窗"))),
		wsPopup|wsClipChild,
		uintptr(x), uintptr(y), uintptr(w), uintptr(h),
		0, 0, s.hInst, 0,
	)
	s.miniHwnd = hwnd
	if hwnd != 0 {
		isDark := s.cb.GetSettings != nil && s.cb.GetSettings().Theme == "dark"
		applyWindowDWM(hwnd, isDark)
	}
}

func (s *windowsShell) initWebView2() {
	userDataDir := resolveWebView2UserDataFolder()
	err := createWebView2Environment(userDataDir, func(env *iCoreWebView2Environment, envErr error) {
		if envErr != nil || env == nil {
			s.enterBrowserFallback()
			return
		}
		s.wv2Env = env

		attachWebView2Controller(
			env,
			s.mainHwnd,
			s.cb.MainURL,
			true,
			s.handleDesktopAction,
			s.openExternalURL,
			func(view *wv2View, ctrlErr error) {
				if ctrlErr != nil || view == nil {
					s.enterBrowserFallback()
					return
				}
				s.mainView = view
				view.resize()
				s.syncMaximizedState()
			},
		)

		if s.miniHwnd != 0 {
			attachWebView2Controller(
				env,
				s.miniHwnd,
				s.cb.MiniURL,
				false,
				s.handleDesktopAction,
				s.openExternalURL,
				func(view *wv2View, ctrlErr error) {
					if ctrlErr == nil && view != nil {
						s.miniView = view
						view.resize()
						vis, _, _ := procIsWindowVisible.Call(s.miniHwnd)
						view.setVisible(vis != 0)
					}
				},
			)
		}
	})
	if err != nil {
		s.enterBrowserFallback()
	}
}

func (s *windowsShell) enterBrowserFallback() {
	if s.browserFallback {
		return
	}
	s.browserFallback = true
	if s.mainHwnd != 0 {
		_, _, _ = procShowWindow.Call(s.mainHwnd, swHide)
	}
	if s.miniHwnd != 0 {
		_, _, _ = procShowWindow.Call(s.miniHwnd, swHide)
	}
	if s.cb.WebURL != "" {
		if s.cb.OpenInBrowser != nil {
			go s.cb.OpenInBrowser(s.cb.WebURL)
		} else {
			shellOpenURL(s.cb.WebURL)
		}
	}
	s.showTrayNotification(
		"鸽子下载已转入浏览器模式",
		"未检测到 Edge WebView2 运行时，已在浏览器打开 WebUI（系统托盘常驻与剪贴板联动仍正常可用）。",
	)
}

func (s *windowsShell) openExternalURL(rawURL string) {
	if s.cb.OpenInBrowser != nil {
		go s.cb.OpenInBrowser(rawURL)
		return
	}
	shellOpenURL(rawURL)
}

// -------------------- 系统托盘图标与动态右键菜单 --------------------

func (s *windowsShell) setupTrayIcon() {
	if s.mainHwnd == 0 {
		return
	}
	var nid notifyIconDataW
	nid.cbSize = uint32(unsafe.Sizeof(nid))
	nid.hWnd = s.mainHwnd
	nid.uID = trayIconID
	nid.uFlags = nifMessage | nifIcon | nifTip
	nid.uCallbackMessage = wmGeZiTray
	nid.hIcon = s.trayIcon
	copyUTF16Fixed(nid.szTip[:], "鸽子下载 · 单击开关小窗，双击打开主窗，右键菜单")

	r, _, _ := procShellNotifyIconW.Call(nimAdd, uintptr(unsafe.Pointer(&nid)))
	if r != 0 {
		s.trayAdded = true
	}
}

func (s *windowsShell) removeTrayIcon() {
	if !s.trayAdded || s.mainHwnd == 0 {
		return
	}
	var nid notifyIconDataW
	nid.cbSize = uint32(unsafe.Sizeof(nid))
	nid.hWnd = s.mainHwnd
	nid.uID = trayIconID
	_, _, _ = procShellNotifyIconW.Call(nimDelete, uintptr(unsafe.Pointer(&nid)))
	s.trayAdded = false
}

func (s *windowsShell) showTrayNotification(title, body string) {
	if !s.trayAdded || s.mainHwnd == 0 {
		return
	}
	if strings.TrimSpace(title) == "" {
		title = "鸽子下载"
	}
	var nid notifyIconDataW
	nid.cbSize = uint32(unsafe.Sizeof(nid))
	nid.hWnd = s.mainHwnd
	nid.uID = trayIconID
	nid.uFlags = nifInfo
	nid.dwInfoFlags = niifInfo | niifNoSound
	copyUTF16Fixed(nid.szInfoTitle[:], title)
	copyUTF16Fixed(nid.szInfo[:], body)
	_, _, _ = procShellNotifyIconW.Call(nimModify, uintptr(unsafe.Pointer(&nid)))
}

func (s *windowsShell) showTrayContextMenu() {
	if s.mainHwnd == 0 {
		return
	}
	var sum TaskSummary
	if s.cb.TaskSummary != nil {
		sum = s.cb.TaskSummary()
	}

	hMenu, _, _ := procCreatePopupMenu.Call()
	if hMenu == 0 {
		return
	}
	defer procDestroyMenu.Call(hMenu)

	appendItem := func(flags uintptr, id uintptr, text string) {
		p := utf16Ptr(text)
		_, _, _ = procAppendMenuW.Call(hMenu, flags, id, uintptr(unsafe.Pointer(p)))
	}

	appendItem(mfString, menuIDShowMain, "显示主窗口")

	if !s.browserFallback {
		miniVis := s.isMiniVisible()
		miniFlags := uintptr(mfString)
		miniText := "显示小窗"
		if miniVis {
			miniFlags |= mfChecked
			miniText = "隐藏小窗"
		}
		appendItem(miniFlags, menuIDToggleMini, miniText)
	}

	if sum.Active > 0 {
		appendItem(mfString, menuIDPauseAll, fmt.Sprintf("暂停全部（%d）", sum.Active))
	} else if sum.Paused > 0 {
		appendItem(mfString, menuIDResumeAll, fmt.Sprintf("恢复全部（%d）", sum.Paused))
	} else {
		appendItem(mfString|mfGrayed, menuIDPauseAll, "暂停全部")
	}

	appendItem(mfString, menuIDOpenWebUI, "在浏览器中打开 WebUI")
	_, _, _ = procAppendMenuW.Call(hMenu, mfSeparator, 0, 0)
	appendItem(mfString, menuIDQuit, "退出")

	var pt winPoint
	_, _, _ = procGetCursorPos.Call(uintptr(unsafe.Pointer(&pt)))

	// Win32 规范：弹出托盘右键菜单前必须 SetForegroundWindow，并在结束后发送 WM_NULL
	_, _, _ = procSetForegroundWindow.Call(s.mainHwnd)
	cmd, _, _ := procTrackPopupMenuEx.Call(
		hMenu,
		tpmLeftAlign|tpmBottomAlign|tpmRightButton|tpmReturnCmd|tpmNonotify,
		uintptr(pt.X),
		uintptr(pt.Y),
		s.mainHwnd,
		0,
	)
	_, _, _ = procPostMessageW.Call(s.mainHwnd, wmNull, 0, 0)

	switch cmd {
	case menuIDShowMain:
		s.showMainWindow()
	case menuIDToggleMini:
		s.toggleMiniWindow()
	case menuIDPauseAll:
		if s.cb.PauseAll != nil {
			go s.cb.PauseAll()
		}
	case menuIDResumeAll:
		if s.cb.ResumeAll != nil {
			go s.cb.ResumeAll()
		}
	case menuIDOpenWebUI:
		if s.cb.WebURL != "" {
			s.openExternalURL(s.cb.WebURL)
		}
	case menuIDQuit:
		s.confirmAndQuit()
	}
}

func (s *windowsShell) handleTrayMessage(event uint32) {
	switch event {
	case wmLButtonUp:
		if s.browserFallback {
			s.showMainWindow()
			return
		}
		// 延迟 240ms 分流单击（小窗）与双击（主窗）
		if !s.trayTimerActive {
			delay := uintptr(240)
			if dbl, _, _ := procGetDoubleClickTime.Call(); dbl >= 200 && dbl <= 320 {
				delay = dbl
			}
			_, _, _ = procSetTimer.Call(s.mainHwnd, trayClickTimerID, delay, 0)
			s.trayTimerActive = true
		}
	case wmLButtonDblClk:
		s.cancelTrayClickTimer()
		s.showMainWindow()
	case wmRButtonUp, wmContextMenu:
		s.cancelTrayClickTimer()
		s.showTrayContextMenu()
	case ninBalloonUserClk:
		s.showMainWindow()
	}
}

func (s *windowsShell) cancelTrayClickTimer() {
	if s.trayTimerActive && s.mainHwnd != 0 {
		_, _, _ = procKillTimer.Call(s.mainHwnd, trayClickTimerID)
		s.trayTimerActive = false
	}
}

// -------------------- 窗口显隐、关闭策略与退出流程 --------------------

func (s *windowsShell) isMainHidden() bool {
	if s.browserFallback || s.mainHwnd == 0 {
		return true
	}
	vis, _, _ := procIsWindowVisible.Call(s.mainHwnd)
	if vis == 0 {
		return true
	}
	iconic, _, _ := procIsIconic.Call(s.mainHwnd)
	return iconic != 0
}

func (s *windowsShell) showMainWindow() {
	if s.browserFallback {
		if s.cb.WebURL != "" {
			s.openExternalURL(s.cb.WebURL)
		}
		return
	}
	if s.mainHwnd == 0 {
		return
	}
	iconic, _, _ := procIsIconic.Call(s.mainHwnd)
	if iconic != 0 {
		_, _, _ = procShowWindow.Call(s.mainHwnd, swRestore)
	} else {
		_, _, _ = procShowWindow.Call(s.mainHwnd, swShow)
	}
	_, _, _ = procSetForegroundWindow.Call(s.mainHwnd)
	if s.mainView != nil {
		s.mainView.setVisible(true)
		s.mainView.resize()
		s.mainView.executeScript("if (window.__geziOnShowMain) window.__geziOnShowMain();")
	}
}

func (s *windowsShell) hideMainWindow(allowHint bool) {
	if s.mainHwnd == 0 {
		return
	}
	if s.mainView != nil {
		s.mainView.setVisible(false)
	}
	_, _, _ = procShowWindow.Call(s.mainHwnd, swHide)
	if allowHint && !s.hasShownFirstMinToast {
		s.hasShownFirstMinToast = true
		s.showTrayNotification("鸽子下载仍在后台运行", "双击系统托盘图标重新打开，右键可选「退出」")
	}
}

func (s *windowsShell) isMiniVisible() bool {
	if s.miniHwnd == 0 {
		return false
	}
	vis, _, _ := procIsWindowVisible.Call(s.miniHwnd)
	return vis != 0
}

func (s *windowsShell) resolveMiniOrigin(w, h int32) (int32, int32) {
	if s.hasMiniPos {
		x := int32(s.miniLeft)
		y := int32(s.miniTop)
		if isPointInAnyMonitorWorkArea(x, y, w, h) {
			return x, y
		}
	}
	wa := getPrimaryWorkArea()
	return wa.Right - w - 20, wa.Bottom - h - 24
}

func (s *windowsShell) toggleMiniWindow() {
	if s.browserFallback || s.miniHwnd == 0 {
		return
	}
	if s.isMiniVisible() {
		s.hideMiniWindow()
		return
	}
	dpi := getWindowDPI(s.miniHwnd)
	w := scaleDPI(winMiniWidth, dpi)
	h := scaleDPI(winMiniHeight, dpi)
	x, y := s.resolveMiniOrigin(w, h)
	_, _, _ = procSetWindowPos.Call(s.miniHwnd, hwndTopMost, uintptr(x), uintptr(y), uintptr(w), uintptr(h), swpShowWindow|swpNoActivate)
	if s.miniView != nil {
		s.miniView.resize()
		s.miniView.setVisible(true)
	}
}

func (s *windowsShell) hideMiniWindow() {
	if s.miniHwnd == 0 {
		return
	}
	s.saveMiniPosition()
	if s.miniView != nil {
		s.miniView.setVisible(false)
	}
	_, _, _ = procShowWindow.Call(s.miniHwnd, swHide)
}

func (s *windowsShell) saveMiniPosition() {
	if s.miniHwnd == 0 {
		return
	}
	var rc winRect
	r, _, _ := procGetWindowRect.Call(s.miniHwnd, uintptr(unsafe.Pointer(&rc)))
	if r == 0 {
		return
	}
	s.hasMiniPos = true
	s.miniLeft = float64(rc.Left)
	s.miniTop = float64(rc.Top)
	if s.cb.SaveMiniPos != nil {
		go s.cb.SaveMiniPos(s.miniLeft, s.miniTop)
	}
}

func (s *windowsShell) handleDesktopAction(action string, _ map[string]any) {
	switch action {
	case "minimize":
		if s.mainHwnd != 0 {
			_, _, _ = procShowWindow.Call(s.mainHwnd, swMinimize)
		}
	case "maximize":
		if s.mainHwnd != 0 {
			zoomed, _, _ := procIsZoomed.Call(s.mainHwnd)
			if zoomed != 0 {
				_, _, _ = procShowWindow.Call(s.mainHwnd, swRestore)
			} else {
				_, _, _ = procShowWindow.Call(s.mainHwnd, swMaximize)
			}
		}
	case "close":
		s.handleMainCloseRequest()
	case "drag-main":
		if s.mainHwnd != 0 {
			_, _, _ = procReleaseCapture.Call()
			_, _, _ = procSendMessageW.Call(s.mainHwnd, wmNCLButtonDown, htCaption, 0)
		}
	case "drag-mini":
		if s.miniHwnd != 0 {
			_, _, _ = procReleaseCapture.Call()
			_, _, _ = procSendMessageW.Call(s.miniHwnd, wmNCLButtonDown, htCaption, 0)
		}
	case "hide-mini":
		s.hideMiniWindow()
	case "open-main":
		s.showMainWindow()
	}
}

func (s *windowsShell) syncMaximizedState() {
	if s.mainHwnd == 0 || s.mainView == nil {
		return
	}
	zoomed, _, _ := procIsZoomed.Call(s.mainHwnd)
	js := fmt.Sprintf("window.postMessage({type:'gezi-window-state', maximized:%t}, '*');", zoomed != 0)
	s.mainView.executeScript(js)
}

func (s *windowsShell) handleMainCloseRequest() {
	action := appstore.OnCloseAsk
	if s.cb.GetSettings != nil {
		action = s.cb.GetSettings().OnCloseAction
	}

	if action == appstore.OnCloseMinimizeToTray {
		s.hideMainWindow(true)
		return
	}
	if action == appstore.OnCloseExit {
		s.confirmAndQuit()
		return
	}

	const (
		btnMinimize = 101
		btnExit     = 102
		btnCancel   = 103
	)
	chosen, remember, ok := showTaskDialog(
		s.mainHwnd,
		"鸽子下载",
		"关闭窗口",
		"最小化后仍在后台下载，彻底退出请右键系统托盘图标选「退出」。\n直接退出会中断下载，已下部分保留，下次可续传。",
		"此后不再提示",
		tdInformationIcon,
		[]taskDialogButtonSpec{
			{ID: btnMinimize, Text: "最小化到系统托盘"},
			{ID: btnExit, Text: "直接退出"},
			{ID: btnCancel, Text: "取消"},
		},
		btnMinimize,
	)
	if ok {
		switch chosen {
		case btnMinimize:
			if remember && s.cb.SaveCloseAction != nil {
				go s.cb.SaveCloseAction(appstore.OnCloseMinimizeToTray)
			}
			s.hideMainWindow(true)
		case btnExit:
			if remember && s.cb.SaveCloseAction != nil {
				go s.cb.SaveCloseAction(appstore.OnCloseExit)
			}
			s.confirmAndQuit()
		}
		return
	}

	// 回退 MessageBoxW（无 ComCtl32 v6 清单场景）
	ret, _, _ := procMessageBoxW.Call(
		s.mainHwnd,
		uintptr(unsafe.Pointer(utf16Ptr("点击「是」最小化到系统托盘继续后台下载；\n点击「否」直接退出程序；点击「取消」保持窗口打开。"))),
		uintptr(unsafe.Pointer(utf16Ptr("关闭窗口 - 鸽子下载"))),
		mbYesNoCancel|mbIconInformation,
	)
	switch ret {
	case idYes:
		s.hideMainWindow(true)
	case idNo:
		s.confirmAndQuit()
	}
}

func (s *windowsShell) confirmAndQuit() {
	if s.quitting {
		return
	}
	var sum TaskSummary
	if s.cb.TaskSummary != nil {
		sum = s.cb.TaskSummary()
	}
	if sum.Active > 0 {
		const (
			btnQuit   = 201
			btnCancel = 202
		)
		instr := fmt.Sprintf("仍有 %d 个任务正在下载，确定要退出吗？", sum.Active)
		content := "直接退出会中断当前传输，已下载部分将保留断点，下次启动可继续续传。"
		chosen, _, ok := showTaskDialog(
			s.mainHwnd,
			"退出确认 - 鸽子下载",
			instr,
			content,
			"",
			tdWarningIcon,
			[]taskDialogButtonSpec{
				{ID: btnQuit, Text: "直接退出"},
				{ID: btnCancel, Text: "取消"},
			},
			btnCancel,
		)
		if ok {
			if chosen != btnQuit {
				return
			}
		} else {
			ret, _, _ := procMessageBoxW.Call(
				s.mainHwnd,
				uintptr(unsafe.Pointer(utf16Ptr(instr+"\n\n"+content))),
				uintptr(unsafe.Pointer(utf16Ptr("退出确认 - 鸽子下载"))),
				mbOKCancel|mbIconWarning,
			)
			if ret != idOK {
				return
			}
		}
	}
	s.performFinalQuit()
}

func (s *windowsShell) performFinalQuit() {
	if s.quitting {
		return
	}
	s.quitting = true

	s.cancelTrayClickTimer()
	s.stopClipboardListener()
	if s.isMiniVisible() {
		s.saveMiniPosition()
	}
	s.removeTrayIcon()

	// 立即隐藏窗口并释放 WebView2，实现 0ms 视觉秒退
	if s.mainHwnd != 0 {
		_, _, _ = procShowWindow.Call(s.mainHwnd, swHide)
	}
	if s.miniHwnd != 0 {
		_, _, _ = procShowWindow.Call(s.miniHwnd, swHide)
	}
	if s.mainView != nil {
		s.mainView.close()
		s.mainView = nil
	}
	if s.miniView != nil {
		s.miniView.close()
		s.miniView = nil
	}
	if s.wv2Env != nil {
		_, _, _ = syscall.SyscallN(s.wv2Env.vtbl.Release, uintptr(unsafe.Pointer(s.wv2Env)))
		s.wv2Env = nil
	}

	// 后台 goroutine 执行优雅停机（先断 SSE 再关 HTTP 与断点落盘），绝不阻塞 Win32 消息循环
	hwnd := s.mainHwnd
	go func() {
		s.quitOnce.Do(func() {
			if s.cb.OnQuit != nil {
				s.cb.OnQuit()
			}
		})
		if hwnd != 0 {
			_, _, _ = procPostMessageW.Call(hwnd, wmGeZiExitLoop, 0, 0)
		}
	}()
}

func (s *windowsShell) cleanupResources() {
	s.cancelTrayClickTimer()
	s.stopClipboardListener()
	s.removeTrayIcon()
	if s.miniHwnd != 0 {
		_, _, _ = procDestroyWindow.Call(s.miniHwnd)
		s.miniHwnd = 0
	}
	if s.mainHwnd != 0 {
		_, _, _ = procDestroyWindow.Call(s.mainHwnd)
		s.mainHwnd = 0
	}
	if s.ownedTrayIcon && s.trayIcon != 0 {
		_, _, _ = procDestroyIcon.Call(s.trayIcon)
		s.trayIcon = 0
		s.ownedTrayIcon = false
	}
}

// -------------------- 剪贴板变更监听（AddClipboardFormatListener / WM_CLIPBOARDUPDATE） --------------------

func (s *windowsShell) startClipboardListener() {
	if s.mainHwnd == 0 || procAddClipboardListener.Find() != nil {
		return
	}
	r, _, _ := procAddClipboardListener.Call(s.mainHwnd)
	s.clipboardRegistered = r != 0
}

func (s *windowsShell) stopClipboardListener() {
	if !s.clipboardRegistered || s.mainHwnd == 0 || procRemoveClipboardListener.Find() != nil {
		return
	}
	_, _, _ = procRemoveClipboardListener.Call(s.mainHwnd)
	s.clipboardRegistered = false
}

func (s *windowsShell) onClipboardUpdate() {
	if s.cb.OnClipboardText == nil {
		return
	}
	if s.cb.GetSettings != nil && !s.cb.GetSettings().ClipboardAutoParse {
		return
	}
	text, ok := readClipboardText(s.mainHwnd)
	if !ok || text == s.lastClipboardText {
		return
	}
	s.lastClipboardText = text
	go s.cb.OnClipboardText(text)
}

func (s *windowsShell) drainToastQueue() {
	s.toastMu.Lock()
	items := s.toastQueue
	s.toastQueue = nil
	s.toastMu.Unlock()

	if len(items) == 0 || !s.isMainHidden() {
		return
	}
	last := items[len(items)-1]
	s.showTrayNotification(last.title, last.body)
}

// -------------------- Win32 窗口过程 --------------------

func winMainWndProc(hwnd uintptr, msg uint32, wParam, lParam uintptr) uintptr {
	s := currentWinShell()
	if s == nil {
		r, _, _ := procDefWindowProcW.Call(hwnd, uintptr(msg), wParam, lParam)
		return r
	}

	if s.taskbarCreatedMsg != 0 && msg == s.taskbarCreatedMsg {
		s.trayAdded = false
		s.setupTrayIcon()
		return 0
	}

	switch msg {
	case wmNCCalcSize:
		// 去掉系统默认标题栏与厚边框，最大化时将客户区精准对齐当前显示器工作区（多屏与 DPI 无偏差）
		if wParam != 0 {
			zoomed, _, _ := procIsZoomed.Call(hwnd)
			if zoomed != 0 {
				params := (*nccalcsizeParams)(foreignPtr(lParam))
				mi, _ := getMonitorInfoForWindow(hwnd)
				params.rgrc[0] = mi.rcWork
			}
			return 0
		}

	case wmNCHitTest:
		zoomed, _, _ := procIsZoomed.Call(hwnd)
		if zoomed != 0 {
			return htClient
		}
		var rc winRect
		_, _, _ = procGetWindowRect.Call(hwnd, uintptr(unsafe.Pointer(&rc)))
		x := int32(loword(lParam))
		y := int32(hiword(lParam))
		border := scaleDPI(6, getWindowDPI(hwnd))
		left := x < rc.Left+border
		right := x >= rc.Right-border
		top := y < rc.Top+border
		bottom := y >= rc.Bottom-border
		switch {
		case top && left:
			return htTopLeft
		case top && right:
			return htTopRight
		case bottom && left:
			return htBottomLeft
		case bottom && right:
			return htBottomRight
		case left:
			return htLeft
		case right:
			return htRight
		case top:
			return htTop
		case bottom:
			return htBottom
		}
		return htClient

	case wmGetMinMaxInfo:
		mmi := (*minMaxInfo)(foreignPtr(lParam))
		dpi := getWindowDPI(hwnd)
		mmi.ptMinTrackSize.X = scaleDPI(winMainMinW, dpi)
		mmi.ptMinTrackSize.Y = scaleDPI(winMainMinH, dpi)
		mi, _ := getMonitorInfoForWindow(hwnd)
		// Win32 规范：ptMaxPosition 相对于当前显示器左上角（rcMonitor.Left/Top），保障多屏最大化不偏移
		mmi.ptMaxPosition.X = mi.rcWork.Left - mi.rcMonitor.Left
		mmi.ptMaxPosition.Y = mi.rcWork.Top - mi.rcMonitor.Top
		mmi.ptMaxSize.X = mi.rcWork.Right - mi.rcWork.Left
		mmi.ptMaxSize.Y = mi.rcWork.Bottom - mi.rcWork.Top
		return 0

	case wmSize:
		// wParam == 1 为 SIZE_MINIMIZED，最小化时不收缩 WebView 尺寸
		if wParam != 1 && s.mainView != nil {
			s.mainView.resize()
			s.syncMaximizedState()
		}
		return 0

	case wmMove:
		if s.mainView != nil {
			s.mainView.notifyPosChanged()
		}
		return 0

	case wmDPIChanged:
		if lParam != 0 {
			suggested := (*winRect)(foreignPtr(lParam))
			_, _, _ = procSetWindowPos.Call(
				hwnd, 0,
				uintptr(suggested.Left), uintptr(suggested.Top),
				uintptr(suggested.Right-suggested.Left), uintptr(suggested.Bottom-suggested.Top),
				swpNoZOrder|swpNoActivate,
			)
		}
		return 0

	case wmClose:
		s.handleMainCloseRequest()
		return 0

	case wmTimer:
		if wParam == trayClickTimerID {
			s.cancelTrayClickTimer()
			s.toggleMiniWindow()
			return 0
		}

	case wmClipboardUpdate:
		s.onClipboardUpdate()
		return 0

	case wmGeZiTray:
		s.handleTrayMessage(uint32(lParam & 0xFFFF))
		return 0

	case wmGeZiShowMain:
		s.showMainWindow()
		return 0

	case wmGeZiNotify:
		s.drainToastQueue()
		return 0

	case wmGeZiRefreshTray:
		return 0

	case wmGeZiQuit:
		s.performFinalQuit()
		return 0

	case wmGeZiExitLoop:
		_, _, _ = procPostQuitMessage.Call(0)
		return 0

	case wmDestroy:
		_, _, _ = procPostQuitMessage.Call(0)
		return 0
	}

	r, _, _ := procDefWindowProcW.Call(hwnd, uintptr(msg), wParam, lParam)
	return r
}

func winMiniWndProc(hwnd uintptr, msg uint32, wParam, lParam uintptr) uintptr {
	s := currentWinShell()
	if s == nil {
		r, _, _ := procDefWindowProcW.Call(hwnd, uintptr(msg), wParam, lParam)
		return r
	}

	switch msg {
	case wmSize:
		if s.miniView != nil {
			s.miniView.resize()
		}
		return 0
	case wmMove:
		if s.miniView != nil {
			s.miniView.notifyPosChanged()
		}
		return 0
	case wmExitSizeMove:
		if s.isMiniVisible() {
			s.saveMiniPosition()
		}
		return 0
	case wmClose:
		s.hideMiniWindow()
		return 0
	}

	r, _, _ := procDefWindowProcW.Call(hwnd, uintptr(msg), wParam, lParam)
	return r
}
