// GeZi-Web —— 多网盘高并发下载器
// Copyright (C) 2026  GeZi contributors
// SPDX-License-Identifier: AGPL-3.0-or-later

// Package uc 实现 UC 网盘全功能客户端与 Provider 适配器（对照 UcConstants.cs 与 UcDriveClient.cs）。
//
// 核心防坑铁律：
//   - 双域名：业务接口在 pc-api.uc.cn（带 pr=UCBrowser、sys=win32、ve=1.8.8、Sec-Ch-Ua 及可选 x-csrf-token）；
//     账号信息接口在 drive.uc.cn/account/info，且必须使用普通 Chrome WebUA 并剔除 UC 客户端 Sec-Ch-Ua。
//   - 登录校验以本地 Cookie 同时包含非空 __pus 与 __puus 为主判据；account/info 仅作尽力补充昵称与头像，
//     遇空 data:{} 或网络异常一律回退 "UC网盘用户"，绝不误杀有效 Cookie。
//   - 分享列表必须走 POST /1/clouddrive/share/sharepage/v2/detail（GET 会返回 405）。
//   - 免转存取链无夸克 10MB 限制，支持三入口择优直下，同时完整保留转存 /GeZi 兜底与终态清理。
package uc

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"sync"
	"time"

	"gezi/core/cookie"
	"gezi/core/tlstransport"
	"gezi/provider"
	"gezi/provider/quark"
)

const (
	APIBase             = quark.UCAPIBase
	WebBase             = "https://drive.uc.cn"
	Referer             = "https://drive.uc.cn/"
	Origin              = "https://drive.uc.cn"
	Pr                  = "UCBrowser"
	AccountInfoURL      = quark.UCAccountURL
	ConfigURL           = quark.UCConfigURL
	CookiePus           = quark.CookieKeyPus
	CookiePuus          = quark.CookieKeyPuus
	CsrfCookieName      = "ctoken"
	CsrfTokenHeader     = "x-csrf-token"
	DefaultNick         = "UC网盘用户"
	PuusRefreshInterval = 90 * time.Minute
	WebUA               = "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/131.0.0.0 Safari/537.36"
)

// ClientOptions 配置 UC 网盘客户端的端点、节流、重试与回调（零值均采用官方默认）。
type ClientOptions struct {
	Cookie          string
	Transport       *tlstransport.Transport
	APIBase         string
	AccountURL      string
	ConfigURL       string
	DefaultSaveDir  string
	MinInterval     time.Duration
	MaxAttempts     int
	BackoffBase     time.Duration
	AuthRetryDelay  time.Duration
	TaskPollBackoff []time.Duration
	PuusRefreshInt  time.Duration
	OnCookieChanged func(newCookie string)
	OnLoginExpired  func()
}

// Client 为 UC 网盘全功能客户端，复用同源 ucpro 会话与传输引擎并严格执行 UC 专有协议语义。
type Client struct {
	inner *quark.Client

	metaMu     sync.RWMutex
	account    string
	accountSig string
	avatarURL  string
	lastErr    string
}

// NewClient 创建 UC 网盘客户端。
func NewClient(opts ClientOptions) *Client {
	qOpts := quark.ClientOptions{
		Kind:            provider.PanUC,
		Cookie:          opts.Cookie,
		Transport:       opts.Transport,
		APIBase:         opts.APIBase,
		AccountURL:      opts.AccountURL,
		ConfigURL:       opts.ConfigURL,
		DefaultSaveDir:  opts.DefaultSaveDir,
		MinInterval:     opts.MinInterval,
		MaxAttempts:     opts.MaxAttempts,
		BackoffBase:     opts.BackoffBase,
		AuthRetryDelay:  opts.AuthRetryDelay,
		TaskPollBackoff: opts.TaskPollBackoff,
		PuusRefreshInt:  opts.PuusRefreshInt,
		OnCookieChanged: opts.OnCookieChanged,
		OnLoginExpired:  opts.OnLoginExpired,
	}
	return &Client{
		inner: quark.NewClient(qOpts),
	}
}

