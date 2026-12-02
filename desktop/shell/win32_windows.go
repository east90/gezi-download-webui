// GeZi-Web —— 多网盘高并发下载器
// Copyright (C) 2026  GeZi contributors
// SPDX-License-Identifier: AGPL-3.0-or-later

//go:build windows

package shell

import (
	"encoding/binary"
	"math"
	"runtime"
	"strings"
	"syscall"
	"unsafe"
)

const (
	// Win32 窗口样式与扩展样式
	wsPopup       = 0x80000000
	wsClipChild   = 0x02000000
	wsSysMenu     = 0x00080000
	wsThickFrame  = 0x00040000
	wsMinimizeBox = 0x00020000
	wsMaximizeBox = 0x00010000

	wsExTopMost    = 0x00000008
	wsExToolWindow = 0x00000080
	wsExAppWindow  = 0x00040000

	csHRedraw = 0x0002
	csVRedraw = 0x0001

	// Win32 窗口消息
	wmNull            = 0x0000
	wmDestroy         = 0x0002
	wmMove            = 0x0003
	wmSize            = 0x0005
	wmClose           = 0x0010
	wmGetMinMaxInfo   = 0x0024
	wmNCCalcSize      = 0x0083
	wmNCHitTest       = 0x0084
	wmNCLButtonDown   = 0x00A1
	wmTimer           = 0x0113
	wmLButtonUp       = 0x0202
	wmLButtonDblClk   = 0x0203
	wmRButtonUp       = 0x0205
	wmContextMenu     = 0x007B
	wmExitSizeMove    = 0x0232
	wmDPIChanged      = 0x02E0
	wmClipboardUpdate = 0x031D
	wmApp             = 0x8000

	// 自定义跨线程唤醒消息
	wmGeZiTray        = wmApp + 1
	wmGeZiShowMain    = wmApp + 2
	wmGeZiNotify      = wmApp + 3
	wmGeZiRefreshTray = wmApp + 4
	wmGeZiQuit        = wmApp + 5
	wmGeZiExitLoop    = wmApp + 6

	// HitTest 返回值
	htClient      = 1
	htCaption     = 2
	htLeft        = 10
	htRight       = 11
	htTop         = 12
	htTopLeft     = 13
	htTopRight    = 14
	htBottom      = 15
	htBottomLeft  = 16
	htBottomRight = 17

	// ShowWindow 参数
	swHide       = 0
	swShowNormal = 1
	swMaximize   = 3
	swShow       = 5
	swMinimize   = 6
	swRestore    = 9

	// SetWindowPos 参数
	hwndTopMost     = ^uintptr(0) // (HWND)-1
	swpNoZOrder     = 0x0004
	swpNoActivate   = 0x0010
	swpFrameChanged = 0x0020
	swpShowWindow   = 0x0040

	// 托盘通知图标（NOTIFYICONDATAW）
	nimAdd            = 0x00000000
	nimModify         = 0x00000001
	nimDelete         = 0x00000002
	nifMessage        = 0x00000001
	nifIcon           = 0x00000002
	nifTip            = 0x00000004
	nifInfo           = 0x00000010
	niifInfo          = 0x00000001
	niifNoSound       = 0x00000010
	ninBalloonUserClk = 0x0405

	// 菜单项标志
	mfString       = 0x00000000
	mfGrayed       = 0x00000001
	mfChecked      = 0x00000008
	mfSeparator    = 0x00000800
	tpmLeftAlign   = 0x0000
	tpmBottomAlign = 0x0020
	tpmRightButton = 0x0002
	tpmReturnCmd   = 0x0100
	tpmNonotify    = 0x0080

	// 剪贴板与光标/图标/度量
	cfUnicodeText           = 13
	idcArrow                = 32512
	idiApplication          = 32512
	smCxSmIcon              = 49
	spiGetWorkArea          = 0x0030
	monitorDefaultToNearest = 0x00000002

	// DPI Awareness Context
	dpiAwarenessContextPerMonitorAwareV2 = ^uintptr(3) // (DPI_AWARENESS_CONTEXT)-4

	// DWM 属性
	dwmwaUseImmersiveDarkMode = 20
	dwmwaWindowCornerPref     = 33
	dwmwcpRound               = 2

	// MessageBox 标志与返回值
	mbOKCancel        = 0x00000001
	mbYesNoCancel     = 0x00000003
	mbIconInformation = 0x00000040
	mbIconWarning     = 0x00000030
	idOK              = 1
	idYes             = 6
	idNo              = 7

	// TaskDialog 标志
	tdfAllowDialogCancellation = 0x0008
	tdfPositionRelativeToWin   = 0x1000
	tdInformationIcon          = uintptr(0xFFFF - 2) // MAKEINTRESOURCEW(-3)
	tdWarningIcon              = uintptr(0xFFFF - 0) // MAKEINTRESOURCEW(-1)

	// 注册表常量
	hkeyCurrentUser  = uintptr(0x80000001)
	hkeyLocalMachine = uintptr(0x80000002)
	keyRead          = uintptr(0x20019)
	regSZ            = 1
	regExpandSZ      = 2

	// COM 常量
	coInitApartmentThreaded = 0x2
	coInitDisableOle1Dde    = 0x4
)

