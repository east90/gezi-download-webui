// GeZi-Web —— 多网盘高并发下载器
// Copyright (C) 2026  GeZi contributors
// SPDX-License-Identifier: AGPL-3.0-or-later

// Package shell 定义跨平台原生桌面壳（状态栏常驻、原生主窗、250px 悬浮迷你小窗、
// 剪贴板监听与后台轻通知）的平台无关接口，由各平台 build-tag 文件分别实现。
package shell

// SettingsSnapshot 描述桌面壳关心的持久化窗口与后台配置快照。
type SettingsSnapshot struct {
	OnCloseAction      string
	ClipboardAutoParse bool
	MiniLeft           float64
	MiniTop            float64
	MiniPosSet         bool
	Theme              string
}

// TaskSummary 描述供状态栏菜单与退出确认使用的任务概览计数。
type TaskSummary struct {
	Active int
	Paused int
	Total  int
}

// Callbacks 汇集桌面壳与同进程核心服务（AppService）交互所需的全部回调。
type Callbacks struct {
	MainURL         string
	MiniURL         string
	WebURL          string
	GetSettings     func() SettingsSnapshot
	SaveCloseAction func(action string)
	SaveMiniPos     func(left, top float64)
	TaskSummary     func() TaskSummary
	PauseAll        func()
	ResumeAll       func()
	OnClipboardText func(text string)
	OpenInBrowser   func(url string)
	OnQuit          func()
}

// App 为跨平台原生桌面应用壳接口。
type App interface {
	// Run 启动原生 UI 主事件循环（阻塞至用户退出）。
	Run()
	// ShowMain 唤醒并置顶主窗口（线程安全，可由任意 goroutine 调用）。
	ShowMain()
	// NotifyIfHidden 仅当主窗口当前隐藏/最小化时，在屏幕右下角弹出非抢占式轻通知。
	NotifyIfHidden(title, body string)
	// RefreshTrayState 通知状态栏刷新菜单状态（线程安全）。
	RefreshTrayState()
	// Quit 触发原生应用安全退出（线程安全）。
	Quit()
}
