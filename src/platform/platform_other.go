// GeZi-Web —— 多网盘高并发下载器
// Copyright (C) 2026  GeZi contributors
// SPDX-License-Identifier: AGPL-3.0-or-later

//go:build !darwin && !linux && !windows

package platform

import (
	"fmt"
	"runtime"
)

func detectCapabilitiesOS() Capabilities {
	return Capabilities{
		OS:   runtime.GOOS,
		Arch: runtime.GOARCH,
	}
}

func findVLCOS() (string, bool) {
	return "", false
}

func revealInFinderOS(string) error {
	return fmt.Errorf("当前平台 (%s) 不支持文件定位", runtime.GOOS)
}

func openDirectoryOS(string) error {
	return fmt.Errorf("当前平台 (%s) 不支持打开目录", runtime.GOOS)
}

func openInPlayerOS(string) error {
	return fmt.Errorf("当前平台 (%s) 不支持拉起本地播放器", runtime.GOOS)
}

func openBrowserOS(string) error {
	return fmt.Errorf("当前平台 (%s) 不支持自动打开浏览器", runtime.GOOS)
}
