// GeZi-Web —— 多网盘高并发下载器
// Copyright (C) 2026  GeZi contributors
// SPDX-License-Identifier: AGPL-3.0-or-later

package aliyun

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"path"
	"strings"
	"sync"
	"time"

	"gezi/core/pathutil"
	"gezi/core/tlstransport"
	"gezi/provider"
)

// ClientOptions 配置阿里云盘客户端的凭据、端点、重试与凭据变更回调。
type ClientOptions struct {
	RefreshToken        string
	AccessToken         string
	DeviceID            string
	DevicePrivateKey    string
	UserID              string
	Transport           *tlstransport.Transport
	APIBase             string
	AuthBase            string
	OpenAuthBase        string
	UserBase            string
	MaxAttempts         int           // 429 / BlockException / 5xx 最大尝试次数（默认 4）
	RetryBackoffBase    time.Duration // 退避基数（默认 1s）
	AsyncPollInterval   time.Duration // /v2/async_task/get 轮询间隔（默认 500ms）
	SavePollInterval    time.Duration // 转存后列表可见轮询间隔（默认 1s）
	RequestTimeout      time.Duration // 单次请求超时（默认 60s）
	OnCredentialChanged func(cred provider.Credential)
}

// Client 为阿里云盘全功能业务客户端（对照 AliyunClient.cs 全篇）。
type Client struct {
	transport           *tlstransport.Transport
	apiBase             string
	authBase            string
	openAuthBase        string
	userBase            string
	maxAttempts         int
	retryBackoffBase    time.Duration
	asyncPollInterval   time.Duration
	savePollInterval    time.Duration
	requestTimeout      time.Duration
	onCredentialChanged func(provider.Credential)

	tokenGate  chan struct{}
	deviceGate chan struct{}

	stateMu                sync.RWMutex
	refreshToken           string
	webAccessToken         string
	accessToken            string
	accessTokenExpiresAt   time.Time
	userID                 string
	driveID                string
	resourceDriveID        string
	accountName            string
	avatarURL              string
	driveNote              string
	deviceSessionNote      string
	lastError              string
	lastSaveError          string
	deviceID               string
	devicePrivateKey       string
	deviceSignature        string
	deviceSessionExpiresAt time.Time
	shareTokens            map[string]string
}

// NewClient 创建阿里云盘客户端实例。
func NewClient(opts ClientOptions) *Client {
	tr := opts.Transport
	if tr == nil {
		tr = tlstransport.New(tlstransport.Config{})
	}
	apiBase := strings.TrimRight(opts.APIBase, "/")
	if apiBase == "" {
		apiBase = APIBase
	}
	authBase := strings.TrimRight(opts.AuthBase, "/")
	if authBase == "" {
		authBase = AuthBase
	}
	openAuthBase := strings.TrimRight(opts.OpenAuthBase, "/")
	if openAuthBase == "" {
		openAuthBase = OpenAuthBase
	}
	userBase := strings.TrimRight(opts.UserBase, "/")
	if userBase == "" {
		userBase = UserBase
	}
	maxAttempts := opts.MaxAttempts
	if maxAttempts <= 0 {
		maxAttempts = 4
	}
	retryBase := opts.RetryBackoffBase
	if retryBase <= 0 {
		retryBase = time.Second
	}
	asyncPoll := opts.AsyncPollInterval
	if asyncPoll <= 0 {
		asyncPoll = 500 * time.Millisecond
	}
	savePoll := opts.SavePollInterval
	if savePoll <= 0 {
		savePoll = time.Second
	}
	reqTimeout := opts.RequestTimeout
	if reqTimeout <= 0 {
		reqTimeout = 60 * time.Second
	}

	rt := strings.TrimSpace(opts.RefreshToken)
	at := strings.TrimSpace(opts.AccessToken)

	c := &Client{
		transport:           tr,
		apiBase:             apiBase,
		authBase:            authBase,
		openAuthBase:        openAuthBase,
		userBase:            userBase,
		maxAttempts:         maxAttempts,
		retryBackoffBase:    retryBase,
		asyncPollInterval:   asyncPoll,
		savePollInterval:    savePoll,
		requestTimeout:      reqTimeout,
		onCredentialChanged: opts.OnCredentialChanged,
		tokenGate:           make(chan struct{}, 1),
		deviceGate:          make(chan struct{}, 1),
		refreshToken:        rt,
		webAccessToken:      at,
		userID:              strings.TrimSpace(opts.UserID),
		deviceID:            strings.TrimSpace(opts.DeviceID),
		devicePrivateKey:    strings.TrimSpace(opts.DevicePrivateKey),
		shareTokens:         make(map[string]string),
	}
	if at != "" && rt == "" {
		// 仅持有网页短期 access_token（无 refresh_token）：保守按 90 分钟有效
		c.accessToken = at
		c.accessTokenExpiresAt = time.Now().UTC().Add(ShortLivedTokenTTL)
	}
	return c
}

// ---------------- 状态访问器 ----------------

func (c *Client) Kind() provider.PanKind { return provider.PanAliyun }
func (c *Client) DisplayName() string    { return provider.PanAliyun.DisplayName() }
func (c *Client) Capabilities() provider.Capabilities {
	return provider.CapabilitiesOf(provider.PanAliyun)
}

func (c *Client) IsLoggedIn() bool {
	c.stateMu.RLock()
	defer c.stateMu.RUnlock()
	return c.refreshToken != "" || c.webAccessToken != "" || c.accessToken != ""
}

func (c *Client) IsShortLivedOnly() bool {
	c.stateMu.RLock()
	defer c.stateMu.RUnlock()
	return c.refreshToken == "" && c.webAccessToken != ""
}

func (c *Client) AccountName() string {
	c.stateMu.RLock()
	defer c.stateMu.RUnlock()
	return c.accountName
}

func (c *Client) AvatarURL() string {
	c.stateMu.RLock()
	defer c.stateMu.RUnlock()
	return c.avatarURL
}

func (c *Client) LastError() string {
	c.stateMu.RLock()
	defer c.stateMu.RUnlock()
	return c.lastError
}

func (c *Client) LastSaveError() string {
	c.stateMu.RLock()
	defer c.stateMu.RUnlock()
	return c.lastSaveError
}

func (c *Client) RefreshToken() string {
	c.stateMu.RLock()
	defer c.stateMu.RUnlock()
	return c.refreshToken
}

func (c *Client) AccessToken() string {
	c.stateMu.RLock()
	defer c.stateMu.RUnlock()
	return c.accessToken
}

func (c *Client) UserID() string {
	c.stateMu.RLock()
	defer c.stateMu.RUnlock()
	return c.userID
}