var (
	modKernel32 = syscall.NewLazyDLL("kernel32.dll")
	modUser32   = syscall.NewLazyDLL("user32.dll")
	modGdi32    = syscall.NewLazyDLL("gdi32.dll")
	modShell32  = syscall.NewLazyDLL("shell32.dll")
	modOle32    = syscall.NewLazyDLL("ole32.dll")
	modComctl32 = syscall.NewLazyDLL("comctl32.dll")
	modDwmapi   = syscall.NewLazyDLL("dwmapi.dll")
	modAdvapi32 = syscall.NewLazyDLL("advapi32.dll")

	procGetModuleHandleW  = modKernel32.NewProc("GetModuleHandleW")
	procGlobalLock        = modKernel32.NewProc("GlobalLock")
	procGlobalUnlock      = modKernel32.NewProc("GlobalUnlock")
	procLoadLibraryW      = modKernel32.NewProc("LoadLibraryW")
	procGetProcAddress    = modKernel32.NewProc("GetProcAddress")
	procExpandEnvStringsW = modKernel32.NewProc("ExpandEnvironmentStringsW")

	procRegisterClassExW        = modUser32.NewProc("RegisterClassExW")
	procCreateWindowExW         = modUser32.NewProc("CreateWindowExW")
	procDestroyWindow           = modUser32.NewProc("DestroyWindow")
	procShowWindow              = modUser32.NewProc("ShowWindow")
	procIsWindowVisible         = modUser32.NewProc("IsWindowVisible")
	procIsIconic                = modUser32.NewProc("IsIconic")
	procIsZoomed                = modUser32.NewProc("IsZoomed")
	procSetWindowPos            = modUser32.NewProc("SetWindowPos")
	procGetClientRect           = modUser32.NewProc("GetClientRect")
	procGetWindowRect           = modUser32.NewProc("GetWindowRect")
	procGetMessageW             = modUser32.NewProc("GetMessageW")
	procTranslateMessage        = modUser32.NewProc("TranslateMessage")
	procDispatchMessageW        = modUser32.NewProc("DispatchMessageW")
	procPostMessageW            = modUser32.NewProc("PostMessageW")
	procPostQuitMessage         = modUser32.NewProc("PostQuitMessage")
	procDefWindowProcW          = modUser32.NewProc("DefWindowProcW")
	procSetForegroundWindow     = modUser32.NewProc("SetForegroundWindow")
	procReleaseCapture          = modUser32.NewProc("ReleaseCapture")
	procSendMessageW            = modUser32.NewProc("SendMessageW")
	procSetTimer                = modUser32.NewProc("SetTimer")
	procKillTimer               = modUser32.NewProc("KillTimer")
	procGetCursorPos            = modUser32.NewProc("GetCursorPos")
	procCreatePopupMenu         = modUser32.NewProc("CreatePopupMenu")
	procAppendMenuW             = modUser32.NewProc("AppendMenuW")
	procTrackPopupMenuEx        = modUser32.NewProc("TrackPopupMenuEx")
	procDestroyMenu             = modUser32.NewProc("DestroyMenu")
	procLoadIconW               = modUser32.NewProc("LoadIconW")
	procLoadCursorW             = modUser32.NewProc("LoadCursorW")
	procCreateIconIndirect      = modUser32.NewProc("CreateIconIndirect")
	procDestroyIcon             = modUser32.NewProc("DestroyIcon")
	procGetSystemMetrics        = modUser32.NewProc("GetSystemMetrics")
	procGetDoubleClickTime      = modUser32.NewProc("GetDoubleClickTime")
	procSystemParametersInfoW   = modUser32.NewProc("SystemParametersInfoW")
	procMonitorFromWindow       = modUser32.NewProc("MonitorFromWindow")
	procMonitorFromPoint        = modUser32.NewProc("MonitorFromPoint")
	procGetMonitorInfoW         = modUser32.NewProc("GetMonitorInfoW")
	procRegisterWindowMessageW  = modUser32.NewProc("RegisterWindowMessageW")
	procMessageBoxW             = modUser32.NewProc("MessageBoxW")
	procAddClipboardListener    = modUser32.NewProc("AddClipboardFormatListener")
	procRemoveClipboardListener = modUser32.NewProc("RemoveClipboardFormatListener")
	procOpenClipboard           = modUser32.NewProc("OpenClipboard")
	procCloseClipboard          = modUser32.NewProc("CloseClipboard")
	procGetClipboardData        = modUser32.NewProc("GetClipboardData")
	procIsClipboardFormatAvail  = modUser32.NewProc("IsClipboardFormatAvailable")
	procSetProcessDpiCtx        = modUser32.NewProc("SetProcessDpiAwarenessContext")
	procGetDpiForWindow         = modUser32.NewProc("GetDpiForWindow")
	procGetDC                   = modUser32.NewProc("GetDC")
	procReleaseDC               = modUser32.NewProc("ReleaseDC")

	procCreateDIBSection = modGdi32.NewProc("CreateDIBSection")
	procCreateBitmap     = modGdi32.NewProc("CreateBitmap")
	procDeleteObject     = modGdi32.NewProc("DeleteObject")

	procShellNotifyIconW = modShell32.NewProc("Shell_NotifyIconW")
	procShellExecuteW    = modShell32.NewProc("ShellExecuteW")

	procCoInitializeEx = modOle32.NewProc("CoInitializeEx")
	procCoUninitialize = modOle32.NewProc("CoUninitialize")
	procCoTaskMemFree  = modOle32.NewProc("CoTaskMemFree")

	procTaskDialogIndirect    = modComctl32.NewProc("TaskDialogIndirect")
	procDwmSetWindowAttribute = modDwmapi.NewProc("DwmSetWindowAttribute")
	procDwmExtendFrame        = modDwmapi.NewProc("DwmExtendFrameIntoClientArea")

	procRegOpenKeyExW    = modAdvapi32.NewProc("RegOpenKeyExW")
	procRegQueryValueExW = modAdvapi32.NewProc("RegQueryValueExW")
	procRegCloseKey      = modAdvapi32.NewProc("RegCloseKey")
)

