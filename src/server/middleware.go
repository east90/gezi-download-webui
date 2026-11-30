// GeZi-Web —— 多网盘高并发下载器
// Copyright (C) 2026  GeZi contributors
// SPDX-License-Identifier: AGPL-3.0-or-later

package server

import (
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
)

const (
	csrfHeaderName  = "X-GeZi-Client"
	csrfHeaderValue = "webui"
	maxJSONBodySize = 2 * 1024 * 1024 // 2 MB
)

// IsLoopbackListenAddr 判断监听地址是否仅绑定到本机回环接口（127.0.0.1 / ::1 / localhost）。
// 绑定 0.0.0.0、::、空主机（如 ":8976"）或局域网 IP 时返回 false，以兼容 NAS 局域网与反向代理部署。
func IsLoopbackListenAddr(addr string) bool {
	s := strings.TrimSpace(addr)
	if s == "" {
		return false
	}
	host, _, err := net.SplitHostPort(s)
	if err != nil {
		// 兼容不带端口的裸主机名/IP（含带方括号的 IPv6 如 "[::1]"）
		host = strings.TrimPrefix(strings.TrimSuffix(s, "]"), "[")
	}
	host = strings.TrimSpace(host)
	if host == "" || host == "0.0.0.0" || host == "::" || host == "*" {
		return false
	}
	if strings.EqualFold(host, "localhost") {
		return true
	}
	// 去除可能的 IPv6 zone 标识（如 "::1%lo0"）
	if idx := strings.IndexByte(host, '%'); idx >= 0 {
		host = host[:idx]
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

// isLoopbackHostHeader 严格校验 HTTP Host 请求头（剥离端口与 IPv6 方括号后）
// 是否为 127.0.0.1、localhost 或 ::1，抵御针对本机回环服务的 DNS Rebinding 攻击。
func isLoopbackHostHeader(hostHeader string) bool {
	s := strings.TrimSpace(hostHeader)
	if s == "" {
		return false
	}
	var host string
	if h, _, err := net.SplitHostPort(s); err == nil {
		host = h
	} else if strings.HasPrefix(s, "[") && strings.HasSuffix(s, "]") {
		host = s[1 : len(s)-1]
	} else {
		host = s
	}
	host = strings.TrimSpace(host)
	if strings.EqualFold(host, "localhost") || host == "127.0.0.1" || host == "::1" {
		return true
	}
	if ip := net.ParseIP(host); ip != nil && (ip.Equal(net.IPv4(127, 0, 0, 1)) || ip.Equal(net.IPv6loopback)) {
		return true
	}
	return false
}

// hostGuard 在回环专用模式下拦截所有非本机回环 Host 的请求（含 GET、静态页、SSE、API），
// 防止恶意网站通过 DNS Rebinding 访问本机 127.0.0.1 接口。
func (s *HTTPServer) hostGuard(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if s.loopbackOnly.Load() && !isLoopbackHostHeader(r.Host) {
			writeError(w, http.StatusForbidden, "拒绝非本机回环 Host 请求（DNS Rebinding 防护）")
			return
		}
		next.ServeHTTP(w, r)
	})
}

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
