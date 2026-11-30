// GeZi-Web —— 多网盘高并发下载器
// Copyright (C) 2026  GeZi contributors
// SPDX-License-Identifier: AGPL-3.0-or-later

package server

import (
	"context"
	"fmt"
	"net/http"
	"strings"
	"time"

	"gezi/core/appstore"
	"gezi/provider"
)

// ClipboardShareResult 表示剪贴板自动识别并预解析后的四网盘分享结果，供 SSE 推送与前端恢复展示。
type ClipboardShareResult struct {
	Seq          int64                 `json:"seq"`
	RawText      string                `json:"raw_text"`
	Ref          provider.ShareRef     `json:"ref"`
	PanName      string                `json:"pan_name"`
	Capabilities provider.Capabilities `json:"capabilities"`
	Stoken       string                `json:"stoken,omitempty"`
	Items        []provider.FileEntry  `json:"items,omitempty"`
	Error        string                `json:"error,omitempty"`
	ParsedAt     time.Time             `json:"parsed_at"`
}

func (c *ClipboardShareResult) clone() *ClipboardShareResult {
	if c == nil {
		return nil
	}
	cp := *c
	if len(c.Items) > 0 {
		cp.Items = make([]provider.FileEntry, len(c.Items))
		copy(cp.Items, c.Items)
	}
	return &cp
}

// SetActivateHandler 注册单实例唤醒回调（桌面端第二次启动时触发，无头/Docker 模式保持为空）。
func (a *AppService) SetActivateHandler(fn func()) {
	a.desktopMu.Lock()
	a.activateFn = fn
	a.desktopMu.Unlock()
}

// SetNotifyHandler 注册后台轻通知回调（仅当桌面主窗口隐藏时由桌面壳渲染右下角轻提示）。
func (a *AppService) SetNotifyHandler(fn func(title, body string)) {
	a.desktopMu.Lock()
	a.notifyFn = fn
	a.desktopMu.Unlock()
}

// SetSettingsChangeHandler 注册设置变更回调，用于桌面端及时同步后台开关状态。
func (a *AppService) SetSettingsChangeHandler(fn func(oldSettings, newSettings appstore.Settings)) {
	a.desktopMu.Lock()
	a.settingsChangeFn = fn
	a.desktopMu.Unlock()
}

func (a *AppService) triggerActivate() bool {
	a.desktopMu.Lock()
	fn := a.activateFn
	a.desktopMu.Unlock()
	if fn == nil {
		return false
	}
	fn()
	return true
}

func (a *AppService) notifyDesktop(title, body string) {
	a.desktopMu.Lock()
	fn := a.notifyFn
	a.desktopMu.Unlock()
	if fn != nil {
		fn(title, body)
	}
}

func (a *AppService) onSettingsChanged(oldSettings, newSettings appstore.Settings) {
	if !newSettings.ClipboardAutoParse {
		a.ResetClipboardDedup()
	}
	a.desktopMu.Lock()
	fn := a.settingsChangeFn
	a.desktopMu.Unlock()
	if fn != nil {
		fn(oldSettings, newSettings)
	}
}

// ResetClipboardDedup 清空剪贴板分享去重记忆（关闭自动解析时自动调用）。
func (a *AppService) ResetClipboardDedup() {
	a.desktopMu.Lock()
	a.clipLastKey = ""
	a.desktopMu.Unlock()
}

// LatestClipboardShare 返回最近一次剪贴板自动解析结果的只读副本。
func (a *AppService) LatestClipboardShare() *ClipboardShareResult {
	a.desktopMu.Lock()
	defer a.desktopMu.Unlock()
	return a.latestClip.clone()
}

