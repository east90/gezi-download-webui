// GeZi-Web —— 多网盘高并发下载器
// Copyright (C) 2026  GeZi contributors
// SPDX-License-Identifier: AGPL-3.0-or-later

//go:build windows

package shell

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"unsafe"
)

const (
	sOK          = 0x00000000
	eNoInterface = 0x80004002

	wv2ClientGUID = "{F3017226-FE2A-4295-8BDF-00C3A9A7E4C5}"
)

var (
	iidIUnknown = guid{
		Data1: 0x00000000, Data2: 0x0000, Data3: 0x0000,
		Data4: [8]byte{0xC0, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x46},
	}
	iidEnvCompletedHandler = guid{
		Data1: 0x4E8A3389, Data2: 0xC9D8, Data3: 0x4BD2,
		Data4: [8]byte{0xB6, 0xB5, 0x12, 0x4F, 0xEE, 0x6C, 0xC1, 0x4D},
	}
	iidCtrlCompletedHandler = guid{
		Data1: 0x6C4819F3, Data2: 0xC9B7, Data3: 0x4260,
		Data4: [8]byte{0x81, 0x27, 0xC9, 0xF5, 0xBD, 0xE7, 0xF6, 0x8C},
	}
	iidWebMessageHandler = guid{
		Data1: 0x57213F19, Data2: 0x00E6, Data3: 0x49FA,
		Data4: [8]byte{0x8E, 0x07, 0x89, 0x8E, 0xA0, 0x1E, 0xCB, 0xD2},
	}
	iidNavStartingHandler = guid{
		Data1: 0x9ADBE429, Data2: 0xF36D, Data3: 0x432B,
		Data4: [8]byte{0x9D, 0xDC, 0xF8, 0x88, 0x1F, 0xBD, 0x76, 0xE3},
	}
	iidNewWindowHandler = guid{
		Data1: 0xD4C185FE, Data2: 0xC81C, Data3: 0x4989,
		Data4: [8]byte{0x97, 0xAF, 0x2D, 0x3F, 0xA7, 0xAB, 0x56, 0x51},
	}
)

// -------------------- COM VTable 定义（严格匹配 Microsoft WebView2.h） --------------------

type iUnknownVtbl struct {
	QueryInterface uintptr
	AddRef         uintptr
	Release        uintptr
}

type iCoreWebView2Environment struct {
	vtbl *iCoreWebView2EnvironmentVtbl
}

type iCoreWebView2EnvironmentVtbl struct {
	iUnknownVtbl
	CreateCoreWebView2Controller uintptr
	CreateWebResourceResponse    uintptr
	GetBrowserVersionString      uintptr
}

type iCoreWebView2Controller struct {
	vtbl *iCoreWebView2ControllerVtbl
}

type iCoreWebView2ControllerVtbl struct {
	iUnknownVtbl
	GetIsVisible                      uintptr
	PutIsVisible                      uintptr
	GetBounds                         uintptr
	PutBounds                         uintptr
	GetZoomFactor                     uintptr
	PutZoomFactor                     uintptr
	AddZoomFactorChanged              uintptr
	RemoveZoomFactorChanged           uintptr
	SetBoundsAndZoomFactor            uintptr
	MoveFocus                         uintptr
	AddMoveFocusRequested             uintptr
	RemoveMoveFocusRequested          uintptr
	AddGotFocus                       uintptr
	RemoveGotFocus                    uintptr
	AddLostFocus                      uintptr
	RemoveLostFocus                   uintptr
	AddAcceleratorKeyPressed          uintptr
	RemoveAcceleratorKeyPressed       uintptr
	GetParentWindow                   uintptr
	PutParentWindow                   uintptr
	NotifyParentWindowPositionChanged uintptr
	Close                             uintptr
	GetCoreWebView2                   uintptr
}

type iCoreWebView2 struct {
	vtbl *iCoreWebView2Vtbl
}

