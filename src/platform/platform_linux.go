// GeZi-Web —— 多网盘高并发下载器
// Copyright (C) 2026  GeZi contributors
// SPDX-License-Identifier: AGPL-3.0-or-later

//go:build linux

package platform

import (
	"errors"
	"fmt"
	"os/exec"
	"path/filepath"
	"runtime"
)

func detectCapabilitiesOS() Capabilities {
	vlcPath, vlcOK := findVLCOS()
	canReveal := false
	if _, err := exec.LookPath("xdg-open"); err == nil {
		canReveal = true
	}
	return Capabilities{
		OS:            runtime.GOOS,
		Arch:          runtime.GOARCH,
		VLCAvailable:  vlcOK,
		VLCPath:       vlcPath,
		CanReveal:     canReveal,
		CanSleepGuard: false,
	}
}

func findVLCOS() (string, bool) {
	if p, err := exec.LookPath("vlc"); err == nil && p != "" {
		return p, true
	}
	return "", false
}

func revealInFinderOS(absPath string) error {
	bin, err := exec.LookPath("xdg-open")
	if err != nil {
		return errors.New("当前系统未安装 xdg-open，无法定位文件")
	}
	return startDetached(bin, filepath.Dir(absPath))
}

func openDirectoryOS(absPath string) error {
	bin, err := exec.LookPath("xdg-open")
	if err != nil {
		return errors.New("当前系统未安装 xdg-open，无法打开目录")
	}
	return startDetached(bin, absPath)
}

func openInPlayerOS(absPath string) error {
	if vlcPath, ok := findVLCOS(); ok {
		return startDetached(vlcPath, absPath)
	}
	bin, err := exec.LookPath("xdg-open")
	if err != nil {
		return errors.New("未找到 VLC 或 xdg-open，无法拉起播放器")
	}
	return startDetached(bin, absPath)
}

func openBrowserOS(rawURL string) error {
	bin, err := exec.LookPath("xdg-open")
	if err != nil {
		return errors.New("未找到 xdg-open，无法自动打开浏览器")
	}
	return startDetached(bin, rawURL)
}

func startDetached(bin string, args ...string) error {
	cmd := exec.Command(bin, args...)
	if err := cmd.Start(); err != nil {
		return fmt.Errorf("启动命令失败 (%s): %w", filepath.Base(bin), err)
	}
	go func() {
		_ = cmd.Wait()
	}()
	return nil
}
