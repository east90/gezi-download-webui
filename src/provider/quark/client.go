// GeZi-Web —— 多网盘高并发下载器
// Copyright (C) 2026  GeZi contributors
// SPDX-License-Identifier: AGPL-3.0-or-later

package quark

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math/rand/v2"
	"net/http"
	"net/url"
	"path"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"gezi/core/cookie"
	"gezi/core/link"
	"gezi/core/pathutil"
	"gezi/core/tlstransport"
	"gezi/provider"
	"gezi/provider/qr"
)

const (
	dirPageSize           = 50
	keepAliveFailLimit    = 2
	maxSaveBatchSize      = 50
	defaultTaskTimeout    = 300 * time.Second
	defaultRequestTimeout = 30 * time.Second
)

// ClientOptions 配置 QuarkClient 的端点、节流、重试与回调（零值即全部采用夸克官方默认值）。
type ClientOptions struct {
	Kind            provider.PanKind
	Cookie          string
	Transport       *tlstransport.Transport
	Bridge          *qr.AccountBridge
	APIBase         string
	AccountURL      string
	ConfigURL       string
	DefaultSaveDir  string
	MinInterval     time.Duration   // 传 <0 关闭节流
	MaxAttempts     int             // 默认 3
	BackoffBase     time.Duration   // 默认 600ms
	AuthRetryDelay  time.Duration   // 默认 2~4s 随机退避；>0 时固定使用该值（便于测试）
	TaskPollBackoff []time.Duration // 默认 0/150/250/400/600/900/1500ms
	PuusRefreshInt  time.Duration   // 默认 90 分钟
	OnCookieChanged func(newCookie string)
	OnLoginExpired  func()
}

// DirPage 表示目录分页查询的一页结果。
type DirPage struct {
	Items   []provider.FileEntry `json:"items"`
	HasMore bool                 `json:"has_more"`
}

// ExpandedFile 表示递归展开目录后的单个待下载文件及其相对子目录路径。
type ExpandedFile struct {
	Entry   provider.FileEntry `json:"entry"`
	RelPath string             `json:"rel_path"` // POSIX 相对路径（含子目录），如 "剧集/EP01.mp4"
}

// SavedLinkResult 表示转存后取链的完整结果（包含供终态清理的顶层 StoredFIDs）。
type SavedLinkResult struct {
	Links         []provider.DownloadLink `json:"links"`
	TopStoredFIDs []string                `json:"top_stored_fids"`
}

// Client 为夸克（及同源 ucpro UC）全功能业务客户端（对照 QuarkClient.cs 全篇）。
type Client struct {
	kind           provider.PanKind
	pr             string
	apiBase        string
	accountURL     string
	configURL      string
	defaultSaveDir string
	session        *Session
	bridge         *qr.AccountBridge

	authRetryDelay  time.Duration
	taskPollBackoff []time.Duration
	puusRefreshInt  time.Duration
	onLoginExpired  func()

	metaMu     sync.RWMutex
	accountSig string
	account    string
	avatarURL  string
	lastErr    string

	// 单飞 __puus 续期闸门（并发 401 风暴时只发 1 次 /1/clouddrive/config）
	refreshMu       sync.Mutex
	refreshing      bool
	refreshDone     chan struct{}
	lastRefreshOK   bool
	lastRefreshAt   time.Time
	keepAliveMu     sync.Mutex
	keepAliveCancel context.CancelFunc
	keepAliveFails  int
}

// NewClient 创建夸克全功能客户端。
func NewClient(opts ClientOptions) *Client {
	kind := opts.Kind
	if kind != provider.PanUC {
		kind = provider.PanQuark
	}
	isUC := kind == provider.PanUC

	apiBase := strings.TrimRight(opts.APIBase, "/")
	if apiBase == "" {
		if isUC {
			apiBase = UCAPIBase
		} else {
			apiBase = QuarkAPIBase
		}
	}
	accountURL := strings.TrimRight(opts.AccountURL, "/")
	if accountURL == "" {
		if isUC {
			accountURL = UCAccountURL
		} else {
			accountURL = QuarkAccountURL
		}
	}
	configURL := opts.ConfigURL
	if configURL == "" {
		if isUC {
			configURL = UCConfigURL
		} else {
			configURL = QuarkConfigURL
		}
	}
	saveDir := opts.DefaultSaveDir
	if saveDir == "" {
		saveDir = DefaultSaveDir
	}
	pr := "ucpro"
	if isUC {
		pr = "UCBrowser"
	}

	tr := opts.Transport
	if tr == nil {
		tr = tlstransport.New(tlstransport.Config{})
	}
	sess := NewSession(SessionConfig{
		Kind:            kind,
		Cookie:          opts.Cookie,
		Transport:       tr,
		MinInterval:     opts.MinInterval,
		MaxAttempts:     opts.MaxAttempts,
		BackoffBase:     opts.BackoffBase,
		OnCookieChanged: opts.OnCookieChanged,
	})
	bridge := opts.Bridge
	if bridge == nil {
		bridge = qr.NewAccountBridge(qr.BridgeConfig{Transport: tr})
	}
	backoff := opts.TaskPollBackoff
	if len(backoff) == 0 {
		backoff = []time.Duration{
			0,
			150 * time.Millisecond,
			250 * time.Millisecond,
			400 * time.Millisecond,
			600 * time.Millisecond,
			900 * time.Millisecond,
			1500 * time.Millisecond,
		}
	}
	refreshInt := opts.PuusRefreshInt
	if refreshInt <= 0 {
		refreshInt = time.Duration(DefaultPuusRefreshIntervalMS) * time.Millisecond
	}

	return &Client{
		kind:            kind,
		pr:              pr,
		apiBase:         apiBase,
		accountURL:      accountURL,
		configURL:       configURL,
		defaultSaveDir:  saveDir,
		session:         sess,
		bridge:          bridge,
		authRetryDelay:  opts.AuthRetryDelay,
		taskPollBackoff: backoff,
		puusRefreshInt:  refreshInt,
		onLoginExpired:  opts.OnLoginExpired,
	}
}

// Session 返回底层会话层（供同源 ucpro 子客户端复用请求头与传输通道）。
func (c *Client) Session() *Session { return c.session }

// AccountURL 返回账号信息接口地址。
func (c *Client) AccountURL() string { return c.accountURL }

// Kind 返回网盘种类。
func (c *Client) Kind() provider.PanKind { return c.kind }

// CookieString 返回当前实时 Cookie 串。
func (c *Client) CookieString() string { return c.session.CookieString() }

// AccountSig 返回账号稳定标识（UID / account_id）。
func (c *Client) AccountSig() string {
	c.metaMu.RLock()
	defer c.metaMu.RUnlock()
	return c.accountSig
}

// AccountName 返回账号昵称。
func (c *Client) AccountName() string {
	c.metaMu.RLock()
	defer c.metaMu.RUnlock()
	return c.account
}