type iCoreWebView2Vtbl struct {
	iUnknownVtbl
	GetSettings                            uintptr // 3
	GetSource                              uintptr // 4
	Navigate                               uintptr // 5
	NavigateToString                       uintptr // 6
	AddNavigationStarting                  uintptr // 7
	RemoveNavigationStarting               uintptr // 8
	AddContentLoading                      uintptr // 9
	RemoveContentLoading                   uintptr // 10
	AddSourceChanged                       uintptr // 11
	RemoveSourceChanged                    uintptr // 12
	AddHistoryChanged                      uintptr // 13
	RemoveHistoryChanged                   uintptr // 14
	AddNavigationCompleted                 uintptr // 15
	RemoveNavigationCompleted              uintptr // 16
	AddFrameNavigationStarting             uintptr // 17
	RemoveFrameNavigationStarting          uintptr // 18
	AddFrameNavigationCompleted            uintptr // 19
	RemoveFrameNavigationCompleted         uintptr // 20
	AddScriptDialogOpening                 uintptr // 21
	RemoveScriptDialogOpening              uintptr // 22
	AddPermissionRequested                 uintptr // 23
	RemovePermissionRequested              uintptr // 24
	AddProcessFailed                       uintptr // 25
	RemoveProcessFailed                    uintptr // 26
	AddScriptToExecuteOnDocumentCreated    uintptr // 27
	RemoveScriptToExecuteOnDocumentCreated uintptr // 28
	ExecuteScript                          uintptr // 29
	CapturePreview                         uintptr // 30
	Reload                                 uintptr // 31
	PostWebMessageAsJson                   uintptr // 32
	PostWebMessageAsString                 uintptr // 33
	AddWebMessageReceived                  uintptr // 34
	RemoveWebMessageReceived               uintptr // 35
	CallDevToolsProtocolMethod             uintptr // 36
	GetBrowserProcessId                    uintptr // 37
	GetCanGoBack                           uintptr // 38
	GetCanGoForward                        uintptr // 39
	GoBack                                 uintptr // 40
	GoForward                              uintptr // 41
	GetDevToolsProtocolEventReceiver       uintptr // 42
	Stop                                   uintptr // 43
	AddNewWindowRequested                  uintptr // 44
	RemoveNewWindowRequested               uintptr // 45
}

type iCoreWebView2Settings struct {
	vtbl *iCoreWebView2SettingsVtbl
}

type iCoreWebView2SettingsVtbl struct {
	iUnknownVtbl
	GetIsScriptEnabled                uintptr // 3
	PutIsScriptEnabled                uintptr // 4
	GetIsWebMessageEnabled            uintptr // 5
	PutIsWebMessageEnabled            uintptr // 6
	GetAreDefaultScriptDialogsEnabled uintptr // 7
	PutAreDefaultScriptDialogsEnabled uintptr // 8
	GetIsStatusBarEnabled             uintptr // 9
	PutIsStatusBarEnabled             uintptr // 10
	GetAreDevToolsEnabled             uintptr // 11
	PutAreDevToolsEnabled             uintptr // 12
	GetAreDefaultContextMenusEnabled  uintptr // 13
	PutAreDefaultContextMenusEnabled  uintptr // 14
	GetAreHostObjectsAllowed          uintptr // 15
	PutAreHostObjectsAllowed          uintptr // 16
	GetIsZoomControlEnabled           uintptr // 17
	PutIsZoomControlEnabled           uintptr // 18
	GetIsBuiltInErrorPageEnabled      uintptr // 19
	PutIsBuiltInErrorPageEnabled      uintptr // 20
}

type iCoreWebView2WebMessageReceivedEventArgs struct {
	vtbl *iCoreWebView2WebMessageReceivedEventArgsVtbl
}

type iCoreWebView2WebMessageReceivedEventArgsVtbl struct {
	iUnknownVtbl
	GetSource                uintptr // 3
	GetWebMessageAsJson      uintptr // 4
	TryGetWebMessageAsString uintptr // 5
}

type iCoreWebView2NavigationStartingEventArgs struct {
	vtbl *iCoreWebView2NavigationStartingEventArgsVtbl
}

type iCoreWebView2NavigationStartingEventArgsVtbl struct {
	iUnknownVtbl
	GetUri             uintptr // 3
	GetIsUserInitiated uintptr // 4
	GetIsRedirected    uintptr // 5
	GetRequestHeaders  uintptr // 6
	GetCancel          uintptr // 7
	PutCancel          uintptr // 8
	GetNavigationId    uintptr // 9
}

type iCoreWebView2NewWindowRequestedEventArgs struct {
	vtbl *iCoreWebView2NewWindowRequestedEventArgsVtbl
}

type iCoreWebView2NewWindowRequestedEventArgsVtbl struct {
	iUnknownVtbl
	GetUri             uintptr // 3
	PutNewWindow       uintptr // 4
	GetNewWindow       uintptr // 5
	PutHandled         uintptr // 6
	GetHandled         uintptr // 7
	GetIsUserInitiated uintptr // 8
	GetDeferral        uintptr // 9
}

type eventRegistrationToken struct {
	Value int64
}

