// GeZi-Web —— 多网盘高并发下载器
// Copyright (C) 2026  GeZi contributors
// SPDX-License-Identifier: AGPL-3.0-or-later

//go:build windows

package platform

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"time"
	"unsafe"
)

const (
	winHKeyCurrentUser  = uintptr(0x80000001)
	winHKeyLocalMachine = uintptr(0x80000002)
	winKeyRead          = uintptr(0x20019)
	winRegSZ            = 1
	winRegExpandSZ      = 2

	winSWShowNormal          = 1
	winCoInitApartment       = 0x2
	winCoInitDisableOle1Dde  = 0x4
	winCreateNewProcessGroup = 0x00000200
)

var (
	modAdvapi32 = syscall.NewLazyDLL("advapi32.dll")
	modShell32  = syscall.NewLazyDLL("shell32.dll")
	modOle32    = syscall.NewLazyDLL("ole32.dll")
	modKernel32 = syscall.NewLazyDLL("kernel32.dll")

	procRegOpenKeyExW         = modAdvapi32.NewProc("RegOpenKeyExW")
	procRegQueryValueExW      = modAdvapi32.NewProc("RegQueryValueExW")
	procRegCloseKey           = modAdvapi32.NewProc("RegCloseKey")
	procShellExecuteW         = modShell32.NewProc("ShellExecuteW")
	procILCreateFromPathW     = modShell32.NewProc("ILCreateFromPathW")
	procILFree                = modShell32.NewProc("ILFree")
	procSHOpenFolderAndSelect = modShell32.NewProc("SHOpenFolderAndSelectItems")
	procCoInitializeEx        = modOle32.NewProc("CoInitializeEx")
	procCoUninitialize        = modOle32.NewProc("CoUninitialize")
	procExpandEnvStringsW     = modKernel32.NewProc("ExpandEnvironmentStringsW")
)

func detectCapabilitiesOS() Capabilities {
	vlcPath, vlcOK := findVLCOS()
	return Capabilities{
		OS:            runtime.GOOS,
		Arch:          runtime.GOARCH,
		VLCAvailable:  vlcOK,
		VLCPath:       vlcPath,
		CanReveal:     true,
		CanSleepGuard: true,
	}
}

func findVLCOS() (string, bool) {
	// 1. 注册表 App Paths（与上游 PlayerLocator.cs 对齐）
	type regLoc struct {
		root uintptr
		path string
	}
	regLocations := []regLoc{
		{winHKeyLocalMachine, `SOFTWARE\Microsoft\Windows\CurrentVersion\App Paths\vlc.exe`},
		{winHKeyLocalMachine, `SOFTWARE\WOW6432Node\Microsoft\Windows\CurrentVersion\App Paths\vlc.exe`},
		{winHKeyCurrentUser, `SOFTWARE\Microsoft\Windows\CurrentVersion\App Paths\vlc.exe`},
	}
	for _, loc := range regLocations {
		if raw, ok := readRegistryString(loc.root, loc.path, ""); ok {
			if resolved := normalizeExeCandidate(raw); resolved != "" {
				return resolved, true
			}
		}
	}

	// 2. 常见安装目录
	var candidates []string
	for _, envKey := range []string{"ProgramFiles", "ProgramFiles(x86)", "ProgramW6432"} {
		if base := strings.TrimSpace(os.Getenv(envKey)); base != "" {
			candidates = append(candidates, filepath.Join(base, "VideoLAN", "VLC", "vlc.exe"))
		}
	}
	if localAppData := strings.TrimSpace(os.Getenv("LOCALAPPDATA")); localAppData != "" {
		candidates = append(candidates, filepath.Join(localAppData, "Programs", "VideoLAN", "VLC", "vlc.exe"))
	}
	for _, p := range candidates {
		if isRegularFile(p) {
			return p, true
		}
	}

	// 3. PATH 便携版
	for _, name := range []string{"vlc.exe", "vlc"} {
		if p, err := exec.LookPath(name); err == nil && isRegularFile(p) {
			return p, true
		}
	}
	return "", false
}

func revealInFinderOS(absPath string) error {
	cleanPath := filepath.Clean(absPath)

	// 优先走 Shell COM API（SHOpenFolderAndSelectItems），支持含空格/逗号/中文路径且复用现有资源管理器窗口
	if err := selectInExplorerCOM(cleanPath); err == nil {
		return nil
	}

	// 兜底一：explorer.exe /select,"<path>"（直接构造 CmdLine 避免 Go 参数转义破坏 /select, 语义）
	explorerBin := resolveExplorerExe()
	cmd := exec.Command(explorerBin)
	safeArg := strings.ReplaceAll(cleanPath, `"`, "")
	cmd.SysProcAttr = &syscall.SysProcAttr{
		CmdLine: fmt.Sprintf(`explorer.exe /select,"%s"`, safeArg),
	}
	if err := cmd.Start(); err == nil {
		go func() {
			_ = cmd.Wait()
		}()
		return nil
	}

	// 兜底二：至少打开文件所在目录
	return openDirectoryOS(filepath.Dir(cleanPath))
}

func openDirectoryOS(absPath string) error {
	cleanPath := filepath.Clean(absPath)
	if err := shellExecuteW("explore", cleanPath); err == nil {
		return nil
	}
	return startDetached(resolveExplorerExe(), cleanPath)
}