// AvatarURL 返回账号头像 URL。
func (c *Client) AvatarURL() string {
	c.metaMu.RLock()
	defer c.metaMu.RUnlock()
	return c.avatarURL
}

// LastError 返回最近一次校验失败原因。
func (c *Client) LastError() string {
	c.metaMu.RLock()
	defer c.metaMu.RUnlock()
	return c.lastErr
}

// SetAvatarURL 外部回填头像地址。
func (c *Client) SetAvatarURL(u string) {
	if strings.TrimSpace(u) == "" {
		return
	}
	c.metaMu.Lock()
	c.avatarURL = strings.TrimSpace(u)
	c.metaMu.Unlock()
}

// Close 停止保活心跳。
func (c *Client) Close() error {
	c.StopKeepAlive()
	return nil
}

// ---------------- 账号、校验与容量 ----------------

// FetchAccountInfo 查询 pan.quark.cn/account/info 获取昵称、头像与 UID。
func (c *Client) FetchAccountInfo(ctx context.Context) (nick, avatar, uid string, err error) {
	res, err := c.request(ctx, http.MethodGet, c.accountURL, map[string]string{
		"fr":       "pc",
		"platform": "pc",
	}, nil, defaultRequestTimeout)
	if err != nil {
		return "", "", "", err
	}
	data := asMap(res["data"])
	if len(data) == 0 {
		return "", "", "", &APIError{Message: "未登录或登录态为空", HTTPStatus: 401}
	}
	nick = strings.TrimSpace(asString(data["nickname"]))
	if nick == "" {
		nick = "已登录用户"
	}
	for _, k := range []string{"id", "account_id", "uid", "user_id"} {
		if v := asStringOrNumber(data[k]); v != "" {
			uid = v
			break
		}
	}
	if uid == "" {
		uid = nick
	}
	avatar = pickAvatarURL(data)

	c.metaMu.Lock()
	c.account = nick
	c.accountSig = uid
	if avatar != "" {
		c.avatarURL = avatar
	}
	c.lastErr = ""
	c.metaMu.Unlock()
	return nick, avatar, uid, nil
}

// Validate 校验登录态：先问 account/info -> 失败则静默 RefreshPuus 再问 -> 仍失败再以 ListDir(0, 1) 交叉验证。
func (c *Client) Validate(ctx context.Context) (bool, string, error) {
	if nick, _, _, err := c.FetchAccountInfo(ctx); err == nil {
		return true, nick, nil
	}
	if c.RefreshPuus(ctx) {
		if nick, _, _, err := c.FetchAccountInfo(ctx); err == nil {
			return true, nick, nil
		}
	}
	if _, err := c.ListDir(ctx, "0", 1); err == nil {
		c.metaMu.Lock()
		if c.account == "" {
			c.account = "已登录用户"
		}
		c.lastErr = ""
		nick := c.account
		c.metaMu.Unlock()
		return true, nick, nil
	} else {
		c.metaMu.Lock()
		c.lastErr = err.Error()
		c.metaMu.Unlock()
		return false, "", err
	}
}

// QuickValidate 轻量校验登录态是否仍有效（用于 401/412 续期后交叉核验，网络抖动保守视为有效）。
func (c *Client) QuickValidate(ctx context.Context) bool {
	var err error
	if c.kind != provider.PanUC {
		var res map[string]any
		res, err = c.requestCore(ctx, http.MethodGet, c.accountURL, map[string]string{
			"fr":       "pc",
			"platform": "pc",
		}, nil, 10*time.Second)
		if err == nil {
			if len(asMap(res["data"])) > 0 {
				return true
			}
			// pan.quark.cn/account/info 未登录时会返回 HTTP 200 + data:{}，继续用 file/sort 交叉核验
		} else {
			var apiErr *APIError
			if errors.As(err, &apiErr) && apiErr.IsAuthError() {
				return false
			}
		}
	}

	// 交叉核验网盘列表接口（UC account/info 可能对已登录账号返回空 data，直接走 file/sort 更可靠）
	res2, err2 := c.requestCore(ctx, http.MethodGet, c.apiBase+"/1/clouddrive/file/sort", map[string]string{
		"pr":       c.pr,
		"fr":       "pc",
		"pdir_fid": "0",
		"_page":    "1",
		"_size":    "1",
	}, nil, 10*time.Second)
	if err2 == nil {
		return checkResponse(res2, "校验登录态") == nil
	}
	var apiErr2 *APIError
	if errors.As(err2, &apiErr2) && apiErr2.IsAuthError() {
		return false
	}
	// 若夸克 account/info 明确返回空 data 且 file/sort 不可达，保守视为未登录；纯网络错误时保守视为有效
	if c.kind != provider.PanUC && err == nil {
		return false
	}
	return true
}

// GetCapacity 查询网盘总空间与已用空间（字节）。
func (c *Client) GetCapacity(ctx context.Context) (provider.SpaceInfo, error) {
	res, err := c.request(ctx, http.MethodGet, c.apiBase+"/1/clouddrive/member", map[string]string{
		"pr": c.pr,
		"fr": "pc",
	}, nil, defaultRequestTimeout)
	if err != nil {
		return provider.SpaceInfo{}, err
	}
	if err := checkResponse(res, "查询网盘容量"); err != nil {
		return provider.SpaceInfo{}, err
	}
	data := asMap(res["data"])
	total := pickPositiveInt64(data, "total_capacity", "secret_total_capacity", "total")
	used := pickPositiveInt64(data, "use_capacity", "secret_use_capacity", "used_capacity", "used")
	return provider.SpaceInfo{Total: total, Used: used}, nil
}

// ---------------- 单飞 __puus 续期与后台保活 ----------------

// RefreshPuus 摘除 __puus 只带 __pus 请求 /1/clouddrive/config 换取新 __puus。
// 采用 singleflight 互斥：高并发 401 风暴时同一时刻仅发 1 次请求，其余等待者直接复用结果。
func (c *Client) RefreshPuus(ctx context.Context) bool {
	c.refreshMu.Lock()
	if c.refreshing {
		ch := c.refreshDone
		c.refreshMu.Unlock()
		select {
		case <-ch:
			c.refreshMu.Lock()
			ok := c.lastRefreshOK
			c.refreshMu.Unlock()
			return ok
		case <-ctx.Done():
			return false
		}
	}
	c.refreshing = true
	done := make(chan struct{})
	c.refreshDone = done
	c.refreshMu.Unlock()

	ok := c.refreshPuusCore(ctx)

	c.refreshMu.Lock()
	c.lastRefreshOK = ok
	c.lastRefreshAt = time.Now().UTC()
	c.refreshing = false
	close(done)
	c.refreshMu.Unlock()
	return ok
}

