package gezi_tests

import (
	"path/filepath"
	"testing"

	"gezi/platform"
)

func TestPlatformCapabilitiesSleepGuardAndValidation(t *testing.T) {
	caps := platform.DetectCapabilities()
	if caps.OS == "" || caps.Arch == "" {
		t.Fatalf("DetectCapabilities returned empty OS/Arch: %+v", caps)
	}

	// SleepGuard 引用计数（disabled=true 避免沙箱拉起系统守护进程）
	sg := platform.NewSleepGuard(true)
	if sg.IsGuarding() {
		t.Fatal("fresh SleepGuard should not be guarding")
	}
	sg.Acquire()
	sg.Acquire()
	if !sg.IsGuarding() {
		t.Fatal("SleepGuard should be guarding after Acquire")
	}
	sg.Release()
	if !sg.IsGuarding() {
		t.Fatal("SleepGuard should still guard with active=1")
	}
	sg.Release()
	if sg.IsGuarding() {
		t.Fatal("SleepGuard should stop guarding when active reaches 0")
	}
	sg.SetActiveCount(3)
	if !sg.IsGuarding() {
		t.Fatal("SleepGuard should guard with active=3")
	}
	sg.Stop()
	if sg.IsGuarding() {
		t.Fatal("SleepGuard should stop after Stop()")
	}

	// 非法路径与非法 URL 协议拦截
	if err := platform.RevealInFinder(""); err == nil {
		t.Fatal("RevealInFinder empty should fail")
	}
	if err := platform.RevealInFinder(filepath.Join(t.TempDir(), "does-not-exist.mp4")); err == nil {
		t.Fatal("RevealInFinder missing file should fail")
	}
	if err := platform.OpenDirectory(filepath.Join(t.TempDir(), "missing-dir")); err == nil {
		t.Fatal("OpenDirectory missing dir should fail")
	}
	if err := platform.OpenInPlayer(filepath.Join(t.TempDir(), "missing.mp4")); err == nil {
		t.Fatal("OpenInPlayer missing file should fail")
	}
	if err := platform.OpenBrowser("javascript:alert(1)"); err == nil {
		t.Fatal("OpenBrowser must reject javascript: scheme")
	}
	if err := platform.OpenBrowser("file:///etc/passwd"); err == nil {
		t.Fatal("OpenBrowser must reject file: scheme")
	}
}
