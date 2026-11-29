// GeZi-Web —— 多网盘高并发下载器
// Copyright (C) 2026  GeZi contributors
// SPDX-License-Identifier: AGPL-3.0-or-later

package quark

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"math/rand/v2"
	"net/http"
	"strings"
	"sync"
	"time"

	"gezi/core/cookie"
	"gezi/core/tlstransport"
	"gezi/provider"
)

const (
	defaultMinInterval = 260 * time.Millisecond
	defaultBurst       = 8
	ucWebUA            = "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/131.0.0.0 Safari/537.36"
)

// SessionConfig 配置夸克/UC 会话层的节流、重试与 Cookie 变更回调。
type SessionConfig struct {
	Kind            provider.PanKind
	Cookie          string
	Transport       *tlstransport.Transport
	MinInterval     time.Duration // 默认 260ms；传 <0 表示显式关闭节流（用于单测或一次性续期）
	Burst           int           // 默认 8
	MaxAttempts     int           // 默认 3
	BackoffBase     time.Duration // 默认 600ms
	OnCookieChanged func(newCookie string)
}

// Session 统一管理请求头指纹、令牌桶节流、瞬态退避重试与线程安全 Cookie 合并（对照 QuarkSession.cs）。
type Session struct {
	kind            provider.PanKind
	transport       *tlstransport.Transport
	maxAttempts     int
	backoffBase     time.Duration
	onCookieChanged func(string)

	cookieMu  sync.RWMutex
	cookieStr string

	throttleMu  sync.Mutex
	minInterval time.Duration
	burst       float64
	tokens      float64
	lastRefill  time.Time
}

// NewSession 创建新的夸克/UC 会话底座。
func NewSession(cfg SessionConfig) *Session {
	kind := cfg.Kind
	if kind != provider.PanUC {
		kind = provider.PanQuark
	}
	tr := cfg.Transport
	if tr == nil {
		tr = tlstransport.New(tlstransport.Config{})
	}
	minInt := cfg.MinInterval
	if minInt == 0 {
		minInt = defaultMinInterval
	} else if minInt < 0 {
		minInt = 0
	}
	burst := cfg.Burst
	if burst <= 0 {
		burst = defaultBurst
	}
	attempts := cfg.MaxAttempts
	if attempts <= 0 {
		attempts = 3
	}
	backoffBase := cfg.BackoffBase
	if backoffBase <= 0 {
		backoffBase = 600 * time.Millisecond
	}

	return &Session{
		kind:            kind,
		transport:       tr,
		maxAttempts:     attempts,
		backoffBase:     backoffBase,
		onCookieChanged: cfg.OnCookieChanged,
		cookieStr:       cookie.Parse(cfg.Cookie),
		minInterval:     minInt,
		burst:           float64(burst),
	}
}

// Kind 返回本会话服务的网盘类型（PanQuark / PanUC）。
func (s *Session) Kind() provider.PanKind {
	return s.kind
}

// Transport 返回底层 TLS 传输层。
func (s *Session) Transport() *tlstransport.Transport {
	return s.transport
}

// CookieString 返回当前实时汇总的 Cookie 串。
func (s *Session) CookieString() string {
	s.cookieMu.RLock()
	defer s.cookieMu.RUnlock()
	return s.cookieStr
}

// GetCookie 读取指定名称的 Cookie 值（大小写不敏感）。
func (s *Session) GetCookie(name string) (string, bool) {
	return cookie.Get(s.CookieString(), name)
}

// SetCookies 批量更新非空键值对 Cookie；如有实质变更则触发 OnCookieChanged 回调。
func (s *Session) SetCookies(updates map[string]string) bool {
	if len(updates) == 0 {
		return false
	}
	s.cookieMu.Lock()
	old := s.cookieStr
	updated := cookie.Merge(old, updates)
	changed := updated != old
	if changed {
		s.cookieStr = updated
	}
	cb := s.onCookieChanged
	s.cookieMu.Unlock()

	if changed && cb != nil {
		// 回调绝不能影响主流程
		func() {
			defer func() { _ = recover() }()
			cb(updated)
		}()
	}
	return changed
}