func (c *Client) refreshPuusCore(ctx context.Context) bool {
	current := c.CookieString()
	if current == "" {
		return false
	}
	pus, hasPus := cookie.Get(current, CookieKeyPus)
	if !hasPus || pus == "" {
		return false
	}

	// 核心手法：先摘除 __puus 再请求 /config，服务端才会重新签发新鲜的 __puus
	stripped := cookie.RemoveKeys(current, CookieKeyPuus)
	if stripped == "" {
		return false
	}

	headers := c.session.BuildHeaders(c.configURL, true, stripped)
	resp, err := c.session.Transport().Do(ctx, tlstransport.Request{
		Method:  http.MethodGet,
		URL:     c.configURL,
		Headers: headers,
		Timeout: 20 * time.Second,
	})
	if err != nil {
		return false
	}

	var freshPuus, freshPus string
	for _, ck := range resp.Cookies {
		if strings.TrimSpace(ck.Name) == "" || strings.TrimSpace(ck.Value) == "" {
			continue
		}
		if strings.EqualFold(ck.Name, CookieKeyPuus) {
			freshPuus = ck.Value
		} else if strings.EqualFold(ck.Name, CookieKeyPus) {
			freshPus = ck.Value
		}
	}
	if freshPuus == "" {
		return false
	}

	updates := map[string]string{CookieKeyPuus: freshPuus}
	if freshPus != "" && freshPus != pus {
		updates[CookieKeyPus] = freshPus
	}
	c.session.SetCookies(updates)
	return true
}

// KeepAlive 执行一次轻量保活；若距上次 __puus 续期已超 90 分钟则预防性续期。
func (c *Client) KeepAlive(ctx context.Context) bool {
	if _, err := c.ListDir(ctx, "0", 1); err != nil {
		return false
	}
	c.refreshMu.Lock()
	needRefresh := c.lastRefreshAt.IsZero() || time.Since(c.lastRefreshAt) > c.puusRefreshInt
	c.refreshMu.Unlock()
	if needRefresh {
		_ = c.RefreshPuus(ctx)
	}
	return true
}

// StartKeepAlive 启动后台定时保活（首次触发带 50%~100% 随机抖动，连续失败 2 次通知 OnLoginExpired 并停机）。
func (c *Client) StartKeepAlive(interval time.Duration) {
	if interval <= 0 {
		interval = 5 * time.Minute
	}
	c.keepAliveMu.Lock()
	defer c.keepAliveMu.Unlock()
	if c.keepAliveCancel != nil {
		c.keepAliveCancel()
	}
	c.keepAliveFails = 0
	ctx, cancel := context.WithCancel(context.Background())
	c.keepAliveCancel = cancel

	go func() {
		initial := time.Duration(float64(interval) * (0.5 + 0.5*rand.Float64()))
		timer := time.NewTimer(initial)
		defer timer.Stop()

		for {
			select {
			case <-ctx.Done():
				return
			case <-timer.C:
			}

			ok := c.KeepAlive(ctx)
			if ctx.Err() != nil {
				return
			}
			c.keepAliveMu.Lock()
			if ok {
				c.keepAliveFails = 0
			} else {
				c.keepAliveFails++
				if c.keepAliveFails >= keepAliveFailLimit {
					cb := c.onLoginExpired
					if c.keepAliveCancel != nil {
						c.keepAliveCancel()
						c.keepAliveCancel = nil
					}
					c.keepAliveMu.Unlock()
					if cb != nil {
						func() {
							defer func() { _ = recover() }()
							cb()
						}()
					}
					return
				}
			}
			c.keepAliveMu.Unlock()
			timer.Reset(interval)
		}
	}()
}

// StopKeepAlive 停止后台保活心跳。
func (c *Client) StopKeepAlive() {
	c.keepAliveMu.Lock()
	defer c.keepAliveMu.Unlock()
	c.keepAliveFails = 0
	if c.keepAliveCancel != nil {
		c.keepAliveCancel()
		c.keepAliveCancel = nil
	}
}

// ---------------- 分享解析、探测与递归展开 ----------------

// GetStoken 换取分享凭证 stoken。
func (c *Client) GetStoken(ctx context.Context, pwdID, passcode string) (string, error) {
	res, err := c.request(ctx, http.MethodPost, c.apiBase+"/1/clouddrive/share/sharepage/token",
		map[string]string{"pr": c.pr, "fr": "pc"},
		map[string]any{"pwd_id": pwdID, "passcode": passcode},
		defaultRequestTimeout,
	)
	if err != nil {
		return "", err
	}
	if err := checkResponse(res, "获取分享凭证"); err != nil {
		return "", err
	}
	data := asMap(res["data"])
	return asString(data["stoken"]), nil
}

// ProbeShare 轻量三态探测分享有效性（只换 stoken 不列目录，网络错误绝不误判为 Invalid）。
func (c *Client) ProbeShare(ctx context.Context, ref provider.ShareRef) provider.ShareProbeResult {
	if strings.TrimSpace(ref.ShareID) == "" {
		return provider.ShareProbeResult{Status: provider.ShareProbeUnknown, Reason: "分享 ID 为空"}
	}
	stoken, err := c.GetStoken(ctx, ref.ShareID, ref.Passcode)
	if err != nil {
		var apiErr *APIError
		if errors.As(err, &apiErr) {
			return provider.ShareProbeResult{
				Status: provider.ShareProbeInvalid,
				Reason: describeProbeError(apiErr.Message),
			}
		}
		return provider.ShareProbeResult{
			Status: provider.ShareProbeUnknown,
			Reason: "网络没通，暂时判断不了",
		}
	}
	if stoken == "" {
		return provider.ShareProbeResult{
			Status: provider.ShareProbeInvalid,
			Reason: "链接已失效，或提取码不对",
		}
	}
	return provider.ShareProbeResult{Status: provider.ShareProbeAlive}
}

