// GeZi-Web —— 多网盘高并发下载器
// Copyright (C) 2026  GeZi contributors
// SPDX-License-Identifier: AGPL-3.0-or-later

package platform

import (
	"errors"
	"fmt"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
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
	vlcPath, vlcOK := FindVLC()
	canReveal := false
	canSleep := false
	switch runtime.GOOS {
	case "darwin":
		if _, err := os.Stat("/usr/bin/open"); err == nil {
			canReveal = true
		}
		if _, err := os.Stat("/usr/bin/caffeinate"); err == nil {
			canSleep = true
		}
	case "linux":
		if _, err := exec.LookPath("xdg-open"); err == nil {
			canReveal = true
		}
	}
	return Capabilities{
		OS:            runtime.GOOS,
		Arch:          runtime.GOARCH,
		VLCAvailable:  vlcOK,
		VLCPath:       vlcPath,
		CanReveal:     canReveal,
		CanSleepGuard: canSleep,
	}
}

// FindVLC 按 macOS 常见安装位置与 PATH 依次探测 VLC 可执行文件。
func FindVLC() (string, bool) {
	candidates := make([]string, 0, 5)
	if runtime.GOOS == "darwin" {
		candidates = append(candidates, "/Applications/VLC.app/Contents/MacOS/VLC")
		if home, err := os.UserHomeDir(); err == nil && home != "" {
			candidates = append(candidates, filepath.Join(home, "Applications", "VLC.app", "Contents", "MacOS", "VLC"))
		}
		candidates = append(candidates, "/opt/homebrew/bin/vlc", "/usr/local/bin/vlc")
	}
	for _, p := range candidates {
		if info, err := os.Stat(p); err == nil && !info.IsDir() {
			return p, true
		}
	}
	if p, err := exec.LookPath("vlc"); err == nil && p != "" {
		return p, true
	}
	return "", false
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

	switch runtime.GOOS {
	case "darwin":
		return startDetached("/usr/bin/open", "-R", absPath)
	case "linux":
		bin, err := exec.LookPath("xdg-open")
		if err != nil {
			return errors.New("当前系统未安装 xdg-open，无法定位文件")
		}
		return startDetached(bin, filepath.Dir(absPath))
	default:
		return fmt.Errorf("当前平台 (%s) 不支持文件定位", runtime.GOOS)
	}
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

	switch runtime.GOOS {
	case "darwin":
		return startDetached("/usr/bin/open", absPath)
	case "linux":
		bin, err := exec.LookPath("xdg-open")
		if err != nil {
			return errors.New("当前系统未安装 xdg-open，无法打开目录")
		}
		return startDetached(bin, absPath)
	default:
		return fmt.Errorf("当前平台 (%s) 不支持打开目录", runtime.GOOS)
	}
}

// OpenInPlayer 优先拉起本机 VLC 播放器打开文件以实现边下边播，找不到 VLC 时在 macOS 优雅回退。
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

	if vlcPath, ok := FindVLC(); ok {
		return startDetached(vlcPath, absPath)
	}

	switch runtime.GOOS {
	case "darwin":
		if err := startDetached("/usr/bin/open", "-a", "VLC", absPath); err == nil {
			return nil
		}
		return startDetached("/usr/bin/open", absPath)
	case "linux":
		bin, err := exec.LookPath("xdg-open")
		if err != nil {
			return errors.New("未找到 VLC 或 xdg-open，无法拉起播放器")
		}
		return startDetached(bin, absPath)
	default:
		return fmt.Errorf("当前平台 (%s) 不支持拉起本地播放器", runtime.GOOS)
	}
}

// OpenBrowser 使用系统默认浏览器打开指定的 http/https URL。
func OpenBrowser(rawURL string) error {
	u, err := url.Parse(strings.TrimSpace(rawURL))
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return errors.New("仅允许打开有效的 http/https 链接")
	}
	switch runtime.GOOS {
	case "darwin":
		return startDetached("/usr/bin/open", u.String())
	case "linux":
		bin, err := exec.LookPath("xdg-open")
		if err != nil {
			return errors.New("未找到 xdg-open，无法自动打开浏览器")
		}
		return startDetached(bin, u.String())
	default:
		return fmt.Errorf("当前平台 (%s) 不支持自动打开浏览器", runtime.GOOS)
	}
}

// startDetached 非阻塞启动本机桌面命令，并在后台回收子进程防止僵尸进程堆积。
func startDetached(bin string, args ...string) error {
	if _, err := os.Stat(bin); err != nil {
		if _, lerr := exec.LookPath(bin); lerr != nil {
			return fmt.Errorf("本机命令不可用 (%s): %w", bin, err)
		}
	}
	cmd := exec.Command(bin, args...)
	if err := cmd.Start(); err != nil {
		return fmt.Errorf("启动命令失败 (%s): %w", filepath.Base(bin), err)
	}
	go func() {
		_ = cmd.Wait()
	}()
	return nil
}
