// GeZi-Web —— 多网盘高并发下载器
// Copyright (C) 2026  GeZi contributors
// SPDX-License-Identifier: AGPL-3.0-or-later

package aliyun

import (
	"context"
	"encoding/json"
	"strings"
	"time"

	"gezi/provider"
)

// ParsedCredential 表示从用户粘贴的多种阿里云盘凭据文本中提取出的字段。
type ParsedCredential struct {
	RefreshToken     string `json:"refresh_token,omitempty"`
	AccessToken      string `json:"access_token,omitempty"`
	UserID           string `json:"user_id,omitempty"`
	NickName         string `json:"nick_name,omitempty"`
	Avatar           string `json:"avatar,omitempty"`
	DefaultDriveID   string `json:"default_drive_id,omitempty"`
	IsShortLivedOnly bool   `json:"is_short_lived_only"`
}

// HasAny 返回解析结果是否包含任一可用令牌。
func (p ParsedCredential) HasAny() bool {
	return p.RefreshToken != "" || p.AccessToken != ""
}

// ParseCredentialInput 解析阿里云盘多种登录凭据输入格式：
//  1. 浏览器 localStorage.getItem("token") 导出的 JSON（含直接对象或带外层引号的 JSON 字符串，以及 pds_login_result 嵌套）；
//  2. 显式前缀格式："rt:<refresh_token>" 或 "at:<access_token>"；
//  3. 裸短期 access_token（三段式 JWT eyJ...，标注 IsShortLivedOnly=true）；
//  4. 裸 refresh_token（常规 32 位十六进制或不透明串）。
func ParseCredentialInput(raw string) ParsedCredential {
	s := strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(raw), "\uFEFF"))
	if s == "" {
		return ParsedCredential{}
	}

	// 兼容从浏览器控制台直接复制带外层双引号的 JSON 字符串："{ \"refresh_token\": ... }"
	if len(s) >= 2 && s[0] == '"' && s[len(s)-1] == '"' {
		var unquoted string
		if err := json.Unmarshal([]byte(s), &unquoted); err == nil {
			s = strings.TrimSpace(unquoted)
		}
	}

	// 1) JSON 对象（localStorage token / pds_login_result）
	if strings.HasPrefix(s, "{") {
		var obj map[string]any
		if err := json.Unmarshal([]byte(s), &obj); err == nil && len(obj) > 0 {
			if p := extractFromJSONMap(obj); p.HasAny() {
				p.IsShortLivedOnly = p.RefreshToken == "" && p.AccessToken != ""
				return p
			}
		}
	}

	// 2) 显式前缀
	if strings.HasPrefix(s, "at:") {
		tok := strings.TrimSpace(strings.TrimPrefix(s, "at:"))
		if tok != "" {
			return ParsedCredential{AccessToken: tok, IsShortLivedOnly: true}
		}
		return ParsedCredential{}
	}
	if strings.HasPrefix(s, "rt:") {
		tok := strings.TrimSpace(strings.TrimPrefix(s, "rt:"))
		if tok != "" {
			return ParsedCredential{RefreshToken: tok}
		}
		return ParsedCredential{}
	}

	// 3) 剥离可能粘贴进来的 "Bearer " 与首尾引号
	if len(s) > 7 && strings.EqualFold(s[:7], "bearer ") {
		s = strings.TrimSpace(s[7:])
	}
	s = strings.Trim(s, `"'`)
	if s == "" {
		return ParsedCredential{}
	}

	// 4) 裸 JWT 识别为短期 access_token，其余识别为 refresh_token
	if looksLikeJWT(s) {
		return ParsedCredential{
			AccessToken:      s,
			IsShortLivedOnly: true,
		}
	}
	return ParsedCredential{
		RefreshToken: s,
	}
}

func extractFromJSONMap(obj map[string]any) ParsedCredential {
	// 支持直接顶层字段，也支持嵌套在 pds_login_result / token / data 中
	candidates := []map[string]any{obj}
	for _, nestedKey := range []string{"pds_login_result", "token", "data"} {
		if m := asMap(obj[nestedKey]); len(m) > 0 {
			candidates = append(candidates, m)
		} else if str := asString(obj[nestedKey]); strings.HasPrefix(strings.TrimSpace(str), "{") {
			var sub map[string]any
			if err := json.Unmarshal([]byte(str), &sub); err == nil && len(sub) > 0 {
				candidates = append(candidates, sub)
			}
		}
	}

	var out ParsedCredential
	for _, m := range candidates {
		if out.RefreshToken == "" {
			out.RefreshToken = firstNonEmpty(asString(m["refresh_token"]), asString(m["refreshToken"]))
		}
		if out.AccessToken == "" {
			out.AccessToken = firstNonEmpty(asString(m["access_token"]), asString(m["accessToken"]))
		}
		if out.UserID == "" {
			out.UserID = firstNonEmpty(asString(m["user_id"]), asString(m["userId"]))
		}
		if out.NickName == "" {
			out.NickName = firstNonEmpty(
				asString(m["nick_name"]),
				asString(m["nickName"]),
				asString(m["name"]),
				asString(m["user_name"]),
				asString(m["userName"]),
			)
		}
		if out.Avatar == "" {
			out.Avatar = firstNonEmpty(asString(m["avatar"]), asString(m["avatar_url"]), asString(m["avatarUrl"]))
		}
		if out.DefaultDriveID == "" {
			out.DefaultDriveID = firstNonEmpty(asString(m["default_drive_id"]), asString(m["defaultDriveId"]))
		}
	}
	return out
}

