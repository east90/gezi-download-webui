// GeZi-Web —— 多网盘高并发下载器
// Copyright (C) 2026  GeZi contributors
// SPDX-License-Identifier: AGPL-3.0-or-later

package qr

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"time"

	"gezi/core/tlstransport"
	"gezi/provider"
)

const (
	defaultPanBaseURL   = "https://pan.quark.cn"
	defaultDrivePCBase  = "https://drive-pc.quark.cn"
	defaultDriveWebBase = "https://drive.quark.cn"
	defaultDriveUA      = "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 Chrome/124.0 Safari/537.36"
)

// BridgeConfig 配置 AccountBridge 的传输层与端点（零值自动使用夸克官方地址）。
type BridgeConfig struct {
	Transport  *tlstransport.Transport
	PanBaseURL string   // 默认 https://pan.quark.cn
	EnrichURLs []string // 默认 3 条官方补全 URL
	Timeout    time.Duration
}

// AccountBridge 负责与 pan.quark.cn 交互：用扫码 service_ticket 换取登录 Cookie 与获取账号昵称/头像
// （对照 PanAccountBridge.cs，直接使用 Go 1.27 PQ-TLS 传输层，零外部依赖）。
type AccountBridge struct {
	transport  *tlstransport.Transport
	panBaseURL string
	enrichURLs []string
	timeout    time.Duration
}

// ExchangeOutcome 表示一次 service_ticket 换 Cookie 的完整结果。
type ExchangeOutcome struct {
	OK       bool   `json:"ok"`
	Cookie   string `json:"cookie,omitempty"`
	Nickname string `json:"nickname,omitempty"`
	Avatar   string `json:"avatar,omitempty"`
	UID      string `json:"uid,omitempty"`
	Error    string `json:"error,omitempty"`
	Detail   string `json:"detail,omitempty"`
}

// AccountInfo 表示从 pan.quark.cn/account/info 获取的账号信息。
type AccountInfo struct {
	OK       bool   `json:"ok"`
	Nickname string `json:"nickname,omitempty"`
	Avatar   string `json:"avatar,omitempty"`
	UID      string `json:"uid,omitempty"`
	Error    string `json:"error,omitempty"`
}

// NewAccountBridge 创建夸克账号桥接器。
func NewAccountBridge(cfg BridgeConfig) *AccountBridge {
	tr := cfg.Transport
	if tr == nil {
		tr = tlstransport.New(tlstransport.Config{})
	}
	panBase := strings.TrimRight(cfg.PanBaseURL, "/")
	if panBase == "" {
		panBase = defaultPanBaseURL
	}
	enrich := cfg.EnrichURLs
	if len(enrich) == 0 {
		enrich = []string{
			panBase + "/list",
			defaultDrivePCBase + "/1/clouddrive/file/sort?pr=ucpro&fr=pc&uc_param_str=&pdir_fid=0&_page=1&_size=50&_fetch_total=1&_sort=file_type:asc,updated_at:desc",
			defaultDriveWebBase + "/1/clouddrive/member?pr=ucpro&fr=pc&uc_param_str=&fetch_subscribe=true",
		}
	}
	timeout := cfg.Timeout
	if timeout <= 0 {
		timeout = 20 * time.Second
	}
	return &AccountBridge{
		transport:  tr,
		panBaseURL: panBase,
		enrichURLs: enrich,
		timeout:    timeout,
	}
}

// FetchAccountInfo 请求 pan.quark.cn/account/info 获取昵称、头像与账号 UID。
func (b *AccountBridge) FetchAccountInfo(ctx context.Context, cookieStr string) AccountInfo {
	if strings.TrimSpace(cookieStr) == "" {
		return AccountInfo{OK: false, Error: "cookie 为空"}
	}
	hdrs := b.baseHeaders()
	hdrs["Cookie"] = strings.TrimSpace(cookieStr)

	resp, err := b.transport.Do(ctx, tlstransport.Request{
		Method:  http.MethodGet,
		URL:     b.panBaseURL + "/account/info?fr=pc&platform=pc",
		Headers: hdrs,
		Timeout: b.timeout,
	})
	if err != nil {
		return AccountInfo{OK: false, Error: err.Error()}
	}
	if resp.StatusCode != http.StatusOK {
		return AccountInfo{OK: false, Error: fmt.Sprintf("HTTP %d", resp.StatusCode)}
	}
	nick, avatar, uid, failed, errMsg := parseAccountInfoBody(resp.Body)
	if failed {
		return AccountInfo{OK: false, Error: errMsg}
	}
	return AccountInfo{
		OK:       true,
		Nickname: nick,
		Avatar:   avatar,
		UID:      uid,
	}
}