// ParseShare 统一解析四网盘分享链接并记录解析历史，供 REST API 与桌面端剪贴板静默解析共用。
func (a *AppService) ParseShare(ctx context.Context, rawText, passcode string) (*ClipboardShareResult, int, error) {
	ref, ok := provider.ParseShareURL(rawText)
	if !ok {
		return nil, http.StatusBadRequest, fmt.Errorf("未识别到有效的网盘分享链接（支持夸克 / UC / 阿里云盘 / 迅雷云盘）")
	}
	if strings.TrimSpace(passcode) != "" {
		ref.Passcode = strings.TrimSpace(passcode)
	}
	startFID := strings.TrimSpace(ref.StartFID)
	if startFID == "" {
		startFID = "0"
	}

	var (
		stoken string
		items  []provider.FileEntry
		err    error
	)

	switch ref.Kind {
	case provider.PanQuark:
		cl, _, gerr := a.getQuarkClient("")
		if gerr != nil {
			return nil, http.StatusUnauthorized, gerr
		}
		stoken, err = cl.GetStoken(ctx, ref.ShareID, ref.Passcode)
		if err != nil {
			return nil, http.StatusBadGateway, err
		}
		if stoken == "" {
			return nil, http.StatusBadRequest, fmt.Errorf("分享链接已失效或提取码错误")
		}
		items, err = cl.ShareDetail(ctx, ref.ShareID, stoken, startFID)

	case provider.PanUC:
		cl, _, gerr := a.getUCClient("")
		if gerr != nil {
			return nil, http.StatusUnauthorized, gerr
		}
		stoken, err = cl.GetStoken(ctx, ref.ShareID, ref.Passcode)
		if err != nil {
			return nil, http.StatusBadGateway, err
		}
		if stoken == "" {
			return nil, http.StatusBadRequest, fmt.Errorf("UC 分享链接已失效或提取码错误")
		}
		items, err = cl.ShareDetail(ctx, ref.ShareID, stoken, startFID)

	case provider.PanAliyun:
		cl, _, gerr := a.getAliyunClient("")
		if gerr != nil {
			return nil, http.StatusUnauthorized, gerr
		}
		stoken, err = cl.GetShareToken(ctx, ref.ShareID, ref.Passcode)
		if err != nil {
			return nil, http.StatusBadGateway, err
		}
		items, err = cl.ListShareWithToken(ctx, ref.ShareID, stoken, startFID)

	case provider.PanXunlei:
		cl, _, gerr := a.getXunleiClient("")
		if gerr != nil {
			return nil, http.StatusUnauthorized, gerr
		}
		items, err = cl.ListShare(ctx, *ref, startFID)

	default:
		return nil, http.StatusBadRequest, fmt.Errorf("不支持的网盘类型: %s", ref.Kind)
	}

	if err != nil {
		return nil, http.StatusBadGateway, err
	}

	// 记录解析历史（优先使用首个文件夹名，否则标注根目录文件数）
	histName := fmt.Sprintf("（根目录）· %d 项", len(items))
	isFolder := false
	for _, it := range items {
		if it.IsDir {
			histName = it.Name
			isFolder = true
			break
		}
	}
	if !isFolder && len(items) == 1 {
		histName = items[0].Name
	}
	_ = a.history.AddShareHistory(appstore.ShareHistoryEntry{
		PwdID:    ref.ShareID,
		Passcode: ref.Passcode,
		StartFID: startFID,
		Name:     histName,
		IsFolder: isFolder,
		PanKind:  ref.Kind,
	})
	a.logs.Info(fmt.Sprintf("解析%s分享 %s 成功，共 %d 项", ref.Kind.DisplayName(), ref.ShareID, len(items)))

	return &ClipboardShareResult{
		RawText:      strings.TrimSpace(rawText),
		Ref:          *ref,
		PanName:      ref.Kind.DisplayName(),
		Capabilities: provider.CapabilitiesOf(ref.Kind),
		Stoken:       stoken,
		Items:        items,
		ParsedAt:     time.Now().UTC(),
	}, http.StatusOK, nil
}

// ProcessClipboardText 处理来自桌面壳的剪贴板文本：按配置开关、长度 <= 20000 与 kind:share_id 去重后预解析并广播 SSE。
// 返回解析结果及是否真正触发了一次新分享识别。
func (a *AppService) ProcessClipboardText(ctx context.Context, text string) (*ClipboardShareResult, bool) {
	if !a.settings.Get().ClipboardAutoParse {
		a.ResetClipboardDedup()
		return nil, false
	}
	ref, ok := provider.ParseShareText(text)
	if !ok {
		return nil, false
	}
	dedupKey := fmt.Sprintf("%s:%s", ref.Kind, ref.ShareID)

	a.desktopMu.Lock()
	if a.clipLastKey == dedupKey {
		a.desktopMu.Unlock()
		return nil, false
	}
	a.clipLastKey = dedupKey
	a.desktopMu.Unlock()

	res, _, err := a.ParseShare(ctx, text, ref.Passcode)
	if err != nil {
		res = &ClipboardShareResult{
			RawText:      strings.TrimSpace(text),
			Ref:          *ref,
			PanName:      ref.Kind.DisplayName(),
			Capabilities: provider.CapabilitiesOf(ref.Kind),
			Error:        err.Error(),
			ParsedAt:     time.Now().UTC(),
		}
	}

	a.desktopMu.Lock()
	a.clipSeq++
	res.Seq = a.clipSeq
	a.latestClip = res.clone()
	snap := res.clone()
	a.desktopMu.Unlock()

	a.broadcastSSE("clipboard_share", snap)
	if snap.Error != "" {
		a.notifyDesktop("鸽子下载", "自动解析失败："+snap.Error)
	} else {
		a.notifyDesktop("鸽子下载", fmt.Sprintf("已解析 %s 分享 · 共 %d 项", snap.PanName, len(snap.Items)))
	}
	return snap, true
}

// ---------------- 桌面协同 REST 路由 ----------------

// POST /api/v1/desktop/activate
func (s *HTTPServer) handleDesktopActivate(w http.ResponseWriter, r *http.Request) {
	activated := s.app.triggerActivate()
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":        true,
		"activated": activated,
	})
}

// GET /api/v1/desktop/clipboard/latest
func (s *HTTPServer) handleDesktopClipboardLatest(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":    true,
		"share": s.app.LatestClipboardShare(),
	})
}

// POST /api/v1/desktop/clipboard
func (s *HTTPServer) handleDesktopClipboard(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Text string `json:"text"`
	}
	if err := decodeJSON(w, r, &body); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	res, triggered := s.app.ProcessClipboardText(r.Context(), body.Text)
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":        true,
		"triggered": triggered,
		"share":     res,
	})
}