type guid struct {
	Data1 uint32
	Data2 uint16
	Data3 uint16
	Data4 [8]byte
}

type winPoint struct {
	X int32
	Y int32
}

type winRect struct {
	Left   int32
	Top    int32
	Right  int32
	Bottom int32
}

type wndClassExW struct {
	cbSize        uint32
	style         uint32
	lpfnWndProc   uintptr
	cbClsExtra    int32
	cbWndExtra    int32
	hInstance     uintptr
	hIcon         uintptr
	hCursor       uintptr
	hbrBackground uintptr
	lpszMenuName  *uint16
	lpszClassName *uint16
	hIconSm       uintptr
}

type winMsg struct {
	hwnd    uintptr
	message uint32
	wParam  uintptr
	lParam  uintptr
	time    uint32
	pt      winPoint
}

type minMaxInfo struct {
	ptReserved     winPoint
	ptMaxSize      winPoint
	ptMaxPosition  winPoint
	ptMinTrackSize winPoint
	ptMaxTrackSize winPoint
}

type nccalcsizeParams struct {
	rgrc  [3]winRect
	lppos uintptr
}

type monitorInfo struct {
	cbSize    uint32
	rcMonitor winRect
	rcWork    winRect
	dwFlags   uint32
}

type dwmMargins struct {
	cxLeftWidth    int32
	cxRightWidth   int32
	cyTopHeight    int32
	cyBottomHeight int32
}