// ShareDetailPage 读取分享目录的指定页（page 从 1 开始）。
func (c *Client) ShareDetailPage(ctx context.Context, pwdID, stoken, pdirFID string, page int) (*DirPage, error) {
	if pdirFID == "" {
		pdirFID = "0"
	}
	if page < 1 {
		page = 1
	}
	query := map[string]string{
		"pr":                    c.pr,
		"fr":                    "pc",
		"pwd_id":                pwdID,
		"stoken":                stoken,
		"pdir_fid":              pdirFID,
		"force":                 "0",
		"_page":                 strconv.Itoa(page),
		"_size":                 strconv.Itoa(dirPageSize),
		"_fetch_banner":         "0",
		"_fetch_share":          "0",
		"_fetch_total":          "1",
		"_sort":                 "file_type:asc,updated_at:desc",
		"ver":                   "2",
		"fetch_share_full_path": "0",
	}
	var (
		res map[string]any
		err error
	)
	if c.kind == provider.PanUC {
		// 实测：UC 分享列表必须是 POST /1/clouddrive/share/sharepage/v2/detail（GET 会回 405）
		body := map[string]any{
			"pwd_id":                pwdID,
			"stoken":                stoken,
			"pdir_fid":              pdirFID,
			"force":                 "0",
			"_page":                 page,
			"_size":                 dirPageSize,
			"_fetch_banner":         "0",
			"_fetch_share":          "0",
			"_fetch_total":          "1",
			"_sort":                 "file_type:asc,updated_at:desc",
			"ver":                   "2",
			"fetch_share_full_path": "0",
		}
		res, err = c.request(ctx, http.MethodPost, c.apiBase+"/1/clouddrive/share/sharepage/v2/detail", query, body, defaultRequestTimeout)
	} else {
		res, err = c.request(ctx, http.MethodGet, c.apiBase+"/1/clouddrive/share/sharepage/detail", query, nil, defaultRequestTimeout)
	}
	if err != nil {
		return nil, err
	}
	if err := checkResponse(res, "读取分享列表"); err != nil {
		return nil, err
	}

	pageRes := &DirPage{}
	for _, raw := range asSlice(asMap(res["data"])["list"]) {
		pageRes.Items = append(pageRes.Items, normalizeEntry(raw, true))
	}
	total := asInt64(asMap(res["metadata"])["_total"])
	pageRes.HasMore = pageHasMore(total, page, len(pageRes.Items))
	return pageRes, nil
}

// ShareDetail 自动翻页拉全分享目录下的所有条目（上限 200 页）。
func (c *Client) ShareDetail(ctx context.Context, pwdID, stoken, pdirFID string) ([]provider.FileEntry, error) {
	var merged []provider.FileEntry
	for page := 1; page <= 200; page++ {
		one, err := c.ShareDetailPage(ctx, pwdID, stoken, pdirFID, page)
		if err != nil {
			return nil, err
		}
		merged = append(merged, one.Items...)
		if !one.HasMore {
			break
		}
	}
	return merged, nil
}

// ExpandShareTree 递归展开选中的分享文件/文件夹列表，生成带安全相对路径的扁平文件清单。
func (c *Client) ExpandShareTree(ctx context.Context, pwdID, stoken string, entries []provider.FileEntry) ([]ExpandedFile, error) {
	var out []ExpandedFile
	visited := make(map[string]struct{})
	var walk func(items []provider.FileEntry, prefix string) error
	walk = func(items []provider.FileEntry, prefix string) error {
		for _, it := range items {
			if err := ctx.Err(); err != nil {
				return err
			}
			safeName := pathutil.SanitizeFileName(it.Name)
			rel := safeName
			if prefix != "" {
				rel = path.Join(prefix, safeName)
			}
			if !it.IsDir {
				out = append(out, ExpandedFile{Entry: it, RelPath: rel})
				continue
			}
			if _, seen := visited[it.FID]; seen {
				continue
			}
			visited[it.FID] = struct{}{}
			children, err := c.ShareDetail(ctx, pwdID, stoken, it.FID)
			if err != nil {
				return fmt.Errorf("展开分享目录 %q 失败: %w", it.Name, err)
			}
			if err := walk(children, rel); err != nil {
				return err
			}
		}
		return nil
	}
	if err := walk(entries, ""); err != nil {
		return nil, err
	}
	return out, nil
}

// ---------------- 我的网盘目录与文件操作 ----------------

// ListDirPage 读取自有网盘目录的一页（page 从 1 开始）。
func (c *Client) ListDirPage(ctx context.Context, pdirFID string, page int) (*DirPage, error) {
	if pdirFID == "" {
		pdirFID = "0"
	}
	if page < 1 {
		page = 1
	}
	query := map[string]string{
		"pr":                   c.pr,
		"fr":                   "pc",
		"uc_param_str":         "",
		"pdir_fid":             pdirFID,
		"_page":                strconv.Itoa(page),
		"_size":                strconv.Itoa(dirPageSize),
		"_fetch_total":         "1",
		"_fetch_sub_dirs":      "0",
		"_sort":                "file_type:asc,updated_at:desc",
		"_fetch_full_path":     "0",
		"fetch_all_file":       "1",
		"fetch_risk_file_name": "1",
	}
	res, err := c.request(ctx, http.MethodGet, c.apiBase+"/1/clouddrive/file/sort", query, nil, defaultRequestTimeout)
	if err != nil {
		return nil, err
	}
	if err := checkResponse(res, "读取网盘列表"); err != nil {
		return nil, err
	}

	pageRes := &DirPage{}
	for _, raw := range asSlice(asMap(res["data"])["list"]) {
		pageRes.Items = append(pageRes.Items, normalizeEntry(raw, false))
	}
	total := asInt64(asMap(res["metadata"])["_total"])
	pageRes.HasMore = pageHasMore(total, page, len(pageRes.Items))
	return pageRes, nil
}

// ListDir 自动翻页读取自有网盘目录（maxPages <= 0 时默认 40 页）。
func (c *Client) ListDir(ctx context.Context, pdirFID string, maxPages int) ([]provider.FileEntry, error) {
	if maxPages <= 0 {
		maxPages = 40
	}
	var merged []provider.FileEntry
	for page := 1; page <= maxPages; page++ {
		one, err := c.ListDirPage(ctx, pdirFID, page)
		if err != nil {
			return nil, err
		}
		merged = append(merged, one.Items...)
		if !one.HasMore {
			break
		}
	}
	return merged, nil
}

// ExpandOwnTree 递归展开自己网盘中选中的文件/文件夹，产出带相对路径的文件树。
func (c *Client) ExpandOwnTree(ctx context.Context, entries []provider.FileEntry) ([]ExpandedFile, error) {
	var out []ExpandedFile
	visited := make(map[string]struct{})
	var walk func(items []provider.FileEntry, prefix string) error
	walk = func(items []provider.FileEntry, prefix string) error {
		for _, it := range items {
			if err := ctx.Err(); err != nil {
				return err
			}
			safeName := pathutil.SanitizeFileName(it.Name)
			rel := safeName
			if prefix != "" {
				rel = path.Join(prefix, safeName)
			}
			if !it.IsDir {
				out = append(out, ExpandedFile{Entry: it, RelPath: rel})
				continue
			}
			if _, seen := visited[it.FID]; seen {
				continue
			}
			visited[it.FID] = struct{}{}
			children, err := c.ListDir(ctx, it.FID, 200)
			if err != nil {
				return fmt.Errorf("展开网盘目录 %q 失败: %w", it.Name, err)
			}
			if err := walk(children, rel); err != nil {
				return err
			}
		}
		return nil
	}
	if err := walk(entries, ""); err != nil {
		return nil, err
	}
	return out, nil
}