// Exchange 用扫码拿到的 service_ticket 换取完整登录态（__pus / __puus）并获取昵称与头像：
//  1. GET pan.quark.cn/account/info?st=<ticket>&lw=scan（自动收集 302 中间跳与最终跳 Set-Cookie）；
//  2. 依次访问 3 条 EnrichURLs 补全 __puus 等业务 Cookie；
//  3. 汇总检查 __pus 或 __puus 是否就绪。
func (b *AccountBridge) Exchange(ctx context.Context, ticket string) ExchangeOutcome {
	ticket = strings.TrimSpace(ticket)
	if ticket == "" {
		return ExchangeOutcome{OK: false, Error: "service_ticket 为空"}
	}

	var problems []string
	jar := make(map[string]string)
	var nickname, avatar, uid string

	// 1) 主入口：激活登录态
	hdrs := b.baseHeaders()
	hdrs["Origin"] = defaultPanBaseURL
	hdrs["Accept"] = "text/html,application/xhtml+xml,*/*;q=0.8"
	accountURL := b.panBaseURL + "/account/info?st=" + url.QueryEscape(ticket) + "&lw=scan"

	resp, err := b.getAndCollect(ctx, accountURL, hdrs, jar)
	if err != nil {
		problems = append(problems, "account/info 连接失败: "+err.Error())
	} else if resp.StatusCode != http.StatusOK {
		problems = append(problems, fmt.Sprintf("account/info HTTP %d", resp.StatusCode))
	} else {
		n, av, id, failed, errMsg := parseAccountInfoBody(resp.Body)
		if failed {
			problems = append(problems, errMsg)
		} else {
			nickname, avatar, uid = n, av, id
		}
	}

	// 2) 补全 Cookie：按顺序访问 3 条 EnrichURLs，逐跳攒齐 __puus 等
	for _, u := range b.enrichURLs {
		eh := b.baseHeaders()
		eh["User-Agent"] = defaultDriveUA
		eh["Origin"] = defaultPanBaseURL
		if _, err := b.getAndCollect(ctx, u, eh, jar); err != nil {
			host := u
			if parsed, perr := url.Parse(u); perr == nil && parsed.Host != "" {
				host = parsed.Host
			}
			problems = append(problems, host+" 失败: "+err.Error())
		}
	}

	cookieStr := formatJar(jar)
	if hasCookieKey(jar, "__pus") || hasCookieKey(jar, "__puus") {
		return ExchangeOutcome{
			OK:       true,
			Cookie:   cookieStr,
			Nickname: nickname,
			Avatar:   avatar,
			UID:      uid,
		}
	}

	names := make([]string, 0, len(jar))
	for k := range jar {
		names = append(names, k)
	}
	sort.Strings(names)
	detail := fmt.Sprintf("拿到 %d 个 Cookie：%s", len(names), strings.Join(names, ","))
	if len(problems) > 0 {
		detail = strings.Join(problems, " | ") + " | " + detail
	}
	return ExchangeOutcome{
		OK:     false,
		Cookie: cookieStr,
		Error:  "未取回关键登录态(__pus/__puus)",
		Detail: detail,
	}
}

func (b *AccountBridge) getAndCollect(
	ctx context.Context,
	targetURL string,
	headers map[string]string,
	jar map[string]string,
) (*tlstransport.Response, error) {
	if len(jar) > 0 {
		headers["Cookie"] = formatJar(jar)
	}
	resp, err := b.transport.Do(ctx, tlstransport.Request{
		Method:  http.MethodGet,
		URL:     targetURL,
		Headers: headers,
		Timeout: b.timeout,
	})
	if err != nil {
		return nil, err
	}
	for _, c := range resp.Cookies {
		if strings.TrimSpace(c.Name) == "" || strings.TrimSpace(c.Value) == "" {
			continue
		}
		setJarCI(jar, c.Name, c.Value)
	}
	return resp, nil
}

func (b *AccountBridge) baseHeaders() map[string]string {
	prof := provider.ProfileFor(provider.PanQuark)
	return map[string]string{
		"User-Agent":      prof.DownloadUserAgent,
		"Referer":         prof.Referer,
		"Accept":          "application/json, text/plain, */*",
		"Accept-Language": "zh-CN,zh;q=0.9",
	}
}

func setJarCI(jar map[string]string, k, v string) {
	for existing := range jar {
		if strings.EqualFold(existing, k) {
			if existing != k {
				delete(jar, existing)
			}
			break
		}
	}
	jar[k] = v
}

func hasCookieKey(jar map[string]string, want string) bool {
	for k, v := range jar {
		if strings.EqualFold(k, want) && strings.TrimSpace(v) != "" {
			return true
		}
	}
	return false
}

func formatJar(jar map[string]string) string {
	if len(jar) == 0 {
		return ""
	}
	keys := make([]string, 0, len(jar))
	for k := range jar {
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
		b.WriteString(jar[k])
	}
	return b.String()
}

func parseAccountInfoBody(body []byte) (nick, avatar, uid string, failed bool, errMsg string) {
	var root map[string]any
	if err := json.Unmarshal(body, &root); err != nil {
		return "", "", "", false, ""
	}
	if okVal, exists := root["success"]; exists {
		if b, ok := okVal.(bool); ok && !b {
			msg := anyStr(root["msg"])
			if msg == "" {
				msg = anyStr(root["message"])
			}
			if msg == "" {
				msg = anyStr(root["code"])
			}
			if msg == "" {
				msg = "?"
			}
			return "", "", "", true, "account/info 返回失败: " + msg
		}
	}

	data, _ := root["data"].(map[string]any)
	if len(data) == 0 {
		// 空 data 对象表示未登录态，不报错也不提供昵称
		return "", "", "", false, ""
	}

	nick = strings.TrimSpace(anyStr(data["nickname"]))
	for _, k := range []string{"id", "account_id", "uid", "user_id"} {
		if v := anyStr(data[k]); v != "" {
			uid = v
			break
		}
	}
	for _, k := range []string{"avatarUri", "avatar_uri", "avatar", "avatar_url", "avatarUrl", "headimg", "portrait", "icon"} {
		v := strings.TrimSpace(anyStr(data[k]))
		if strings.HasPrefix(strings.ToLower(v), "http://") || strings.HasPrefix(strings.ToLower(v), "https://") {
			avatar = v
			break
		}
	}
	return nick, avatar, uid, false, ""
}

func anyStr(v any) string {
	switch x := v.(type) {
	case string:
		return x
	case float64:
		if x == float64(int64(x)) {
			return strconv.FormatInt(int64(x), 10)
		}
		return strconv.FormatFloat(x, 'f', -1, 64)
	case json.Number:
		return x.String()
	default:
		return ""
	}
}