func (c *Client) DeviceID() string {
	c.stateMu.RLock()
	defer c.stateMu.RUnlock()
	return c.deviceID
}

func (c *Client) DevicePrivateKey() string {
	c.stateMu.RLock()
	defer c.stateMu.RUnlock()
	return c.devicePrivateKey
}

func (c *Client) DeviceSignature() string {
	c.stateMu.RLock()
	defer c.stateMu.RUnlock()
	return c.deviceSignature
}

func (c *Client) DriveID() string {
	c.stateMu.RLock()
	defer c.stateMu.RUnlock()
	return c.driveID
}

func (c *Client) ResourceDriveID() string {
	c.stateMu.RLock()
	defer c.stateMu.RUnlock()
	return c.resourceDriveID
}

func (c *Client) DriveNote() string {
	c.stateMu.RLock()
	defer c.stateMu.RUnlock()
	return c.driveNote
}

func (c *Client) DeviceSessionNote() string {
	c.stateMu.RLock()
	defer c.stateMu.RUnlock()
	return c.deviceSessionNote
}

// OwnDriveID 返回当前用于列目录、转存与取直链的盘 ID：资源盘优先，取不到才回退备份盘。
func (c *Client) OwnDriveID() string {
	c.stateMu.RLock()
	defer c.stateMu.RUnlock()
	if c.resourceDriveID != "" {
		return c.resourceDriveID
	}
	return c.driveID
}

// CredentialSnapshot 返回当前最新凭据与设备密钥对的完整快照。
func (c *Client) CredentialSnapshot() provider.Credential {
	c.stateMu.RLock()
	defer c.stateMu.RUnlock()
	return c.credentialSnapshotLocked()
}

func (c *Client) requireOwnDriveID() (string, error) {
	if id := c.OwnDriveID(); id != "" {
		return id, nil
	}
	return "", &APIError{
		Message: "阿里云盘未取到盘 ID（资源盘和备份盘均为空），请先校验登录态或重新登录",
	}
}

func (c *Client) currentTokensAndDevice() (accessToken, deviceID, deviceSig string) {
	c.stateMu.RLock()
	defer c.stateMu.RUnlock()
	return c.accessToken, c.deviceID, c.deviceSignature
}

// ---------------- 校验与设备会话 ----------------

// Validate 校验登录态：
//  1. EnsureAccessToken；
//  2. POST /v2/user/get 提取 nick_name / avatar / user_id / default_drive_id / resource_drive_id；
//  3. 若缺少 resource_drive_id，则调 user.aliyundrive.com/v2/user/driveMigrate 补取资源盘 ID；
//  4. 尽力建立 secp256k1 设备会话（不阻断登录成功判定）。
func (c *Client) Validate(ctx context.Context) (bool, string, error) {
	if err := c.EnsureAccessToken(ctx); err != nil {
		c.setLastErr(err.Error())
		return false, "", err
	}

	at, _, _ := c.currentTokensAndDevice()
	res, err := c.postJSON(ctx, c.apiBase+UserGetPath, map[string]any{}, at, "", "", "", true)
	if err != nil {
		c.setLastErr(err.Error())
		return false, "", err
	}

	nick := firstNonEmpty(asString(res["nick_name"]), asString(res["name"]))
	avatar := firstNonEmpty(
		asString(res["avatar"]),
		asString(res["avatar_url"]),
		asString(res["avatarUrl"]),
		asString(res["icon"]),
	)
	uid := strings.TrimSpace(asString(res["user_id"]))
	did := strings.TrimSpace(asString(res["default_drive_id"]))
	rid := strings.TrimSpace(asString(res["resource_drive_id"]))

	driveNote := ""
	if rid == "" {
		// 补取资源盘 / 备份盘 ID（解决阿里改版后 default_drive_id 指向空备份盘的问题）
		atNow, _, _ := c.currentTokensAndDevice()
		mig, merr := c.postJSON(ctx, c.userBase+DriveMigratePath, map[string]any{}, atNow, "", "", "", true)
		if merr == nil && mig != nil {
			if r := strings.TrimSpace(asString(mig["resource_drive_id"])); r != "" {
				rid = r
			}
			if b := strings.TrimSpace(asString(mig["backup_drive_id"])); b != "" {
				did = b
			}
		} else if merr != nil {
			driveNote = "资源盘 ID 未取到：" + merr.Error()
		}
	}

	c.stateMu.Lock()
	uidChanged := uid != "" && uid != c.userID
	c.accountName = nick
	c.avatarURL = avatar
	if uid != "" {
		c.userID = uid
	}
	if did != "" {
		c.driveID = did
	}
	if rid != "" {
		c.resourceDriveID = rid
	}
	c.driveNote = driveNote
	c.deviceSessionNote = ""
	c.lastError = ""
	snap := c.credentialSnapshotLocked()
	c.stateMu.Unlock()

	if uidChanged {
		c.notifyCredentialChanged(snap)
	}

	// 尽力建立设备会话（失败只记录 note，不阻断分享下载场景的登录判定）
	if err := c.EnsureDeviceSession(ctx); err != nil {
		c.stateMu.Lock()
		if c.driveNote == "" {
			c.deviceSessionNote = err.Error()
		}
		c.stateMu.Unlock()
	}

	return true, nick, nil
}