// -------------------- 进程级 COM 回调分发器（仅分配固定少量 syscall.NewCallback） --------------------

type comHandlerVtbl struct {
	QueryInterface uintptr
	AddRef         uintptr
	Release        uintptr
	Invoke         uintptr
}

type comHandlerObj struct {
	vtbl *comHandlerVtbl
	id   uintptr
}

type comHandlerEntry struct {
	obj    *comHandlerObj
	iid    guid
	invoke func(a1, a2 uintptr) uintptr
}

var (
	comRegOnce sync.Once
	comVtbl    comHandlerVtbl

	comRegMu   sync.RWMutex
	comNextID  atomic.Uintptr
	comEntries = map[uintptr]*comHandlerEntry{}
)

func initCOMDispatcher() {
	comRegOnce.Do(func() {
		comVtbl = comHandlerVtbl{
			QueryInterface: syscall.NewCallback(comQueryInterface),
			AddRef:         syscall.NewCallback(comAddRef),
			Release:        syscall.NewCallback(comRelease),
			Invoke:         syscall.NewCallback(comInvoke),
		}
	})
}

func newCOMHandler(iid guid, invoke func(a1, a2 uintptr) uintptr) (uintptr, *comHandlerObj) {
	initCOMDispatcher()
	id := comNextID.Add(1)
	obj := &comHandlerObj{
		vtbl: &comVtbl,
		id:   id,
	}
	comRegMu.Lock()
	comEntries[id] = &comHandlerEntry{
		obj:    obj,
		iid:    iid,
		invoke: invoke,
	}
	comRegMu.Unlock()
	return id, obj
}

func releaseCOMHandler(id uintptr) {
	if id == 0 {
		return
	}
	comRegMu.Lock()
	delete(comEntries, id)
	comRegMu.Unlock()
}

func lookupCOMHandler(this uintptr) *comHandlerEntry {
	if this == 0 {
		return nil
	}
	obj := (*comHandlerObj)(foreignPtr(this))
	comRegMu.RLock()
	entry := comEntries[obj.id]
	comRegMu.RUnlock()
	return entry
}

func comQueryInterface(this, riid, ppv uintptr) uintptr {
	if ppv == 0 {
		return 0x80004003 // E_POINTER
	}
	out := (*uintptr)(foreignPtr(ppv))
	*out = 0
	if riid == 0 {
		return eNoInterface
	}
	req := *(*guid)(foreignPtr(riid))
	entry := lookupCOMHandler(this)
	if entry != nil && (req == iidIUnknown || req == entry.iid) {
		*out = this
		return sOK
	}
	return eNoInterface
}

func comAddRef(this uintptr) uintptr  { return 1 }
func comRelease(this uintptr) uintptr { return 1 }

func comInvoke(this, a1, a2 uintptr) uintptr {
	entry := lookupCOMHandler(this)
	if entry == nil || entry.invoke == nil {
		return sOK
	}
	return entry.invoke(a1, a2)
}

// -------------------- WebView2 环境与视图封装 --------------------

type wv2View struct {
	hwnd       uintptr
	controller *iCoreWebView2Controller
	webview    *iCoreWebView2
	handlerIDs []uintptr
	pendingURL string
	visible    bool
}

func (v *wv2View) resize() {
	if v == nil || v.controller == nil || v.hwnd == 0 {
		return
	}
	var rc winRect
	r, _, _ := procGetClientRect.Call(v.hwnd, uintptr(unsafe.Pointer(&rc)))
	if r == 0 {
		return
	}
	// 按架构遵循 Windows ABI 传递 16 字节 RECT：
	//   - amd64: 超过 8 字节的值结构体按隐藏指针传入
	//   - arm64: <=16 字节的整数聚合体按两个 64 位寄存器传入
	//   - 386  : 按四个 32 位栈槽依次传入
	switch runtime.GOARCH {
	case "arm64":
		r1 := uintptr(uint64(uint32(rc.Left)) | (uint64(uint32(rc.Top)) << 32))
		r2 := uintptr(uint64(uint32(rc.Right)) | (uint64(uint32(rc.Bottom)) << 32))
		_, _, _ = syscall.SyscallN(
			v.controller.vtbl.PutBounds,
			uintptr(unsafe.Pointer(v.controller)),
			r1,
			r2,
		)
	case "386":
		_, _, _ = syscall.SyscallN(
			v.controller.vtbl.PutBounds,
			uintptr(unsafe.Pointer(v.controller)),
			uintptr(uint32(rc.Left)),
			uintptr(uint32(rc.Top)),
			uintptr(uint32(rc.Right)),
			uintptr(uint32(rc.Bottom)),
		)
	default:
		_, _, _ = syscall.SyscallN(
			v.controller.vtbl.PutBounds,
			uintptr(unsafe.Pointer(v.controller)),
			uintptr(unsafe.Pointer(&rc)),
		)
	}
}