// notifyIconDataW 严格对齐 Windows Vista+ NOTIFYICONDATAW（64 位下 976 字节）。
type notifyIconDataW struct {
	cbSize           uint32
	hWnd             uintptr
	uID              uint32
	uFlags           uint32
	uCallbackMessage uint32
	hIcon            uintptr
	szTip            [128]uint16
	dwState          uint32
	dwStateMask      uint32
	szInfo           [256]uint16
	uVersion         uint32
	szInfoTitle      [64]uint16
	dwInfoFlags      uint32
	guidItem         guid
	hBalloonIcon     uintptr
}

type bitmapInfoHeader struct {
	biSize          uint32
	biWidth         int32
	biHeight        int32
	biPlanes        uint16
	biBitCount      uint16
	biCompression   uint32
	biSizeImage     uint32
	biXPelsPerMeter int32
	biYPelsPerMeter int32
	biClrUsed       uint32
	biClrImportant  uint32
}

type iconInfo struct {
	fIcon    uint32
	xHotspot uint32
	yHotspot uint32
	hbmMask  uintptr
	hbmColor uintptr
}

func utf16Ptr(s string) *uint16 {
	p, err := syscall.UTF16PtrFromString(s)
	if err != nil {
		p, _ = syscall.UTF16PtrFromString("")
	}
	return p
}

func copyUTF16Fixed(dst []uint16, s string) {
	if len(dst) == 0 {
		return
	}
	for i := range dst {
		dst[i] = 0
	}
	u, err := syscall.UTF16FromString(s)
	if err != nil {
		return
	}
	n := len(u) - 1 // exclude trailing NUL
	if n > len(dst)-1 {
		n = len(dst) - 1
	}
	copy(dst[:n], u[:n])
	dst[n] = 0
}

// foreignPtr 将 Win32/COM 回调或系统 API 返回的原生非托管指针地址转换为 unsafe.Pointer。
// 仅用于操作系统/COM 拥有的稳定内存地址，严禁用于 Go 堆对象的整数化中转。
func foreignPtr(addr uintptr) unsafe.Pointer {
	return unsafe.Add(nil, addr)
}

func utf16PtrToString(p *uint16) string {
	if p == nil {
		return ""
	}
	// 上限 65536 字符防畸形指针越界扫描
	var buf []uint16
	for i := uintptr(0); i < 65536; i++ {
		ch := *(*uint16)(unsafe.Add(unsafe.Pointer(p), i*2))
		if ch == 0 {
			break
		}
		buf = append(buf, ch)
	}
	return syscall.UTF16ToString(buf)
}

func loword(v uintptr) int16 {
	return int16(uint16(v & 0xFFFF))
}

func hiword(v uintptr) int16 {
	return int16(uint16((v >> 16) & 0xFFFF))
}

func getWindowDPI(hwnd uintptr) int32 {
	if hwnd != 0 && procGetDpiForWindow.Find() == nil {
		dpi, _, _ := procGetDpiForWindow.Call(hwnd)
		if dpi >= 72 && dpi <= 576 {
			return int32(dpi)
		}
	}
	return 96
}

func scaleDPI(logicalPx int32, dpi int32) int32 {
	if dpi <= 0 {
		dpi = 96
	}
	return int32(math.Round(float64(logicalPx) * float64(dpi) / 96.0))
}

func getPrimaryWorkArea() winRect {
	var rc winRect
	r, _, _ := procSystemParametersInfoW.Call(spiGetWorkArea, 0, uintptr(unsafe.Pointer(&rc)), 0)
	if r != 0 && rc.Right > rc.Left && rc.Bottom > rc.Top {
		return rc
	}
	return winRect{Left: 0, Top: 0, Right: 1440, Bottom: 860}
}