// EnsureDeviceSession 确保 secp256k1 设备会话有效（25 分钟有效，提前 1 分钟自动续签）。
// 首次使用时自动生成 device_id + device_private_key 并通过 OnCredentialChanged 回调持久化。
func (c *Client) EnsureDeviceSession(ctx context.Context) error {
	now := time.Now().UTC()
	c.stateMu.RLock()
	valid := c.deviceSignature != "" && now.Before(c.deviceSessionExpiresAt.Add(-DeviceSessionRenew))
	c.stateMu.RUnlock()
	if valid {
		return nil
	}

	select {
	case c.deviceGate <- struct{}{}:
		defer func() { <-c.deviceGate }()
	case <-ctx.Done():
		return ctx.Err()
	}

	// 双重检查
	now = time.Now().UTC()
	c.stateMu.RLock()
	if c.deviceSignature != "" && now.Before(c.deviceSessionExpiresAt.Add(-DeviceSessionRenew)) {
		c.stateMu.RUnlock()
		return nil
	}
	devID := c.deviceID
	privKey := c.devicePrivateKey
	uid := c.userID
	c.stateMu.RUnlock()

	if err := c.EnsureAccessToken(ctx); err != nil {
		return err
	}

	credMutated := false
	if privKey == "" {
		k, err := NewPrivateKeyHex()
		if err != nil {
			return err
		}
		privKey = k
		credMutated = true
	}
	if devID == "" {
		id, err := NewDeviceID()
		if err != nil {
			return err
		}
		devID = id
		credMutated = true
	}

	// 签名摘要需要 user_id，尚未获取则先调 /v2/user/get 补取
	if uid == "" {
		at, _, _ := c.currentTokensAndDevice()
		me, err := c.postJSON(ctx, c.apiBase+UserGetPath, map[string]any{}, at, "", "", "", true)
		if err != nil {
			return err
		}
		uid = strings.TrimSpace(asString(me["user_id"]))
		if uid == "" {
			return &APIError{Message: "阿里云盘未返回账号标识 (user_id)，无法建立设备会话"}
		}
		credMutated = true

		did := strings.TrimSpace(asString(me["default_drive_id"]))
		rid := strings.TrimSpace(asString(me["resource_drive_id"]))
		c.stateMu.Lock()
		c.userID = uid
		if did != "" {
			c.driveID = did
		}
		if rid != "" {
			c.resourceDriveID = rid
		}
		c.stateMu.Unlock()
	}

	signed, err := Sign(privKey, devID, uid, 0)
	if err != nil {
		return &APIError{Message: "阿里云盘设备签名失败：" + err.Error()}
	}

	at, _, _ := c.currentTokensAndDevice()
	body := map[string]any{
		"deviceName": DeviceName,
		"modelName":  DeviceModel,
		"pubKey":     signed.PublicKey,
	}
	res, err := c.postJSON(ctx, c.apiBase+DeviceSessionPath, body, at, "", devID, signed.Signature, true)
	if err != nil {
		return err
	}
	if !asBool(res["result"]) {
		msg := strings.TrimSpace(asString(res["message"]))
		if msg == "" {
			msg = "服务端未返回 result=true"
		}
		return &APIError{Message: "阿里云盘设备会话创建失败：" + msg}
	}

	c.stateMu.Lock()
	c.deviceID = devID
	c.devicePrivateKey = privKey
	c.deviceSignature = signed.Signature
	c.deviceSessionExpiresAt = time.Now().UTC().Add(DeviceSessionTTL)
	snap := c.credentialSnapshotLocked()
	c.stateMu.Unlock()

	if credMutated {
		c.notifyCredentialChanged(snap)
	}
	return nil
}

// ---------------- 分享链路 ----------------

// GetShareToken 换取分享凭证 x-share-token（按 share_id + passcode 缓存）。
func (c *Client) GetShareToken(ctx context.Context, shareID, passcode string) (string, error) {
	sid := strings.TrimSpace(shareID)
	if sid == "" {
		return "", &APIError{Message: "阿里云盘分享 ID 为空"}
	}
	cacheKey := sid + "\x00" + passcode

	c.stateMu.RLock()
	if cached := c.shareTokens[cacheKey]; cached != "" {
		c.stateMu.RUnlock()
		return cached, nil
	}
	c.stateMu.RUnlock()

	body := map[string]any{
		"share_id":  sid,
		"share_pwd": passcode,
	}
	res, err := c.postJSON(ctx, c.apiBase+ShareTokenPath, body, "", "", "", "", false)
	if err != nil {
		return "", err
	}

	token := strings.TrimSpace(asString(res["share_token"]))
	if token == "" {
		msg := firstNonEmpty(asString(res["message"]), "未返回 share_token")
		code := asString(res["code"])
		hint := ""
		if strings.Contains(strings.ToLower(code), "notfound.sharelink") {
			hint = "（分享链接已失效、被取消，或 share_id 不正确）"
		} else if strings.Contains(strings.ToLower(msg), "password") || strings.Contains(msg, "密码") {
			hint = "（提取码不正确）"
		}
		return "", &APIError{
			Message: "阿里云盘获取分享凭证失败：" + msg + hint,
			Code:    code,
		}
	}

	c.stateMu.Lock()
	c.shareTokens[cacheKey] = token
	c.stateMu.Unlock()
	return token, nil
}

// ProbeShare 轻量三态探测阿里云盘分享有效性（仅换 share_token，网络错误绝不误判为 Invalid）。
func (c *Client) ProbeShare(ctx context.Context, ref provider.ShareRef) (provider.ShareProbeResult, error) {
	if strings.TrimSpace(ref.ShareID) == "" {
		return provider.ShareProbeResult{Status: provider.ShareProbeUnknown, Reason: "分享 ID 为空"}, nil
	}
	token, err := c.GetShareToken(ctx, ref.ShareID, ref.Passcode)
	if err != nil {
		var apiErr *APIError
		if errors.As(err, &apiErr) {
			return provider.ShareProbeResult{
				Status: provider.ShareProbeInvalid,
				Reason: describeProbeError(apiErr.Message),
			}, nil
		}
		return provider.ShareProbeResult{
			Status: provider.ShareProbeUnknown,
			Reason: "网络没通，暂时判断不了",
		}, nil
	}
	if token == "" {
		return provider.ShareProbeResult{
			Status: provider.ShareProbeInvalid,
			Reason: "链接已失效，或提取码不对",
		}, nil
	}
	return provider.ShareProbeResult{Status: provider.ShareProbeAlive}, nil
}

func normalizeRootParent(parentID string) string {
	p := strings.TrimSpace(parentID)
	if p == "" || p == "0" {
		return "root"
	}
	return p
}

// ListShare 自动翻页列出分享目录（/adrive/v2/file/list_by_share + next_marker）。
func (c *Client) ListShare(ctx context.Context, ref provider.ShareRef, parentFID string) ([]provider.FileEntry, error) {
	if strings.TrimSpace(ref.ShareID) == "" {
		return nil, &APIError{Message: "分享引用为空"}
	}
	shareToken, err := c.GetShareToken(ctx, ref.ShareID, ref.Passcode)
	if err != nil {
		return nil, err
	}
	return c.ListShareWithToken(ctx, ref.ShareID, shareToken, parentFID)
}

// ListShareWithToken 使用已取得的 share_token 自动翻页列出分享目录。
func (c *Client) ListShareWithToken(ctx context.Context, shareID, shareToken, parentFID string) ([]provider.FileEntry, error) {
	parent := normalizeRootParent(parentFID)
	marker := ""
	var merged []provider.FileEntry

	for page := 0; page < 100; page++ {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		body := map[string]any{
			"share_id":                shareID,
			"parent_file_id":          parent,
			"limit":                   SharePageSize,
			"marker":                  marker,
			"all":                     false,
			"fields":                  "*",
			"url_expire_sec":          DownloadURLExpireSec,
			"order_by":                "name",
			"order_direction":         "ASC",
			"image_thumbnail_process": "image/resize,w_160/format,jpeg",
			"image_url_process":       "image/resize,w_1920/format,jpeg",
			"video_thumbnail_process": "video/snapshot,t_1000,f_jpg,ar_auto,w_300",
		}
		res, err := c.postJSON(ctx, c.apiBase+ShareFileListPath, body, "", shareToken, "", "", false)
		if err != nil {
			return nil, err
		}
		items := asSlice(res["items"])
		if len(items) == 0 {
			break
		}
		for _, it := range items {
			merged = append(merged, normalizeEntry(it, true))
		}
		marker = strings.TrimSpace(asString(res["next_marker"]))
		if marker == "" {
			break
		}
	}
	return merged, nil
}