// BuildHeaders 按 Kind 与目标 URL 构造完整、自洽的客户端请求头字典。
func (s *Session) BuildHeaders(targetURL string, api bool, overrideCookie string) map[string]string {
	prof := provider.ProfileFor(s.kind)
	isUCWeb := s.kind == provider.PanUC && isUCWebAccountURL(targetURL)

	ua := prof.DownloadUserAgent
	if api {
		ua = prof.APIUserAgent
		if isUCWeb {
			ua = ucWebUA
		}
	}

	accept := "text/html,application/xhtml+xml,application/xml;q=0.9,image/avif,image/webp,*/*;q=0.8"
	if api {
		accept = "application/json, text/plain, */*"
	}

	h := map[string]string{
		"User-Agent": ua,
		"Accept":     accept,
		"Referer":    prof.Referer,
		"Origin":     prof.Origin,
		"DNT":        "1",
	}
	prof.ApplyHeaders(h)

	// UC 网页域账号接口用普通 Chrome UA，必须剔除 UC 客户端的 Sec-Ch-Ua
	if isUCWeb {
		delete(h, "Sec-Ch-Ua")
	}

	ck := overrideCookie
	if ck == "" {
		ck = s.CookieString()
	}
	if ck != "" {
		h["Cookie"] = ck
		// UC 业务接口：若 Cookie 含 ctoken（或 csrf），自动附带 x-csrf-token 头
		if s.kind == provider.PanUC && api && !isUCWeb {
			if csrf, ok := cookie.Get(ck, "ctoken"); ok && strings.TrimSpace(csrf) != "" {
				h["x-csrf-token"] = strings.TrimSpace(csrf)
			} else if csrf, ok := cookie.Get(ck, "csrf"); ok && strings.TrimSpace(csrf) != "" {
				h["x-csrf-token"] = strings.TrimSpace(csrf)
			}
		}
	}
	return h
}

func isUCWebAccountURL(rawURL string) bool {
	low := strings.ToLower(rawURL)
	return strings.Contains(low, "drive.uc.cn") || strings.Contains(low, "/account/info")
}

// Throttle 执行令牌桶节流（桶满立即放行，透支时按间隔叠加 [0.85, 1.15] 随机抖动排队）。
func (s *Session) Throttle(ctx context.Context) error {
	if s.minInterval <= 0 {
		return ctx.Err()
	}

	s.throttleMu.Lock()
	now := time.Now()
	if s.lastRefill.IsZero() {
		s.tokens = s.burst
		s.lastRefill = now
	} else {
		elapsed := now.Sub(s.lastRefill)
		if elapsed > 0 {
			add := float64(elapsed) / float64(s.minInterval)
			s.tokens = math.Min(s.burst, s.tokens+add)
			s.lastRefill = now
		}
	}

	s.tokens -= 1.0
	var wait time.Duration
	if s.tokens < 0 {
		jitter := 0.85 + 0.30*rand.Float64()
		wait = time.Duration(math.Ceil(-s.tokens * float64(s.minInterval) * jitter))
	}
	s.throttleMu.Unlock()

	if wait <= 0 {
		return ctx.Err()
	}
	timer := time.NewTimer(wait)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

// SendWithRetry 发送带节流、非空 Set-Cookie 合并及 408/429/5xx 指数退避重试的 API 请求。
func (s *Session) SendWithRetry(
	ctx context.Context,
	method string,
	targetURL string,
	body any,
	timeout time.Duration,
	overrideCookie string,
) (*tlstransport.Response, error) {
	var bodyBytes []byte
	if body != nil {
		var err error
		bodyBytes, err = json.Marshal(body)
		if err != nil {
			return nil, fmt.Errorf("quark: marshal request body: %w", err)
		}
	}

	var lastErr error
	for attempt := 0; attempt < s.maxAttempts; attempt++ {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if err := s.Throttle(ctx); err != nil {
			return nil, err
		}

		headers := s.BuildHeaders(targetURL, true, overrideCookie)
		if bodyBytes != nil {
			headers["Content-Type"] = "application/json;charset=UTF-8"
		}

		resp, err := s.transport.Do(ctx, tlstransport.Request{
			Method:  method,
			URL:     targetURL,
			Headers: headers,
			Body:    bodyBytes,
			Timeout: timeout,
		})
		if err != nil {
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			lastErr = err
			if attempt < s.maxAttempts-1 {
				if berr := s.backoffSleep(ctx, attempt); berr != nil {
					return nil, berr
				}
				continue
			}
			break
		}

		// 仅合并非空 Set-Cookie（避免服务端鉴权失败回空值清空现有会话）
		if overrideCookie == "" && len(resp.Cookies) > 0 {
			updates := make(map[string]string, len(resp.Cookies))
			for _, c := range resp.Cookies {
				if strings.TrimSpace(c.Name) != "" && strings.TrimSpace(c.Value) != "" {
					updates[c.Name] = c.Value
				}
			}
			s.SetCookies(updates)
		}

		if isRetryableStatus(resp.StatusCode) && attempt < s.maxAttempts-1 {
			lastErr = fmt.Errorf("HTTP %d", resp.StatusCode)
			if berr := s.backoffSleep(ctx, attempt); berr != nil {
				return nil, berr
			}
			continue
		}
		return resp, nil
	}

	return nil, fmt.Errorf("请求失败(已重试 %d 次): %w", s.maxAttempts, lastErr)
}

func isRetryableStatus(code int) bool {
	return code == http.StatusRequestTimeout ||
		code == http.StatusTooManyRequests ||
		(code >= 500 && code < 600)
}

func (s *Session) backoffSleep(ctx context.Context, attempt int) error {
	base := float64(s.backoffBase) * math.Pow(2.2, float64(attempt))
	jitter := 0.6 + 0.8*rand.Float64()
	d := time.Duration(base * jitter)
	if d > 15*time.Second {
		d = 15 * time.Second
	}
	if d <= 0 {
		return nil
	}
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}