func looksLikeJWT(s string) bool {
	if !strings.HasPrefix(s, "eyJ") {
		return false
	}
	parts := strings.Split(s, ".")
	return len(parts) == 3 && len(parts[0]) >= 8 && len(parts[1]) >= 8 && len(parts[2]) >= 4
}

// EnsureAccessToken 使用单飞互斥闸门确保 access_token 有效。
//
// 关键并发安全保证：
//   - 阿里云盘 refresh_token 为单次有效轮换凭证；高并发同时触发过期时，仅放行 1 个协程发 OAuth 请求，
//     其余等待者直接复用刷新后的新 access_token；
//   - 优先调用新版 open.aliyundrive.com/oauth/access_token（带固定 client_id），
//     失败自动回退旧版 auth.aliyundrive.com/v2/account/token；
//   - 接住服务端轮换下发的新 refresh_token 后立即触发 OnCredentialChanged 回调，确保加密持久化不丢失。
func (c *Client) EnsureAccessToken(ctx context.Context) error {
	now := time.Now().UTC()
	c.stateMu.RLock()
	valid := c.accessToken != "" && now.Before(c.accessTokenExpiresAt)
	rt := c.refreshToken
	webAT := c.webAccessToken
	c.stateMu.RUnlock()
	if valid {
		return nil
	}
	if rt == "" {
		if webAT != "" {
			return &APIError{
				Message:    "阿里云盘登录已过期：当前仅持有网页短期 access_token（无 refresh_token），请重新登录",
				HTTPStatus: 401,
			}
		}
		return &APIError{
			Message:    "阿里云盘未登录：缺少 refresh_token",
			HTTPStatus: 401,
		}
	}

	// 单飞闸门：同一时刻只允许一个协程执行 refresh_token 交换
	select {
	case c.tokenGate <- struct{}{}:
		defer func() { <-c.tokenGate }()
	case <-ctx.Done():
		return ctx.Err()
	}

	// 双重检查：等待闸门期间可能已由同伴完成刷新
	now = time.Now().UTC()
	c.stateMu.RLock()
	if c.accessToken != "" && now.Before(c.accessTokenExpiresAt) {
		c.stateMu.RUnlock()
		return nil
	}
	rt = c.refreshToken
	c.stateMu.RUnlock()
	if rt == "" {
		return &APIError{Message: "阿里云盘未登录：缺少 refresh_token", HTTPStatus: 401}
	}

	var (
		res     map[string]any
		lastErr error
	)

	// 1) 优先走新版开放 OAuth 端点
	oauthBody := map[string]any{
		"client_id":     WebClientID,
		"grant_type":    "refresh_token",
		"refresh_token": rt,
	}
	if r1, err := c.postJSON(ctx, c.openAuthBase+OpenOAuthTokenPath, oauthBody, "", "", "", "", false); err == nil {
		if asString(r1["access_token"]) != "" {
			res = r1
		}
	} else {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		lastErr = err
	}

	// 2) 回退旧版 OAuth 端点
	if res == nil {
		legacyBody := map[string]any{
			"refresh_token": rt,
			"grant_type":    "refresh_token",
		}
		if r2, err := c.postJSON(ctx, c.authBase+LegacyOAuthTokenPath, legacyBody, "", "", "", "", false); err == nil {
			if asString(r2["access_token"]) != "" {
				res = r2
			}
		} else {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			lastErr = err
		}
	}

	newAccess := ""
	if res != nil {
		newAccess = strings.TrimSpace(asString(res["access_token"]))
	}
	if newAccess == "" {
		msg := "换取 token 请求失败"
		if res != nil {
			msg = firstNonEmpty(asString(res["message"]), asString(res["error_description"]), msg)
		} else if lastErr != nil {
			msg = lastErr.Error()
		}
		return &APIError{
			Message:    "阿里云盘刷新登录态失败：" + msg + "（refresh_token 可能已过期，需重新登录）",
			HTTPStatus: 401,
		}
	}

	rotated := strings.TrimSpace(asString(res["refresh_token"]))
	driveID := strings.TrimSpace(asString(res["default_drive_id"]))
	uid := strings.TrimSpace(asString(res["user_id"]))
	expiresIn := asInt64(res["expires_in"])

	// 提前 5 分钟过期，避免边界时刻拿着即将失效的 token 发请求
	var expiresAt time.Time
	if expiresIn > 300 {
		expiresAt = time.Now().UTC().Add(time.Duration(expiresIn-300) * time.Second)
	} else {
		expiresAt = time.Now().UTC().Add(60 * time.Second)
	}

	c.stateMu.Lock()
	c.accessToken = newAccess
	c.accessTokenExpiresAt = expiresAt
	if rotated != "" {
		c.refreshToken = rotated
	}
	if driveID != "" {
		c.driveID = driveID
	}
	if uid != "" {
		c.userID = uid
	}
	snap := c.credentialSnapshotLocked()
	c.stateMu.Unlock()

	c.notifyCredentialChanged(snap)
	return nil
}

func (c *Client) credentialSnapshotLocked() provider.Credential {
	return provider.Credential{
		AliyunRefreshToken:  c.refreshToken,
		AliyunAccessToken:   c.accessToken,
		AliyunDeviceID:      c.deviceID,
		AliyunDevicePrivKey: c.devicePrivateKey,
		AliyunUserID:        c.userID,
	}
}

func (c *Client) notifyCredentialChanged(cred provider.Credential) {
	if c.onCredentialChanged == nil {
		return
	}
	defer func() { _ = recover() }()
	c.onCredentialChanged(cred)
}
