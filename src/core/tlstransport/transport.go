// GeZi-Web —— 多网盘高并发下载器
// Copyright (C) 2026  GeZi contributors
// SPDX-License-Identifier: AGPL-3.0-or-later

// Package tlstransport 提供支持后量子混合密钥交换（X25519MLKEM768）的 HTTPS 传输通道，
// 用于通过 pan.quark.cn / pc-api.uc.cn 等按 TLS ClientHello supported_groups 过滤的前置 ALB，
// 同时支持高并发 Range 流式取流与重定向全链 Set-Cookie 捕获。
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
	"net/url"
	"sort"
	"strconv"
	"strings"
	"time"
)

const (
	// MaxResponseBytes 单次 JSON/文本 API 响应体上限（16 MB），对齐原版 OpenSslTls.cs。
	MaxResponseBytes = 16 * 1024 * 1024

	defaultDialTimeout = 15 * time.Second
	defaultTimeout     = 30 * time.Second
	maxRedirects       = 10
)

// Config 控制 TlsTransport 的连接、超时与测试注入行为。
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
	// DialContext 可选自定义拨号器（为 nil 时使用标准 net.Dialer；测试可注入内存 net.Pipe）。
	DialContext func(ctx context.Context, network, addr string) (net.Conn, error)
}

// Request 描述一次单次 HTTPS API 请求。
type Request struct {
	Method  string
	URL     string
	Headers map[string]string
	Body    []byte
	Timeout time.Duration
	// DisableRedirect 为 true 时不自动跟随 301/302/307/308，原样返回该跳响应与 Set-Cookie。
	DisableRedirect bool
}

// NameValue 表示一条 Set-Cookie 名值对（不含属性）。
type NameValue struct {
	Name  string
	Value string
}

// Response 描述单次 HTTPS API 请求的结果（包含重定向链上所有中间跳收集的 Set-Cookie）。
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
	End          int64 // End >= Start && End >= 0 -> bytes=Start-End；End < 0 && Start > 0 -> bytes=Start-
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

	dialFn := cfg.DialContext
	if dialFn == nil {
		dialer := &net.Dialer{
			Timeout:   cfg.DialTimeout,
			KeepAlive: 30 * time.Second,
		}
		dialFn = dialer.DialContext
	}

	tr := &http.Transport{
		DialContext:           dialFn,
		TLSClientConfig:       tlsCfg,
		TLSHandshakeTimeout:   cfg.DialTimeout,
		ResponseHeaderTimeout: cfg.Timeout,
		IdleConnTimeout:       90 * time.Second,
		ExpectContinueTimeout: 0,
		MaxIdleConns:          cfg.MaxIdleConns,
		MaxIdleConnsPerHost:   cfg.MaxIdleConnsPerHost,
		MaxConnsPerHost:       cfg.MaxConnsPerHost,
		ForceAttemptHTTP2:     false,
		TLSNextProto:          make(map[string]func(string, *tls.Conn) http.RoundTripper),
		DisableCompression:    true,
	}
	if cfg.UseSystemProxy {
		tr.Proxy = http.ProxyFromEnvironment
	} else {
		tr.Proxy = nil
	}

	// 流式分片下载：不设整体 Client.Timeout（由 ctx 与首字节超时控制），
	// CDN 302 跳转时明确保留 Range / If-Range / UA / Referer / Origin，且同主域保留 Cookie。
	chunkClient := &http.Client{
		Transport: tr,
		Timeout:   0,
		Jar:       nil,
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if len(via) >= maxRedirects {
				return fmt.Errorf("tlstransport: stopped after %d redirects", maxRedirects)
			}
			prev := via[len(via)-1]
			preserveHeadersOnRedirect(prev, req, true)
			if sameSiteHost(prev.URL, req.URL) {
				if c := prev.Header.Get("Cookie"); c != "" && req.Header.Get("Cookie") == "" {
					req.Header.Set("Cookie", c)
				}
			}
			return nil
		},
	}

	return &Transport{
		cfg:           cfg,
		httpTransport: tr,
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

// Do 执行单次 HTTPS API 请求，读取完整响应体（上限 16MB）并汇总全重定向链的 Set-Cookie。
func (t *Transport) Do(ctx context.Context, req Request) (*Response, error) {
	if strings.TrimSpace(req.URL) == "" {
		return nil, errors.New("tlstransport: empty request URL")
	}
	method := strings.TrimSpace(req.Method)
	if method == "" {
		method = http.MethodGet
	}

	timeout := t.cfg.Timeout
	if req.Timeout > 0 {
		timeout = req.Timeout
	}
	if timeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, timeout)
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

	// 每次调用使用轻量 http.Client 复用底层 httpTransport 连接池，
	// 以便在重定向链上无竞态地逐跳收集 Set-Cookie 与透传同主域凭证。
	var hopCookies []NameValue
	client := &http.Client{
		Transport: t.httpTransport,
		Timeout:   0, // 由上方的 ctx 超时统一控制
		Jar:       nil,
	}
	if req.DisableRedirect {
		client.CheckRedirect = func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		}
	} else {
		client.CheckRedirect = func(nextReq *http.Request, via []*http.Request) error {
			if len(via) >= maxRedirects {
				return fmt.Errorf("tlstransport: stopped after %d redirects", maxRedirects)
			}
			prev := via[len(via)-1]
			if nextReq.Response != nil {
				hopCookies = append(hopCookies, extractSetCookies(nextReq.Response.Header.Values("Set-Cookie"))...)
			}
			preserveHeadersOnRedirect(prev, nextReq, false)
			if sameSiteHost(prev.URL, nextReq.URL) {
				merged := mergeCookieHeader(prev.Header.Get("Cookie"), hopCookies)
				if merged != "" {
					nextReq.Header.Set("Cookie", merged)
				}
			}
			return nil
		}
	}

	resp, err := client.Do(httpReq)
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

	allCookies := append(hopCookies, extractSetCookies(resp.Header.Values("Set-Cookie"))...)
	return &Response{
		StatusCode: resp.StatusCode,
		Headers:    resp.Header.Clone(),
		Body:       rawBody,
		Cookies:    dedupCookies(allCookies),
		Truncated:  truncated,
	}, nil
}

