// GeZi-Web —— 多网盘高并发下载器
// Copyright (C) 2026  GeZi contributors
// SPDX-License-Identifier: AGPL-3.0-or-later

// Package tlstransport 提供支持后量子混合密钥交换（X25519MLKEM768）的 HTTPS 传输通道，
// 用于通过 pan.quark.cn / pc-api.uc.cn 等按 TLS ClientHello supported_groups 过滤的前置 ALB，
// 同时支持高并发 Range 流式取流。
//
// 安全基线：始终严格校验证书链与主机名，严禁关闭证书校验（无 InsecureSkipVerify 开关）。
package tlstransport

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"strconv"
	"strings"
	"time"
)

const (
	// MaxResponseBytes 单次 JSON/文本 API 响应体上限（16 MB），对齐原版 OpenSslTls.cs。
	MaxResponseBytes = 16 * 1024 * 1024

	defaultDialTimeout = 15 * time.Second
	defaultTimeout     = 30 * time.Second
)

// Config 控制 TlsTransport 的连接与超时行为。
type Config struct {
	DialTimeout         time.Duration
	Timeout             time.Duration
	MaxIdleConns        int
	MaxIdleConnsPerHost int
	MaxConnsPerHost     int
	// UseSystemProxy 默认 false（强制直连），避免本机代理软件篡改 TLS 指纹或拖慢 CDN。
	UseSystemProxy bool
	// RootCAs 可选自定义信任根（仅用于本地 HTTPS 单元测试注入自签测试 CA，绝不跳过校验）。
	RootCAs *x509.CertPool
}

// Request 描述一次单次 HTTPS API 请求。
type Request struct {
	Method  string
	URL     string
	Headers map[string]string
	Body    []byte
	Timeout time.Duration
}

// NameValue 表示一条 Set-Cookie 名值对（不含属性）。
type NameValue struct {
	Name  string
	Value string
}

// Response 描述单次 HTTPS API 请求的结果。
type Response struct {
	StatusCode int
	Headers    http.Header
	Body       []byte
	Cookies    []NameValue
	Truncated  bool
}

// OK 判断 HTTP 状态码是否为 2xx/3xx。
func (r *Response) OK() bool {
	return r != nil && r.StatusCode >= 200 && r.StatusCode < 400
}

// ChunkRequest 描述一次流式 Range 下载请求。
type ChunkRequest struct {
	URL          string
	Start        int64
	End          int64 // End >= Start 时发 bytes=Start-End；End < Start 且 Start > 0 时发 bytes=Start-
	UserAgent    string
	Referer      string
	Origin       string
	Cookie       string
	IfRange      string
	ExtraHeaders map[string]string
	Timeout      time.Duration
}

// ChunkResponse 描述一次流式 Range 响应（Body 需由调用方 Close）。
type ChunkResponse struct {
	Body              io.ReadCloser
	StatusCode        int
	ContentLength     int64
	ContentRangeStart int64
	ContentRangeEnd   int64
	ContentRangeTotal int64
	ETag              string
	LastModified      string
	Headers           http.Header
}

// Transport 封装并发安全的 TLS 传输层（基于 Go 1.27 原生 PQ-TLS：X25519MLKEM768）。
type Transport struct {
	cfg           Config
	httpTransport *http.Transport
	apiClient     *http.Client
	chunkClient   *http.Client
}

// New 创建新的 TLS 传输层实例。
func New(cfg Config) *Transport {
	if cfg.DialTimeout <= 0 {
		cfg.DialTimeout = defaultDialTimeout
	}
	if cfg.Timeout <= 0 {
		cfg.Timeout = defaultTimeout
	}
	if cfg.MaxIdleConns <= 0 {
		cfg.MaxIdleConns = 512
	}
	if cfg.MaxIdleConnsPerHost <= 0 {
		cfg.MaxIdleConnsPerHost = 256
	}

	tlsCfg := buildTLSConfig(cfg.RootCAs)

	dialer := &net.Dialer{
		Timeout:   cfg.DialTimeout,
		KeepAlive: 30 * time.Second,
	}

	tr := &http.Transport{
		DialContext:           dialer.DialContext,
		TLSClientConfig:       tlsCfg,
		TLSHandshakeTimeout:   cfg.DialTimeout,
		ResponseHeaderTimeout: cfg.Timeout,
		IdleConnTimeout:       90 * time.Second,
		ExpectContinueTimeout: 0,
		MaxIdleConns:          cfg.MaxIdleConns,
		MaxIdleConnsPerHost:   cfg.MaxIdleConnsPerHost,
		MaxConnsPerHost:       cfg.MaxConnsPerHost,
		// 与原版 OpenSslTls 一致：使用 HTTP/1.1 且不启用透明解压（由调用方决定）
		ForceAttemptHTTP2:  false,
		TLSNextProto:       make(map[string]func(string, *tls.Conn) http.RoundTripper),
		DisableCompression: true,
	}
	if cfg.UseSystemProxy {
		tr.Proxy = http.ProxyFromEnvironment
	} else {
		tr.Proxy = nil
	}

	apiClient := &http.Client{
		Transport: tr,
		Timeout:   cfg.Timeout,
		// 显式禁用 CookieJar：Cookie 由上层显式管理，避免域间静默污染
		Jar: nil,
	}

	// 流式分片下载不设整体 Client.Timeout（由 ctx 控制生命周期，避免大块下载被整体超时掐断）
	chunkClient := &http.Client{
		Transport: tr,
		Timeout:   0,
		Jar:       nil,
	}

	return &Transport{
		cfg:           cfg,
		httpTransport: tr,
		apiClient:     apiClient,
		chunkClient:   chunkClient,
	}
}

