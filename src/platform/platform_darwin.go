// GeZi-Web —— 多网盘高并发下载器
// Copyright (C) 2026  GeZi contributors
// SPDX-License-Identifier: AGPL-3.0-or-later

//go:build darwin

package platform

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
)

func detectCapabilitiesOS() Capabilities {
	vlcPath, vlcOK := findVLCOS()
	canReveal := false
	canSleep := false
	if _, err := os.Stat("/usr/bin/open"); err == nil {
		canReveal = true
	}
	if _, err := os.Stat("/usr/bin/caffeinate"); err == nil {
		canSleep = true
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

func findVLCOS() (string, bool) {
	candidates := make([]string, 0, 5)
	candidates = append(candidates, "/Applications/VLC.app/Contents/MacOS/VLC")
	if home, err := os.UserHomeDir(); err == nil && home != "" {
		candidates = append(candidates, filepath.Join(home, "Applications", "VLC.app", "Contents", "MacOS", "VLC"))
	}
	candidates = append(candidates, "/opt/homebrew/bin/vlc", "/usr/local/bin/vlc")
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

func revealInFinderOS(absPath string) error {
	return startDetached("/usr/bin/open", "-R", absPath)
}

func openDirectoryOS(absPath string) error {
	return startDetached("/usr/bin/open", absPath)
}

func openInPlayerOS(absPath string) error {
	if vlcPath, ok := findVLCOS(); ok {
		return startDetached(vlcPath, absPath)
	}
	if err := startDetached("/usr/bin/open", "-a", "VLC", absPath); err == nil {
		return nil
	}
	return startDetached("/usr/bin/open", absPath)
}

func openBrowserOS(rawURL string) error {
	return startDetached("/usr/bin/open", rawURL)
}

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