// ExpandShareTree 递归展开阿里云盘分享目录树，产出带安全相对路径的扁平文件清单。
func (c *Client) ExpandShareTree(ctx context.Context, ref provider.ShareRef, entries []provider.FileEntry) ([]ExpandedFile, error) {
	shareToken, err := c.GetShareToken(ctx, ref.ShareID, ref.Passcode)
	if err != nil {
		return nil, err
	}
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
			children, err := c.ListShareWithToken(ctx, ref.ShareID, shareToken, it.FID)
			if err != nil {
				return fmt.Errorf("展开阿里分享目录 %q 失败: %w", it.Name, err)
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

// ---------------- 分享取链：免转存 + 转存 /GeZi 自动兜底 ----------------

// GetShareDownloadLinks 双路径取分享直链：
//  1. 优先尝试免转存 POST /v2/file/get_share_link_download_url（不写入用户网盘）；
//  2. 若免转存返回 410 / 受限 / 无直链，自动降级至转存 /GeZi/t_<rand>（/adrive/v4/batch /file/copy +
//     /v2/async_task/get 轮询 + /v2/file/get_download_url），记录 StoredID 供终态 CleanupStored 清理；
//  3. 仍无直链时最后尝试按原 file_id 取自有盘直链。
//
// 🚨 返回的 OSS 直链下载时必须配合 ProfileFor(PanAliyun).Referer ("https://www.alipan.com/")。
func (c *Client) GetShareDownloadLinks(ctx context.Context, ref provider.ShareRef, files []provider.FileEntry) ([]provider.DownloadLink, error) {
	if strings.TrimSpace(ref.ShareID) == "" {
		return nil, &APIError{Message: "分享引用为空"}
	}
	if len(files) == 0 {
		return nil, nil
	}
	shareToken, err := c.GetShareToken(ctx, ref.ShareID, ref.Passcode)
	if err != nil {
		return nil, err
	}

	var (
		result  []provider.DownloadLink
		lastErr string
	)

	for _, f := range files {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		var (
			dlURL        string
			resHash      string
			resName      string
			resSize      int64
			storedFolder string
			freeErrMsg   string
		)

		// 1) 免转存路径
		freeBody := map[string]any{
			"share_id":   ref.ShareID,
			"file_id":    f.FID,
			"expire_sec": DownloadURLExpireSec,
		}
		freeRes, freeErr := c.postJSON(ctx, c.apiBase+ShareDownloadURLPath, freeBody, "", shareToken, "", "", false)
		if freeErr == nil && freeRes != nil {
			dlURL = firstNonEmpty(asString(freeRes["url"]), asString(freeRes["download_url"]))
			resHash = asString(freeRes["content_hash"])
			resName = asString(freeRes["name"])
			resSize = asInt64(freeRes["size"])
		} else if freeErr != nil {
			freeErrMsg = freeErr.Error()
		}

		// 2) 免转存失败（410/受限）-> 自动降级到转存 /GeZi + batch copy + async_task + get_download_url
		if dlURL == "" && c.IsLoggedIn() {
			savedURL, savedHash, folderID := c.saveShareFile(ctx, ref, f, shareToken)
			dlURL = savedURL
			if savedHash != "" {
				resHash = savedHash
			}
			storedFolder = folderID
		}

		// 3) 兜底：文件可能已在自己网盘
		if dlURL == "" && c.IsLoggedIn() {
			dlURL = c.tryOwnDriveDownloadURL(ctx, f.FID)
		}

		if dlURL == "" {
			if storedFolder != "" {
				_ = c.CleanupStored(ctx, []string{storedFolder})
			}
			msg := firstNonEmpty(c.LastSaveError(), freeErrMsg, "未返回下载地址")
			if c.LastSaveError() != "" && freeErrMsg != "" {
				msg = "免转存失败(" + freeErrMsg + ")；转存兜底也失败：" + c.LastSaveError()
			}
			lastErr = fmt.Sprintf("「%s」取直链失败：%s", f.Name, msg)
			continue
		}

		name := f.Name
		if name == "" {
			name = firstNonEmpty(resName, f.FID)
		}
		size := f.Size
		if size <= 0 {
			size = resSize
		}
		// 🚨 阿里 content_hash 为 SHA-1，绝不塞入 MD5 字段
		result = append(result, provider.DownloadLink{
			FID:         f.FID,
			DownloadURL: dlURL,
			Name:        name,
			Size:        size,
			MD5:         f.MD5,
			SHA1:        firstNonEmpty(f.SHA1, resHash),
			SHA256:      f.SHA256,
			StoredID:    storedFolder,
		})
	}

	if len(result) == 0 && lastErr != "" {
		return nil, &APIError{Message: lastErr}
	}
	return result, nil
}

// SaveAndGetLinks 显式走转存 /GeZi 路径取分享直链（不先试免转存），返回带 StoredID 的下载链接列表。
func (c *Client) SaveAndGetLinks(ctx context.Context, ref provider.ShareRef, files []provider.FileEntry) ([]provider.DownloadLink, error) {
	if strings.TrimSpace(ref.ShareID) == "" {
		return nil, &APIError{Message: "分享引用为空"}
	}
	if len(files) == 0 {
		return nil, nil
	}
	shareToken, err := c.GetShareToken(ctx, ref.ShareID, ref.Passcode)
	if err != nil {
		return nil, err
	}

	var (
		result  []provider.DownloadLink
		lastErr string
	)
	for _, f := range files {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		dlURL, savedHash, folderID := c.saveShareFile(ctx, ref, f, shareToken)
		if dlURL == "" {
			if folderID != "" {
				_ = c.CleanupStored(ctx, []string{folderID})
			}
			lastErr = fmt.Sprintf("「%s」转存下载失败：%s", f.Name, firstNonEmpty(c.LastSaveError(), "未返回下载地址"))
			continue
		}
		result = append(result, provider.DownloadLink{
			FID:         f.FID,
			DownloadURL: dlURL,
			Name:        firstNonEmpty(f.Name, f.FID),
			Size:        f.Size,
			MD5:         f.MD5,
			SHA1:        firstNonEmpty(f.SHA1, savedHash),
			SHA256:      f.SHA256,
			StoredID:    folderID,
		})
	}
	if len(result) == 0 && lastErr != "" {
		return nil, &APIError{Message: lastErr}
	}
	return result, nil
}

func (c *Client) saveShareFile(ctx context.Context, ref provider.ShareRef, file provider.FileEntry, shareToken string) (dlURL, contentHash, folderID string) {
	c.setLastSaveErr("")
	if err := c.EnsureAccessToken(ctx); err != nil {
		c.setLastSaveErr("刷新登录态失败：" + err.Error())
		return "", "", ""
	}
	if c.OwnDriveID() == "" {
		_, _, _ = c.Validate(ctx)
	}
	driveID, err := c.requireOwnDriveID()
	if err != nil {
		c.setLastSaveErr(err.Error())
		return "", "", ""
	}
	if err := c.EnsureDeviceSession(ctx); err != nil {
		c.setLastSaveErr("建立设备会话失败：" + err.Error())
		return "", "", ""
	}

	// ① 确保根目录下固定 GeZi 中转目录存在
	parentFID, err := c.ensureRootFolder(ctx, TransitFolderName)
	if err != nil || parentFID == "" {
		if err != nil {
			c.setLastSaveErr("创建 GeZi 中转目录失败：" + err.Error())
		} else {
			c.setLastSaveErr("无法创建 GeZi 中转目录")
		}
		return "", "", ""
	}

	// ② 在 GeZi 下建隔离任务子目录（终态仅清理此子目录，保留根目录 GeZi）
	subName := "t_" + newRandomHex(6)
	at, devID, devSig := c.currentTokensAndDevice()
	mkBody := map[string]any{
		"drive_id":        driveID,
		"parent_file_id":  parentFID,
		"name":            subName,
		"type":            "folder",
		"check_name_mode": "refuse",
	}
	mkRes, err := c.postJSON(ctx, c.apiBase+FileCreateWithFoldersPath, mkBody, at, "", devID, devSig, true)
	if err != nil {
		c.setLastSaveErr("创建临时子目录失败：" + err.Error())
		return "", "", ""
	}
	folderID = strings.TrimSpace(asString(mkRes["file_id"]))
	if folderID == "" {
		c.setLastSaveErr("创建临时子目录失败：" + describeObjError(mkRes))
		return "", "", ""
	}

	// ③ 通过 /adrive/v4/batch 内嵌 /file/copy 转存分享文件并等待 async_task
	cpBody := map[string]any{
		"share_id":          ref.ShareID,
		"file_id":           file.FID,
		"to_drive_id":       driveID,
		"to_parent_file_id": folderID,
		"auto_rename":       true,
	}
	cpRes, err := c.postBatch(ctx, BatchInnerFileCopyPath, cpBody, shareToken)
	if err != nil {
		c.setLastSaveErr("批量转存失败：" + err.Error())
		return "", "", folderID
	}
	savedID := strings.TrimSpace(asString(cpRes["file_id"]))

	// ④ 轮询临时目录等待文件可见（首轮 0 延迟）
	var finalID string
	for attempt := 0; attempt < 15 && finalID == ""; attempt++ {
		if attempt > 0 {
			if err := sleepWithContext(ctx, c.savePollInterval); err != nil {
				c.setLastSaveErr("转存等待被取消")
				return "", "", folderID
			}
		}
		entries, listErr := c.ListOwnDir(ctx, folderID)
		if listErr != nil {
			continue
		}
		for _, e := range entries {
			if e.IsDir {
				continue
			}
			if savedID != "" && e.FID == savedID {
				finalID = e.FID
				contentHash = e.SHA1
				break
			}
			if savedID == "" && e.Name == file.Name {
				finalID = e.FID
				contentHash = e.SHA1
				break
			}
		}
		if finalID == "" && len(entries) > 0 {
			for _, e := range entries {
				if !e.IsDir {
					finalID = e.FID
					contentHash = e.SHA1
					break
				}
			}
		}
	}
	if finalID == "" && savedID != "" {
		finalID = savedID
	}
	if finalID == "" {
		c.setLastSaveErr("转存后在临时目录未找到目标文件")
		return "", "", folderID
	}

	// ⑤ 取自有盘直链（expire_sec=14400）
	at, devID, devSig = c.currentTokensAndDevice()
	dlBody := map[string]any{
		"drive_id":   driveID,
		"file_id":    finalID,
		"expire_sec": DownloadURLExpireSec,
	}
	dlRes, err := c.postJSON(ctx, c.apiBase+OwnDownloadURLPath, dlBody, at, "", devID, devSig, true)
	if err != nil {
		c.setLastSaveErr("转存成功但取自有盘直链失败：" + err.Error())
		return "", "", folderID
	}
	dlURL = firstNonEmpty(asString(dlRes["url"]), asString(dlRes["download_url"]))
	if dlURL == "" {
		c.setLastSaveErr("转存成功但直链为空：" + describeObjError(dlRes))
		return "", "", folderID
	}
	if contentHash == "" {
		contentHash = asString(dlRes["content_hash"])
	}
	return dlURL, contentHash, folderID
}

func (c *Client) ensureRootFolder(ctx context.Context, name string) (string, error) {
	if found := c.findRootFolder(ctx, name); found != "" {
		return found, nil
	}
	driveID, err := c.requireOwnDriveID()
	if err != nil {
		return "", err
	}
	at, devID, devSig := c.currentTokensAndDevice()
	mkBody := map[string]any{
		"drive_id":        driveID,
		"parent_file_id":  "root",
		"name":            name,
		"type":            "folder",
		"check_name_mode": "refuse",
	}
	mkRes, err := c.postJSON(ctx, c.apiBase+FileCreateWithFoldersPath, mkBody, at, "", devID, devSig, true)
	if err == nil {
		if fid := strings.TrimSpace(asString(mkRes["file_id"])); fid != "" {
			return fid, nil
		}
	}
	// 并发创建同名目录冲突时回查一次根目录
	if found := c.findRootFolder(ctx, name); found != "" {
		return found, nil
	}
	if err != nil {
		return "", err
	}
	return "", &APIError{Message: "创建中转目录未返回 file_id"}
}

func (c *Client) findRootFolder(ctx context.Context, name string) string {
	driveID := c.OwnDriveID()
	if driveID == "" {
		return ""
	}
	at, devID, devSig := c.currentTokensAndDevice()
	body := map[string]any{
		"drive_id":        driveID,
		"parent_file_id":  "root",
		"limit":           100,
		"order_by":        "name",
		"order_direction": "ASC",
	}
	res, err := c.postJSON(ctx, c.apiBase+OwnFileListPath, body, at, "", devID, devSig, true)
	if err != nil || res == nil {
		return ""
	}
	for _, raw := range asSlice(res["items"]) {
		it := asMap(raw)
		if it == nil {
			continue
		}
		if asString(it["name"]) == name && strings.EqualFold(asString(it["type"]), "folder") {
			return strings.TrimSpace(asString(it["file_id"]))
		}
	}
	return ""
}

func (c *Client) postBatch(ctx context.Context, innerPath string, innerBody map[string]any, shareToken string) (map[string]any, error) {
	reqItem := map[string]any{
		"id":      "0",
		"method":  "POST",
		"url":     innerPath,
		"headers": map[string]any{"Content-Type": "application/json"},
		"body":    innerBody,
	}
	batchBody := map[string]any{
		"resource": "file",
		"requests": []any{reqItem},
	}
	at, devID, devSig := c.currentTokensAndDevice()
	batchRes, err := c.postJSON(ctx, c.apiBase+BatchPath, batchBody, at, shareToken, devID, devSig, true)
	if err != nil {
		return nil, err
	}
	replies := asSlice(batchRes["responses"])
	if len(replies) == 0 {
		return nil, &APIError{Message: "阿里批量接口未返回 responses：" + describeObjError(batchRes)}
	}
	reply := asMap(replies[0])
	status := asInt64(reply["status"])
	innerRes := asMap(reply["body"])
	if status < 200 || status >= 300 {
		return nil, &APIError{
			Message:    fmt.Sprintf("阿里批量操作失败（HTTP %d）：%s", status, describeObjError(innerRes)),
			HTTPStatus: int(status),
		}
	}
	if err := c.waitAsyncTask(ctx, innerRes); err != nil {
		return nil, err
	}
	return innerRes, nil
}

func (c *Client) waitAsyncTask(ctx context.Context, body map[string]any) error {
	taskID := strings.TrimSpace(asString(body["async_task_id"]))
	if taskID == "" {
		return nil
	}
	for attempt := 0; attempt < 80; attempt++ {
		if err := ctx.Err(); err != nil {
			return err
		}
		if attempt > 0 {
			if err := sleepWithContext(ctx, c.asyncPollInterval); err != nil {
				return err
			}
		}
		at, devID, devSig := c.currentTokensAndDevice()
		res, err := c.postJSON(ctx, c.apiBase+AsyncTaskGetPath, map[string]any{"async_task_id": taskID}, at, "", devID, devSig, true)
		if err != nil {
			return err
		}
		state := strings.ToLower(strings.TrimSpace(asString(res["state"])))
		if state == "succeed" || state == "success" {
			return nil
		}
		if state == "failed" || state == "fail" || state == "cancelled" {
			return &APIError{
				Message: "阿里异步任务失败：" + firstNonEmpty(asString(res["message"]), state),
			}
		}
	}
	return &APIError{Message: "阿里转存任务长时间未完成（异步任务超时）"}
}

func (c *Client) tryOwnDriveDownloadURL(ctx context.Context, fileID string) string {
	if c.OwnDriveID() == "" {
		return ""
	}
	if err := c.EnsureAccessToken(ctx); err != nil {
		return ""
	}
	at, devID, devSig := c.currentTokensAndDevice()
	body := map[string]any{
		"drive_id":   c.OwnDriveID(),
		"file_id":    fileID,
		"expire_sec": DownloadURLExpireSec,
	}
	res, err := c.postJSON(ctx, c.apiBase+OwnDownloadURLPath, body, at, "", devID, devSig, true)
	if err != nil || res == nil {
		return ""
	}
	return firstNonEmpty(asString(res["url"]), asString(res["download_url"]))
}

// ---------------- 自有网盘浏览、容量、下载与清理 ----------------

// GetSpace 查询阿里云盘容量用量（/v2/databox/get_personal_info，强制携带设备签名）。
func (c *Client) GetSpace(ctx context.Context) (provider.SpaceInfo, error) {
	if err := c.EnsureDeviceSession(ctx); err != nil {
		c.setLastErr("容量获取失败：" + err.Error())
		return provider.SpaceInfo{}, err
	}
	at, devID, devSig := c.currentTokensAndDevice()
	res, err := c.postJSON(ctx, c.apiBase+SpaceInfoPath, map[string]any{}, at, "", devID, devSig, true)
	if err != nil {
		c.setLastErr("容量获取失败：" + err.Error())
		return provider.SpaceInfo{}, err
	}
	spaceMap := asMap(res["personal_space_info"])
	if spaceMap == nil {
		spaceMap = res
	}
	info := provider.SpaceInfo{
		Used:  asInt64(spaceMap["used_size"]),
		Total: asInt64(spaceMap["total_size"]),
	}
	if info.Total > 0 {
		c.setLastErr("")
	}
	return info, nil
}

// ListOwnDir 列出自己网盘指定目录（/adrive/v3/file/list，单页 200 条 + next_marker 自动翻页，强制设备签名）。
// 自动使用 OwnDriveID（资源盘优先，回退备份盘）。
func (c *Client) ListOwnDir(ctx context.Context, parentID string) ([]provider.FileEntry, error) {
	if c.OwnDriveID() == "" {
		if _, _, err := c.Validate(ctx); err != nil {
			return nil, err
		}
	}
	driveID, err := c.requireOwnDriveID()
	if err != nil {
		return nil, err
	}
	return c.ListOwnDirInDrive(ctx, driveID, parentID)
}

// ListOwnDirInDrive 列出指定盘 ID（资源盘或备份盘）下的目录内容。
func (c *Client) ListOwnDirInDrive(ctx context.Context, driveID, parentID string) ([]provider.FileEntry, error) {
	if strings.TrimSpace(driveID) == "" {
		return nil, &APIError{Message: "阿里云盘 drive_id 为空"}
	}
	if err := c.EnsureDeviceSession(ctx); err != nil {
		return nil, err
	}

	parent := normalizeRootParent(parentID)
	marker := ""
	var result []provider.FileEntry

	for page := 0; page < 200; page++ {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		body := map[string]any{
			"drive_id":        driveID,
			"parent_file_id":  parent,
			"limit":           OwnPageSize,
			"all":             false,
			"fields":          "*",
			"url_expire_sec":  DownloadURLExpireSec,
			"order_by":        "name",
			"order_direction": "ASC",
		}
		if marker != "" {
			body["marker"] = marker
		}
		at, devID, devSig := c.currentTokensAndDevice()
		res, err := c.postJSON(ctx, c.apiBase+OwnFileListPath, body, at, "", devID, devSig, true)
		if err != nil {
			return nil, err
		}
		for _, it := range asSlice(res["items"]) {
			result = append(result, normalizeEntry(it, false))
		}
		marker = strings.TrimSpace(asString(res["next_marker"]))
		if marker == "" {
			break
		}
	}
	return result, nil
}

// ExpandOwnTree 递归展开自己网盘中选中的文件/文件夹（默认资源盘优先）。
func (c *Client) ExpandOwnTree(ctx context.Context, entries []provider.FileEntry) ([]ExpandedFile, error) {
	if c.OwnDriveID() == "" {
		if _, _, err := c.Validate(ctx); err != nil {
			return nil, err
		}
	}
	driveID, err := c.requireOwnDriveID()
	if err != nil {
		return nil, err
	}
	return c.ExpandOwnTreeInDrive(ctx, driveID, entries)
}

// ExpandOwnTreeInDrive 递归展开指定盘 ID（资源盘或备份盘）中选中的文件/文件夹。
func (c *Client) ExpandOwnTreeInDrive(ctx context.Context, driveID string, entries []provider.FileEntry) ([]ExpandedFile, error) {
	if strings.TrimSpace(driveID) == "" {
		var err error
		driveID, err = c.requireOwnDriveID()
		if err != nil {
			return nil, err
		}
	}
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
			children, err := c.ListOwnDirInDrive(ctx, driveID, it.FID)
			if err != nil {
				return fmt.Errorf("展开阿里网盘目录 %q 失败: %w", it.Name, err)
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

// GetOwnDownloadLinks 取自己网盘内文件的 OSS 直链（expire_sec=14400，默认资源盘优先）。
func (c *Client) GetOwnDownloadLinks(ctx context.Context, files []provider.FileEntry) ([]provider.DownloadLink, error) {
	if len(files) == 0 {
		return nil, nil
	}
	if err := c.EnsureAccessToken(ctx); err != nil {
		return nil, err
	}
	if c.OwnDriveID() == "" {
		if _, _, err := c.Validate(ctx); err != nil {
			return nil, err
		}
	}
	driveID, err := c.requireOwnDriveID()
	if err != nil {
		return nil, err
	}
	return c.GetOwnDownloadLinksInDrive(ctx, driveID, files)
}

// GetOwnDownloadLinksInDrive 取指定盘 ID（资源盘或备份盘）内文件的 OSS 直链（expire_sec=14400）。
func (c *Client) GetOwnDownloadLinksInDrive(ctx context.Context, driveID string, files []provider.FileEntry) ([]provider.DownloadLink, error) {
	if len(files) == 0 {
		return nil, nil
	}
	if err := c.EnsureAccessToken(ctx); err != nil {
		return nil, err
	}
	driveID = strings.TrimSpace(driveID)
	if driveID == "" {
		if c.OwnDriveID() == "" {
			if _, _, err := c.Validate(ctx); err != nil {
				return nil, err
			}
		}
		var err error
		driveID, err = c.requireOwnDriveID()
		if err != nil {
			return nil, err
		}
	}
	// 尽力附带设备签名（若尚未建会话则尝试建立）
	_ = c.EnsureDeviceSession(ctx)

	var result []provider.DownloadLink
	for _, f := range files {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		at, devID, devSig := c.currentTokensAndDevice()
		body := map[string]any{
			"drive_id":   driveID,
			"file_id":    f.FID,
			"expire_sec": DownloadURLExpireSec,
		}
		res, err := c.postJSON(ctx, c.apiBase+OwnDownloadURLPath, body, at, "", devID, devSig, true)
		if err != nil {
			return nil, err
		}
		u := firstNonEmpty(asString(res["url"]), asString(res["download_url"]))
		if u == "" {
			continue
		}
		result = append(result, provider.DownloadLink{
			FID:         f.FID,
			DownloadURL: u,
			Name:        f.Name,
			Size:        f.Size,
			MD5:         f.MD5,
			SHA1:        firstNonEmpty(f.SHA1, asString(res["content_hash"])),
			SHA256:      f.SHA256,
		})
	}
	return result, nil
}

// CleanupStored 下载终态后清理临时转存子目录（移入回收站 /v2/recyclebin/trash；永不删除 root；失败仅记录不中断主流程）。
func (c *Client) CleanupStored(ctx context.Context, storedIDs []string) error {
	if len(storedIDs) == 0 {
		return nil
	}
	if err := c.EnsureAccessToken(ctx); err != nil {
		c.setLastErr("清理转存临时文件失败：" + err.Error())
		return nil
	}
	driveID, err := c.requireOwnDriveID()
	if err != nil {
		c.setLastErr("清理转存临时文件失败：" + err.Error())
		return nil
	}
	for _, id := range storedIDs {
		id = strings.TrimSpace(id)
		if id == "" || id == "root" {
			continue
		}
		at, devID, devSig := c.currentTokensAndDevice()
		body := map[string]any{
			"drive_id": driveID,
			"file_id":  id,
		}
		if _, err := c.postJSON(ctx, c.apiBase+RecyclebinTrashPath, body, at, "", devID, devSig, true); err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			c.setLastErr("清理转存临时文件失败：" + err.Error())
		}
	}
	return nil
}

// DeleteFiles 将指定文件逐个移入回收站（/v2/recyclebin/trash），汇总所有失败项并报错。
func (c *Client) DeleteFiles(ctx context.Context, fileIDs []string) error {
	if len(fileIDs) == 0 {
		return nil
	}
	if err := c.EnsureAccessToken(ctx); err != nil {
		return err
	}
	driveID, err := c.requireOwnDriveID()
	if err != nil {
		return err
	}
	var (
		failed   int
		firstErr error
	)
	for _, id := range fileIDs {
		id = strings.TrimSpace(id)
		if id == "" || id == "root" {
			continue
		}
		at, devID, devSig := c.currentTokensAndDevice()
		body := map[string]any{
			"drive_id": driveID,
			"file_id":  id,
		}
		if _, err := c.postJSON(ctx, c.apiBase+RecyclebinTrashPath, body, at, "", devID, devSig, true); err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			failed++
			if firstErr == nil {
				firstErr = err
			}
		}
	}
	if failed > 0 {
		return &APIError{
			Message: fmt.Sprintf("阿里云盘删除失败 %d/%d 项：%v", failed, len(fileIDs), firstErr),
		}
	}
	return nil
}

func (c *Client) Close() error { return nil }

// ---------------- HTTP 传输层（含 401 单飞刷新与 429/BlockException 退避重试） ----------------

func (c *Client) postJSON(
	ctx context.Context,
	targetURL string,
	body any,
	accessToken string,
	shareToken string,
	deviceID string,
	signature string,
	allowTokenRefresh bool,
) (map[string]any, error) {
	payload, err := json.Marshal(body)
	if err != nil {
		return nil, fmt.Errorf("aliyun: marshal request body: %w", err)
	}

	refreshedOnce := false
	for attempt := 1; ; attempt++ {
		if err := ctx.Err(); err != nil {
			return nil, err
		}

		headers := map[string]string{
			"User-Agent":      provider.ProfileFor(provider.PanAliyun).APIUserAgent,
			"Content-Type":    "application/json",
			"Accept":          "application/json, text/plain, */*",
			"Accept-Language": "zh-CN,zh;q=0.9,en;q=0.8",
			"Referer":         APIReferer,
			"Origin":          APIOrigin,
			"Cache-Control":   "no-cache",
			"Sec-Fetch-Dest":  "empty",
			"Sec-Fetch-Mode":  "cors",
			"Sec-Fetch-Site":  "same-site",
		}
		if accessToken != "" {
			headers["Authorization"] = "Bearer " + accessToken
		}
		if shareToken != "" {
			headers[ShareTokenHeader] = shareToken
		}
		if deviceID != "" {
			headers["X-Device-Id"] = deviceID
			headers["X-Canary"] = Canary
			headers["X-Request-Id"] = newRandomHex(16)
			if signature != "" {
				headers["X-Signature"] = signature
			}
		}

		resp, err := c.transport.Do(ctx, tlstransport.Request{
			Method:  http.MethodPost,
			URL:     targetURL,
			Headers: headers,
			Body:    payload,
			Timeout: c.requestTimeout,
		})
		if err != nil {
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			// 保留底层网络 error（非 *APIError），使 ProbeShare 可正确判为 Unknown
			return nil, fmt.Errorf("网络请求失败: %w", err)
		}

		if resp.StatusCode < 200 || resp.StatusCode >= 300 {
			var errObj map[string]any
			_ = json.Unmarshal(resp.Body, &errObj)
			emsg := asString(errObj["message"])
			ecode := asString(errObj["code"])

			tokenRejected := resp.StatusCode == http.StatusUnauthorized ||
				(resp.StatusCode == http.StatusForbidden && strings.Contains(strings.ToLower(ecode), "token"))
			if tokenRejected && !refreshedOnce && allowTokenRefresh && accessToken != "" {
				refreshedOnce = true
				// 仅当缓存令牌仍等于本次失效令牌时才作废，避免并发冲掉同伴刚换好的新令牌
				c.stateMu.Lock()
				if c.accessToken == accessToken {
					c.accessToken = ""
					c.accessTokenExpiresAt = time.Time{}
				}
				c.stateMu.Unlock()

				if rerr := c.EnsureAccessToken(ctx); rerr == nil {
					accessToken = c.AccessToken()
					continue
				}
			}

			retriable := resp.StatusCode == http.StatusTooManyRequests ||
				resp.StatusCode >= 500 ||
				strings.Contains(strings.ToLower(ecode), "blockexception")
			if retriable && attempt < c.maxAttempts {
				delay := c.retryBackoffBase * time.Duration(1<<(attempt-1))
				if serr := sleepWithContext(ctx, delay); serr != nil {
					return nil, serr
				}
				continue
			}

			if retriable {
				return nil, &APIError{
					Message:    fmt.Sprintf("阿里云盘限流（%s）：%s。稍等一会儿再试", ecode, firstNonEmpty(emsg, "请求过于频繁")),
					Code:       ecode,
					HTTPStatus: resp.StatusCode,
				}
			}
			if emsg != "" {
				return nil, &APIError{
					Message:    fmt.Sprintf("阿里云盘返回错误（%s）：%s", ecode, emsg),
					Code:       ecode,
					HTTPStatus: resp.StatusCode,
				}
			}
			return nil, &APIError{
				Message:    fmt.Sprintf("阿里云盘接口返回 HTTP %d：%s", resp.StatusCode, truncate(string(resp.Body), 200)),
				Code:       ecode,
				HTTPStatus: resp.StatusCode,
			}
		}

		var parsed map[string]any
		if err := json.Unmarshal(resp.Body, &parsed); err != nil {
			// /v2/recyclebin/trash 等 204/空体接口允许返回空 map
			if len(strings.TrimSpace(string(resp.Body))) == 0 {
				return map[string]any{}, nil
			}
			return nil, &APIError{
				Message:    "阿里云盘接口返回无法解析：" + truncate(string(resp.Body), 200),
				HTTPStatus: resp.StatusCode,
			}
		}
		return parsed, nil
	}
}

// ---------------- 内部工具 ----------------

func (c *Client) setLastErr(msg string) {
	c.stateMu.Lock()
	c.lastError = msg
	c.stateMu.Unlock()
}

func (c *Client) setLastSaveErr(msg string) {
	c.stateMu.Lock()
	c.lastSaveError = msg
	c.stateMu.Unlock()
}

func normalizeEntry(raw any, isShare bool) provider.FileEntry {
	d := asMap(raw)
	if d == nil {
		return provider.FileEntry{}
	}
	typ := asString(d["type"])
	fid := asString(d["file_id"])
	tok := ""
	if isShare {
		tok = fid
	}
	return provider.FileEntry{
		FID:   fid,
		Name:  asString(d["name"]),
		Size:  asInt64(d["size"]),
		IsDir: strings.EqualFold(typ, "folder"),
		Token: tok,
		// 阿里云盘 content_hash 为 SHA-1，绝不误填到 MD5
		SHA1: asString(d["content_hash"]),
	}
}

func describeProbeError(msg string) string {
	low := strings.ToLower(msg)
	if strings.Contains(msg, "提取码") || strings.Contains(msg, "密码") || strings.Contains(low, "password") {
		return "提取码不对"
	}
	if strings.Contains(msg, "失效") || strings.Contains(msg, "取消") || strings.Contains(msg, "不存在") || strings.Contains(low, "notfound") {
		return "链接已失效"
	}
	return "链接已失效或提取码不对"
}

func describeObjError(res map[string]any) string {
	if len(res) == 0 {
		return "无响应"
	}
	msg := asString(res["message"])
	code := asString(res["code"])
	if msg != "" && code != "" {
		return msg + "（" + code + "）"
	}
	if msg != "" {
		return msg
	}
	if code != "" {
		return code
	}
	raw, _ := json.Marshal(res)
	return truncate(string(raw), 240)
}

func newRandomHex(byteLen int) string {
	buf := make([]byte, byteLen)
	_, _ = rand.Read(buf)
	return hex.EncodeToString(buf)
}

func sleepWithContext(ctx context.Context, d time.Duration) error {
	if d <= 0 {
		return ctx.Err()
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
