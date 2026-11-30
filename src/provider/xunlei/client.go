// GeZi-Web —— 多网盘高并发下载器
// Copyright (C) 2026  GeZi contributors
// SPDX-License-Identifier: AGPL-3.0-or-later

package xunlei

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"path"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"gezi/core/pathutil"
	"gezi/core/redact"
	"gezi/core/tlstransport"
	"gezi/provider"
)

const maxSharePassTokens = 256

// ClientOptions 配置迅雷云盘客户端的凭据、端点与凭据变更回调。
type ClientOptions struct {
	PanToken            string
	RefreshToken        string
	CaptchaToken        string
	DeviceID            string
	AltDeviceID         string
	UserID              string
	Transport           *tlstransport.Transport
	APIBase             string
	AuthBase            string
	RequestTimeout      time.Duration
	RestorePollInterval time.Duration // 异步转存任务轮询间隔（默认 500ms）
	OnCredentialChanged func(cred provider.Credential)
}

// Client 为迅雷云盘全功能客户端（对照 XunleiClient.cs 全篇）。
type Client struct {
	transport           *tlstransport.Transport
	apiBase             string
	authBase            string
	requestTimeout      time.Duration
	restorePollInterval time.Duration
	onCredentialChanged func(provider.Credential)

	captchaGate chan struct{}
	tokenGate   chan struct{}

	stateMu         sync.RWMutex
	panToken        string
	refreshToken    string
	captchaToken    string
	deviceID        string
	altDeviceID     string
	clientID        string
	userID          string
	accountName     string
	avatarURL       string
	lastError       string
	lastCaptchaErr  string
	sharePassTokens map[string]string
}

// NewClient 创建迅雷云盘客户端实例。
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
	reqTimeout := opts.RequestTimeout
	if reqTimeout <= 0 {
		reqTimeout = 60 * time.Second
	}
	pollInt := opts.RestorePollInterval
	if pollInt <= 0 {
		pollInt = 500 * time.Millisecond
	}

	panTok := strings.TrimSpace(opts.PanToken)
	uid := strings.TrimSpace(opts.UserID)
	if uid == "" && panTok != "" {
		uid = ExtractJWTUserID(panTok)
	}

	return &Client{
		transport:           tr,
		apiBase:             apiBase,
		authBase:            authBase,
		requestTimeout:      reqTimeout,
		restorePollInterval: pollInt,
		onCredentialChanged: opts.OnCredentialChanged,
		captchaGate:         make(chan struct{}, 1),
		tokenGate:           make(chan struct{}, 1),
		panToken:            panTok,
		refreshToken:        strings.TrimSpace(opts.RefreshToken),
		captchaToken:        strings.TrimSpace(opts.CaptchaToken),
		deviceID:            strings.TrimSpace(opts.DeviceID),
		altDeviceID:         strings.TrimSpace(opts.AltDeviceID),
		clientID:            ExtractJWTClientID(panTok),
		userID:              uid,
		sharePassTokens:     make(map[string]string),
	}
}

// ---------------- 状态访问器 ----------------

func (c *Client) Kind() provider.PanKind           { return provider.PanXunlei }
func (c *Client) DisplayName() string              { return provider.PanXunlei.DisplayName() }
func (c *Client) Capabilities() provider.Capabilities { return provider.CapabilitiesOf(provider.PanXunlei) }

