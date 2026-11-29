// GeZi-Web —— 多网盘高并发下载器
// Copyright (C) 2026  GeZi contributors
// SPDX-License-Identifier: AGPL-3.0-or-later

package server

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
	"strings"
)

const (
	csrfHeaderName  = "X-GeZi-Client"
	csrfHeaderValue = "webui"
	maxJSONBodySize = 2 * 1024 * 1024 // 2 MB
)

// csrfGuard 对所有 /api/* 写接口实施同源与自定义头双校验，
// 防止恶意外部网页利用浏览器静默跨域请求本机 127.0.0.1 服务。
func csrfGuard(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if isMutatingMethod(r.Method) && strings.HasPrefix(r.URL.Path, "/api/") {
			origin := strings.TrimSpace(r.Header.Get("Origin"))
			hasClientHeader := strings.EqualFold(strings.TrimSpace(r.Header.Get(csrfHeaderName)), csrfHeaderValue)

			if origin != "" {
				if !isSameOrigin(origin, r.Host) {
					writeError(w, http.StatusForbidden, "拒绝跨站请求（Origin 与本机监听地址不匹配）")
					return
				}
			}
			if !hasClientHeader && origin == "" {
				writeError(w, http.StatusForbidden, "缺少同源防护请求头 X-GeZi-Client: webui")
				return
			}
			if !hasClientHeader && !isSameOrigin(origin, r.Host) {
				writeError(w, http.StatusForbidden, "拒绝未携带客户端标识的写请求")
				return
			}
		}
		next.ServeHTTP(w, r)
	})
}

func isMutatingMethod(method string) bool {
	switch method {
	case http.MethodPost, http.MethodPut, http.MethodPatch, http.MethodDelete:
		return true
	default:
		return false
	}
}

func isSameOrigin(originHeader, reqHost string) bool {
	u, err := url.Parse(originHeader)
	if err != nil || u.Host == "" {
		return false
	}
	if u.Scheme != "http" && u.Scheme != "https" {
		return false
	}
	return strings.EqualFold(u.Host, strings.TrimSpace(reqHost))
}

func decodeJSON(w http.ResponseWriter, r *http.Request, dst any) error {
	if r.Body == nil {
		return nil
	}
	limited := http.MaxBytesReader(w, r.Body, maxJSONBodySize)
	defer limited.Close()
	data, err := io.ReadAll(limited)
	if err != nil {
		return err
	}
	if len(strings.TrimSpace(string(data))) == 0 {
		return nil
	}
	if err := json.Unmarshal(data, dst); err != nil {
		return errors.New("请求 JSON 格式无效: " + err.Error())
	}
	return nil
}

func writeJSON(w http.ResponseWriter, status int, payload any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(payload)
}

func writeError(w http.ResponseWriter, status int, msg string) {
	writeJSON(w, status, map[string]any{
		"ok":    false,
		"error": msg,
	})
}