// PathFID 根据网盘路径（如 "/GeZi"）查询目录 FID，不存在返回 ("", nil)。
func (c *Client) PathFID(ctx context.Context, dirPath string) (string, error) {
	res, err := c.request(ctx, http.MethodPost, c.apiBase+"/1/clouddrive/file/info/path_list",
		map[string]string{"pr": c.pr, "fr": "pc"},
		map[string]any{"file_path": []string{dirPath}, "namespace": "0"},
		defaultRequestTimeout,
	)
	if err != nil {
		return "", err
	}
	if err := checkResponse(res, "查询目录"); err != nil {
		return "", err
	}
	for _, it := range asSlice(res["data"]) {
		d := asMap(it)
		if d != nil && asString(d["file_path"]) == dirPath {
			return asString(d["fid"]), nil
		}
	}
	return "", nil
}

// Mkdir 在自己网盘创建目录并返回新目录 FID。
func (c *Client) Mkdir(ctx context.Context, dirPath string) (string, error) {
	res, err := c.request(ctx, http.MethodPost, c.apiBase+"/1/clouddrive/file",
		map[string]string{"pr": c.pr, "fr": "pc", "uc_param_str": ""},
		map[string]any{
			"pdir_fid":      "0",
			"file_name":     "",
			"dir_path":      dirPath,
			"dir_init_lock": false,
		},
		defaultRequestTimeout,
	)
	if err != nil {
		return "", err
	}
	if err := checkResponse(res, "创建文件夹"); err != nil {
		return "", err
	}
	fid := asString(asMap(res["data"])["fid"])
	if fid == "" {
		return "", &APIError{Message: "创建文件夹失败: 未返回目录ID"}
	}
	return fid, nil
}

// EnsureDir 确保指定目录存在（如 "/GeZi"），不存在则创建并返回 FID。
func (c *Client) EnsureDir(ctx context.Context, dirPath string) (string, error) {
	if dirPath == "" {
		dirPath = c.defaultSaveDir
	}
	fid, err := c.PathFID(ctx, dirPath)
	if err == nil && fid != "" {
		return fid, nil
	}
	return c.Mkdir(ctx, dirPath)
}

// ---------------- 双模式取链：免转存 & 转存后取链 ----------------

// GetDownload 三入口取自有网盘直链：按 LinkQuality 打分择优，入口 1 平均分 >= 130 走快速路径。
func (c *Client) GetDownload(ctx context.Context, fids []string) ([]provider.DownloadLink, error) {
	if len(fids) == 0 {
		return nil, nil
	}
	attempts := []map[string]string{
		c.downloadQuery("uc_param_str", ""),
		c.downloadQuery("uc_param_str", "", "entry", "ft"),
		c.downloadQuery("uc_param_str", "", "fr", "android"),
	}
	return c.fetchDownloadBest(ctx, attempts, map[string]any{"fids": fids}, "获取直链")
}

// GetShareDownload 免转存三入口取分享直链（不写入用户网盘，适用于夸克允许的 <=10MB 文件）。
func (c *Client) GetShareDownload(ctx context.Context, fids, tokens []string, pwdID, stoken string) ([]provider.DownloadLink, error) {
	if len(fids) == 0 {
		return nil, nil
	}
	attempts := []map[string]string{
		c.downloadQuery("entry", "ft"),
		c.downloadQuery("uc_param_str", ""),
		c.downloadQuery("uc_param_str", "", "fr", "android"),
	}
	body := map[string]any{
		"fids":       fids,
		"fids_token": tokens,
		"pwd_id":     pwdID,
		"stoken":     stoken,
	}
	return c.fetchDownloadBest(ctx, attempts, body, "获取分享直链")
}

func (c *Client) fetchDownloadBest(
	ctx context.Context,
	attempts []map[string]string,
	body map[string]any,
	what string,
) ([]provider.DownloadLink, error) {
	var (
		best    []provider.DownloadLink
		lastRes map[string]any
		lastErr error
	)
	for ai, q := range attempts {
		res, err := c.request(ctx, http.MethodPost, c.apiBase+"/1/clouddrive/file/download", q, body, defaultRequestTimeout)
		if err != nil {
			lastErr = err
			continue
		}
		if err := checkResponse(res, what); err != nil {
			lastErr = err
			continue
		}
		lastRes = res
		list := parseDownloadData(res["data"])
		if link.IsUsable(list) {
			if best == nil || link.TotalScore(list) > link.TotalScore(best) {
				best = list
			}
			// 快速路径：入口 1 质量已达标（>=130）直接返回，将 3 次请求压为 1 次
			if ai == 0 && link.AvgScore(list) >= link.FastPathScore {
				return list, nil
			}
		}
	}
	if best != nil {
		return best, nil
	}
	if lastRes != nil {
		return parseDownloadData(lastRes["data"]), nil
	}
	if lastErr != nil {
		return nil, lastErr
	}
	return nil, &APIError{Message: what + "失败"}
}

// SaveShare 提交分享转存任务，返回异步 task_id。
func (c *Client) SaveShare(ctx context.Context, fids, tokens []string, toPdirFID, pwdID, stoken string) (string, error) {
	query := map[string]string{
		"pr":           c.pr,
		"fr":           "pc",
		"uc_param_str": "",
		"app":          "clouddrive",
		"__dt":         strconv.Itoa(60000 + rand.IntN(240001)),
		"__t":          strconv.FormatInt(time.Now().UnixMilli(), 10),
	}
	body := map[string]any{
		"fid_list":       fids,
		"fid_token_list": tokens,
		"to_pdir_fid":    toPdirFID,
		"pwd_id":         pwdID,
		"stoken":         stoken,
		"pdir_fid":       "0",
		"scene":          "link",
	}
	res, err := c.request(ctx, http.MethodPost, c.apiBase+"/1/clouddrive/share/sharepage/save", query, body, defaultRequestTimeout)
	if err != nil {
		return "", err
	}
	if err := checkResponse(res, "转存"); err != nil {
		return "", err
	}
	taskID := asString(asMap(res["data"])["task_id"])
	if taskID == "" {
		return "", &APIError{Message: "转存接口未返回任务ID"}
	}
	return taskID, nil
}