func (v *wv2View) setVisible(vis bool) {
	if v == nil {
		return
	}
	v.visible = vis
	if v.controller == nil {
		return
	}
	var flag uintptr
	if vis {
		flag = 1
	}
	_, _, _ = syscall.SyscallN(
		v.controller.vtbl.PutIsVisible,
		uintptr(unsafe.Pointer(v.controller)),
		flag,
	)
}

func (v *wv2View) notifyPosChanged() {
	if v == nil || v.controller == nil {
		return
	}
	_, _, _ = syscall.SyscallN(
		v.controller.vtbl.NotifyParentWindowPositionChanged,
		uintptr(unsafe.Pointer(v.controller)),
	)
}

func (v *wv2View) executeScript(script string) {
	if v == nil || v.webview == nil || script == "" {
		return
	}
	sPtr := utf16Ptr(script)
	_, _, _ = syscall.SyscallN(
		v.webview.vtbl.ExecuteScript,
		uintptr(unsafe.Pointer(v.webview)),
		uintptr(unsafe.Pointer(sPtr)),
		0,
	)
	runtime.KeepAlive(sPtr)
}

func (v *wv2View) navigate(targetURL string) {
	if v == nil || targetURL == "" {
		return
	}
	v.pendingURL = targetURL
	if v.webview == nil {
		return
	}
	uPtr := utf16Ptr(targetURL)
	_, _, _ = syscall.SyscallN(
		v.webview.vtbl.Navigate,
		uintptr(unsafe.Pointer(v.webview)),
		uintptr(unsafe.Pointer(uPtr)),
	)
	runtime.KeepAlive(uPtr)
}

func (v *wv2View) close() {
	if v == nil {
		return
	}
	if v.controller != nil {
		_, _, _ = syscall.SyscallN(v.controller.vtbl.Close, uintptr(unsafe.Pointer(v.controller)))
		_, _, _ = syscall.SyscallN(v.controller.vtbl.Release, uintptr(unsafe.Pointer(v.controller)))
		v.controller = nil
	}
	if v.webview != nil {
		_, _, _ = syscall.SyscallN(v.webview.vtbl.Release, uintptr(unsafe.Pointer(v.webview)))
		v.webview = nil
	}
	for _, id := range v.handlerIDs {
		releaseCOMHandler(id)
	}
	v.handlerIDs = nil
}

// createWebView2Environment 零外置 DLL 启动 WebView2 环境：
//  1. 若程序同目录或系统路径存在 WebView2Loader.dll，优先走官方 CreateCoreWebView2EnvironmentWithOptions；
//  2. 否则直接通过注册表与安装目录定位系统 Edge WebView2 Runtime 的 EmbeddedBrowserWebView.dll，
//     调用 CreateWebViewEnvironmentWithOptionsInternal，实现单 EXE 零依赖运行。
func createWebView2Environment(userDataFolder string, onReady func(env *iCoreWebView2Environment, err error)) error {
	var handlerID uintptr
	var handlerObj *comHandlerObj
	handlerID, handlerObj = newCOMHandler(iidEnvCompletedHandler, func(hrArg, envPtr uintptr) uintptr {
		defer releaseCOMHandler(handlerID)
		hr := int32(hrArg)
		if hr < 0 || envPtr == 0 {
			onReady(nil, fmt.Errorf("WebView2 environment creation failed: 0x%08x", uint32(hr)))
			return sOK
		}
		env := (*iCoreWebView2Environment)(foreignPtr(envPtr))
		// AddRef 保持环境对象在两个窗口初始化期间存活
		_, _, _ = syscall.SyscallN(env.vtbl.AddRef, envPtr)
		onReady(env, nil)
		return sOK
	})

	udPtr := utf16Ptr(userDataFolder)

	// 通道 1：同目录或系统路径的 WebView2Loader.dll
	if proc := findWebView2LoaderProc(); proc != 0 {
		hr, _, _ := syscall.SyscallN(
			proc,
			0, // browserExecutableFolder (nil = auto Evergreen)
			uintptr(unsafe.Pointer(udPtr)),
			0, // environmentOptions
			uintptr(unsafe.Pointer(handlerObj)),
		)
		runtime.KeepAlive(udPtr)
		if int32(hr) >= 0 {
			return nil
		}
	}

	// 通道 2：直连系统已安装的 Edge WebView2 Runtime (EmbeddedBrowserWebView.dll)
	dllPath, ok := locateEmbeddedBrowserWebViewDLL()
	if !ok {
		releaseCOMHandler(handlerID)
		return errors.New("Microsoft Edge WebView2 Runtime not found")
	}
	hMod, _, _ := procLoadLibraryW.Call(uintptr(unsafe.Pointer(utf16Ptr(dllPath))))
	if hMod == 0 {
		releaseCOMHandler(handlerID)
		return fmt.Errorf("failed to load %s", dllPath)
	}
	procName, _ := syscall.BytePtrFromString("CreateWebViewEnvironmentWithOptionsInternal")
	proc, _, _ := procGetProcAddress.Call(hMod, uintptr(unsafe.Pointer(procName)))
	runtime.KeepAlive(procName)
	if proc == 0 {
		releaseCOMHandler(handlerID)
		return errors.New("CreateWebViewEnvironmentWithOptionsInternal export not found")
	}

	// CreateWebViewEnvironmentWithOptionsInternal(checkRunningInstance=true, runtimeType=0(Evergreen), userDataDir, options=nil, handler)
	hr, _, _ := syscall.SyscallN(
		proc,
		1,
		0,
		uintptr(unsafe.Pointer(udPtr)),
		0,
		uintptr(unsafe.Pointer(handlerObj)),
	)
	runtime.KeepAlive(udPtr)
	if int32(hr) < 0 {
		releaseCOMHandler(handlerID)
		return fmt.Errorf("CreateWebViewEnvironmentWithOptionsInternal failed: 0x%08x", uint32(hr))
	}
	return nil
}