func getMonitorInfoForWindow(hwnd uintptr) (monitorInfo, bool) {
	if hwnd != 0 {
		hMon, _, _ := procMonitorFromWindow.Call(hwnd, monitorDefaultToNearest)
		if hMon != 0 {
			var mi monitorInfo
			mi.cbSize = uint32(unsafe.Sizeof(mi))
			r, _, _ := procGetMonitorInfoW.Call(hMon, uintptr(unsafe.Pointer(&mi)))
			if r != 0 && mi.rcWork.Right > mi.rcWork.Left && mi.rcWork.Bottom > mi.rcWork.Top {
				return mi, true
			}
		}
	}
	wa := getPrimaryWorkArea()
	return monitorInfo{rcMonitor: wa, rcWork: wa}, false
}

func isPointInAnyMonitorWorkArea(x, y, w, h int32) bool {
	// 用窗口中心点探测最近显示器，再验证至少有 24px 交叠落在工作区内
	cx := x + w/2
	cy := y + h/2
	var hMon uintptr
	if unsafe.Sizeof(uintptr(0)) == 8 {
		pt := (uint64(uint32(cy)) << 32) | uint64(uint32(cx))
		hMon, _, _ = procMonitorFromPoint.Call(uintptr(pt), monitorDefaultToNearest)
	} else {
		hMon, _, _ = procMonitorFromPoint.Call(uintptr(uint32(cx)), uintptr(uint32(cy)), monitorDefaultToNearest)
	}
	if hMon == 0 {
		return false
	}
	var mi monitorInfo
	mi.cbSize = uint32(unsafe.Sizeof(mi))
	r, _, _ := procGetMonitorInfoW.Call(hMon, uintptr(unsafe.Pointer(&mi)))
	if r == 0 {
		return false
	}
	wf := mi.rcWork
	return x+w > wf.Left+24 && x < wf.Right-24 && y+h > wf.Top+24 && y < wf.Bottom-24
}

func applyWindowDWM(hwnd uintptr, dark bool) {
	if hwnd == 0 || procDwmSetWindowAttribute.Find() != nil {
		return
	}
	// Windows 11 原生圆角
	pref := uint32(dwmwcpRound)
	_, _, _ = procDwmSetWindowAttribute.Call(hwnd, dwmwaWindowCornerPref, uintptr(unsafe.Pointer(&pref)), unsafe.Sizeof(pref))

	var darkVal uint32
	if dark {
		darkVal = 1
	}
	_, _, _ = procDwmSetWindowAttribute.Call(hwnd, dwmwaUseImmersiveDarkMode, uintptr(unsafe.Pointer(&darkVal)), unsafe.Sizeof(darkVal))

	// 1px 非客户区延展使无边框窗口拥有 Windows 10/11 原生投影
	if procDwmExtendFrame.Find() == nil {
		m := dwmMargins{cyBottomHeight: 1}
		_, _, _ = procDwmExtendFrame.Call(hwnd, uintptr(unsafe.Pointer(&m)))
	}
}

func readClipboardText(ownerHwnd uintptr) (string, bool) {
	avail, _, _ := procIsClipboardFormatAvail.Call(cfUnicodeText)
	if avail == 0 {
		return "", false
	}
	opened, _, _ := procOpenClipboard.Call(ownerHwnd)
	if opened == 0 {
		return "", false
	}
	defer procCloseClipboard.Call()

	hData, _, _ := procGetClipboardData.Call(cfUnicodeText)
	if hData == 0 {
		return "", false
	}
	ptr, _, _ := procGlobalLock.Call(hData)
	if ptr == 0 {
		return "", false
	}
	defer procGlobalUnlock.Call(hData)

	s := utf16PtrToString((*uint16)(foreignPtr(ptr)))
	if s == "" || len(s) > 20000 {
		return "", false
	}
	return s, true
}