// LooksLikeCompleteCookie 检查 UC Cookie 是否同时包含非空的 __pus 与 __puus。
// 挡掉登录中间态（如 "__puus=;" 空值）而不误伤有效 Cookie。
func LooksLikeCompleteCookie(rawCookie string) bool {
	if strings.TrimSpace(rawCookie) == "" {
		return false
	}
	pus, hasPus := cookie.Get(rawCookie, CookiePus)
	puus, hasPuus := cookie.Get(rawCookie, CookiePuus)
	return hasPus && strings.TrimSpace(pus) != "" && hasPuus && strings.TrimSpace(puus) != ""
}

// Inner 返回底层同源 ucpro 客户端。
func (c *Client) Inner() *quark.Client { return c.inner }

func (c *Client) Kind() provider.PanKind              { return provider.PanUC }
func (c *Client) DisplayName() string                 { return provider.PanUC.DisplayName() }
func (c *Client) Capabilities() provider.Capabilities { return provider.CapabilitiesOf(provider.PanUC) }
func (c *Client) IsLoggedIn() bool                    { return LooksLikeCompleteCookie(c.CookieString()) }
func (c *Client) CookieString() string                { return c.inner.CookieString() }

func (c *Client) AccountName() string {
	c.metaMu.RLock()
	nick := c.account
	c.metaMu.RUnlock()
	if nick != "" {
		return nick
	}
	return c.inner.AccountName()
}

func (c *Client) AccountSig() string {
	c.metaMu.RLock()
	sig := c.accountSig
	c.metaMu.RUnlock()
	if sig != "" {
		return sig
	}
	return c.inner.AccountSig()
}

func (c *Client) AvatarURL() string {
	c.metaMu.RLock()
	av := c.avatarURL
	c.metaMu.RUnlock()
	if av != "" {
		return av
	}
	return c.inner.AvatarURL()
}

func (c *Client) LastError() string {
	c.metaMu.RLock()
	e := c.lastErr
	c.metaMu.RUnlock()
	if e != "" {
		return e
	}
	return c.inner.LastError()
}

// Validate 校验当前会话 UC Cookie：
//  1. 以本地同时存在非空 __pus 与 __puus 为决定性判据；
//  2. 尽力使用 Chrome WebUA 访问 drive.uc.cn/account/info 补充昵称与头像；
//  3. account/info 异常或返回空 data:{} 时优雅回退 "UC网盘用户"，绝不误判已登录凭证为失效。
func (c *Client) Validate(ctx context.Context) (bool, string, error) {
	return c.ValidateCookie(ctx, c.CookieString())
}

// ValidateCookie 校验指定 UC Cookie 并尽力获取昵称与头像。
func (c *Client) ValidateCookie(ctx context.Context, rawCookie string) (bool, string, error) {
	parsed := cookie.Parse(rawCookie)
	if parsed == "" {
		err := errors.New("UC 网盘 Cookie 为空")
		c.setLastErr(err.Error())
		return false, "", err
	}
	if !LooksLikeCompleteCookie(parsed) {
		err := errors.New("UC 网盘 Cookie 不完整：需要同时包含非空的 __pus 与 __puus")
		c.setLastErr(err.Error())
		return false, "", err
	}

	nick, avatar, uid := c.tryFetchAccountInfo(ctx, parsed)
	if nick == "" {
		nick = DefaultNick
	}
	if uid == "" {
		if pus, ok := cookie.Get(parsed, CookiePus); ok && pus != "" {
			uid = pus
		} else {
			uid = nick
		}
	}

	c.metaMu.Lock()
	c.account = nick
	c.accountSig = uid
	if avatar != "" {
		c.avatarURL = avatar
	}
	c.lastErr = ""
	c.metaMu.Unlock()
	if avatar != "" {
		c.inner.SetAvatarURL(avatar)
	}
	return true, nick, nil
}

