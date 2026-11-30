// GeZi-Web —— 多网盘高并发下载器
// Copyright (C) 2026  GeZi contributors
// SPDX-License-Identifier: AGPL-3.0-or-later

package platform

import (
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strings"
)

// Capabilities 描述当前宿主机的本地桌面集成能力，供 WebUI 动态展示对应按钮。
type Capabilities struct {
	OS            string `json:"os"`
	Arch          string `json:"arch"`
	VLCAvailable  bool   `json:"vlc_available"`
	VLCPath       string `json:"vlc_path,omitempty"`
	CanReveal     bool   `json:"can_reveal"`
	CanSleepGuard bool   `json:"can_sleep_guard"`
}

// DetectCapabilities 探测本机操作系统、VLC 播放器、Finder 与防休眠支持情况。
func DetectCapabilities() Capabilities {
	return detectCapabilitiesOS()
}

// FindVLC 按平台常见安装位置与 PATH 依次探测 VLC 可执行文件。
func FindVLC() (string, bool) {
	return findVLCOS()
}

// RevealInFinder 在 Finder（macOS）或系统文件管理器中高亮选中目标文件。
func RevealInFinder(targetPath string) error {
	p := strings.TrimSpace(targetPath)
	if p == "" {
		return errors.New("目标路径为空")
	}
	absPath, err := filepath.Abs(p)
	if err != nil {
		return fmt.Errorf("无法解析路径: %w", err)
	}
	if _, err := os.Stat(absPath); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return errors.New("文件尚不存在或已被移动")
		}
		return fmt.Errorf("无法访问文件: %w", err)
	}
	return revealInFinderOS(absPath)
}

// OpenDirectory 在 Finder（macOS）或系统文件管理器中打开指定目录。
func OpenDirectory(dirPath string) error {
	p := strings.TrimSpace(dirPath)
	if p == "" {
		return errors.New("目录路径为空")
	}
	absPath, err := filepath.Abs(p)
	if err != nil {
		return fmt.Errorf("无法解析目录路径: %w", err)
	}
	info, err := os.Stat(absPath)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return errors.New("目录不存在")
		}
		return fmt.Errorf("无法访问目录: %w", err)
	}
	if !info.IsDir() {
		absPath = filepath.Dir(absPath)
	}
	return openDirectoryOS(absPath)
}

// OpenInPlayer 优先拉起本机 VLC 播放器打开文件以实现边下边播，找不到 VLC 时在桌面平台优雅回退。
func OpenInPlayer(filePath string) error {
	p := strings.TrimSpace(filePath)
	if p == "" {
		return errors.New("视频路径为空")
	}
	absPath, err := filepath.Abs(p)
	if err != nil {
		return fmt.Errorf("无法解析视频路径: %w", err)
	}
	info, err := os.Stat(absPath)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return errors.New("文件尚未开始写入磁盘，请等待几秒后重试播放")
		}
		return fmt.Errorf("无法访问视频文件: %w", err)
	}
	if info.IsDir() {
		return errors.New("目标是目录而非媒体文件")
	}
	return openInPlayerOS(absPath)
}

// OpenBrowser 使用系统默认浏览器打开指定的 http/https URL。
func OpenBrowser(rawURL string) error {
	u, err := url.Parse(strings.TrimSpace(rawURL))
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return errors.New("仅允许打开有效的 http/https 链接")
	}
	return openBrowserOS(u.String())
}