// QueryTask 按 0/150/250/400/600/900/1500ms 阶梯退避轮询异步转存任务。
// 识别到 failed_code == 32003（容量不足）或 status < 0 立即快速失败，绝不傻等超时。
func (c *Client) QueryTask(ctx context.Context, taskID string, timeout time.Duration) (map[string]any, error) {
	if timeout <= 0 {
		timeout = defaultTaskTimeout
	}
	deadline := time.Now().Add(timeout)
	retry := 0

	for time.Now().Before(deadline) {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		query := map[string]string{
			"pr":           c.pr,
			"fr":           "pc",
			"uc_param_str": "",
			"task_id":      taskID,
			"retry_index":  strconv.Itoa(retry),
			"__dt":         strconv.Itoa(60000 + rand.IntN(240001)),
			"__t":          strconv.FormatInt(time.Now().UnixMilli(), 10),
		}
		res, err := c.request(ctx, http.MethodGet, c.apiBase+"/1/clouddrive/task", query, nil, defaultRequestTimeout)
		if err != nil {
			return nil, err
		}
		if err := checkResponse(res, "查询转存任务"); err != nil {
			return nil, err
		}
		data := asMap(res["data"])
		status := asInt64(data["status"])

		if status == TaskStatusSuccess {
			return data, nil
		}

		failedCode := asInt64(data["failed_code"])
		if failedCode != 0 || status < 0 {
			msg := asString(data["message"])
			if IsCapacityCode(failedCode) || IsCapacityMessage(msg) {
				return nil, &APIError{
					Message:    "网盘容量不足，无法完成转存（请清理网盘空间或减少选择文件）",
					Code:       failedCode,
					Status:     status,
					IsCapacity: true,
				}
			}
			return nil, &APIError{
				Message: fmt.Sprintf("转存任务失败（code=%d, status=%d）", failedCode, status),
				Code:    failedCode,
				Status:  status,
			}
		}

		retry++
		wait := c.taskPollBackoff[len(c.taskPollBackoff)-1]
		if retry < len(c.taskPollBackoff) {
			wait = c.taskPollBackoff[retry]
		}
		if wait > 0 {
			timer := time.NewTimer(wait)
			select {
			case <-ctx.Done():
				timer.Stop()
				return nil, ctx.Err()
			case <-timer.C:
			}
		}
	}
	return nil, &APIError{Message: "转存任务超时"}
}

// SaveShareAndGetFids 转存一批分享条目到 toPdirFID 并等待完成，返回 save_as_top_fids。
func (c *Client) SaveShareAndGetFids(ctx context.Context, fids, tokens []string, toPdirFID, pwdID, stoken string) ([]string, error) {
	taskID, err := c.SaveShare(ctx, fids, tokens, toPdirFID, pwdID, stoken)
	if err != nil {
		return nil, err
	}
	data, err := c.QueryTask(ctx, taskID, defaultTaskTimeout)
	if err != nil {
		return nil, err
	}
	saveAs := asMap(data["save_as"])
	var out []string
	for _, raw := range asSlice(saveAs["save_as_top_fids"]) {
		if s := asString(raw); s != "" {
			out = append(out, s)
		}
	}
	return out, nil
}

// SaveAndGetLinks 完整的「转存后取链」链路：
//  1. 确保网盘内 /GeZi 临时目录存在；
//  2. 若入参含文件夹则先展开出叶子文件；
//  3. 分批 SaveShare -> QueryTask（32003 容量不足立即快速失败）；
//  4. 对转存后的 fid 调用三入口 GetDownload 取高分直链，并记录 StoredID 供下载终态清理。
func (c *Client) SaveAndGetLinks(ctx context.Context, ref provider.ShareRef, entries []provider.FileEntry) (*SavedLinkResult, error) {
	if len(entries) == 0 {
		return &SavedLinkResult{}, nil
	}
	stoken, err := c.GetStoken(ctx, ref.ShareID, ref.Passcode)
	if err != nil {
		return nil, err
	}
	if stoken == "" {
		return nil, &APIError{Message: "分享链接无效或提取码错误（未取到分享凭证）"}
	}

	// 若包含文件夹则先递归展开，确保精确取到所有叶子文件与相对路径
	hasDir := false
	for _, e := range entries {
		if e.IsDir {
			hasDir = true
			break
		}
	}
	leafFiles := entries
	if hasDir {
		expanded, err := c.ExpandShareTree(ctx, ref.ShareID, stoken, entries)
		if err != nil {
			return nil, err
		}
		leafFiles = make([]provider.FileEntry, 0, len(expanded))
		for _, item := range expanded {
			leafFiles = append(leafFiles, item.Entry)
		}
	}
	if len(leafFiles) == 0 {
		return &SavedLinkResult{}, nil
	}

	saveDirFID, err := c.EnsureDir(ctx, c.defaultSaveDir)
	if err != nil {
		return nil, err
	}

	result := &SavedLinkResult{}
	for start := 0; start < len(leafFiles); start += maxSaveBatchSize {
		end := start + maxSaveBatchSize
		if end > len(leafFiles) {
			end = len(leafFiles)
		}
		batch := leafFiles[start:end]
		fids := make([]string, len(batch))
		tokens := make([]string, len(batch))
		for i, f := range batch {
			fids[i] = f.FID
			tokens[i] = f.Token
		}

		savedFids, err := c.SaveShareAndGetFids(ctx, fids, tokens, saveDirFID, ref.ShareID, stoken)
		if err != nil {
			return result, err
		}
		if len(savedFids) == 0 {
			return result, &APIError{Message: "转存完成但未返回新文件 ID"}
		}
		result.TopStoredFIDs = append(result.TopStoredFIDs, savedFids...)

		links, err := c.GetDownload(ctx, savedFids)
		if err != nil {
			return result, err
		}
		for i := range links {
			// 记录对应顶层转存 FID（供任务终态后清理临时副本）
			if links[i].FID != "" {
				links[i].StoredID = links[i].FID
			} else if i < len(savedFids) {
				links[i].StoredID = savedFids[i]
			}
			result.Links = append(result.Links, links[i])
		}
	}
	return result, nil
}

// ---------------- 删除与回收站彻底清理 ----------------

// Delete 删除自己网盘中的文件（移入回收站）。
func (c *Client) Delete(ctx context.Context, fids []string) error {
	if len(fids) == 0 {
		return nil
	}
	res, err := c.request(ctx, http.MethodPost, c.apiBase+"/1/clouddrive/file/delete",
		map[string]string{"pr": c.pr, "fr": "pc", "uc_param_str": ""},
		map[string]any{"action_type": 2, "filelist": fids, "exclude_fids": []string{}},
		defaultRequestTimeout,
	)
	if err != nil {
		return err
	}
	return checkResponse(res, "删除文件")
}