// tryFetchAccountInfo 使用普通 Chrome WebUA（不含 UC Sec-Ch-Ua）尽力查询 drive.uc.cn/account/info。
// 任何网络错误、非 2xx、HTML 响应或空 data:{} 均返回空串而不报错。
func (c *Client) tryFetchAccountInfo(ctx context.Context, rawCookie string) (nick, avatar, uid string) {
	acctURL := c.inner.AccountURL()
	sess := c.inner.Session()
	headers := sess.BuildHeaders(acctURL, true, rawCookie)
	// 双重保险：明确强制 WebUA 并移除 UC 客户端 Sec-Ch-Ua
	headers["User-Agent"] = WebUA
	delete(headers, "Sec-Ch-Ua")
	delete(headers, "x-csrf-token")

	resp, err := sess.Transport().Do(ctx, tlstransport.Request{
		Method:  http.MethodGet,
		URL:     acctURL,
		Headers: headers,
		Timeout: 15 * time.Second,
	})
	if err != nil || resp == nil || resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return "", "", ""
	}
	bodyStr := strings.TrimSpace(string(resp.Body))
	if bodyStr == "" || strings.HasPrefix(bodyStr, "<") {
		return "", "", ""
	}
	var parsed map[string]any
	if err := json.Unmarshal(resp.Body, &parsed); err != nil {
		return "", "", ""
	}
	data, _ := parsed["data"].(map[string]any)
	if len(data) == 0 {
		return "", "", ""
	}

	for _, k := range []string{"nickname", "nick_name", "name"} {
		if v, ok := data[k].(string); ok && strings.TrimSpace(v) != "" {
			nick = strings.TrimSpace(v)
			break
		}
	}
	for _, k := range []string{"avatarUri", "avatar_uri", "avatar", "avatar_url", "avatarUrl"} {
		if v, ok := data[k].(string); ok && strings.TrimSpace(v) != "" {
			avatar = strings.TrimSpace(v)
			break
		}
	}
	for _, k := range []string{"id", "account_id", "uid", "user_id"} {
		switch v := data[k].(type) {
		case string:
			if strings.TrimSpace(v) != "" {
				uid = strings.TrimSpace(v)
			}
		case float64:
			if v > 0 {
				uid = strings.TrimSuffix(jsonNumberStr(v), ".0")
			}
		}
		if uid != "" {
			break
		}
	}
	return nick, avatar, uid
}

func jsonNumberStr(f float64) string {
	b, _ := json.Marshal(int64(f))
	return string(b)
}

func (c *Client) setLastErr(msg string) {
	c.metaMu.Lock()
	c.lastErr = msg
	c.metaMu.Unlock()
}

// ---------------- 静默续期与保活 ----------------

// RefreshPuus 单飞摘除 __puus 并携带 __pus 请求 UC /config 换取新鲜 __puus。
func (c *Client) RefreshPuus(ctx context.Context) bool {
	return c.inner.RefreshPuus(ctx)
}

// KeepAlive 执行一次轻量保活并在超过 90 分钟时预防性续期 __puus。
func (c *Client) KeepAlive(ctx context.Context) bool {
	return c.inner.KeepAlive(ctx)
}

// StartKeepAlive 启动后台保活循环。
func (c *Client) StartKeepAlive(interval time.Duration) {
	c.inner.StartKeepAlive(interval)
}

// StopKeepAlive 停止后台保活循环。
func (c *Client) StopKeepAlive() {
	c.inner.StopKeepAlive()
}

// ---------------- 分享解析、探测、展开与取链 ----------------

// GetStoken 换取 UC 分享凭证 stoken。
func (c *Client) GetStoken(ctx context.Context, shareID, passcode string) (string, error) {
	return c.inner.GetStoken(ctx, shareID, passcode)
}

// ShareDetailPage 按页读取 UC 分享目录（底层走 POST /1/clouddrive/share/sharepage/v2/detail）。
func (c *Client) ShareDetailPage(ctx context.Context, shareID, stoken, parentFID string, page int) (*quark.DirPage, error) {
	return c.inner.ShareDetailPage(ctx, shareID, stoken, parentFID, page)
}

// ShareDetail 自动翻页读取 UC 分享目录全部条目。
func (c *Client) ShareDetail(ctx context.Context, shareID, stoken, parentFID string) ([]provider.FileEntry, error) {
	return c.inner.ShareDetail(ctx, shareID, stoken, parentFID)
}

// ListShare 实现 provider.Provider：换取 stoken 并自动翻页列出分享目录。
func (c *Client) ListShare(ctx context.Context, ref provider.ShareRef, parentFID string) ([]provider.FileEntry, error) {
	stoken, err := c.inner.GetStoken(ctx, ref.ShareID, ref.Passcode)
	if err != nil {
		return nil, err
	}
	if stoken == "" {
		return nil, &quark.APIError{Message: "分享链接无效或提取码错误（未取到分享凭证）"}
	}
	if parentFID == "" {
		parentFID = "0"
	}
	return c.inner.ShareDetail(ctx, ref.ShareID, stoken, parentFID)
}