func attachWebView2Controller(
	env *iCoreWebView2Environment,
	hwnd uintptr,
	initialURL string,
	initialVisible bool,
	onAction func(action string, payload map[string]any),
	onExternalURL func(rawURL string),
	onReady func(view *wv2View, err error),
) {
	if env == nil || hwnd == 0 {
		onReady(nil, errors.New("invalid webview2 environment or hwnd"))
		return
	}

	var ctrlHandlerID uintptr
	var ctrlHandlerObj *comHandlerObj
	ctrlHandlerID, ctrlHandlerObj = newCOMHandler(iidCtrlCompletedHandler, func(hrArg, ctrlPtr uintptr) uintptr {
		defer releaseCOMHandler(ctrlHandlerID)
		hr := int32(hrArg)
		if hr < 0 || ctrlPtr == 0 {
			onReady(nil, fmt.Errorf("CreateCoreWebView2Controller failed: 0x%08x", uint32(hr)))
			return sOK
		}

		ctrl := (*iCoreWebView2Controller)(foreignPtr(ctrlPtr))
		_, _, _ = syscall.SyscallN(ctrl.vtbl.AddRef, ctrlPtr)

		var wv *iCoreWebView2
		hr2, _, _ := syscall.SyscallN(ctrl.vtbl.GetCoreWebView2, ctrlPtr, uintptr(unsafe.Pointer(&wv)))
		if int32(hr2) < 0 || wv == nil {
			_, _, _ = syscall.SyscallN(ctrl.vtbl.Release, ctrlPtr)
			onReady(nil, fmt.Errorf("GetCoreWebView2 failed: 0x%08x", uint32(hr2)))
			return sOK
		}
		wvPtr := uintptr(unsafe.Pointer(wv))
		_, _, _ = syscall.SyscallN(wv.vtbl.AddRef, wvPtr)

		view := &wv2View{
			hwnd:       hwnd,
			controller: ctrl,
			webview:    wv,
			pendingURL: initialURL,
			visible:    initialVisible,
		}

		configureWebView2Settings(wv)

		// 注入原生桌面壳桥接对象（与 shell_darwin.m 保持 1:1 协议一致）
		bridgeJS := `window.__GEZI_DESKTOP__ = {` +
			`  platform: 'windows',` +
			`  windowAction: function(action, payload) {` +
			`    try { window.chrome.webview.postMessage(JSON.stringify({ action: String(action || ''), payload: payload || {} })); } catch (e) {}` +
			`  }` +
			`};`
		jsPtr := utf16Ptr(bridgeJS)
		_, _, _ = syscall.SyscallN(
			wv.vtbl.AddScriptToExecuteOnDocumentCreated,
			wvPtr,
			uintptr(unsafe.Pointer(jsPtr)),
			0,
		)
		runtime.KeepAlive(jsPtr)

		// 绑定 JS -> Go 消息桥接
		var msgTok eventRegistrationToken
		msgID, msgObj := newCOMHandler(iidWebMessageHandler, func(_, argsPtr uintptr) uintptr {
			if argsPtr == 0 || onAction == nil {
				return sOK
			}
			args := (*iCoreWebView2WebMessageReceivedEventArgs)(foreignPtr(argsPtr))
			var strPtr *uint16
			hrStr, _, _ := syscall.SyscallN(args.vtbl.TryGetWebMessageAsString, argsPtr, uintptr(unsafe.Pointer(&strPtr)))
			if int32(hrStr) < 0 || strPtr == nil {
				hrStr, _, _ = syscall.SyscallN(args.vtbl.GetWebMessageAsJson, argsPtr, uintptr(unsafe.Pointer(&strPtr)))
			}
			if int32(hrStr) >= 0 && strPtr != nil {
				raw := utf16PtrToString(strPtr)
				_, _, _ = procCoTaskMemFree.Call(uintptr(unsafe.Pointer(strPtr)))
				var msg struct {
					Action  string         `json:"action"`
					Payload map[string]any `json:"payload"`
				}
				if err := json.Unmarshal([]byte(raw), &msg); err == nil && msg.Action != "" {
					onAction(msg.Action, msg.Payload)
				}
			}
			return sOK
		})
		view.handlerIDs = append(view.handlerIDs, msgID)
		_, _, _ = syscall.SyscallN(
			wv.vtbl.AddWebMessageReceived,
			wvPtr,
			uintptr(unsafe.Pointer(msgObj)),
			uintptr(unsafe.Pointer(&msgTok)),
		)

		// 拦截非回环外链导航，改由系统默认浏览器打开
		var navTok eventRegistrationToken
		navID, navObj := newCOMHandler(iidNavStartingHandler, func(_, argsPtr uintptr) uintptr {
			if argsPtr == 0 {
				return sOK
			}
			args := (*iCoreWebView2NavigationStartingEventArgs)(foreignPtr(argsPtr))
			var uriPtr *uint16
			hrURI, _, _ := syscall.SyscallN(args.vtbl.GetUri, argsPtr, uintptr(unsafe.Pointer(&uriPtr)))
			if int32(hrURI) >= 0 && uriPtr != nil {
				rawURI := utf16PtrToString(uriPtr)
				_, _, _ = procCoTaskMemFree.Call(uintptr(unsafe.Pointer(uriPtr)))
				if !isLocalWebViewURL(rawURI) {
					_, _, _ = syscall.SyscallN(args.vtbl.PutCancel, argsPtr, 1)
					if isHTTPOrHTTPS(rawURI) && onExternalURL != nil {
						onExternalURL(rawURI)
					}
				}
			}
			return sOK
		})
		view.handlerIDs = append(view.handlerIDs, navID)
		_, _, _ = syscall.SyscallN(
			wv.vtbl.AddNavigationStarting,
			wvPtr,
			uintptr(unsafe.Pointer(navObj)),
			uintptr(unsafe.Pointer(&navTok)),
		)

		// 拦截 target="_blank" / window.open，改由系统默认浏览器打开
		var nwTok eventRegistrationToken
		nwID, nwObj := newCOMHandler(iidNewWindowHandler, func(_, argsPtr uintptr) uintptr {
			if argsPtr == 0 {
				return sOK
			}
			args := (*iCoreWebView2NewWindowRequestedEventArgs)(foreignPtr(argsPtr))
			var uriPtr *uint16
			hrURI, _, _ := syscall.SyscallN(args.vtbl.GetUri, argsPtr, uintptr(unsafe.Pointer(&uriPtr)))
			if int32(hrURI) >= 0 && uriPtr != nil {
				rawURI := utf16PtrToString(uriPtr)
				_, _, _ = procCoTaskMemFree.Call(uintptr(unsafe.Pointer(uriPtr)))
				if isHTTPOrHTTPS(rawURI) && onExternalURL != nil {
					onExternalURL(rawURI)
				}
			}
			_, _, _ = syscall.SyscallN(args.vtbl.PutHandled, argsPtr, 1)
			return sOK
		})
		view.handlerIDs = append(view.handlerIDs, nwID)
		_, _, _ = syscall.SyscallN(
			wv.vtbl.AddNewWindowRequested,
			wvPtr,
			uintptr(unsafe.Pointer(nwObj)),
			uintptr(unsafe.Pointer(&nwTok)),
		)

		view.resize()
		view.setVisible(initialVisible)
		view.navigate(initialURL)
		onReady(view, nil)
		return sOK
	})

	hr, _, _ := syscall.SyscallN(
		env.vtbl.CreateCoreWebView2Controller,
		uintptr(unsafe.Pointer(env)),
		hwnd,
		uintptr(unsafe.Pointer(ctrlHandlerObj)),
	)
	if int32(hr) < 0 {
		releaseCOMHandler(ctrlHandlerID)
		onReady(nil, fmt.Errorf("CreateCoreWebView2Controller dispatch failed: 0x%08x", uint32(hr)))
	}
}