// PurgeRecycle 在回收站中查找并彻底清除指定 fids 对应的记录，释放网盘空间。
func (c *Client) PurgeRecycle(ctx context.Context, fids []string) error {
	if len(fids) == 0 {
		return nil
	}
	fidSet := make(map[string]struct{}, len(fids))
	for _, f := range fids {
		if f != "" {
			fidSet[f] = struct{}{}
		}
	}
	var records []string
	for page := 1; page <= 20; page++ {
		res, err := c.request(ctx, http.MethodGet, c.apiBase+"/1/clouddrive/file/recycle/list",
			map[string]string{
				"_page":        strconv.Itoa(page),
				"_size":        "50",
				"pr":           c.pr,
				"fr":           "pc",
				"uc_param_str": "",
			}, nil, defaultRequestTimeout,
		)
		if err != nil {
			return err
		}
		if err := checkResponse(res, "读取回收站"); err != nil {
			return err
		}
		lst := asSlice(asMap(res["data"])["list"])
		for _, it := range lst {
			d := asMap(it)
			if d == nil {
				continue
			}
			fid := asString(d["fid"])
			if _, hit := fidSet[fid]; hit {
				if rid := asString(d["record_id"]); rid != "" {
					records = append(records, rid)
				}
			}
		}
		if len(lst) < 50 {
			break
		}
	}
	if len(records) == 0 {
		return nil
	}
	res, err := c.request(ctx, http.MethodPost, c.apiBase+"/1/clouddrive/file/recycle/remove",
		map[string]string{"uc_param_str": "", "fr": "pc", "pr": c.pr},
		map[string]any{"select_mode": 2, "record_list": records},
		defaultRequestTimeout,
	)
	if err != nil {
		return err
	}
	return checkResponse(res, "清理回收站")
}

// ---------------- 底层请求与 401/412 无感鉴权重试 ----------------

func (c *Client) request(
	ctx context.Context,
	method string,
	rawURL string,
	query map[string]string,
	body any,
	timeout time.Duration,
) (map[string]any, error) {
	const maxAuthRetry = 1
	for authRetry := 0; ; authRetry++ {
		cookieUsed := c.CookieString()
		res, err := c.requestCore(ctx, method, rawURL, query, body, timeout)
		if err == nil {
			return res, nil
		}
		var apiErr *APIError
		if !errors.As(err, &apiErr) || !apiErr.IsAuthError() || authRetry >= maxAuthRetry {
			return nil, err
		}

		// 鉴权退避：默认 2~4 秒随机抖动，避免紧接撞上风控窗口
		delay := c.authRetryDelay
		if delay <= 0 {
			delay = time.Duration(2000+rand.IntN(2000)) * time.Millisecond
		}
		timer := time.NewTimer(delay)
		select {
		case <-ctx.Done():
			timer.Stop()
			return nil, ctx.Err()
		case <-timer.C:
		}

		// 若并发同伴已在退避期间把 __puus 换新，则直接复核/重试，不再重复打 /config
		if c.CookieString() == cookieUsed {
			_ = c.RefreshPuus(ctx)
		}
		if !c.QuickValidate(ctx) {
			msg := "登录态已失效(401)，请重新登录"
			if apiErr.HTTPStatus == 412 {
				msg = "请求被拦截(412)，登录态可能已失效，请重新登录"
			}
			return nil, &APIError{
				Message:    msg,
				Code:       apiErr.Code,
				Status:     apiErr.Status,
				HTTPStatus: apiErr.HTTPStatus,
			}
		}
	}
}

func (c *Client) requestCore(
	ctx context.Context,
	method string,
	rawURL string,
	query map[string]string,
	body any,
	timeout time.Duration,
) (map[string]any, error) {
	target := appendQuery(rawURL, query)
	resp, err := c.session.SendWithRetry(ctx, method, target, body, timeout, "")
	if err != nil {
		if errors.Is(err, context.DeadlineExceeded) {
			return nil, &APIError{Message: fmt.Sprintf("请求超时(%ds): %s", int(timeout.Seconds()), safeURLPath(target))}
		}
		if errors.Is(err, context.Canceled) {
			return nil, err
		}
		// 保留原始非 APIError（供 ProbeShare 识别为网络故障而非链接失效）
		return nil, fmt.Errorf("网络请求失败: %w", err)
	}

	// HTTP 401 / 412 优先作为鉴权错误返回，确保触发上层 RefreshPuus 无感续期重试
	if resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusPreconditionFailed {
		hint := authHint(resp.StatusCode)
		return nil, &APIError{
			Message:    hint,
			HTTPStatus: resp.StatusCode,
		}
	}

	var parsed map[string]any
	if err := json.Unmarshal(resp.Body, &parsed); err != nil {
		if looksLikeHTML(resp.Body) {
			return nil, &APIError{
				Message:    "登录态无效或已过期（服务端返回了网页而非数据），请重新登录更新 Cookie",
				HTTPStatus: resp.StatusCode,
			}
		}
		if hint := authHint(resp.StatusCode); hint != "" {
			return nil, &APIError{Message: hint, HTTPStatus: resp.StatusCode}
		}
		snippet := string(resp.Body)
		if len(snippet) > 200 {
			snippet = snippet[:200]
		}
		return nil, &APIError{
			Message:    fmt.Sprintf("HTTP %d（响应解析失败: %v）: %s", resp.StatusCode, err, snippet),
			HTTPStatus: resp.StatusCode,
		}
	}
	return parsed, nil
}

func looksLikeHTML(body []byte) bool {
	s := strings.TrimSpace(string(body))
	if s == "" {
		return false
	}
	low := strings.ToLower(s)
	return strings.HasPrefix(low, "<!doctype") || strings.HasPrefix(low, "<html") || strings.HasPrefix(s, "<")
}

func (c *Client) downloadQuery(extra ...string) map[string]string {
	d := make(map[string]string)
	for k, v := range provider.ProfileFor(c.kind).Query {
		d[k] = v
	}
	for i := 0; i+1 < len(extra); i += 2 {
		d[extra[i]] = extra[i+1]
	}
	return d
}

// ---------------- 解析与工具函数 ----------------

func checkResponse(res map[string]any, what string) error {
	if res == nil {
		return &APIError{Message: "[" + what + "] 接口返回异常"}
	}
	status := asInt64(res["status"])
	code := asInt64(res["code"])
	// 夸克通常返回 status=200, code=0；UC 部分接口仅返回 code=0 或 status=200
	if (code == 0 || code == 200) && (status == 0 || status == 200) {
		return nil
	}
	msg := firstNonEmpty(asString(res["message"]), asString(res["msg"]))
	if msg == "" {
		raw, _ := json.Marshal(res)
		msg = string(raw)
	}
	if len(msg) > 200 {
		msg = msg[:200]
	}
	if strings.Contains(msg, "user NOT real name") {
		return &APIError{Message: "账号未实名无法分享，请前往官方进行实名", Code: code, Status: status}
	}
	if IsCapacityMessage(msg) || IsCapacityCode(code) {
		return &APIError{
			Message:    "网盘容量不足，无法完成转存（请清理网盘空间或减少选择文件）",
			Code:       code,
			Status:     status,
			IsCapacity: true,
		}
	}
	if code == 41006 {
		return &APIError{Message: "[" + what + "] " + msg + "（分享链接已失效、被取消，或分享 ID 不正确）", Code: code, Status: status}
	}
	if code == 14001 {
		return &APIError{Message: "[" + what + "] " + msg + "（分享凭证无效或分享已失效）", Code: code, Status: status}
	}
	return &APIError{Message: "[" + what + "] " + msg, Code: code, Status: status}
}