// OpenChunk 建立流式 Range 下载连接。返回的 ChunkResponse.Body 必须由调用方 Close。
// 若 req.Timeout > 0，仅约束建连与等待响应头阶段，拿到响应头后自动解除，并在 Close 时释放子 context。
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

func preserveHeadersOnRedirect(prev, next *http.Request, includeRange bool) {
	keys := []string{"User-Agent", "Referer", "Origin", "Accept-Language"}
	if includeRange {
		keys = append(keys, "Range", "If-Range")
	}
	for _, k := range keys {
		if v := prev.Header.Get(k); v != "" && next.Header.Get(k) == "" {
			next.Header.Set(k, v)
		}
	}
}

// sameSiteHost 判断两个 URL 是否同主机或属于同一网盘主域（如 *.quark.cn / *.uc.cn）。
func sameSiteHost(a, b *url.URL) bool {
	if a == nil || b == nil {
		return false
	}
	ha := strings.ToLower(a.Hostname())
	hb := strings.ToLower(b.Hostname())
	if ha == "" || hb == "" {
		return false
	}
	if ha == hb {
		return true
	}
	return rootDomain(ha) != "" && rootDomain(ha) == rootDomain(hb)
}

func rootDomain(host string) string {
	// IP 地址不做主域归并
	if net.ParseIP(host) != nil {
		return ""
	}
	parts := strings.Split(host, ".")
	if len(parts) < 2 {
		return ""
	}
	// 处理常见双后缀（如 .com.cn）及常规二级域（.quark.cn / .uc.cn / .alipan.com / .xunlei.com）
	if len(parts) >= 3 && parts[len(parts)-1] == "cn" &&
		(parts[len(parts)-2] == "com" || parts[len(parts)-2] == "net" || parts[len(parts)-2] == "org") {
		return strings.Join(parts[len(parts)-3:], ".")
	}
	return strings.Join(parts[len(parts)-2:], ".")
}

func mergeCookieHeader(existing string, added []NameValue) string {
	kv := make(map[string]string)
	lowerIdx := make(map[string]string)
	set := func(k, v string) {
		k = strings.TrimSpace(k)
		v = strings.TrimSpace(v)
		if k == "" || v == "" {
			return
		}
		lk := strings.ToLower(k)
		if old, ok := lowerIdx[lk]; ok && old != k {
			delete(kv, old)
		}
		kv[k] = v
		lowerIdx[lk] = k
	}

	for _, seg := range strings.Split(existing, ";") {
		k, v, ok := strings.Cut(strings.TrimSpace(seg), "=")
		if ok {
			set(k, v)
		}
	}
	for _, c := range added {
		set(c.Name, c.Value)
	}
	if len(kv) == 0 {
		return ""
	}
	keys := make([]string, 0, len(kv))
	for k := range kv {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	var b strings.Builder
	for i, k := range keys {
		if i > 0 {
			b.WriteString("; ")
		}
		b.WriteString(k)
		b.WriteByte('=')
		b.WriteString(kv[k])
	}
	return b.String()
}

func dedupCookies(in []NameValue) []NameValue {
	if len(in) == 0 {
		return nil
	}
	order := make([]string, 0, len(in))
	vals := make(map[string]NameValue, len(in))
	for _, c := range in {
		if c.Name == "" {
			continue
		}
		lk := strings.ToLower(c.Name)
		if _, exists := vals[lk]; !exists {
			order = append(order, lk)
		}
		vals[lk] = c
	}
	out := make([]NameValue, 0, len(order))
	for _, lk := range order {
		out = append(out, vals[lk])
	}
	return out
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