func shellOpenURL(rawURL string) {
	if rawURL == "" {
		return
	}
	_, _, _ = procShellExecuteW.Call(
		0,
		uintptr(unsafe.Pointer(utf16Ptr("open"))),
		uintptr(unsafe.Pointer(utf16Ptr(rawURL))),
		0,
		0,
		swShowNormal,
	)
}

func readRegString(root uintptr, subKey, valueName string) (string, bool) {
	var hKey uintptr
	r, _, _ := procRegOpenKeyExW.Call(
		root,
		uintptr(unsafe.Pointer(utf16Ptr(subKey))),
		0,
		keyRead,
		uintptr(unsafe.Pointer(&hKey)),
	)
	if r != 0 {
		return "", false
	}
	defer procRegCloseKey.Call(hKey)

	var valPtr uintptr
	if valueName != "" {
		valPtr = uintptr(unsafe.Pointer(utf16Ptr(valueName)))
	}

	var typ uint32
	var byteLen uint32
	r, _, _ = procRegQueryValueExW.Call(
		hKey,
		valPtr,
		0,
		uintptr(unsafe.Pointer(&typ)),
		0,
		uintptr(unsafe.Pointer(&byteLen)),
	)
	if r != 0 || byteLen == 0 || (typ != regSZ && typ != regExpandSZ) {
		return "", false
	}
	buf := make([]uint16, (byteLen+1)/2+1)
	r, _, _ = procRegQueryValueExW.Call(
		hKey,
		valPtr,
		0,
		uintptr(unsafe.Pointer(&typ)),
		uintptr(unsafe.Pointer(&buf[0])),
		uintptr(unsafe.Pointer(&byteLen)),
	)
	if r != 0 {
		return "", false
	}
	val := syscall.UTF16ToString(buf)
	if typ == regExpandSZ && strings.Contains(val, "%") {
		src := utf16Ptr(val)
		n, _, _ := procExpandEnvStringsW.Call(uintptr(unsafe.Pointer(src)), 0, 0)
		if n > 0 && n <= 32768 {
			dst := make([]uint16, n)
			if r2, _, _ := procExpandEnvStringsW.Call(uintptr(unsafe.Pointer(src)), uintptr(unsafe.Pointer(&dst[0])), n); r2 != 0 {
				val = syscall.UTF16ToString(dst)
			}
		}
	}
	return val, val != ""
}

// loadEmbeddedAppIcon 从可执行文件资源（ID=1）加载嵌入的应用图标，缺失时返回 0。
func loadEmbeddedAppIcon(hInst uintptr) uintptr {
	icon, _, _ := procLoadIconW.Call(hInst, 1)
	return icon
}