func configureWebView2Settings(wv *iCoreWebView2) {
	if wv == nil {
		return
	}
	var settings *iCoreWebView2Settings
	hr, _, _ := syscall.SyscallN(wv.vtbl.GetSettings, uintptr(unsafe.Pointer(wv)), uintptr(unsafe.Pointer(&settings)))
	if int32(hr) < 0 || settings == nil {
		return
	}
	setPtr := uintptr(unsafe.Pointer(settings))
	defer syscall.SyscallN(settings.vtbl.Release, setPtr)

	_, _, _ = syscall.SyscallN(settings.vtbl.PutIsScriptEnabled, setPtr, 1)
	_, _, _ = syscall.SyscallN(settings.vtbl.PutIsWebMessageEnabled, setPtr, 1)
	_, _, _ = syscall.SyscallN(settings.vtbl.PutAreDefaultScriptDialogsEnabled, setPtr, 1)
	_, _, _ = syscall.SyscallN(settings.vtbl.PutIsStatusBarEnabled, setPtr, 0)
	_, _, _ = syscall.SyscallN(settings.vtbl.PutAreDefaultContextMenusEnabled, setPtr, 1)
	_, _, _ = syscall.SyscallN(settings.vtbl.PutIsZoomControlEnabled, setPtr, 0)
}