func parseDownloadData(data any) []provider.DownloadLink {
	var result []provider.DownloadLink
	if arr := asSlice(data); arr != nil {
		for _, it := range arr {
			result = append(result, normalizeDownload(it))
		}
		return result
	}
	d := asMap(data)
	if d == nil {
		return result
	}
	if list := asSlice(d["list"]); list != nil {
		for _, it := range list {
			result = append(result, normalizeDownload(it))
		}
		return result
	}
	if files := asSlice(d["files"]); files != nil {
		for _, it := range files {
			result = append(result, normalizeDownload(it))
		}
		return result
	}
	result = append(result, normalizeDownload(d))
	return result
}

func normalizeEntry(raw any, share bool) provider.FileEntry {
	it := asMap(raw)
	if it == nil {
		return provider.FileEntry{}
	}
	isDir := asBool(it["dir"]) || asBool(it["is_dir"])
	if !isDir {
		if ft, exists := it["file_type"]; exists && asInt64(ft) == 0 {
			isDir = true
		}
	}
	e := provider.FileEntry{
		FID:    firstNonEmpty(asString(it["fid"]), asString(it["file_id"])),
		Name:   firstNonEmpty(asString(it["file_name"]), asString(it["name"])),
		Size:   asInt64(it["size"]),
		IsDir:  isDir,
		MD5:    firstNonEmpty(asString(it["md5"]), asString(it["file_md5"])),
		SHA1:   firstNonEmpty(asString(it["sha1"]), asString(it["file_sha1"])),
		SHA256: firstNonEmpty(asString(it["sha256"]), asString(it["file_sha256"])),
	}
	if share {
		e.Token = firstNonEmpty(asString(it["share_fid_token"]), asString(it["fid_token"]))
	}
	return e
}

func normalizeDownload(raw any) provider.DownloadLink {
	it := asMap(raw)
	if it == nil {
		return provider.DownloadLink{}
	}
	return provider.DownloadLink{
		FID:         firstNonEmpty(asString(it["fid"]), asString(it["file_id"])),
		DownloadURL: firstNonEmpty(asString(it["download_url"]), asString(it["url"])),
		Name:        firstNonEmpty(asString(it["file_name"]), asString(it["name"])),
		Size:        asInt64(it["size"]),
		MD5:         firstNonEmpty(asString(it["md5"]), asString(it["file_md5"])),
		SHA1:        firstNonEmpty(asString(it["sha1"]), asString(it["file_sha1"])),
		SHA256:      firstNonEmpty(asString(it["sha256"]), asString(it["file_sha256"])),
	}
}

func pageHasMore(total int64, page, added int) bool {
	if added <= 0 {
		return false
	}
	if total > 0 {
		return int64(page-1)*dirPageSize+int64(added) < total
	}
	return added >= dirPageSize
}

func appendQuery(rawURL string, query map[string]string) string {
	if len(query) == 0 {
		return rawURL
	}
	keys := make([]string, 0, len(query))
	for k := range query {
		keys = append(keys, k)
	}
	sort.Strings(keys)

	var b strings.Builder
	b.WriteString(rawURL)
	if strings.Contains(rawURL, "?") {
		b.WriteByte('&')
	} else {
		b.WriteByte('?')
	}
	for i, k := range keys {
		if i > 0 {
			b.WriteByte('&')
		}
		b.WriteString(url.QueryEscape(k))
		b.WriteByte('=')
		b.WriteString(url.QueryEscape(query[k]))
	}
	return b.String()
}

func safeURLPath(raw string) string {
	if idx := strings.IndexByte(raw, '?'); idx >= 0 {
		return raw[:idx]
	}
	return raw
}

func describeProbeError(msg string) string {
	lower := strings.ToLower(msg)
	if strings.Contains(lower, "passcode") || strings.Contains(msg, "提取码") || strings.Contains(msg, "密码") {
		return "提取码不对"
	}
	if strings.Contains(msg, "失效") || strings.Contains(msg, "不存在") || strings.Contains(lower, "invalid") {
		return "链接已失效"
	}
	return "链接已失效或提取码不对"
}

func pickAvatarURL(data map[string]any) string {
	if len(data) == 0 {
		return ""
	}
	keys := []string{
		"avatarUri", "avatar_uri", "avatar", "avatar_url", "avatarUrl", "avatarurl",
		"headimg", "head_img", "headimgurl", "head_url", "headimg_url",
		"pic", "pic_url", "picurl", "icon", "icon_url",
		"user_avatar", "user_icon", "portrait", "photo", "photo_url",
		"figureurl", "figure_url",
	}
	for _, k := range keys {
		if v := asString(data[k]); isHTTPURL(v) {
			return v
		}
	}
	for _, raw := range data {
		v := asString(raw)
		if !isHTTPURL(v) {
			continue
		}
		lv := strings.ToLower(v)
		if strings.Contains(lv, "avatar") || strings.Contains(lv, "head") || strings.Contains(lv, "portrait") {
			return v
		}
	}
	return ""
}

func isHTTPURL(s string) bool {
	ls := strings.ToLower(strings.TrimSpace(s))
	return strings.HasPrefix(ls, "http://") || strings.HasPrefix(ls, "https://")
}

func pickPositiveInt64(data map[string]any, keys ...string) int64 {
	if data == nil {
		return 0
	}
	for _, k := range keys {
		if n := asInt64(data[k]); n > 0 {
			return n
		}
	}
	return 0
}

func asMap(v any) map[string]any {
	m, _ := v.(map[string]any)
	return m
}

func asSlice(v any) []any {
	s, _ := v.([]any)
	return s
}

func asString(v any) string {
	s, _ := v.(string)
	return s
}

func asStringOrNumber(v any) string {
	switch x := v.(type) {
	case string:
		return x
	case float64:
		if x == float64(int64(x)) {
			return strconv.FormatInt(int64(x), 10)
		}
		return strconv.FormatFloat(x, 'f', -1, 64)
	case int64:
		return strconv.FormatInt(x, 10)
	case json.Number:
		return x.String()
	default:
		return ""
	}
}

func asInt64(v any) int64 {
	switch x := v.(type) {
	case float64:
		return int64(x)
	case int64:
		return x
	case int:
		return int64(x)
	case json.Number:
		n, _ := x.Int64()
		return n
	case string:
		n, _ := strconv.ParseInt(strings.TrimSpace(x), 10, 64)
		return n
	default:
		return 0
	}
}

func asBool(v any) bool {
	switch x := v.(type) {
	case bool:
		return x
	case string:
		if n, err := strconv.ParseInt(strings.TrimSpace(x), 10, 64); err == nil {
			return n != 0
		}
		return strings.EqualFold(strings.TrimSpace(x), "true")
	default:
		return asInt64(v) != 0
	}
}

func firstNonEmpty(a, b string) string {
	if a != "" {
		return a
	}
	return b
}