// createDownloadArrowIcon 动态绘制抗锯齿品牌蓝「下载箭头」32 位透明 HICON，
// 与上游 TrayIcon.cs / macOS makeTrayTemplateIcon 视觉保持一致（无需依赖外部 .ico 文件）。
func createDownloadArrowIcon(size int) uintptr {
	if size < 16 {
		size = 16
	}
	if size > 64 {
		size = 64
	}

	hdc, _, _ := procGetDC.Call(0)
	if hdc == 0 {
		return 0
	}
	defer procReleaseDC.Call(0, hdc)

	var bi bitmapInfoHeader
	bi.biSize = uint32(unsafe.Sizeof(bi))
	bi.biWidth = int32(size)
	bi.biHeight = -int32(size) // top-down BGRA
	bi.biPlanes = 1
	bi.biBitCount = 32
	bi.biCompression = 0 // BI_RGB

	var bits unsafe.Pointer
	hColor, _, _ := procCreateDIBSection.Call(
		hdc,
		uintptr(unsafe.Pointer(&bi)),
		0, // DIB_RGB_COLORS
		uintptr(unsafe.Pointer(&bits)),
		0,
		0,
	)
	if hColor == 0 || bits == nil {
		return 0
	}
	defer procDeleteObject.Call(hColor)

	pixels := unsafe.Slice((*byte)(bits), size*size*4)
	for i := range pixels {
		pixels[i] = 0
	}

	// 品牌主色 #4F6BED（BGRA: B=0xED, G=0x6B, R=0x4F）
	const (
		colR = 0x4F
		colG = 0x6B
		colB = 0xED
	)
	fSize := float64(size)
	strokeHalf := math.Max(1.05, fSize*0.072)

	type seg struct{ x1, y1, x2, y2 float64 }
	segs := []seg{
		// 向下箭头主干
		{fSize * 0.50, fSize * 0.14, fSize * 0.50, fSize * 0.66},
		// 箭头双翼
		{fSize * 0.25, fSize * 0.44, fSize * 0.50, fSize * 0.69},
		{fSize * 0.75, fSize * 0.44, fSize * 0.50, fSize * 0.69},
		// 底线托盘
		{fSize * 0.18, fSize * 0.85, fSize * 0.82, fSize * 0.85},
	}

	distToSeg := func(px, py float64, s seg) float64 {
		dx := s.x2 - s.x1
		dy := s.y2 - s.y1
		l2 := dx*dx + dy*dy
		if l2 == 0 {
			return math.Hypot(px-s.x1, py-s.y1)
		}
		t := ((px-s.x1)*dx + (py-s.y1)*dy) / l2
		if t < 0 {
			t = 0
		} else if t > 1 {
			t = 1
		}
		projX := s.x1 + t*dx
		projY := s.y1 + t*dy
		return math.Hypot(px-projX, py-projY)
	}

	for y := 0; y < size; y++ {
		for x := 0; x < size; x++ {
			px := float64(x) + 0.5
			py := float64(y) + 0.5
			minD := 1e9
			for _, s := range segs {
				if d := distToSeg(px, py, s); d < minD {
					minD = d
				}
			}
			// 1px 平滑抗锯齿边缘
			alpha := 0.0
			if minD <= strokeHalf-0.5 {
				alpha = 1.0
			} else if minD < strokeHalf+0.7 {
				alpha = (strokeHalf + 0.7 - minD) / 1.2
			}
			if alpha <= 0 {
				continue
			}
			if alpha > 1 {
				alpha = 1
			}
			a := uint8(math.Round(alpha * 255.0))
			// 预乘 alpha BGRA
			idx := (y*size + x) * 4
			pixels[idx+0] = uint8(math.Round(float64(colB) * alpha))
			pixels[idx+1] = uint8(math.Round(float64(colG) * alpha))
			pixels[idx+2] = uint8(math.Round(float64(colR) * alpha))
			pixels[idx+3] = a
		}
	}

	// 全零 1-bpp 掩码位图（32 位 alpha 图标由颜色位图 alpha 通道主导）
	hMask, _, _ := procCreateBitmap.Call(uintptr(size), uintptr(size), 1, 1, 0)
	if hMask == 0 {
		return 0
	}
	defer procDeleteObject.Call(hMask)

	ii := iconInfo{
		fIcon:    1,
		hbmMask:  hMask,
		hbmColor: hColor,
	}
	hIcon, _, _ := procCreateIconIndirect.Call(uintptr(unsafe.Pointer(&ii)))
	return hIcon
}

type taskDialogButtonSpec struct {
	ID   int32
	Text string
}