// Backend 返回当前传输层后端标识。
func (t *Transport) Backend() string {
	return "go-stdlib-pq-tls"
}

// CloseIdleConnections 关闭当前连接池中的空闲连接。
func (t *Transport) CloseIdleConnections() {
	if t != nil && t.httpTransport != nil {
		t.httpTransport.CloseIdleConnections()
	}
}

// Do 执行单次 HTTPS API 请求，读取完整响应体（上限 16MB）并解析 Set-Cookie。
func (t *Transport) Do(ctx context.Context, req Request) (*Response, error) {
	if strings.TrimSpace(req.URL) == "" {
		return nil, errors.New("tlstransport: empty request URL")
	}
	method := strings.TrimSpace(req.Method)
	if method == "" {
		method = http.MethodGet
	}

	if req.Timeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, req.Timeout)
		defer cancel()
	}

	var bodyReader io.Reader
	if len(req.Body) > 0 {
		bodyReader = bytes.NewReader(req.Body)
	}

	httpReq, err := http.NewRequestWithContext(ctx, method, req.URL, bodyReader)
	if err != nil {
		return nil, fmt.Errorf("tlstransport: build request: %w", err)
	}
	for k, v := range req.Headers {
		if strings.TrimSpace(k) == "" {
			continue
		}
		if strings.EqualFold(k, "Host") {
			httpReq.Host = v
			continue
		}
		httpReq.Header.Set(k, v)
	}

	resp, err := t.apiClient.Do(httpReq)
	if err != nil {
		return nil, fmt.Errorf("tlstransport: do %s: %w", method, err)
	}
	defer resp.Body.Close()

	// 多读 1 字节用于精确检测是否超过 MaxResponseBytes 截断上限
	limited := io.LimitReader(resp.Body, MaxResponseBytes+1)
	rawBody, err := io.ReadAll(limited)
	if err != nil {
		return nil, fmt.Errorf("tlstransport: read body: %w", err)
	}
	truncated := false
	if len(rawBody) > MaxResponseBytes {
		rawBody = rawBody[:MaxResponseBytes]
		truncated = true
	}

	return &Response{
		StatusCode: resp.StatusCode,
		Headers:    resp.Header.Clone(),
		Body:       rawBody,
		Cookies:    extractSetCookies(resp.Header.Values("Set-Cookie")),
		Truncated:  truncated,
	}, nil
}

// OpenChunk 建立流式 Range 下载连接。返回的 ChunkResponse.Body 必须由调用方 Close。
// 若 req.Timeout > 0，仅约束建连与等待响应头阶段，拿到响应头后自动解除，避免截断大块流式读取。
func (t *Transport) OpenChunk(ctx context.Context, req ChunkRequest) (*ChunkResponse, error) {
	if strings.TrimSpace(req.URL) == "" {
		return nil, errors.New("tlstransport: empty chunk URL")
	}

	reqCtx := ctx
	var (
		cancelHeader context.CancelFunc
		headerTimer  *time.Timer
	)
	if req.Timeout > 0 {
		reqCtx, cancelHeader = context.WithCancel(ctx)
		headerTimer = time.AfterFunc(req.Timeout, cancelHeader)
	}

	httpReq, err := http.NewRequestWithContext(reqCtx, http.MethodGet, req.URL, nil)
	if err != nil {
		if headerTimer != nil {
			headerTimer.Stop()
		}
		if cancelHeader != nil {
			cancelHeader()
		}
		return nil, fmt.Errorf("tlstransport: build chunk request: %w", err)
	}

	// Range 约定：End >= Start && End >= 0 -> bytes=Start-End；End < 0 && Start > 0 -> bytes=Start-；其余不发 Range。
	if req.End >= req.Start && req.End >= 0 && req.Start >= 0 {
		httpReq.Header.Set("Range", fmt.Sprintf("bytes=%d-%d", req.Start, req.End))
	} else if req.Start > 0 {
		httpReq.Header.Set("Range", fmt.Sprintf("bytes=%d-", req.Start))
	}
	if req.UserAgent != "" {
		httpReq.Header.Set("User-Agent", req.UserAgent)
	}
	if req.Referer != "" {
		httpReq.Header.Set("Referer", req.Referer)
	}
	if req.Origin != "" {
		httpReq.Header.Set("Origin", req.Origin)
	}
	if req.Cookie != "" {
		httpReq.Header.Set("Cookie", req.Cookie)
	}
	if req.IfRange != "" {
		httpReq.Header.Set("If-Range", req.IfRange)
	}

	for k, v := range req.ExtraHeaders {
		if strings.TrimSpace(k) == "" {
			continue
		}
		if strings.EqualFold(k, "Host") ||
			strings.EqualFold(k, "Content-Length") ||
			strings.EqualFold(k, "Range") ||
			strings.EqualFold(k, "If-Range") {
			continue
		}
		httpReq.Header.Set(k, v)
	}

	resp, err := t.chunkClient.Do(httpReq)
	if headerTimer != nil {
		headerTimer.Stop()
	}
	if err != nil {
		if cancelHeader != nil {
			cancelHeader()
		}
		return nil, fmt.Errorf("tlstransport: open chunk: %w", err)
	}

	body := resp.Body
	if cancelHeader != nil {
		body = &cancelOnCloseReadCloser{ReadCloser: resp.Body, cancel: cancelHeader}
	}

	crStart, crEnd, crTotal := parseContentRange(resp.Header.Get("Content-Range"))
	return &ChunkResponse{
		Body:              body,
		StatusCode:        resp.StatusCode,
		ContentLength:     resp.ContentLength,
		ContentRangeStart: crStart,
		ContentRangeEnd:   crEnd,
		ContentRangeTotal: crTotal,
		ETag:              resp.Header.Get("ETag"),
		LastModified:      resp.Header.Get("Last-Modified"),
		Headers:           resp.Header.Clone(),
	}, nil
}