// ExpandShareTree 递归展开 UC 分享中的文件与文件夹。
func (c *Client) ExpandShareTree(ctx context.Context, shareID, stoken string, entries []provider.FileEntry) ([]quark.ExpandedFile, error) {
	return c.inner.ExpandShareTree(ctx, shareID, stoken, entries)
}

// ProbeShare 三态探测 UC 分享链接有效性（只换 stoken，不列目录）。
func (c *Client) ProbeShare(ctx context.Context, ref provider.ShareRef) (provider.ShareProbeResult, error) {
	return c.inner.ProbeShare(ctx, ref), nil
}

// GetShareDownload 三入口择优免转存取 UC 分享直链（无 10MB 限制）。
func (c *Client) GetShareDownload(ctx context.Context, fids, tokens []string, shareID, stoken string) ([]provider.DownloadLink, error) {
	return c.inner.GetShareDownload(ctx, fids, tokens, shareID, stoken)
}

// GetShareDownloadLinks 实现 provider.Provider：免转存三入口择优取分享直链（支持大文件免转存直下）。
func (c *Client) GetShareDownloadLinks(ctx context.Context, ref provider.ShareRef, files []provider.FileEntry) ([]provider.DownloadLink, error) {
	if len(files) == 0 {
		return nil, nil
	}
	stoken, err := c.inner.GetStoken(ctx, ref.ShareID, ref.Passcode)
	if err != nil {
		return nil, err
	}
	if stoken == "" {
		return nil, &quark.APIError{Message: "分享链接无效或提取码错误（未取到分享凭证）"}
	}
	fids := make([]string, len(files))
	tokens := make([]string, len(files))
	for i, f := range files {
		fids[i] = f.FID
		tokens[i] = f.Token
	}
	return c.inner.GetShareDownload(ctx, fids, tokens, ref.ShareID, stoken)
}

// SaveAndGetLinks 兜底转存至 /GeZi 并取自有盘直链（返回 StoredID 供下载终态后由 CleanupStored 清理）。
func (c *Client) SaveAndGetLinks(ctx context.Context, ref provider.ShareRef, entries []provider.FileEntry) (*quark.SavedLinkResult, error) {
	return c.inner.SaveAndGetLinks(ctx, ref, entries)
}

// ---------------- 自有网盘浏览、容量、下载与清理 ----------------

func (c *Client) GetSpace(ctx context.Context) (provider.SpaceInfo, error) {
	return c.inner.GetCapacity(ctx)
}

func (c *Client) ListDirPage(ctx context.Context, parentID string, page int) (*quark.DirPage, error) {
	return c.inner.ListDirPage(ctx, parentID, page)
}

func (c *Client) ListOwnDir(ctx context.Context, parentID string) ([]provider.FileEntry, error) {
	if parentID == "" {
		parentID = "0"
	}
	return c.inner.ListDir(ctx, parentID, 40)
}

func (c *Client) ExpandOwnTree(ctx context.Context, entries []provider.FileEntry) ([]quark.ExpandedFile, error) {
	return c.inner.ExpandOwnTree(ctx, entries)
}

func (c *Client) GetOwnDownloadLinks(ctx context.Context, files []provider.FileEntry) ([]provider.DownloadLink, error) {
	if len(files) == 0 {
		return nil, nil
	}
	fids := make([]string, len(files))
	for i, f := range files {
		fids[i] = f.FID
	}
	return c.inner.GetDownload(ctx, fids)
}

// CleanupStored 清理转存兜底产生的临时文件并清空对应回收站记录（免转存场景 storedIDs 为空直接返回 nil）。
func (c *Client) CleanupStored(ctx context.Context, storedIDs []string) error {
	if len(storedIDs) == 0 {
		return nil
	}
	if err := c.inner.Delete(ctx, storedIDs); err != nil {
		return err
	}
	_ = c.inner.PurgeRecycle(ctx, storedIDs)
	return nil
}

// DeleteFiles 主动删除用户 UC 网盘中的文件并清理回收站。
func (c *Client) DeleteFiles(ctx context.Context, fileIDs []string) error {
	if len(fileIDs) == 0 {
		return nil
	}
	if err := c.inner.Delete(ctx, fileIDs); err != nil {
		return err
	}
	_ = c.inner.PurgeRecycle(ctx, fileIDs)
	return nil
}

func (c *Client) Close() error {
	return c.inner.Close()
}