// showTaskDialog 使用 1 字节紧凑对齐（严格匹配 CommCtrl.h #pragma pack(1)）调用 TaskDialogIndirect，
// 支持自定义按钮与「此后不再提示」复选框；若系统未激活 ComCtl32 v6 则返回 ok=false 供调用方回退 MessageBoxW。
func showTaskDialog(
	parentHwnd uintptr,
	title, mainInstruction, content, verifyText string,
	iconRes uintptr,
	buttons []taskDialogButtonSpec,
	defaultButtonID int32,
) (buttonID int32, verified bool, ok bool) {
	if procTaskDialogIndirect.Find() != nil {
		return 0, false, false
	}

	ptrSize := int(unsafe.Sizeof(uintptr(0)))
	writeU32 := func(b []byte, off int, v uint32) int {
		binary.LittleEndian.PutUint32(b[off:off+4], v)
		return off + 4
	}
	writePtr := func(b []byte, off int, v uintptr) int {
		if ptrSize == 8 {
			binary.LittleEndian.PutUint64(b[off:off+8], uint64(v))
		} else {
			binary.LittleEndian.PutUint32(b[off:off+4], uint32(v))
		}
		return off + ptrSize
	}

	// 保持全部 UTF-16 缓冲区与按钮数组在系统调用完成前不被 GC 回收
	var keepAlive []any

	ptrOfStr := func(s string) uintptr {
		if s == "" {
			return 0
		}
		u, err := syscall.UTF16FromString(s)
		if err != nil || len(u) == 0 {
			return 0
		}
		keepAlive = append(keepAlive, u)
		return uintptr(unsafe.Pointer(&u[0]))
	}

	// 打包 TASKDIALOG_BUTTON 数组（每项 4 + ptrSize 字节）
	btnStride := 4 + ptrSize
	var btnBuf []byte
	var btnArrPtr uintptr
	if len(buttons) > 0 {
		btnBuf = make([]byte, len(buttons)*btnStride)
		for i, b := range buttons {
			off := i * btnStride
			off = writeU32(btnBuf, off, uint32(b.ID))
			writePtr(btnBuf, off, ptrOfStr(b.Text))
		}
		keepAlive = append(keepAlive, btnBuf)
		btnArrPtr = uintptr(unsafe.Pointer(&btnBuf[0]))
	}

	// 打包 TASKDIALOGCONFIG（#pragma pack(1)：8 个 4 字节字段 + 16 个指针字段 = 64 位 160 字节 / 32 位 96 字节）
	cfgSize := 8*4 + 16*ptrSize
	cfg := make([]byte, cfgSize)
	off := 0
	off = writeU32(cfg, off, uint32(cfgSize))                                     // cbSize
	off = writePtr(cfg, off, parentHwnd)                                          // hwndParent
	off = writePtr(cfg, off, 0)                                                   // hInstance
	off = writeU32(cfg, off, tdfAllowDialogCancellation|tdfPositionRelativeToWin) // dwFlags
	off = writeU32(cfg, off, 0)                                                   // dwCommonButtons
	off = writePtr(cfg, off, ptrOfStr(title))                                     // pszWindowTitle
	off = writePtr(cfg, off, iconRes)                                             // pszMainIcon
	off = writePtr(cfg, off, ptrOfStr(mainInstruction))                           // pszMainInstruction
	off = writePtr(cfg, off, ptrOfStr(content))                                   // pszContent
	off = writeU32(cfg, off, uint32(len(buttons)))                                // cButtons
	off = writePtr(cfg, off, btnArrPtr)                                           // pButtons
	off = writeU32(cfg, off, uint32(defaultButtonID))                             // nDefaultButton
	off = writeU32(cfg, off, 0)                                                   // cRadioButtons
	off = writePtr(cfg, off, 0)                                                   // pRadioButtons
	off = writeU32(cfg, off, 0)                                                   // nDefaultRadioButton
	off = writePtr(cfg, off, ptrOfStr(verifyText))                                // pszVerificationText
	off = writePtr(cfg, off, 0)                                                   // pszExpandedInformation
	off = writePtr(cfg, off, 0)                                                   // pszExpandedControlText
	off = writePtr(cfg, off, 0)                                                   // pszCollapsedControlText
	off = writePtr(cfg, off, 0)                                                   // pszFooterIcon
	off = writePtr(cfg, off, 0)                                                   // pszFooter
	off = writePtr(cfg, off, 0)                                                   // pfCallback
	off = writePtr(cfg, off, 0)                                                   // lpCallbackData
	off = writeU32(cfg, off, 0)                                                   // cxWidth
	_ = off

	var outBtn int32
	var outRadio int32
	var outVerify int32

	hr, _, _ := procTaskDialogIndirect.Call(
		uintptr(unsafe.Pointer(&cfg[0])),
		uintptr(unsafe.Pointer(&outBtn)),
		uintptr(unsafe.Pointer(&outRadio)),
		uintptr(unsafe.Pointer(&outVerify)),
	)
	runtime.KeepAlive(keepAlive)
	runtime.KeepAlive(cfg)

	if int32(hr) < 0 {
		return 0, false, false
	}
	return outBtn, outVerify != 0, true
}