type cancelOnCloseReadCloser struct {
	io.ReadCloser
	cancel context.CancelFunc
}

func (c *cancelOnCloseReadCloser) Close() error {
	err := c.ReadCloser.Close()
	if c.cancel != nil {
		c.cancel()
	}
	return err
}

// buildTLSConfig 构造启用 X25519MLKEM768 后量子混合密钥交换且严格校验证书的 TLS 配置。
func buildTLSConfig(rootCAs *x509.CertPool) *tls.Config {
	return &tls.Config{
		MinVersion: tls.VersionTLS12,
		MaxVersion: tls.VersionTLS13,
		// 严禁跳过证书校验
		InsecureSkipVerify: false,
		RootCAs:            rootCAs,
		// 将后量子混合曲线 X25519MLKEM768 置首，确保 ClientHello 的 supported_groups/key_share 达标
		CurvePreferences: []tls.CurveID{
			tls.X25519MLKEM768,
			tls.X25519,
			tls.CurveP256,
			tls.CurveP384,
		},
		// Chrome 风格 TLS 1.2 密码套件（TLS 1.3 套件由 Go 自动协商）
		CipherSuites: []uint16{
			tls.TLS_ECDHE_ECDSA_WITH_AES_128_GCM_SHA256,
			tls.TLS_ECDHE_RSA_WITH_AES_128_GCM_SHA256,
			tls.TLS_ECDHE_ECDSA_WITH_AES_256_GCM_SHA384,
			tls.TLS_ECDHE_RSA_WITH_AES_256_GCM_SHA384,
			tls.TLS_ECDHE_ECDSA_WITH_CHACHA20_POLY1305_SHA256,
			tls.TLS_ECDHE_RSA_WITH_CHACHA20_POLY1305_SHA256,
		},
	}
}

func extractSetCookies(values []string) []NameValue {
	if len(values) == 0 {
		return nil
	}
	out := make([]NameValue, 0, len(values))
	for _, raw := range values {
		first, _, _ := strings.Cut(raw, ";")
		first = strings.TrimSpace(first)
		k, v, ok := strings.Cut(first, "=")
		if !ok {
			continue
		}
		k = strings.TrimSpace(k)
		v = strings.TrimSpace(v)
		if k == "" {
			continue
		}
		out = append(out, NameValue{Name: k, Value: v})
	}
	return out
}

// parseContentRange 解析 "bytes 0-1023/4096" 或 "bytes 0-1023/*"。缺失字段返回 -1。
func parseContentRange(header string) (start, end, total int64) {
	start, end, total = -1, -1, -1
	h := strings.TrimSpace(header)
	if h == "" {
		return
	}
	// 去掉 "bytes " 前缀
	if sp := strings.IndexByte(h, ' '); sp >= 0 {
		h = strings.TrimSpace(h[sp+1:])
	}
	rangePart, totalPart, hasSlash := strings.Cut(h, "/")
	if hasSlash {
		totalPart = strings.TrimSpace(totalPart)
		if totalPart != "*" {
			if v, err := strconv.ParseInt(totalPart, 10, 64); err == nil {
				total = v
			}
		}
	}
	startStr, endStr, hasDash := strings.Cut(strings.TrimSpace(rangePart), "-")
	if hasDash {
		if v, err := strconv.ParseInt(strings.TrimSpace(startStr), 10, 64); err == nil {
			start = v
		}
		if v, err := strconv.ParseInt(strings.TrimSpace(endStr), 10, 64); err == nil {
			end = v
		}
	}
	return
}
