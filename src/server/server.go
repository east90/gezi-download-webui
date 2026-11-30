// GeZi-Web —— 多网盘高并发下载器
// Copyright (C) 2026  GeZi contributors
// SPDX-License-Identifier: AGPL-3.0-or-later

package server

import (
	"net/http"
	"sync/atomic"

	"gezi/webui"
)

// HTTPServer 封装全部 /api/v1/* 路由、回环 DNS Rebinding 防护、CSRF 防护中间件与内嵌 WebUI 静态资源服务。
type HTTPServer struct {
	app          *AppService
	loopbackOnly atomic.Bool
	handler      http.Handler
}

// NewHTTPServer 构造完整的 HTTP 处理器（可直接挂载到 net/http.Server 或单元测试）。
func NewHTTPServer(app *AppService) *HTTPServer {
	s := &HTTPServer{app: app}

	mux := http.NewServeMux()

	// 首屏聚合与 SSE 事件流
	mux.HandleFunc("GET /api/v1/bootstrap", s.handleBootstrap)
	mux.HandleFunc("GET /api/v1/events", s.handleEvents)

	// 账号、四网盘扫码登录与迅雷原生账号登录
	mux.HandleFunc("GET /api/v1/accounts", s.handleAccountsList)
	mux.HandleFunc("POST /api/v1/accounts/qr/start", s.handleQRStart)
	mux.HandleFunc("GET /api/v1/accounts/qr/poll", s.handleQRPoll)
	mux.HandleFunc("POST /api/v1/accounts/cookie", s.handleAccountImportCookie)
	mux.HandleFunc("POST /api/v1/accounts/xunlei/sms/send", s.handleXunleiSMSSend)
	mux.HandleFunc("POST /api/v1/accounts/xunlei/sms/verify", s.handleXunleiSMSVerify)
	mux.HandleFunc("POST /api/v1/accounts/xunlei/password", s.handleXunleiPasswordLogin)
	mux.HandleFunc("POST /api/v1/accounts/switch", s.handleAccountSwitch)
	mux.HandleFunc("POST /api/v1/accounts/validate", s.handleAccountValidate)
	mux.HandleFunc("PATCH /api/v1/accounts/remark", s.handleAccountRemark)
	mux.HandleFunc("DELETE /api/v1/accounts", s.handleAccountDelete)
	mux.HandleFunc("POST /api/v1/accounts/export", s.handleAccountExport)

	// 分享解析、浏览、下载与导出
	mux.HandleFunc("POST /api/v1/share/parse", s.handleShareParse)
	mux.HandleFunc("POST /api/v1/share/dir", s.handleShareDir)
	mux.HandleFunc("POST /api/v1/share/download", s.handleShareDownload)
	mux.HandleFunc("POST /api/v1/share/export", s.handleShareExport)

	// 我的网盘浏览、下载与导出
	mux.HandleFunc("GET /api/v1/drive/list", s.handleDriveList)
	mux.HandleFunc("POST /api/v1/drive/download", s.handleDriveDownload)
	mux.HandleFunc("POST /api/v1/drive/export", s.handleDriveExport)

	// 传输任务队列与本机桌面联动
	mux.HandleFunc("GET /api/v1/tasks", s.handleTasksList)
	mux.HandleFunc("POST /api/v1/tasks/pause-all", s.handleTasksPauseAll)
	mux.HandleFunc("POST /api/v1/tasks/resume-all", s.handleTasksResumeAll)
	mux.HandleFunc("POST /api/v1/tasks/clear-completed", s.handleTasksClearCompleted)
	mux.HandleFunc("POST /api/v1/tasks/{id}/pause", s.handleTaskPause)
	mux.HandleFunc("POST /api/v1/tasks/{id}/resume", s.handleTaskResume)
	mux.HandleFunc("POST /api/v1/tasks/{id}/cancel", s.handleTaskCancel)
	mux.HandleFunc("DELETE /api/v1/tasks/{id}", s.handleTaskDelete)
	mux.HandleFunc("POST /api/v1/tasks/{id}/reveal", s.handleTaskReveal)
	mux.HandleFunc("POST /api/v1/tasks/{id}/play", s.handleTaskPlay)

	// 系统目录与文件定位
	mux.HandleFunc("POST /api/v1/system/open-outdir", s.handleSystemOpenOutDir)
	mux.HandleFunc("POST /api/v1/system/reveal", s.handleSystemReveal)

	// 桌面端单实例唤醒与剪贴板静默解析联动
	mux.HandleFunc("POST /api/v1/desktop/activate", s.handleDesktopActivate)
	mux.HandleFunc("GET /api/v1/desktop/clipboard/latest", s.handleDesktopClipboardLatest)
	mux.HandleFunc("POST /api/v1/desktop/clipboard", s.handleDesktopClipboard)

	// 收藏、历史、设置与脱敏日志
	mux.HandleFunc("GET /api/v1/favorites", s.handleFavoritesList)
	mux.HandleFunc("POST /api/v1/favorites", s.handleFavoritesAdd)
	mux.HandleFunc("PATCH /api/v1/favorites", s.handleFavoritesRename)
	mux.HandleFunc("DELETE /api/v1/favorites", s.handleFavoritesDelete)
	mux.HandleFunc("POST /api/v1/favorites/probe", s.handleFavoritesProbe)

	mux.HandleFunc("GET /api/v1/history", s.handleHistoryList)
	mux.HandleFunc("PATCH /api/v1/history", s.handleHistoryPin)
	mux.HandleFunc("DELETE /api/v1/history", s.handleHistoryDelete)

	mux.HandleFunc("GET /api/v1/settings", s.handleSettingsGet)
	mux.HandleFunc("PUT /api/v1/settings", s.handleSettingsPut)

	mux.HandleFunc("GET /api/v1/logs", s.handleLogsGet)
	mux.HandleFunc("DELETE /api/v1/logs", s.handleLogsClear)

	// 静态内嵌 WebUI
	mux.Handle("/", webui.Handler())

	s.handler = s.hostGuard(csrfGuard(mux))
	return s
}

// SetLoopbackOnly 启用或关闭回环 Host 强校验（DNS Rebinding 防护）。
// 仅在服务绑定到本机回环地址（127.0.0.1 / ::1 / localhost）时启用；0.0.0.0 / 局域网部署保持关闭。
func (s *HTTPServer) SetLoopbackOnly(enabled bool) {
	s.loopbackOnly.Store(enabled)
}

// Handler 返回可直接传入 http.Server.Handler 的根处理器。
func (s *HTTPServer) Handler() http.Handler {
	return s.handler
}
