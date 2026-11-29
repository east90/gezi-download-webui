// GeZi-Web —— 多网盘高并发下载器
// Copyright (C) 2026  GeZi contributors
// SPDX-License-Identifier: AGPL-3.0-or-later

// Package webui 通过 //go:embed 将离线自包含的现代 WebUI 静态资源内嵌到单二进制中。
package webui

import (
	"embed"
	"io/fs"
	"net/http"
	"strings"
)

//go:embed index.html assets/*
var embeddedFS embed.FS

// FS 返回内嵌的静态文件系统根。
func FS() fs.FS {
	return embeddedFS
}

// Handler 返回提供 WebUI 首页与 /assets/* 静态资源的 HTTP 处理器（零外部 CDN、完全离线可用）。
func Handler() http.Handler {
	fileServer := http.FileServer(http.FS(embeddedFS))
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		p := r.URL.Path
		if p == "/" || p == "/index.html" {
			data, err := embeddedFS.ReadFile("index.html")
			if err != nil {
				http.Error(w, "webui index missing", http.StatusInternalServerError)
				return
			}
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			w.Header().Set("Cache-Control", "no-cache")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write(data)
			return
		}
		if strings.HasPrefix(p, "/assets/") {
			w.Header().Set("Cache-Control", "no-cache")
			fileServer.ServeHTTP(w, r)
			return
		}
		http.NotFound(w, r)
	})
}