func openInPlayerOS(absPath string) error {
	cleanPath := filepath.Clean(absPath)
	if vlcPath, ok := findVLCOS(); ok {
		// 对齐上游 ShellLaunch.cs：传 --started-from-file 与资源管理器右键打开行为一致
		return startDetached(vlcPath, "--started-from-file", cleanPath)
	}
	return shellExecuteW("open", cleanPath)
}

func openBrowserOS(rawURL string) error {
	return shellExecuteW("open", rawURL)
}

func selectInExplorerCOM(absPath string) error {
	done := make(chan error, 1)
	go func() {
		runtime.LockOSThread()
		defer runtime.UnlockOSThread()

		coHr, _, _ := procCoInitializeEx.Call(0, winCoInitApartment|winCoInitDisableOle1Dde)
		coOK := int32(coHr) >= 0
		if coOK {
			defer procCoUninitialize.Call()
		}

		pUTF16, err := syscall.UTF16PtrFromString(absPath)
		if err != nil {
			done <- err
			return
		}
		pidl, _, _ := procILCreateFromPathW.Call(uintptr(unsafe.Pointer(pUTF16)))
		if pidl == 0 {
			done <- errors.New("ILCreateFromPathW returned nil")
			return
		}
		defer procILFree.Call(pidl)

		hr, _, _ := procSHOpenFolderAndSelect.Call(pidl, 0, 0, 0)
		if int32(hr) < 0 {
			done <- fmt.Errorf("SHOpenFolderAndSelectItems failed: 0x%08x", uint32(hr))
			return
		}
		done <- nil
	}()

	select {
	case err := <-done:
		return err
	case <-time.After(3 * time.Second):
		return errors.New("SHOpenFolderAndSelectItems timed out")
	}
}

func shellExecuteW(verb, target string) error {
	verbPtr, err := syscall.UTF16PtrFromString(verb)
	if err != nil {
		return err
	}
	targetPtr, err := syscall.UTF16PtrFromString(target)
	if err != nil {
		return err
	}
	r, _, callErr := procShellExecuteW.Call(
		0,
		uintptr(unsafe.Pointer(verbPtr)),
		uintptr(unsafe.Pointer(targetPtr)),
		0,
		0,
		winSWShowNormal,
	)
	if r <= 32 {
		if callErr != nil && callErr != syscall.Errno(0) {
			return fmt.Errorf("ShellExecuteW(%s) 失败 (code=%d): %w", verb, r, callErr)
		}
		return fmt.Errorf("ShellExecuteW(%s) 失败 (code=%d)", verb, r)
	}
	return nil
}

func startDetached(bin string, args ...string) error {
	if _, err := os.Stat(bin); err != nil {
		if _, lerr := exec.LookPath(bin); lerr != nil {
			return fmt.Errorf("本机命令不可用 (%s): %w", bin, err)
		}
	}
	cmd := exec.Command(bin, args...)
	cmd.SysProcAttr = &syscall.SysProcAttr{
		CreationFlags: winCreateNewProcessGroup,
	}
	if err := cmd.Start(); err != nil {
		return fmt.Errorf("启动命令失败 (%s): %w", filepath.Base(bin), err)
	}
	go func() {
		_ = cmd.Wait()
	}()
	return nil
}

func resolveExplorerExe() string {
	if winDir := strings.TrimSpace(os.Getenv("SystemRoot")); winDir != "" {
		cand := filepath.Join(winDir, "explorer.exe")
		if isRegularFile(cand) {
			return cand
		}
	}
	return "explorer.exe"
}

func readRegistryString(root uintptr, subKey, valueName string) (string, bool) {
	subPtr, err := syscall.UTF16PtrFromString(subKey)
	if err != nil {
		return "", false
	}
	var hKey uintptr
	r, _, _ := procRegOpenKeyExW.Call(
		root,
		uintptr(unsafe.Pointer(subPtr)),
		0,
		winKeyRead,
		uintptr(unsafe.Pointer(&hKey)),
	)
	if r != 0 {
		return "", false
	}
	defer procRegCloseKey.Call(hKey)

	var valPtr uintptr
	if valueName != "" {
		p, err := syscall.UTF16PtrFromString(valueName)
		if err != nil {
			return "", false
		}
		valPtr = uintptr(unsafe.Pointer(p))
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
	if r != 0 || byteLen == 0 || (typ != winRegSZ && typ != winRegExpandSZ) {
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
	if typ == winRegExpandSZ {
		val = expandEnvStrings(val)
	}
	return val, val != ""
}

func expandEnvStrings(s string) string {
	if !strings.Contains(s, "%") {
		return s
	}
	src, err := syscall.UTF16PtrFromString(s)
	if err != nil {
		return s
	}
	n, _, _ := procExpandEnvStringsW.Call(uintptr(unsafe.Pointer(src)), 0, 0)
	if n == 0 || n > 32768 {
		return s
	}
	dst := make([]uint16, n)
	r, _, _ := procExpandEnvStringsW.Call(uintptr(unsafe.Pointer(src)), uintptr(unsafe.Pointer(&dst[0])), n)
	if r == 0 {
		return s
	}
	return syscall.UTF16ToString(dst)
}

func normalizeExeCandidate(raw string) string {
	s := strings.TrimSpace(raw)
	s = strings.Trim(s, `"`)
	if s == "" {
		return ""
	}
	if isRegularFile(s) {
		return s
	}
	return ""
}

func isRegularFile(path string) bool {
	info, err := os.Stat(path)
	return err == nil && !info.IsDir()
}