func (c *Client) IsLoggedIn() bool {
	c.stateMu.RLock()
	defer c.stateMu.RUnlock()
	return c.panToken != "" || c.refreshToken != ""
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

func (c *Client) PanToken() string {
	c.stateMu.RLock()
	defer c.stateMu.RUnlock()
	return c.panToken
}

func (c *Client) RefreshToken() string {
	c.stateMu.RLock()
	defer c.stateMu.RUnlock()
	return c.refreshToken
}

func (c *Client) CaptchaToken() string {
	c.stateMu.RLock()
	defer c.stateMu.RUnlock()
	return c.captchaToken
}

func (c *Client) DeviceID() string {
	c.stateMu.RLock()
	defer c.stateMu.RUnlock()
	return c.deviceID
}

func (c *Client) AltDeviceID() string {
	c.stateMu.RLock()
	defer c.stateMu.RUnlock()
	return c.altDeviceID
}

func (c *Client) UserID() string {
	c.stateMu.RLock()
	defer c.stateMu.RUnlock()
	return c.userID
}

func (c *Client) ResolveClientID() string {
	c.stateMu.RLock()
	cid := c.clientID
	tok := c.panToken
	c.stateMu.RUnlock()
	if cid != "" {
		return cid
	}
	return ExtractJWTClientID(tok)
}

func (c *Client) IsAppToken() bool {
	return c.ResolveClientID() == AppClientID
}

// CredentialSnapshot 返回当前完整加密持久化凭据快照。
func (c *Client) CredentialSnapshot() provider.Credential {
	c.stateMu.RLock()
	defer c.stateMu.RUnlock()
	return c.credentialSnapshotLocked()
}

func (c *Client) credentialSnapshotLocked() provider.Credential {
	return provider.Credential{
		XunleiPanToken:     c.panToken,
		XunleiRefreshToken: c.refreshToken,
		XunleiCaptchaToken: c.captchaToken,
		XunleiDeviceID:     c.deviceID,
		XunleiAltDeviceID:  c.altDeviceID,
		XunleiUserID:       c.userID,
	}
}

func (c *Client) notifyCredentialChanged(cred provider.Credential) {
	if c.onCredentialChanged == nil {
		return
	}
	defer func() { _ = recover() }()
	c.onCredentialChanged(cred)
}

// ---------------- 校验与空间容量 ----------------

// Validate 校验迅雷登录态：调用 GET /drive/v1/about 获取昵称与头像；
// 若 /about 因附加风控报 captcha 错误则降级通过列根目录交叉验证，避免误杀有效 pan_token。
func (c *Client) Validate(ctx context.Context) (bool, string, error) {
	if !c.IsLoggedIn() {
		err := &APIError{Message: "迅雷云盘未登录：缺少 pan_token"}
		c.setLastErr(err.Error())
		return false, "", err
	}
	if c.PanToken() == "" && c.RefreshToken() != "" {
		if err := c.RefreshTokenNow(ctx); err != nil {
			c.setLastErr(err.Error())
			return false, "", err
		}
	}

	res, err := c.getJSON(ctx, c.apiBase+AboutPath, c.fileQuery())
	if err != nil {
		if ctx.Err() != nil {
			return false, "", ctx.Err()
		}
		msg := err.Error()
		if strings.Contains(strings.ToLower(msg), "captcha") || strings.Contains(msg, "验证码") {
			if _, lerr := c.ListOwnDir(ctx, ""); lerr == nil {
				c.stateMu.Lock()
				if c.accountName == "" {
					c.accountName = "迅雷用户"
				}
				nick := c.accountName
				c.lastError = ""
				c.stateMu.Unlock()
				return true, nick, nil
			}
		}
		c.setLastErr(msg)
		return false, "", err
	}

	userObj := asMap(res["user"])
	name := firstNonEmpty(
		asString(res["name"]),
		asString(res["nick_name"]),
		asString(res["user_name"]),
		asString(userObj["name"]),
		asString(userObj["nick_name"]),
		asString(userObj["user_name"]),
	)
	errStr := firstNonEmpty(asString(res["error_description"]), asString(res["error"]))
	if errStr != "" && name == "" {
		c.setLastErr(errStr)
		return false, "", &APIError{Message: errStr}
	}

	avatar := firstNonEmpty(
		asString(res["icon"]),
		asString(res["avatar"]),
		asString(res["avatar_url"]),
		asString(res["portrait"]),
		asString(userObj["icon"]),
		asString(userObj["avatar"]),
		asString(userObj["avatar_url"]),
		asString(userObj["portrait"]),
	)
	if name == "" {
		name = "迅雷用户"
	}

	c.stateMu.Lock()
	c.accountName = name
	if avatar != "" {
		c.avatarURL = avatar
	}
	c.lastError = ""
	c.stateMu.Unlock()
	return true, name, nil
}

// GetSpace 查询迅雷云盘空间容量（GET /drive/v1/about，兼容字符串数字 quota.limit/usage 与 quotas 兜底）。
func (c *Client) GetSpace(ctx context.Context) (provider.SpaceInfo, error) {
	if !c.IsLoggedIn() {
		return provider.SpaceInfo{}, nil
	}
	res, err := c.getJSON(ctx, c.apiBase+AboutPath, c.fileQuery())
	if err != nil {
		c.setLastErr("容量获取失败：" + err.Error())
		return provider.SpaceInfo{}, err
	}

	quota := asMap(res["quota"])
	total := asInt64(quota["limit"])
	used := asInt64(quota["usage"])
	if total <= 0 {
		total = asInt64(res["space"])
	}
	if used <= 0 {
		used = asInt64(res["space_used"])
	}
	if total <= 0 {
		if quotas := asMap(res["quotas"]); len(quotas) > 0 {
			for _, raw := range quotas {
				qm := asMap(raw)
				ql := asInt64(qm["limit"])
				if ql > 0 {
					total += ql
					used += asInt64(qm["usage"])
				}
			}
		}
	}
	return provider.SpaceInfo{Total: total, Used: used}, nil
}

// ---------------- 分享双接口浏览、探测与展开 ----------------

// ListShare 列出迅雷分享目录：
//   - 根目录（"" 或 "0"）走 GET /drive/v1/share，校验 share_status 并缓存 pass_code_token；
//   - 子目录走 GET /drive/v1/share/detail，自动预热 pass_code_token 并按 next_page_token 翻页。
func (c *Client) ListShare(ctx context.Context, ref provider.ShareRef, parentFID string) ([]provider.FileEntry, error) {
	if strings.TrimSpace(ref.ShareID) == "" {
		return nil, &APIError{Message: "迅雷分享 ID 为空"}
	}

	parent := normalizeParentID(parentFID)
	isRoot := parent == ""

	var (
		merged    []provider.FileEntry
		seenIDs   = make(map[string]struct{})
		pageToken string
	)

	for page := 0; page < 100; page++ {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		query := c.fileQuery()
		query["share_id"] = ref.ShareID
		query["limit"] = strconv.Itoa(PageSize)
		query["page_token"] = pageToken

		var targetURL string
		if isRoot {
			query["pass_code"] = ref.Passcode
			targetURL = c.apiBase + ShareRootPath
		} else {
			pct := c.getSharePassCodeToken(ref.ShareID)
			if pct == "" {
				c.PrimeSharePassCodeToken(ctx, ref)
				pct = c.getSharePassCodeToken(ref.ShareID)
			}
			query["parent_id"] = parent
			query["pass_code_token"] = pct
			targetURL = c.apiBase + ShareDetailPath
		}

		res, err := c.getJSON(ctx, targetURL, query)
		if err != nil {
			return nil, err
		}

		if isRoot {
			status := strings.TrimSpace(asString(res["share_status"]))
			switch status {
			case "PASS_CODE_EMPTY":
				return nil, &APIError{Message: "该迅雷分享需要提取码，请在提取码输入框填写后重试", Code: status}
			case "PASS_CODE_NEED":
				return nil, &APIError{Message: "该迅雷分享需要提取码", Code: status}
			case "PASS_CODE_ERROR":
				return nil, &APIError{Message: "迅雷分享提取码错误", Code: status}
			}
			if pct := strings.TrimSpace(asString(res["pass_code_token"])); pct != "" {
				c.setSharePassCodeToken(ref.ShareID, pct)
			}
		}

		files := asSlice(res["files"])
		if files == nil {
			files = asSlice(res["list"])
		}
		if files == nil {
			msg := firstNonEmpty(asString(res["error_description"]), asString(res["message"]), asString(res["error"]), "未返回文件列表")
			return nil, &APIError{Message: "迅雷云盘读取分享失败：" + msg + "（分享可能失效或提取码错误）"}
		}

		added := 0
		for _, it := range files {
			e := normalizeEntry(it, true)
			if e.FID != "" {
				if _, dup := seenIDs[e.FID]; dup {
					continue
				}
				seenIDs[e.FID] = struct{}{}
			}
			merged = append(merged, e)
			added++
		}

		pageToken = strings.TrimSpace(asString(res["next_page_token"]))
		if added == 0 || pageToken == "" {
			break
		}
	}
	return merged, nil
}

// PrimeSharePassCodeToken 预热拉取分享的 pass_code_token 并缓存（用于跳过根目录直接进子目录或转存场景）。
func (c *Client) PrimeSharePassCodeToken(ctx context.Context, ref provider.ShareRef) {
	query := c.fileQuery()
	query["share_id"] = ref.ShareID
	query["pass_code"] = ref.Passcode
	query["limit"] = "1"
	query["page_token"] = ""

	res, err := c.getJSON(ctx, c.apiBase+ShareRootPath, query)
	if err != nil || res == nil {
		return
	}
	if pct := strings.TrimSpace(asString(res["pass_code_token"])); pct != "" {
		c.setSharePassCodeToken(ref.ShareID, pct)
	}
}

// ProbeShare 三态探测迅雷分享链接有效性（仅查 limit=1 根目录，不把需要提取码或网络故障误判为失效）。
func (c *Client) ProbeShare(ctx context.Context, ref provider.ShareRef) (provider.ShareProbeResult, error) {
	if strings.TrimSpace(ref.ShareID) == "" {
		return provider.ShareProbeResult{Status: provider.ShareProbeUnknown, Reason: "分享 ID 为空"}, nil
	}
	query := c.fileQuery()
	query["share_id"] = ref.ShareID
	query["pass_code"] = ref.Passcode
	query["limit"] = "1"
	query["page_token"] = ""

	res, err := c.getJSON(ctx, c.apiBase+ShareRootPath, query)
	if err != nil {
		var apiErr *APIError
		if errors.As(err, &apiErr) {
			msg := apiErr.Message
			if strings.Contains(msg, "提取码") || strings.Contains(strings.ToLower(msg), "pass_code") {
				return provider.ShareProbeResult{Status: provider.ShareProbeInvalid, Reason: "提取码不对"}, nil
			}
			if strings.Contains(msg, "失效") || strings.Contains(msg, "不存在") || strings.Contains(msg, "取消") || strings.Contains(strings.ToLower(msg), "not_found") {
				return provider.ShareProbeResult{Status: provider.ShareProbeInvalid, Reason: "链接已失效"}, nil
			}
		}
		return provider.ShareProbeResult{Status: provider.ShareProbeUnknown, Reason: "网络没通，暂时判断不了"}, nil
	}

	status := strings.TrimSpace(asString(res["share_status"]))
	switch status {
	case "PASS_CODE_ERROR":
		return provider.ShareProbeResult{Status: provider.ShareProbeInvalid, Reason: "提取码不对"}, nil
	case "PASS_CODE_EMPTY", "PASS_CODE_NEED":
		return provider.ShareProbeResult{Status: provider.ShareProbeUnknown, Reason: "需要提取码才能判断"}, nil
	}

	errMsg := firstNonEmpty(asString(res["error_description"]), asString(res["message"]), asString(res["error"]))
	if errMsg != "" && asSlice(res["files"]) == nil && asSlice(res["list"]) == nil {
		return provider.ShareProbeResult{Status: provider.ShareProbeInvalid, Reason: "链接已失效"}, nil
	}
	return provider.ShareProbeResult{Status: provider.ShareProbeAlive}, nil
}

// ExpandShareTree 递归展开迅雷分享中的文件夹，产出带安全相对路径的扁平文件清单。
func (c *Client) ExpandShareTree(ctx context.Context, ref provider.ShareRef, entries []provider.FileEntry) ([]ExpandedFile, error) {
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
			children, err := c.ListShare(ctx, ref, it.FID)
			if err != nil {
				return fmt.Errorf("展开迅雷分享目录 %q 失败: %w", it.Name, err)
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

// ---------------- 分享转存 /GeZi 取直链与终态清理 ----------------

// GetShareDownloadLinks 迅雷不支持未转存直取分享文件，统一委托给 SaveAndGetLinks（转存 GeZi -> 取直链 -> 返回 StoredID 供终态清理）。
func (c *Client) GetShareDownloadLinks(ctx context.Context, ref provider.ShareRef, files []provider.FileEntry) ([]provider.DownloadLink, error) {
	return c.SaveAndGetLinks(ctx, ref, files)
}

// SaveAndGetLinks 执行迅雷分享转存下载链路：
//  1. 预热 pass_code_token（若尚未缓存）；
//  2. 确保根目录下 GeZi 中转目录存在（复用不新建垃圾目录）；
//  3. 逐个调 POST /drive/v1/share/restore 转存（支持同步 trace_file_ids 与异步 task_id 轮询）；
//  4. 调 GET /drive/v1/files/{storedID}（带 10 倍提速参数，空链回落基础参数）提取直链；
//  5. 将 storedID 写入 DownloadLink.StoredID，由调用方在下载终态调 CleanupStored 移入回收站。
func (c *Client) SaveAndGetLinks(ctx context.Context, ref provider.ShareRef, files []provider.FileEntry) ([]provider.DownloadLink, error) {
	if strings.TrimSpace(ref.ShareID) == "" {
		return nil, &APIError{Message: "迅雷分享 ID 为空"}
	}
	if len(files) == 0 {
		return nil, nil
	}

	pct := c.getSharePassCodeToken(ref.ShareID)
	if pct == "" {
		c.PrimeSharePassCodeToken(ctx, ref)
		pct = c.getSharePassCodeToken(ref.ShareID)
	}

	tempFolderID, err := c.ensureTempFolder(ctx)
	if err != nil {
		return nil, err
	}

	var (
		result    []provider.DownloadLink
		trash     []string
		lastErr   string
		handedOff bool
	)

	defer func() {
		// 仅当一个直链都没拿到时当场清理；只要有结果则归调用方在下载终态后清理（防 CDN 回源 503）
		if !handedOff && len(trash) > 0 {
			_ = c.batchDelete(context.Background(), trash)
		}
	}()

	for _, f := range files {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		storedID, rerr := c.restoreShareFile(ctx, ref, pct, f, tempFolderID)
		if rerr != nil {
			lastErr = fmt.Sprintf("「%s」转存失败：%v", f.Name, rerr)
			continue
		}
		if storedID == "" {
			lastErr = fmt.Sprintf("「%s」转存后未返回文件 ID", f.Name)
			continue
		}
		trash = append(trash, storedID)

		detail, derr := c.fetchFileDetail(ctx, storedID)
		if derr != nil {
			lastErr = fmt.Sprintf("「%s」获取直链失败：%v", f.Name, derr)
			continue
		}
		dlURL := ExtractDownloadURL(detail)
		if dlURL == "" {
			lastErr = fmt.Sprintf("「%s」未返回直链", f.Name)
			continue
		}
		size := f.Size
		if size <= 0 {
			size = asInt64(detail["size"])
		}
		result = append(result, provider.DownloadLink{
			FID:         f.FID,
			DownloadURL: dlURL,
			Name:        firstNonEmpty(f.Name, asString(detail["name"]), f.FID),
			Size:        size,
			MD5:         firstNonEmpty(f.MD5, asString(detail["hash"])),
			SHA1:        f.SHA1,
			SHA256:      f.SHA256,
			StoredID:    storedID,
		})
		handedOff = true
	}

	if len(result) == 0 && lastErr != "" {
		return nil, &APIError{Message: lastErr}
	}
	return result, nil
}

func (c *Client) ensureTempFolder(ctx context.Context) (string, error) {
	if existing := c.findRootFolder(ctx, TempFolderName); existing != "" {
		return existing, nil
	}
	body := map[string]any{
		"name":      TempFolderName,
		"parent_id": "",
		"kind":      "drive#folder",
	}
	res, err := c.postJSON(ctx, FilesPath, body)
	if err != nil {
		// 并发创建重名时回查一次
		if existing := c.findRootFolder(ctx, TempFolderName); existing != "" {
			return existing, nil
		}
		return "", err
	}
	node := asMap(res["file"])
	if node == nil {
		node = res
	}
	id := strings.TrimSpace(asString(node["id"]))
	if id == "" {
		return "", &APIError{Message: "迅雷云盘创建 GeZi 中转目录失败（未返回 id）"}
	}
	return id, nil
}

func (c *Client) findRootFolder(ctx context.Context, name string) string {
	query := c.fileQuery()
	query["parent_id"] = ""
	query["limit"] = "100"
	query["page_token"] = ""
	query["filters"] = NotTrashedFilter

	res, err := c.getJSON(ctx, c.apiBase+FilesPath, query)
	if err != nil || res == nil {
		return ""
	}
	for _, raw := range asSlice(res["files"]) {
		it := asMap(raw)
		if it == nil {
			continue
		}
		if asString(it["name"]) == name && strings.Contains(strings.ToLower(asString(it["kind"])), "folder") {
			return strings.TrimSpace(asString(it["id"]))
		}
	}
	return ""
}

func (c *Client) restoreShareFile(ctx context.Context, ref provider.ShareRef, passCodeToken string, file provider.FileEntry, parentID string) (string, error) {
	body := map[string]any{
		"share_id":          ref.ShareID,
		"pass_code":         ref.Passcode,
		"pass_code_token":   passCodeToken,
		"parent_id":         parentID,
		"ancestor_ids":      []any{},
		"file_ids":          []string{file.FID},
		"specify_parent_id": true,
	}
	res, err := c.postJSON(ctx, ShareRestorePath, body)
	if err != nil {
		return "", err
	}

	if id := extractRestoredFileID(res, file.FID); id != "" {
		// 若同时返回 task_id，等待异步任务完成确保文件可读
		if taskID := strings.TrimSpace(asString(res["task_id"])); taskID != "" {
			if _, werr := c.waitRestoreTask(ctx, taskID, file.FID); werr != nil {
				return "", werr
			}
		}
		return id, nil
	}

	if taskID := strings.TrimSpace(asString(res["task_id"])); taskID != "" {
		tidFile, werr := c.waitRestoreTask(ctx, taskID, file.FID)
		if werr != nil {
			return "", werr
		}
		if tidFile != "" {
			return tidFile, nil
		}
		// 异步任务完成但未返回新 ID -> 从目标中转目录按文件名匹配
		if entries, lerr := c.ListOwnDir(ctx, parentID); lerr == nil {
			for _, e := range entries {
				if !e.IsDir && e.Name == file.Name {
					return e.FID, nil
				}
			}
		}
	}

	return "", nil
}

func (c *Client) waitRestoreTask(ctx context.Context, taskID, origFID string) (string, error) {
	for attempt := 0; attempt < 60; attempt++ {
		if err := ctx.Err(); err != nil {
			return "", err
		}
		if attempt > 0 {
			if err := sleepWithContext(ctx, c.restorePollInterval); err != nil {
				return "", err
			}
		}
		res, err := c.getJSON(ctx, c.apiBase+TasksPath+"/"+url.PathEscape(taskID), c.fileQuery())
		if err != nil {
			return "", err
		}
		phase := strings.ToUpper(strings.TrimSpace(firstNonEmpty(asString(res["phase"]), asString(res["status"]))))
		switch phase {
		case "PHASE_TYPE_COMPLETE", "COMPLETED", "SUCCEEDED", "SUCCESS":
			return extractRestoredFileID(res, origFID), nil
		case "PHASE_TYPE_ERROR", "FAILED", "ERROR", "CANCELLED":
			msg := firstNonEmpty(asString(res["message"]), asString(res["error_description"]), phase)
			return "", &APIError{Message: "迅雷转存任务失败：" + msg}
		}
	}
	return "", &APIError{Message: "迅雷转存任务超时"}
}

func extractRestoredFileID(res map[string]any, origFID string) string {
	if res == nil {
		return ""
	}
	// ① 首选 params.trace_file_ids（可能是 JSON 字符串或已展开 map）
	if params := asMap(res["params"]); params != nil {
		if traceStr := strings.TrimSpace(asString(params["trace_file_ids"])); traceStr != "" {
			var m map[string]any
			if err := json.Unmarshal([]byte(traceStr), &m); err == nil {
				if mapped := strings.TrimSpace(asString(m[origFID])); mapped != "" {
					return mapped
				}
				for _, v := range m {
					if mapped := strings.TrimSpace(asString(v)); mapped != "" {
						return mapped
					}
				}
			}
		} else if traceMap := asMap(params["trace_file_ids"]); traceMap != nil {
			if mapped := strings.TrimSpace(asString(traceMap[origFID])); mapped != "" {
				return mapped
			}
		}
	}
	// ② 数组形态
	for _, key := range []string{"recycle_files", "restore_files", "files"} {
		if arr := asSlice(res[key]); len(arr) > 0 {
			if id := strings.TrimSpace(asString(asMap(arr[0])["id"])); id != "" {
				return id
			}
		}
	}
	// ③ 单值兜底
	return firstNonEmpty(asString(res["file_id"]), asString(res["id"]))
}

// ---------------- 自有网盘浏览、直链与删除 ----------------

// ListOwnDir 列出自己网盘目录（GET /drive/v1/files，强制携带 filters={"trashed":{"eq":false}} 防回收站幽灵文件）。
func (c *Client) ListOwnDir(ctx context.Context, parentID string) ([]provider.FileEntry, error) {
	if !c.IsLoggedIn() {
		return nil, &APIError{Message: "迅雷云盘未登录：缺少 pan_token"}
	}
	parent := normalizeParentID(parentID)
	var (
		result    []provider.FileEntry
		offset    int64
		pageToken string
	)

	for page := 0; page < 200; page++ {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		query := c.fileQuery()
		query["parent_id"] = parent
		query["limit"] = strconv.Itoa(PageSize)
		query["with_audit"] = "true"
		// 🚨 必须带 NotTrashedFilter：否则已删除进回收站的文件仍会出现在列表中！
		query["filters"] = NotTrashedFilter
		if pageToken != "" {
			query["page_token"] = pageToken
		} else {
			query["offset"] = strconv.FormatInt(offset, 10)
		}

		res, err := c.getJSON(ctx, c.apiBase+FilesPath, query)
		if err != nil {
			return nil, err
		}
		files := asSlice(res["files"])
		if files == nil {
			files = asSlice(res["list"])
		}
		if files == nil {
			if page == 0 {
				msg := firstNonEmpty(asString(res["error_description"]), asString(res["message"]), "未返回文件列表")
				return nil, &APIError{Message: "迅雷云盘列目录失败：" + msg}
			}
			break
		}
		for _, it := range files {
			result = append(result, normalizeEntry(it, false))
		}

		next := strings.TrimSpace(asString(res["next_page_token"]))
		if next != "" {
			pageToken = next
			continue
		}
		if len(files) < PageSize {
			break
		}
		pageToken = ""
		offset += int64(len(files))
	}
	return result, nil
}

// ExpandOwnTree 递归展开自己网盘中选中的文件/文件夹。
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
			children, err := c.ListOwnDir(ctx, it.FID)
			if err != nil {
				return fmt.Errorf("展开迅雷网盘目录 %q 失败: %w", it.Name, err)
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

// GetOwnDownloadLinks 取自己网盘内文件的直链。
func (c *Client) GetOwnDownloadLinks(ctx context.Context, files []provider.FileEntry) ([]provider.DownloadLink, error) {
	if len(files) == 0 {
		return nil, nil
	}
	var result []provider.DownloadLink
	for _, f := range files {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		res, err := c.fetchFileDetail(ctx, f.FID)
		if err != nil {
			return nil, err
		}
		u := ExtractDownloadURL(res)
		if u == "" {
			continue
		}
		size := f.Size
		if size <= 0 {
			size = asInt64(res["size"])
		}
		result = append(result, provider.DownloadLink{
			FID:         f.FID,
			DownloadURL: u,
			Name:        firstNonEmpty(f.Name, asString(res["name"]), f.FID),
			Size:        size,
			MD5:         firstNonEmpty(f.MD5, asString(res["hash"])),
			SHA1:        f.SHA1,
			SHA256:      f.SHA256,
		})
	}
	return result, nil
}

// CleanupStored 下载终态后批量将临时转存副本移入回收站（失败只记 LastError，不阻断主流程）。
func (c *Client) CleanupStored(ctx context.Context, storedIDs []string) error {
	if len(storedIDs) == 0 {
		return nil
	}
	if err := c.batchDelete(ctx, storedIDs); err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		c.setLastErr("清理转存临时文件失败：" + err.Error())
	}
	return nil
}

// DeleteFiles 主动删除用户网盘文件（POST /drive/v1/files:batchDelete，失败必须返回错误）。
func (c *Client) DeleteFiles(ctx context.Context, fileIDs []string) error {
	if len(fileIDs) == 0 {
		return nil
	}
	return c.batchDelete(ctx, fileIDs)
}

func (c *Client) batchDelete(ctx context.Context, ids []string) error {
	clean := make([]string, 0, len(ids))
	for _, id := range ids {
		if id = strings.TrimSpace(id); id != "" && id != "0" {
			clean = append(clean, id)
		}
	}
	if len(clean) == 0 {
		return nil
	}
	_, err := c.postJSON(ctx, BatchDeletePath, map[string]any{
		"ids":   clean,
		"space": "",
	})
	return err
}

func (c *Client) Close() error { return nil }

// ExtractDownloadURL 从 GET /drive/v1/files/{id} 响应中按优先级提取直链：
// web_content_link -> links["application/octet-stream"].url -> medias[].link.url -> download_url。
func ExtractDownloadURL(res map[string]any) string {
	if res == nil {
		return ""
	}
	if u := strings.TrimSpace(asString(res["web_content_link"])); u != "" {
		return u
	}
	if links := asMap(res["links"]); links != nil {
		if octet := asMap(links["application/octet-stream"]); octet != nil {
			if u := strings.TrimSpace(asString(octet["url"])); u != "" {
				return u
			}
		}
	}
	for _, m := range asSlice(res["medias"]) {
		if linkMap := asMap(asMap(m)["link"]); linkMap != nil {
			if u := strings.TrimSpace(asString(linkMap["url"])); u != "" {
				return u
			}
		}
	}
	return strings.TrimSpace(asString(res["download_url"]))
}

// ---------------- 单飞 Captcha 申请 & 双通道 Refresh 续期 ----------------

// EnsureCaptchaToken 单飞互斥调用 POST /v1/shield/captcha/init 申请新的 captcha_token。
func (c *Client) EnsureCaptchaToken(ctx context.Context, action string) (string, error) {
	select {
	case c.captchaGate <- struct{}{}:
		defer func() { <-c.captchaGate }()
	case <-ctx.Done():
		return "", ctx.Err()
	}

	c.stateMu.Lock()
	devID := c.deviceID
	if devID == "" {
		devID = NewIdentifier()
		c.deviceID = devID
	}
	uid := c.userID
	if uid == "" && c.panToken != "" {
		uid = ExtractJWTUserID(c.panToken)
		c.userID = uid
	}
	oldCap := c.captchaToken
	c.lastCaptchaErr = ""
	c.stateMu.Unlock()

	ts := NowTimestamp()
	capSign, err := CaptchaSign(devID, ts)
	if err != nil {
		return "", err
	}
	body := map[string]any{
		"client_id":     AppClientID,
		"action":        action,
		"device_id":     devID,
		"redirect_uri":  "xlaccsdk01://xunlei.com/callback?state=harbor",
		"captcha_token": oldCap,
		"meta": map[string]any{
			"client_version": AppVersion,
			"package_name":   AppPackageName,
			"timestamp":      ts,
			"captcha_sign":   capSign,
			"user_id":        uid,
		},
	}
	payload, err := json.Marshal(body)
	if err != nil {
		return "", err
	}

	resp, err := c.transport.Do(ctx, tlstransport.Request{
		Method: http.MethodPost,
		URL:    c.authBase + CaptchaInitPath,
		Headers: map[string]string{
			"User-Agent":       AppUA,
			"Accept":           "application/json;charset=UTF-8",
			"Content-Type":     "application/json",
			"X-Client-Id":      AppClientID,
			"X-Device-Id":      devID,
			"X-Client-Version": AppVersion,
		},
		Body:    payload,
		Timeout: 30 * time.Second,
	})
	if err != nil {
		c.setLastCaptchaErr(err.Error())
		return "", err
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		reason := fmt.Sprintf("HTTP %d：%s", resp.StatusCode, safeReason(resp.Body, "服务端未给出原因"))
		c.setLastCaptchaErr(reason)
		return "", &APIError{Message: reason, HTTPStatus: resp.StatusCode}
	}

	var obj map[string]any
	if err := json.Unmarshal(resp.Body, &obj); err != nil {
		c.setLastCaptchaErr("响应解析失败")
		return "", err
	}
	tok := strings.TrimSpace(asString(obj["captcha_token"]))
	if tok == "" {
		reason := "服务端未返回 captcha_token：" + safeReason(resp.Body, "可能触发风控")
		c.setLastCaptchaErr(reason)
		return "", &APIError{Message: reason}
	}

	c.stateMu.Lock()
	c.captchaToken = tok
	snap := c.credentialSnapshotLocked()
	c.stateMu.Unlock()
	c.notifyCredentialChanged(snap)
	return tok, nil
}

// RefreshTokenNow 单飞互斥执行双通道 refresh_token 续期（App 令牌走表单带 secret，网页令牌走 JSON 不带 secret），
// 成功后实时触发 OnCredentialChanged 加密回写 AccountStore。
func (c *Client) RefreshTokenNow(ctx context.Context) error {
	select {
	case c.tokenGate <- struct{}{}:
		defer func() { <-c.tokenGate }()
	case <-ctx.Done():
		return ctx.Err()
	}

	c.stateMu.RLock()
	rt := c.refreshToken
	devID := c.deviceID
	cid := c.clientID
	isApp := cid == AppClientID
	c.stateMu.RUnlock()

	if rt == "" {
		return &APIError{Message: "缺少迅雷 refresh_token，请重新登录", HTTPStatus: 401}
	}

	svc := NewLoginService(LoginConfig{
		DeviceID:  devID,
		AuthBase:  c.authBase,
		Transport: c.transport,
		Timeout:   30 * time.Second,
	})

	var (
		res *LoginResult
		err error
	)
	if isApp {
		res, err = svc.RefreshApp(ctx, rt, devID)
	} else {
		res, err = svc.RefreshWeb(ctx, rt, devID, cid)
	}
	if err != nil {
		return err
	}

	c.stateMu.Lock()
	c.panToken = res.AccessToken
	if res.RefreshToken != "" {
		c.refreshToken = res.RefreshToken
	}
	if res.UserID != "" {
		c.userID = res.UserID
	}
	if nextCID := ExtractJWTClientID(res.AccessToken); nextCID != "" {
		c.clientID = nextCID
	}
	snap := c.credentialSnapshotLocked()
	c.stateMu.Unlock()

	c.notifyCredentialChanged(snap)
	return nil
}

// ---------------- HTTP 请求核心 ----------------

func (c *Client) fileQuery() map[string]string {
	c.stateMu.RLock()
	devID := c.deviceID
	c.stateMu.RUnlock()
	return map[string]string{
		DeviceIDParam: devID,
		ClientIDParam: c.ResolveClientID(),
	}
}

func (c *Client) fileDetailQuery() map[string]string {
	q := c.fileQuery()
	q["_magic"] = "2021"
	q["usage"] = "PLAY"
	q["thumbnail_size"] = "SIZE_LARGE"
	q["with"] = `["hdr10","subtitle_files","task","public_share_tag"]`
	return q
}

func (c *Client) fetchFileDetail(ctx context.Context, fid string) (map[string]any, error) {
	u := c.apiBase + FilesPath + "/" + url.PathEscape(fid)
	res, err := c.getJSON(ctx, u, c.fileDetailQuery())
	if err == nil && ExtractDownloadURL(res) != "" {
		return res, nil
	}
	return c.getJSON(ctx, u, c.fileQuery())
}

func (c *Client) getJSON(ctx context.Context, rawURL string, query map[string]string) (map[string]any, error) {
	return c.sendWithCaptchaAndRefresh(ctx, http.MethodGet, rawURL, query, nil)
}

func (c *Client) postJSON(ctx context.Context, apiPath string, body any) (map[string]any, error) {
	payload, err := json.Marshal(body)
	if err != nil {
		return nil, err
	}
	return c.sendWithCaptchaAndRefresh(ctx, http.MethodPost, c.apiBase+apiPath, nil, payload)
}

type sendOutcome struct {
	payload      map[string]any
	needsCaptcha bool
	needsRefresh bool
	statusCode   int
	errorCode    string
	errorText    string
}

func (c *Client) sendWithCaptchaAndRefresh(
	ctx context.Context,
	method string,
	rawURL string,
	query map[string]string,
	bodyBytes []byte,
) (map[string]any, error) {
	qCopy := cloneStringMap(query)
	usedToken := c.PanToken()

	first, err := c.sendOnce(ctx, method, rawURL, qCopy, bodyBytes)
	if err != nil {
		return nil, err
	}

	// 1) 401 令牌过期 -> 单飞双通道刷新一次后重试
	if first.needsRefresh && c.RefreshToken() != "" {
		if c.PanToken() == usedToken {
			if rerr := c.RefreshTokenNow(ctx); rerr != nil {
				return nil, rerr
			}
		}
		first, err = c.sendOnce(ctx, method, rawURL, qCopy, bodyBytes)
		if err != nil {
			return nil, err
		}
	}

	if !first.needsCaptcha {
		if first.payload != nil {
			return first.payload, nil
		}
		return nil, &APIError{
			Message:    fmt.Sprintf("迅雷云盘接口返回 HTTP %d：%s", first.statusCode, safeOrTruncate(first.errorText)),
			Code:       first.errorCode,
			HTTPStatus: first.statusCode,
		}
	}

	// 2) captcha_required / captcha_invalid -> 单飞申请新 captcha_token 重试
	action := method + ":" + urlPathOf(rawURL)
	if _, cerr := c.EnsureCaptchaToken(ctx, action); cerr != nil {
		return nil, &APIError{
			Message:    fmt.Sprintf("迅雷云盘要求验证码，自动申请 captcha_token 失败（%v）：%s", cerr, safeOrTruncate(first.errorText)),
			Code:       first.errorCode,
			HTTPStatus: first.statusCode,
		}
	}

	second, err := c.sendOnce(ctx, method, rawURL, qCopy, bodyBytes)
	if err != nil {
		return nil, err
	}
	if !second.needsCaptcha {
		if second.payload != nil {
			return second.payload, nil
		}
		return nil, &APIError{
			Message:    fmt.Sprintf("迅雷云盘接口返回 HTTP %d：%s", second.statusCode, safeOrTruncate(second.errorText)),
			Code:       second.errorCode,
			HTTPStatus: second.statusCode,
		}
	}

	// 3) 首选 device_id 仍触发 captcha_invalid -> 若存在 alt_device_id，切换备用设备号并同步 query 再试一次
	c.stateMu.Lock()
	alt := c.altDeviceID
	cur := c.deviceID
	switched := false
	var snap provider.Credential
	if alt != "" && alt != cur {
		c.deviceID = alt
		c.altDeviceID = cur
		switched = true
		snap = c.credentialSnapshotLocked()
	}
	c.stateMu.Unlock()

	if switched {
		c.notifyCredentialChanged(snap)
		third, terr := c.sendOnce(ctx, method, rawURL, qCopy, bodyBytes)
		if terr != nil {
			return nil, terr
		}
		if !third.needsCaptcha {
			if third.payload != nil {
				return third.payload, nil
			}
			return nil, &APIError{
				Message:    fmt.Sprintf("迅雷云盘接口返回 HTTP %d：%s", third.statusCode, safeOrTruncate(third.errorText)),
				Code:       third.errorCode,
				HTTPStatus: third.statusCode,
			}
		}
		second = third
	}

	return nil, &APIError{
		Message:    "迅雷云盘验证码刷新后仍失败：" + safeOrTruncate(second.errorText),
		Code:       second.errorCode,
		HTTPStatus: second.statusCode,
	}
}

func (c *Client) sendOnce(
	ctx context.Context,
	method string,
	rawURL string,
	query map[string]string,
	bodyBytes []byte,
) (sendOutcome, error) {
	c.stateMu.RLock()
	devID := c.deviceID
	panTok := c.panToken
	capTok := c.captchaToken
	c.stateMu.RUnlock()

	if query != nil {
		if _, hasDev := query[DeviceIDParam]; hasDev {
			query[DeviceIDParam] = devID
		}
		if _, hasCID := query[ClientIDParam]; hasCID {
			query[ClientIDParam] = c.ResolveClientID()
		}
	}
	fullURL := buildURL(rawURL, query)

	// 🚨 严禁在 pan API 上附带 Sec-Ch-Ua 头（遵循 ProfileFor(PanXunlei).ForbiddenHeaders）
	prof := provider.ProfileFor(provider.PanXunlei)
	headers := map[string]string{
		"User-Agent":       prof.APIUserAgent,
		"Accept":           "application/json, text/plain, */*",
		"Accept-Language":  "zh-CN,zh;q=0.9,en;q=0.8",
		"Referer":          prof.Referer,
		"Origin":           prof.Origin,
		"Cache-Control":    "no-cache",
		"Sec-Fetch-Dest":   "empty",
		"Sec-Fetch-Mode":   "cors",
		"Sec-Fetch-Site":   "same-site",
		"X-Client-Version": ClientVersion,
	}
	if bodyBytes != nil {
		headers["Content-Type"] = "application/json"
	}
	if devID != "" {
		headers["X-Device-Id"] = devID
	}
	if panTok != "" {
		headers["Authorization"] = "Bearer " + panTok
	}
	if capTok != "" {
		headers[CaptchaTokenHeader] = capTok
	}

	resp, err := c.transport.Do(ctx, tlstransport.Request{
		Method:  method,
		URL:     fullURL,
		Headers: headers,
		Body:    bodyBytes,
		Timeout: c.requestTimeout,
	})
	if err != nil {
		if ctx.Err() != nil {
			return sendOutcome{}, ctx.Err()
		}
		// 保留原始底层网络错误（非 *APIError），使 ProbeShare 正确判为 Unknown
		return sendOutcome{}, fmt.Errorf("网络请求失败: %w", err)
	}

	var obj map[string]any
	_ = json.Unmarshal(resp.Body, &obj)
	errCode := strings.TrimSpace(asString(obj["error"]))
	out := sendOutcome{
		statusCode: resp.StatusCode,
		errorCode:  errCode,
		errorText:  string(resp.Body),
	}

	if errCode == "captcha_required" || errCode == "captcha_invalid" {
		out.needsCaptcha = true
		return out, nil
	}
	if resp.StatusCode == http.StatusUnauthorized || errCode == "unauthenticated" || errCode == "token_expired" {
		out.needsRefresh = true
		return out, nil
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return out, nil
	}
	if obj == nil {
		if len(strings.TrimSpace(string(resp.Body))) == 0 {
			out.payload = map[string]any{}
			return out, nil
		}
		return sendOutcome{}, &APIError{
			Message:    "迅雷云盘接口返回无法解析：" + truncate(redact.Redact(string(resp.Body)), 200),
			HTTPStatus: resp.StatusCode,
		}
	}
	out.payload = obj
	return out, nil
}

// ---------------- 内部辅助 ----------------

func (c *Client) getSharePassCodeToken(shareID string) string {
	c.stateMu.RLock()
	defer c.stateMu.RUnlock()
	return c.sharePassTokens[shareID]
}

func (c *Client) setSharePassCodeToken(shareID, token string) {
	c.stateMu.Lock()
	if _, exists := c.sharePassTokens[shareID]; !exists && len(c.sharePassTokens) >= maxSharePassTokens {
		clear(c.sharePassTokens)
	}
	c.sharePassTokens[shareID] = token
	c.stateMu.Unlock()
}

func (c *Client) setLastErr(msg string) {
	c.stateMu.Lock()
	c.lastError = msg
	c.stateMu.Unlock()
}

func (c *Client) setLastCaptchaErr(msg string) {
	c.stateMu.Lock()
	c.lastCaptchaErr = msg
	c.stateMu.Unlock()
}

func normalizeParentID(parentID string) string {
	p := strings.TrimSpace(parentID)
	if p == "" || p == "0" {
		return ""
	}
	return p
}

func normalizeEntry(raw any, isShare bool) provider.FileEntry {
	d := asMap(raw)
	if d == nil {
		return provider.FileEntry{}
	}
	fid := firstNonEmpty(asString(d["id"]), asString(d["file_id"]))
	kind := asString(d["kind"])
	isDir := strings.EqualFold(kind, "drive#folder") || strings.EqualFold(kind, "folder")
	tok := ""
	if isShare {
		tok = fid
	}
	return provider.FileEntry{
		FID:   fid,
		Name:  asString(d["name"]),
		Size:  asInt64(d["size"]),
		IsDir: isDir,
		Token: tok,
		MD5:   asString(d["hash"]),
	}
}

func cloneStringMap(m map[string]string) map[string]string {
	if m == nil {
		return nil
	}
	cp := make(map[string]string, len(m))
	for k, v := range m {
		cp[k] = v
	}
	return cp
}

func buildURL(rawURL string, query map[string]string) string {
	if len(query) == 0 {
		return rawURL
	}
	keys := make([]string, 0, len(query))
	for k, v := range query {
		if v == "" {
			continue
		}
		keys = append(keys, k)
	}
	if len(keys) == 0 {
		return rawURL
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

func urlPathOf(rawURL string) string {
	u, err := url.Parse(rawURL)
	if err != nil || u.Path == "" {
		return "/"
	}
	return u.Path
}

func safeOrTruncate(text string) string {
	if r := safeReason([]byte(text), ""); r != "" {
		return redact.Redact(r)
	}
	return truncate(redact.Redact(text), 200)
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