func isLocalWebViewURL(raw string) bool {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil {
		return true
	}
	scheme := strings.ToLower(u.Scheme)
	if scheme == "" || scheme == "about" || scheme == "data" || scheme == "blob" {
		return true
	}
	host := strings.ToLower(u.Hostname())
	return host == "127.0.0.1" || host == "localhost" || host == "::1"
}

func isHTTPOrHTTPS(raw string) bool {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil {
		return false
	}
	s := strings.ToLower(u.Scheme)
	return (s == "http" || s == "https") && u.Host != ""
}

func findWebView2LoaderProc() uintptr {
	candidates := []string{"WebView2Loader.dll"}
	if exe, err := os.Executable(); err == nil {
		candidates = append([]string{filepath.Join(filepath.Dir(exe), "WebView2Loader.dll")}, candidates...)
	}
	procName, _ := syscall.BytePtrFromString("CreateCoreWebView2EnvironmentWithOptions")
	defer runtime.KeepAlive(procName)

	for _, c := range candidates {
		hMod, _, _ := procLoadLibraryW.Call(uintptr(unsafe.Pointer(utf16Ptr(c))))
		if hMod == 0 {
			continue
		}
		proc, _, _ := procGetProcAddress.Call(hMod, uintptr(unsafe.Pointer(procName)))
		if proc != 0 {
			return proc
		}
	}
	return 0
}

func webview2ArchDir() string {
	switch runtime.GOARCH {
	case "arm64":
		return "arm64"
	case "386":
		return "x86"
	default:
		return "x64"
	}
}

func locateEmbeddedBrowserWebViewDLL() (string, bool) {
	arch := webview2ArchDir()
	const dllName = "EmbeddedBrowserWebView.dll"

	tryBase := func(base string) (string, bool) {
		base = strings.Trim(strings.TrimSpace(base), `"`)
		if base == "" {
			return "", false
		}
		for _, cand := range []string{
			filepath.Join(base, arch, dllName),
			filepath.Join(base, "EBWebView", arch, dllName),
			filepath.Join(base, dllName),
		} {
			if info, err := os.Stat(cand); err == nil && !info.IsDir() {
				return cand, true
			}
		}
		return "", false
	}

	// 1. 注册表 ClientState\EBWebView（官方 WebView2Loader 优先路径）
	type regLoc struct {
		root uintptr
		key  string
	}
	stateKeys := []regLoc{
		{hkeyLocalMachine, `SOFTWARE\WOW6432Node\Microsoft\EdgeUpdate\ClientState\` + wv2ClientGUID},
		{hkeyLocalMachine, `SOFTWARE\Microsoft\EdgeUpdate\ClientState\` + wv2ClientGUID},
		{hkeyCurrentUser, `SOFTWARE\Microsoft\EdgeUpdate\ClientState\` + wv2ClientGUID},
	}
	for _, loc := range stateKeys {
		if eb, ok := readRegString(loc.root, loc.key, "EBWebView"); ok {
			if p, found := tryBase(eb); found {
				return p, true
			}
		}
	}

	// 2. 注册表 Clients\pv 搭配标准安装根目录
	var appRoots []string
	for _, envKey := range []string{"ProgramFiles(x86)", "ProgramFiles", "ProgramW6432"} {
		if base := strings.TrimSpace(os.Getenv(envKey)); base != "" {
			appRoots = append(appRoots,
				filepath.Join(base, "Microsoft", "EdgeWebView", "Application"),
				filepath.Join(base, "Microsoft", "Edge", "Application"),
			)
		}
	}
	if local := strings.TrimSpace(os.Getenv("LOCALAPPDATA")); local != "" {
		appRoots = append(appRoots,
			filepath.Join(local, "Microsoft", "EdgeWebView", "Application"),
			filepath.Join(local, "Microsoft", "Edge", "Application"),
		)
	}

	clientKeys := []regLoc{
		{hkeyLocalMachine, `SOFTWARE\WOW6432Node\Microsoft\EdgeUpdate\Clients\` + wv2ClientGUID},
		{hkeyLocalMachine, `SOFTWARE\Microsoft\EdgeUpdate\Clients\` + wv2ClientGUID},
		{hkeyCurrentUser, `SOFTWARE\Microsoft\EdgeUpdate\Clients\` + wv2ClientGUID},
	}
	for _, loc := range clientKeys {
		if pv, ok := readRegString(loc.root, loc.key, "pv"); ok && pv != "" && pv != "0.0.0.0" {
			for _, root := range appRoots {
				if p, found := tryBase(filepath.Join(root, pv)); found {
					return p, true
				}
			}
		}
	}

	// 3. 目录扫描兜底（按版本号降序挑选最新 Evergreen Runtime）
	for _, root := range appRoots {
		entries, err := os.ReadDir(root)
		if err != nil {
			continue
		}
		var dirs []string
		for _, e := range entries {
			if e.IsDir() && looksLikeVersionDir(e.Name()) {
				dirs = append(dirs, e.Name())
			}
		}
		sort.Slice(dirs, func(i, j int) bool {
			return compareVersionStrings(dirs[i], dirs[j]) > 0
		})
		for _, ver := range dirs {
			if p, found := tryBase(filepath.Join(root, ver)); found {
				return p, true
			}
		}
	}
	return "", false
}

func looksLikeVersionDir(name string) bool {
	parts := strings.Split(name, ".")
	if len(parts) < 2 {
		return false
	}
	for _, p := range parts {
		if _, err := strconv.Atoi(p); err != nil {
			return false
		}
	}
	return true
}

func compareVersionStrings(a, b string) int {
	pa := strings.Split(a, ".")
	pb := strings.Split(b, ".")
	n := len(pa)
	if len(pb) > n {
		n = len(pb)
	}
	for i := 0; i < n; i++ {
		var va, vb int
		if i < len(pa) {
			va, _ = strconv.Atoi(pa[i])
		}
		if i < len(pb) {
			vb, _ = strconv.Atoi(pb[i])
		}
		if va != vb {
			if va > vb {
				return 1
			}
			return -1
		}
	}
	return 0
}

// resolveWebView2UserDataFolder 按三级可写回退挑选隔离的 WebView2 用户数据目录（对齐上游 WebView2Runtime.cs）。
func resolveWebView2UserDataFolder() string {
	var candidates []string
	if local := strings.TrimSpace(os.Getenv("LOCALAPPDATA")); local != "" {
		candidates = append(candidates, filepath.Join(local, "GeZi", "webview2"))
	}
	if tmp := strings.TrimSpace(os.TempDir()); tmp != "" {
		candidates = append(candidates, filepath.Join(tmp, "GeZi-webview2"))
	}
	if exe, err := os.Executable(); err == nil {
		candidates = append(candidates, filepath.Join(filepath.Dir(exe), "webview2-data"))
	}
	for _, dir := range candidates {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			continue
		}
		probe := filepath.Join(dir, ".probe")
		if err := os.WriteFile(probe, []byte("ok"), 0o600); err == nil {
			_ = os.Remove(probe)
			return dir
		}
	}
	return ""
}
