// GeZi-Web —— 多网盘高并发下载器
// Copyright (C) 2026  GeZi contributors
// SPDX-License-Identifier: AGPL-3.0-or-later

package server

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"strings"
	"time"

	"gezi/core/appstore"
	"gezi/core/export"
	"gezi/core/pathutil"
	"gezi/engine"
	"gezi/platform"
	"gezi/provider"
	"gezi/provider/aliyun"
)

type expandedItem struct {
	Entry   provider.FileEntry
	RelPath string
}

func newTaskGroupID() string {
	var b [8]byte
	if _, err := rand.Read(b[:]); err == nil {
		return "grp_" + hex.EncodeToString(b[:])
	}
	return fmt.Sprintf("grp_%d", time.Now().UnixNano())
}

// allocateTaskGroup 为同一次提交的下载批次分配唯一的 GroupID 与可读 GroupName，并在同网盘已有批次重名时自动追加序号后缀。
func (s *HTTPServer) allocateTaskGroup(kind provider.PanKind, entries []provider.FileEntry, explicitName, fallback string) (string, string) {
	base := strings.TrimSpace(explicitName)
	if base == "" {
		if len(entries) == 1 {
			base = strings.TrimSpace(entries[0].Name)
		} else if len(entries) > 1 {
			first := ""
			for _, e := range entries {
				if e.IsDir && strings.TrimSpace(e.Name) != "" {
					first = strings.TrimSpace(e.Name)
					break
				}
			}
			if first == "" {
				first = strings.TrimSpace(entries[0].Name)
			}
			if first != "" {
				base = fmt.Sprintf("%s 等 %d 项", first, len(entries))
			}
		}
	}
	if base == "" {
		base = strings.TrimSpace(fallback)
	}
	if base == "" {
		base = kind.DisplayName() + "下载"
	}

	used := make(map[string]struct{})
	for _, t := range s.app.scheduler.List() {
		if t.PanKind == kind && t.GroupName != "" {
			used[t.GroupName] = struct{}{}
		}
	}
	name := base
	for idx := 2; ; idx++ {
		if _, exists := used[name]; !exists {
			break
		}
		name = fmt.Sprintf("%s (%d)", base, idx)
	}
	return newTaskGroupID(), name
}

// ---------------- 四网盘分享解析、目录浏览、下载与导出 ----------------

// POST /api/v1/share/parse
func (s *HTTPServer) handleShareParse(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Text     string `json:"text"`
		Passcode string `json:"passcode"`
	}
	if err := decodeJSON(w, r, &body); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	ref, ok := provider.ParseShareURL(body.Text)
	if !ok {
		writeError(w, http.StatusBadRequest, "未识别到有效的网盘分享链接（支持夸克 / UC / 阿里云盘 / 迅雷云盘）")
		return
	}
	if strings.TrimSpace(body.Passcode) != "" {
		ref.Passcode = strings.TrimSpace(body.Passcode)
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
		cl, _, gerr := s.app.getQuarkClient("")
		if gerr != nil {
			writeError(w, http.StatusUnauthorized, gerr.Error())
			return
		}
		stoken, err = cl.GetStoken(r.Context(), ref.ShareID, ref.Passcode)
		if err != nil {
			writeError(w, http.StatusBadGateway, err.Error())
			return
		}
		if stoken == "" {
			writeError(w, http.StatusBadRequest, "分享链接已失效或提取码错误")
			return
		}
		items, err = cl.ShareDetail(r.Context(), ref.ShareID, stoken, startFID)

	case provider.PanUC:
		cl, _, gerr := s.app.getUCClient("")
		if gerr != nil {
			writeError(w, http.StatusUnauthorized, gerr.Error())
			return
		}
		stoken, err = cl.GetStoken(r.Context(), ref.ShareID, ref.Passcode)
		if err != nil {
			writeError(w, http.StatusBadGateway, err.Error())
			return
		}
		if stoken == "" {
			writeError(w, http.StatusBadRequest, "UC 分享链接已失效或提取码错误")
			return
		}
		items, err = cl.ShareDetail(r.Context(), ref.ShareID, stoken, startFID)

	case provider.PanAliyun:
		cl, _, gerr := s.app.getAliyunClient("")
		if gerr != nil {
			writeError(w, http.StatusUnauthorized, gerr.Error())
			return
		}
		stoken, err = cl.GetShareToken(r.Context(), ref.ShareID, ref.Passcode)
		if err != nil {
			writeError(w, http.StatusBadGateway, err.Error())
			return
		}
		items, err = cl.ListShareWithToken(r.Context(), ref.ShareID, stoken, startFID)

	case provider.PanXunlei:
		cl, _, gerr := s.app.getXunleiClient("")
		if gerr != nil {
			writeError(w, http.StatusUnauthorized, gerr.Error())
			return
		}
		items, err = cl.ListShare(r.Context(), *ref, startFID)

	default:
		writeError(w, http.StatusBadRequest, fmt.Sprintf("不支持的网盘类型: %s", ref.Kind))
		return
	}

	if err != nil {
		writeError(w, http.StatusBadGateway, err.Error())
		return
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
	_ = s.app.history.AddShareHistory(appstore.ShareHistoryEntry{
		PwdID:    ref.ShareID,
		Passcode: ref.Passcode,
		StartFID: startFID,
		Name:     histName,
		IsFolder: isFolder,
		PanKind:  ref.Kind,
	})
	s.app.logs.Info(fmt.Sprintf("解析%s分享 %s 成功，共 %d 项", ref.Kind.DisplayName(), ref.ShareID, len(items)))

	writeJSON(w, http.StatusOK, map[string]any{
		"ok":           true,
		"ref":          ref,
		"pan_name":     ref.Kind.DisplayName(),
		"capabilities": provider.CapabilitiesOf(ref.Kind),
		"stoken":       stoken,
		"items":        items,
	})
}

// POST /api/v1/share/dir
func (s *HTTPServer) handleShareDir(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Ref       provider.ShareRef `json:"ref"`
		Stoken    string            `json:"stoken"`
		ParentFID string            `json:"parent_fid"`
	}
	if err := decodeJSON(w, r, &body); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	kind := body.Ref.Kind
	if !kind.Valid() {
		kind = provider.PanQuark
		body.Ref.Kind = kind
	}

	var (
		stoken = strings.TrimSpace(body.Stoken)
		items  []provider.FileEntry
		err    error
	)

	switch kind {
	case provider.PanQuark:
		cl, _, gerr := s.app.getQuarkClient("")
		if gerr != nil {
			writeError(w, http.StatusUnauthorized, gerr.Error())
			return
		}
		if stoken == "" {
			stoken, err = cl.GetStoken(r.Context(), body.Ref.ShareID, body.Ref.Passcode)
			if err != nil {
				writeError(w, http.StatusBadGateway, err.Error())
				return
			}
		}
		items, err = cl.ShareDetail(r.Context(), body.Ref.ShareID, stoken, body.ParentFID)

	case provider.PanUC:
		cl, _, gerr := s.app.getUCClient("")
		if gerr != nil {
			writeError(w, http.StatusUnauthorized, gerr.Error())
			return
		}
		if stoken == "" {
			stoken, err = cl.GetStoken(r.Context(), body.Ref.ShareID, body.Ref.Passcode)
			if err != nil {
				writeError(w, http.StatusBadGateway, err.Error())
				return
			}
		}
		items, err = cl.ShareDetail(r.Context(), body.Ref.ShareID, stoken, body.ParentFID)

	case provider.PanAliyun:
		cl, _, gerr := s.app.getAliyunClient("")
		if gerr != nil {
			writeError(w, http.StatusUnauthorized, gerr.Error())
			return
		}
		if stoken == "" {
			stoken, err = cl.GetShareToken(r.Context(), body.Ref.ShareID, body.Ref.Passcode)
			if err != nil {
				writeError(w, http.StatusBadGateway, err.Error())
				return
			}
		}
		items, err = cl.ListShareWithToken(r.Context(), body.Ref.ShareID, stoken, body.ParentFID)

	case provider.PanXunlei:
		cl, _, gerr := s.app.getXunleiClient("")
		if gerr != nil {
			writeError(w, http.StatusUnauthorized, gerr.Error())
			return
		}
		items, err = cl.ListShare(r.Context(), body.Ref, body.ParentFID)

	default:
		writeError(w, http.StatusBadRequest, fmt.Sprintf("不支持的网盘类型: %s", kind))
		return
	}

	if err != nil {
		writeError(w, http.StatusBadGateway, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":     true,
		"stoken": stoken,
		"items":  items,
	})
}

// POST /api/v1/share/download
func (s *HTTPServer) handleShareDownload(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Ref       provider.ShareRef    `json:"ref"`
		Stoken    string               `json:"stoken"`
		Entries   []provider.FileEntry `json:"entries"`
		Mode      string               `json:"mode"` // auto / transfer_free / save
		GroupName string               `json:"group_name,omitempty"`
	}
	if err := decodeJSON(w, r, &body); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	if len(body.Entries) == 0 {
		writeError(w, http.StatusBadRequest, "请至少选择一个文件或文件夹")
		return
	}
	kind := body.Ref.Kind
	if !kind.Valid() {
		kind = provider.PanQuark
		body.Ref.Kind = kind
	}

	mode := strings.ToLower(strings.TrimSpace(body.Mode))
	if mode == "" {
		mode = "auto"
	}
	if kind == provider.PanXunlei && mode == "transfer_free" {
		writeError(w, http.StatusBadRequest, "迅雷云盘官方协议不支持免转存直取，请使用智能下载或转存下载（将自动转存至 /GeZi 并在下载完成后自动清理）")
		return
	}

	expanded, accKey, stoken, cookieStr, statusCode, err := s.expandShareSelection(r.Context(), body.Ref, body.Stoken, body.Entries)
	if err != nil {
		writeError(w, statusCode, err.Error())
		return
	}
	if len(expanded) == 0 {
		writeError(w, http.StatusBadRequest, "所选文件夹下没有可下载的文件")
		return
	}

	prof := provider.ProfileFor(kind)
	extra := make(map[string]string)
	prof.ApplyHeaders(extra)

	groupID, groupName := s.allocateTaskGroup(kind, body.Entries, body.GroupName, body.Ref.ShareID)

	enqueued := make([]engine.TaskRecord, 0, len(expanded))
	for _, ef := range expanded {
		entry := ef.Entry
		dlURL, storedID, source, ferr := s.resolveShareDownloadItem(r.Context(), body.Ref, stoken, &entry, mode)
		if ferr != nil {
			writeError(w, http.StatusBadGateway, ferr.Error())
			return
		}

		rec, qerr := s.app.scheduler.Enqueue(engine.EnqueueRequest{
			GroupID:      groupID,
			GroupName:    groupName,
			Name:         entry.Name,
			RelDir:       splitRelDir(ef.RelPath),
			PanKind:      kind,
			AccountKey:   accKey,
			Source:       source,
			ShareRef:     body.Ref,
			File:         entry,
			StoredID:     storedID,
			DirectURL:    dlURL,
			Cookie:       cookieStr,
			UserAgent:    prof.DownloadUserAgent,
			Referer:      prof.Referer,
			Origin:       prof.Origin,
			ExtraHeaders: extra,
		})
		if qerr != nil {
			writeError(w, http.StatusInternalServerError, qerr.Error())
			return
		}
		enqueued = append(enqueued, rec)
	}

	s.app.logs.Info(fmt.Sprintf("已入队 %d 个%s分享下载任务（mode=%s，批次=%s）", len(enqueued), kind.DisplayName(), mode, groupName))
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":         true,
		"count":      len(enqueued),
		"group_id":   groupID,
		"group_name": groupName,
		"tasks":      enqueued,
	})
}

// POST /api/v1/share/export
func (s *HTTPServer) handleShareExport(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Ref          provider.ShareRef    `json:"ref"`
		Stoken       string               `json:"stoken"`
		Entries      []provider.FileEntry `json:"entries"`
		Format       string               `json:"format"`
		RedactCookie bool                 `json:"redact_cookie"`
	}
	if err := decodeJSON(w, r, &body); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	kind := body.Ref.Kind
	if !kind.Valid() {
		kind = provider.PanQuark
		body.Ref.Kind = kind
	}

	expanded, _, stoken, cookieStr, statusCode, err := s.expandShareSelection(r.Context(), body.Ref, body.Stoken, body.Entries)
	if err != nil {
		writeError(w, statusCode, err.Error())
		return
	}

	items := make([]export.Item, 0, len(expanded))
	for _, ef := range expanded {
		entry := ef.Entry
		if dlURL, _, _, rerr := s.resolveShareDownloadItem(r.Context(), body.Ref, stoken, &entry, "auto"); rerr == nil && dlURL != "" {
			items = append(items, export.Item{URL: dlURL, OutputPath: ef.RelPath})
		}
	}

	content := export.Build(items, export.Options{
		Kind:         kind,
		Cookie:       cookieStr,
		RedactCookie: body.RedactCookie,
	}, parseExportFormat(body.Format))
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":      true,
		"count":   len(items),
		"content": content,
	})
}

func (s *HTTPServer) expandShareSelection(
	ctx context.Context,
	ref provider.ShareRef,
	stoken string,
	entries []provider.FileEntry,
) ([]expandedItem, string, string, string, int, error) {
	stoken = strings.TrimSpace(stoken)
	switch ref.Kind {
	case provider.PanQuark:
		cl, accKey, err := s.app.getQuarkClient("")
		if err != nil {
			return nil, "", "", "", http.StatusUnauthorized, err
		}
		if stoken == "" {
			stoken, err = cl.GetStoken(ctx, ref.ShareID, ref.Passcode)
			if err != nil || stoken == "" {
				if err == nil {
					err = fmt.Errorf("未取到夸克分享凭证")
				}
				return nil, "", "", "", http.StatusBadGateway, err
			}
		}
		raw, err := cl.ExpandShareTree(ctx, ref.ShareID, stoken, entries)
		if err != nil {
			return nil, "", "", "", http.StatusBadGateway, err
		}
		out := make([]expandedItem, 0, len(raw))
		for _, ef := range raw {
			out = append(out, expandedItem{Entry: ef.Entry, RelPath: ef.RelPath})
		}
		return out, accKey, stoken, cl.CookieString(), http.StatusOK, nil

	case provider.PanUC:
		cl, accKey, err := s.app.getUCClient("")
		if err != nil {
			return nil, "", "", "", http.StatusUnauthorized, err
		}
		if stoken == "" {
			stoken, err = cl.GetStoken(ctx, ref.ShareID, ref.Passcode)
			if err != nil || stoken == "" {
				if err == nil {
					err = fmt.Errorf("未取到 UC 分享凭证")
				}
				return nil, "", "", "", http.StatusBadGateway, err
			}
		}
		raw, err := cl.ExpandShareTree(ctx, ref.ShareID, stoken, entries)
		if err != nil {
			return nil, "", "", "", http.StatusBadGateway, err
		}
		out := make([]expandedItem, 0, len(raw))
		for _, ef := range raw {
			out = append(out, expandedItem{Entry: ef.Entry, RelPath: ef.RelPath})
		}
		return out, accKey, stoken, cl.CookieString(), http.StatusOK, nil

	case provider.PanAliyun:
		cl, accKey, err := s.app.getAliyunClient("")
		if err != nil {
			return nil, "", "", "", http.StatusUnauthorized, err
		}
		raw, err := cl.ExpandShareTree(ctx, ref, entries)
		if err != nil {
			return nil, "", "", "", http.StatusBadGateway, err
		}
		out := make([]expandedItem, 0, len(raw))
		for _, ef := range raw {
			out = append(out, expandedItem{Entry: ef.Entry, RelPath: ef.RelPath})
		}
		return out, accKey, stoken, "", http.StatusOK, nil

	case provider.PanXunlei:
		cl, accKey, err := s.app.getXunleiClient("")
		if err != nil {
			return nil, "", "", "", http.StatusUnauthorized, err
		}
		raw, err := cl.ExpandShareTree(ctx, ref, entries)
		if err != nil {
			return nil, "", "", "", http.StatusBadGateway, err
		}
		out := make([]expandedItem, 0, len(raw))
		for _, ef := range raw {
			out = append(out, expandedItem{Entry: ef.Entry, RelPath: ef.RelPath})
		}
		return out, accKey, stoken, "", http.StatusOK, nil

	default:
		return nil, "", "", "", http.StatusBadRequest, fmt.Errorf("不支持的网盘类型: %s", ref.Kind)
	}
}

func (s *HTTPServer) resolveShareDownloadItem(
	ctx context.Context,
	ref provider.ShareRef,
	stoken string,
	entry *provider.FileEntry,
	mode string,
) (dlURL string, storedID string, source engine.TaskSource, err error) {
	switch ref.Kind {
	case provider.PanQuark:
		cl, _, gerr := s.app.getQuarkClient("")
		if gerr != nil {
			return "", "", "", gerr
		}
		tryFree := mode == "transfer_free" || (mode == "auto" && entry.Size > 0 && entry.Size <= TransferFreeMaxBytes)
		if tryFree {
			if links, ferr := cl.GetShareDownload(ctx, []string{entry.FID}, []string{entry.Token}, ref.ShareID, stoken); ferr == nil && len(links) > 0 && links[0].DownloadURL != "" {
				mergeLinkHashes(entry, links[0])
				return links[0].DownloadURL, "", engine.SourceShareFree, nil
			} else if mode == "transfer_free" {
				msg := "免转存取链失败（夸克通常仅允许 ≤10MB 文件免转存，请尝试智能下载或转存下载）"
				if ferr != nil {
					msg += "：" + ferr.Error()
				}
				return "", "", "", fmt.Errorf("%s", msg)
			}
		}
		saved, serr := cl.SaveAndGetLinks(ctx, ref, []provider.FileEntry{*entry})
		if serr != nil {
			return "", "", "", serr
		}
		if len(saved.Links) == 0 || saved.Links[0].DownloadURL == "" {
			return "", "", "", fmt.Errorf("文件 %s 转存后未返回有效直链", entry.Name)
		}
		mergeLinkHashes(entry, saved.Links[0])
		return saved.Links[0].DownloadURL, saved.Links[0].StoredID, engine.SourceShareSaved, nil

	case provider.PanUC:
		cl, _, gerr := s.app.getUCClient("")
		if gerr != nil {
			return "", "", "", gerr
		}
		// UC 免转存无 10MB 限制：auto / transfer_free 均优先走三入口择优免转存，失败再降级转存 /GeZi
		if mode != "save" {
			if links, ferr := cl.GetShareDownload(ctx, []string{entry.FID}, []string{entry.Token}, ref.ShareID, stoken); ferr == nil && len(links) > 0 && links[0].DownloadURL != "" {
				mergeLinkHashes(entry, links[0])
				return links[0].DownloadURL, "", engine.SourceShareFree, nil
			} else if mode == "transfer_free" {
				msg := "UC 免转存取链失败，请尝试智能下载或转存下载"
				if ferr != nil {
					msg += "：" + ferr.Error()
				}
				return "", "", "", fmt.Errorf("%s", msg)
			}
		}
		saved, serr := cl.SaveAndGetLinks(ctx, ref, []provider.FileEntry{*entry})
		if serr != nil {
			return "", "", "", serr
		}
		if len(saved.Links) == 0 || saved.Links[0].DownloadURL == "" {
			return "", "", "", fmt.Errorf("UC 文件 %s 转存后未返回有效直链", entry.Name)
		}
		mergeLinkHashes(entry, saved.Links[0])
		return saved.Links[0].DownloadURL, saved.Links[0].StoredID, engine.SourceShareSaved, nil

	case provider.PanAliyun:
		cl, _, gerr := s.app.getAliyunClient("")
		if gerr != nil {
			return "", "", "", gerr
		}
		var (
			links []provider.DownloadLink
			lerr  error
		)
		if mode == "save" {
			links, lerr = cl.SaveAndGetLinks(ctx, ref, []provider.FileEntry{*entry})
		} else {
			// auto / transfer_free: 先免转存，遇 410 自动降级转存 /GeZi/t_xxx（带 StoredID）
			links, lerr = cl.GetShareDownloadLinks(ctx, ref, []provider.FileEntry{*entry})
		}
		if lerr != nil {
			return "", "", "", lerr
		}
		if len(links) == 0 || links[0].DownloadURL == "" {
			return "", "", "", fmt.Errorf("阿里云盘文件 %s 未返回有效直链", entry.Name)
		}
		mergeLinkHashes(entry, links[0])
		src := engine.SourceShareFree
		if links[0].StoredID != "" || mode == "save" {
			src = engine.SourceShareSaved
		}
		return links[0].DownloadURL, links[0].StoredID, src, nil

	case provider.PanXunlei:
		cl, _, gerr := s.app.getXunleiClient("")
		if gerr != nil {
			return "", "", "", gerr
		}
		links, lerr := cl.SaveAndGetLinks(ctx, ref, []provider.FileEntry{*entry})
		if lerr != nil {
			return "", "", "", lerr
		}
		if len(links) == 0 || links[0].DownloadURL == "" {
			return "", "", "", fmt.Errorf("迅雷云盘文件 %s 转存后未返回有效直链", entry.Name)
		}
		mergeLinkHashes(entry, links[0])
		return links[0].DownloadURL, links[0].StoredID, engine.SourceShareSaved, nil

	default:
		return "", "", "", fmt.Errorf("不支持的网盘类型: %s", ref.Kind)
	}
}

// ---------------- 四网盘「我的网盘」浏览、下载与导出 ----------------

func resolveAliyunDriveID(ctx context.Context, cl *aliyun.Client, driveType string) (driveID string, actualType string, err error) {
	if cl.OwnDriveID() == "" {
		if _, _, verr := cl.Validate(ctx); verr != nil {
			return "", "", verr
		}
	}
	dt := strings.ToLower(strings.TrimSpace(driveType))
	if dt == "backup" {
		if cl.DriveID() != "" {
			return cl.DriveID(), "backup", nil
		}
		if cl.ResourceDriveID() != "" {
			return cl.ResourceDriveID(), "resource", nil
		}
	} else {
		if cl.ResourceDriveID() != "" {
			return cl.ResourceDriveID(), "resource", nil
		}
		if cl.DriveID() != "" {
			return cl.DriveID(), "backup", nil
		}
	}
	return "", "", fmt.Errorf("阿里云盘未取到盘 ID（请先验证登录态）")
}

// GET /api/v1/drive/list?kind=quark|uc|aliyun|xunlei&parent_id=0&drive_type=resource|backup
func (s *HTTPServer) handleDriveList(w http.ResponseWriter, r *http.Request) {
	kind := parseKindQuery(r.URL.Query().Get("kind"))
	parentID := strings.TrimSpace(r.URL.Query().Get("parent_id"))
	if parentID == "" {
		parentID = "0"
	}

	switch kind {
	case provider.PanQuark:
		cl, _, err := s.app.getQuarkClient("")
		if err != nil {
			writeError(w, http.StatusUnauthorized, err.Error())
			return
		}
		items, err := cl.ListDir(r.Context(), parentID, 40)
		if err != nil {
			writeError(w, http.StatusBadGateway, err.Error())
			return
		}
		sp, _ := cl.GetCapacity(r.Context())
		writeJSON(w, http.StatusOK, map[string]any{
			"ok":    true,
			"kind":  kind,
			"items": items,
			"space": sp,
		})

	case provider.PanUC:
		cl, _, err := s.app.getUCClient("")
		if err != nil {
			writeError(w, http.StatusUnauthorized, err.Error())
			return
		}
		items, err := cl.ListOwnDir(r.Context(), parentID)
		if err != nil {
			writeError(w, http.StatusBadGateway, err.Error())
			return
		}
		sp, _ := cl.GetSpace(r.Context())
		writeJSON(w, http.StatusOK, map[string]any{
			"ok":    true,
			"kind":  kind,
			"items": items,
			"space": sp,
		})

	case provider.PanAliyun:
		cl, _, err := s.app.getAliyunClient("")
		if err != nil {
			writeError(w, http.StatusUnauthorized, err.Error())
			return
		}
		driveID, actualType, derr := resolveAliyunDriveID(r.Context(), cl, r.URL.Query().Get("drive_type"))
		if derr != nil {
			writeError(w, http.StatusBadGateway, derr.Error())
			return
		}
		items, err := cl.ListOwnDirInDrive(r.Context(), driveID, parentID)
		if err != nil {
			writeError(w, http.StatusBadGateway, err.Error())
			return
		}
		sp, _ := cl.GetSpace(r.Context())
		writeJSON(w, http.StatusOK, map[string]any{
			"ok":                true,
			"kind":              kind,
			"drive_type":        actualType,
			"drive_id":          driveID,
			"resource_drive_id": cl.ResourceDriveID(),
			"backup_drive_id":   cl.DriveID(),
			"items":             items,
			"space":             sp,
		})

	case provider.PanXunlei:
		cl, _, err := s.app.getXunleiClient("")
		if err != nil {
			writeError(w, http.StatusUnauthorized, err.Error())
			return
		}
		items, err := cl.ListOwnDir(r.Context(), parentID)
		if err != nil {
			writeError(w, http.StatusBadGateway, err.Error())
			return
		}
		sp, _ := cl.GetSpace(r.Context())
		writeJSON(w, http.StatusOK, map[string]any{
			"ok":    true,
			"kind":  kind,
			"items": items,
			"space": sp,
		})

	default:
		writeError(w, http.StatusBadRequest, fmt.Sprintf("不支持的网盘类型: %s", kind))
	}
}

// POST /api/v1/drive/download
func (s *HTTPServer) handleDriveDownload(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Kind      string               `json:"kind"`
		DriveType string               `json:"drive_type"`
		Entries   []provider.FileEntry `json:"entries"`
		GroupName string               `json:"group_name,omitempty"`
	}
	if err := decodeJSON(w, r, &body); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	if len(body.Entries) == 0 {
		writeError(w, http.StatusBadRequest, "请至少选择一个文件或文件夹")
		return
	}
	kind := parseKindQuery(body.Kind)

	expanded, accKey, cookieStr, driveID, statusCode, err := s.expandOwnSelection(r.Context(), kind, body.DriveType, body.Entries)
	if err != nil {
		writeError(w, statusCode, err.Error())
		return
	}
	if len(expanded) == 0 {
		writeError(w, http.StatusBadRequest, "所选文件夹下没有文件")
		return
	}

	prof := provider.ProfileFor(kind)
	extra := make(map[string]string)
	prof.ApplyHeaders(extra)

	groupID, groupName := s.allocateTaskGroup(kind, body.Entries, body.GroupName, kind.DisplayName())

	enqueued := make([]engine.TaskRecord, 0, len(expanded))
	for _, ef := range expanded {
		entry := ef.Entry
		dl, derr := s.resolveOwnDownloadItem(r.Context(), kind, driveID, entry)
		if derr != nil {
			writeError(w, http.StatusBadGateway, derr.Error())
			return
		}
		mergeLinkHashes(&entry, dl)
		if kind == provider.PanAliyun && driveID != "" {
			// 记录盘 ID（资源盘/备份盘），供下载中断后 ResolveLink 重取直链时使用同一盘
			entry.Token = driveID
		}
		rec, qerr := s.app.scheduler.Enqueue(engine.EnqueueRequest{
			GroupID:      groupID,
			GroupName:    groupName,
			Name:         entry.Name,
			RelDir:       splitRelDir(ef.RelPath),
			PanKind:      kind,
			AccountKey:   accKey,
			Source:       engine.SourceOwn,
			File:         entry,
			DirectURL:    dl.DownloadURL,
			Cookie:       cookieStr,
			UserAgent:    prof.DownloadUserAgent,
			Referer:      prof.Referer,
			Origin:       prof.Origin,
			ExtraHeaders: extra,
		})
		if qerr != nil {
			writeError(w, http.StatusInternalServerError, qerr.Error())
			return
		}
		enqueued = append(enqueued, rec)
	}
	s.app.logs.Info(fmt.Sprintf("已入队 %d 个%s自有网盘下载任务（批次=%s）", len(enqueued), kind.DisplayName(), groupName))
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":         true,
		"count":      len(enqueued),
		"group_id":   groupID,
		"group_name": groupName,
		"tasks":      enqueued,
	})
}

// POST /api/v1/drive/export
func (s *HTTPServer) handleDriveExport(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Kind         string               `json:"kind"`
		DriveType    string               `json:"drive_type"`
		Entries      []provider.FileEntry `json:"entries"`
		Format       string               `json:"format"`
		RedactCookie bool                 `json:"redact_cookie"`
	}
	if err := decodeJSON(w, r, &body); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	kind := parseKindQuery(body.Kind)
	expanded, _, cookieStr, driveID, statusCode, err := s.expandOwnSelection(r.Context(), kind, body.DriveType, body.Entries)
	if err != nil {
		writeError(w, statusCode, err.Error())
		return
	}

	items := make([]export.Item, 0, len(expanded))
	for _, ef := range expanded {
		if dl, derr := s.resolveOwnDownloadItem(r.Context(), kind, driveID, ef.Entry); derr == nil && dl.DownloadURL != "" {
			items = append(items, export.Item{URL: dl.DownloadURL, OutputPath: ef.RelPath})
		}
	}
	content := export.Build(items, export.Options{
		Kind:         kind,
		Cookie:       cookieStr,
		RedactCookie: body.RedactCookie,
	}, parseExportFormat(body.Format))
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":      true,
		"count":   len(items),
		"content": content,
	})
}

func (s *HTTPServer) expandOwnSelection(
	ctx context.Context,
	kind provider.PanKind,
	driveType string,
	entries []provider.FileEntry,
) ([]expandedItem, string, string, string, int, error) {
	switch kind {
	case provider.PanQuark:
		cl, accKey, err := s.app.getQuarkClient("")
		if err != nil {
			return nil, "", "", "", http.StatusUnauthorized, err
		}
		raw, err := cl.ExpandOwnTree(ctx, entries)
		if err != nil {
			return nil, "", "", "", http.StatusBadGateway, err
		}
		out := make([]expandedItem, 0, len(raw))
		for _, ef := range raw {
			out = append(out, expandedItem{Entry: ef.Entry, RelPath: ef.RelPath})
		}
		return out, accKey, cl.CookieString(), "", http.StatusOK, nil

	case provider.PanUC:
		cl, accKey, err := s.app.getUCClient("")
		if err != nil {
			return nil, "", "", "", http.StatusUnauthorized, err
		}
		raw, err := cl.ExpandOwnTree(ctx, entries)
		if err != nil {
			return nil, "", "", "", http.StatusBadGateway, err
		}
		out := make([]expandedItem, 0, len(raw))
		for _, ef := range raw {
			out = append(out, expandedItem{Entry: ef.Entry, RelPath: ef.RelPath})
		}
		return out, accKey, cl.CookieString(), "", http.StatusOK, nil

	case provider.PanAliyun:
		cl, accKey, err := s.app.getAliyunClient("")
		if err != nil {
			return nil, "", "", "", http.StatusUnauthorized, err
		}
		driveID, _, derr := resolveAliyunDriveID(ctx, cl, driveType)
		if derr != nil {
			return nil, "", "", "", http.StatusBadGateway, derr
		}
		raw, err := cl.ExpandOwnTreeInDrive(ctx, driveID, entries)
		if err != nil {
			return nil, "", "", "", http.StatusBadGateway, err
		}
		out := make([]expandedItem, 0, len(raw))
		for _, ef := range raw {
			out = append(out, expandedItem{Entry: ef.Entry, RelPath: ef.RelPath})
		}
		return out, accKey, "", driveID, http.StatusOK, nil

	case provider.PanXunlei:
		cl, accKey, err := s.app.getXunleiClient("")
		if err != nil {
			return nil, "", "", "", http.StatusUnauthorized, err
		}
		raw, err := cl.ExpandOwnTree(ctx, entries)
		if err != nil {
			return nil, "", "", "", http.StatusBadGateway, err
		}
		out := make([]expandedItem, 0, len(raw))
		for _, ef := range raw {
			out = append(out, expandedItem{Entry: ef.Entry, RelPath: ef.RelPath})
		}
		return out, accKey, "", "", http.StatusOK, nil

	default:
		return nil, "", "", "", http.StatusBadRequest, fmt.Errorf("不支持的网盘类型: %s", kind)
	}
}

func (s *HTTPServer) resolveOwnDownloadItem(ctx context.Context, kind provider.PanKind, driveID string, entry provider.FileEntry) (provider.DownloadLink, error) {
	switch kind {
	case provider.PanQuark:
		cl, _, err := s.app.getQuarkClient("")
		if err != nil {
			return provider.DownloadLink{}, err
		}
		links, err := cl.GetDownload(ctx, []string{entry.FID})
		if err != nil || len(links) == 0 || links[0].DownloadURL == "" {
			if err == nil {
				err = fmt.Errorf("文件 %s 未返回有效直链", entry.Name)
			}
			return provider.DownloadLink{}, err
		}
		return links[0], nil

	case provider.PanUC:
		cl, _, err := s.app.getUCClient("")
		if err != nil {
			return provider.DownloadLink{}, err
		}
		links, err := cl.GetOwnDownloadLinks(ctx, []provider.FileEntry{entry})
		if err != nil || len(links) == 0 || links[0].DownloadURL == "" {
			if err == nil {
				err = fmt.Errorf("UC 文件 %s 未返回有效直链", entry.Name)
			}
			return provider.DownloadLink{}, err
		}
		return links[0], nil

	case provider.PanAliyun:
		cl, _, err := s.app.getAliyunClient("")
		if err != nil {
			return provider.DownloadLink{}, err
		}
		var links []provider.DownloadLink
		if driveID != "" {
			links, err = cl.GetOwnDownloadLinksInDrive(ctx, driveID, []provider.FileEntry{entry})
		} else {
			links, err = cl.GetOwnDownloadLinks(ctx, []provider.FileEntry{entry})
		}
		if err != nil || len(links) == 0 || links[0].DownloadURL == "" {
			if err == nil {
				err = fmt.Errorf("阿里云盘文件 %s 未返回有效直链", entry.Name)
			}
			return provider.DownloadLink{}, err
		}
		return links[0], nil

	case provider.PanXunlei:
		cl, _, err := s.app.getXunleiClient("")
		if err != nil {
			return provider.DownloadLink{}, err
		}
		links, err := cl.GetOwnDownloadLinks(ctx, []provider.FileEntry{entry})
		if err != nil || len(links) == 0 || links[0].DownloadURL == "" {
			if err == nil {
				err = fmt.Errorf("迅雷云盘文件 %s 未返回有效直链", entry.Name)
			}
			return provider.DownloadLink{}, err
		}
		return links[0], nil

	default:
		return provider.DownloadLink{}, fmt.Errorf("不支持的网盘类型: %s", kind)
	}
}

// ---------------- 任务管理与桌面联动 ----------------

func (s *HTTPServer) handleTasksList(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":    true,
		"tasks": s.app.scheduler.List(),
	})
}

func (s *HTTPServer) handleTaskPause(w http.ResponseWriter, r *http.Request) {
	if err := s.app.scheduler.Pause(r.PathValue("id")); err != nil {
		writeError(w, http.StatusNotFound, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (s *HTTPServer) handleTaskResume(w http.ResponseWriter, r *http.Request) {
	if err := s.app.scheduler.Resume(r.PathValue("id")); err != nil {
		writeError(w, http.StatusNotFound, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (s *HTTPServer) handleTaskCancel(w http.ResponseWriter, r *http.Request) {
	if err := s.app.scheduler.Cancel(r.PathValue("id")); err != nil {
		writeError(w, http.StatusNotFound, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (s *HTTPServer) handleTaskDelete(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	deleteFile := strings.EqualFold(r.URL.Query().Get("delete_file"), "true")
	var dest string
	if rec, ok := s.app.scheduler.Get(id); ok {
		dest = rec.Dest
	}
	if err := s.app.scheduler.Remove(id); err != nil {
		writeError(w, http.StatusNotFound, err.Error())
		return
	}
	if deleteFile && dest != "" {
		_ = os.Remove(dest)
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (s *HTTPServer) handleTasksPauseAll(w http.ResponseWriter, r *http.Request) {
	s.app.scheduler.PauseAll()
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (s *HTTPServer) handleTasksResumeAll(w http.ResponseWriter, r *http.Request) {
	s.app.scheduler.ResumeAll()
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (s *HTTPServer) handleTasksClearCompleted(w http.ResponseWriter, r *http.Request) {
	n := s.app.scheduler.ClearCompleted()
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "removed": n})
}

func (s *HTTPServer) handleTaskReveal(w http.ResponseWriter, r *http.Request) {
	rec, ok := s.app.scheduler.Get(r.PathValue("id"))
	if !ok {
		writeError(w, http.StatusNotFound, "任务不存在")
		return
	}
	if err := platform.RevealInFinder(rec.Dest); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (s *HTTPServer) handleTaskPlay(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	rec, ok := s.app.scheduler.Get(id)
	if !ok {
		writeError(w, http.StatusNotFound, "任务不存在")
		return
	}
	// 设置边下边播头部 64MB 优先窗口
	s.app.scheduler.SetPriorityWindow(id, 0, 64*1024*1024)
	if err := platform.OpenInPlayer(rec.Dest); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	s.app.logs.Info("已拉起本机播放器边下边播：" + rec.Name)
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (s *HTTPServer) handleSystemOpenOutDir(w http.ResponseWriter, r *http.Request) {
	outDir := s.app.settings.Get().OutDir
	_ = os.MkdirAll(outDir, 0o755)
	if err := platform.OpenDirectory(outDir); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (s *HTTPServer) handleSystemReveal(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Path string `json:"path"`
	}
	if err := decodeJSON(w, r, &body); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	safePath, allowed := s.isAllowedRevealPath(body.Path)
	if !allowed {
		writeError(w, http.StatusForbidden, "仅允许在访达中定位下载目录或已记录的下载文件")
		return
	}
	if err := platform.RevealInFinder(safePath); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

// isAllowedRevealPath 严格校验待定位路径是否落在受控范围内：
//  1. 当前配置的下载目录 OutDir 本身或其子路径（含符号链接防越界与兄弟目录前缀防御）；
//  2. 当前调度器任务记录的保存路径 Dest；
//  3. 下载历史中已记录的文件路径 Path。
func (s *HTTPServer) isAllowedRevealPath(rawPath string) (string, bool) {
	p := strings.TrimSpace(rawPath)
	if p == "" || strings.ContainsRune(p, '\x00') {
		return "", false
	}
	absTarget, err := filepath.Abs(filepath.Clean(p))
	if err != nil {
		return "", false
	}
	canonTarget := resolveCanonicalPath(absTarget)

	// 1) 校验是否在当前下载目录 OutDir 内（词法路径与符号链接解析后的真实路径均须落在目录内）
	if outDir := strings.TrimSpace(s.app.settings.Get().OutDir); outDir != "" {
		if absOut, oerr := filepath.Abs(filepath.Clean(outDir)); oerr == nil {
			canonOut := resolveCanonicalPath(absOut)
			if isPathWithinDir(absTarget, absOut) && isPathWithinDir(canonTarget, canonOut) {
				return absTarget, true
			}
		}
	}

	// 2) 命中当前下载任务队列的保存路径
	for _, task := range s.app.scheduler.List() {
		if task.Dest != "" && sameCanonicalPath(absTarget, canonTarget, task.Dest) {
			return absTarget, true
		}
	}

	// 3) 命中下载历史已记录路径
	for _, rec := range s.app.history.GetHistory() {
		if rec.Path != "" && sameCanonicalPath(absTarget, canonTarget, rec.Path) {
			return absTarget, true
		}
	}

	return "", false
}

func resolveCanonicalPath(absPath string) string {
	cleaned := filepath.Clean(absPath)
	if resolved, err := filepath.EvalSymlinks(cleaned); err == nil {
		return filepath.Clean(resolved)
	}
	// 文件可能尚未落盘或已移动：向上追溯存在的祖先目录做符号链接归一
	cur := cleaned
	var tail []string
	for {
		parent := filepath.Dir(cur)
		if parent == cur {
			return cleaned
		}
		tail = append([]string{filepath.Base(cur)}, tail...)
		cur = parent
		if resolved, err := filepath.EvalSymlinks(cur); err == nil {
			parts := append([]string{resolved}, tail...)
			return filepath.Clean(filepath.Join(parts...))
		}
	}
}

func isPathWithinDir(target, baseDir string) bool {
	rel, err := filepath.Rel(filepath.Clean(baseDir), filepath.Clean(target))
	if err != nil {
		return false
	}
	if rel == "." {
		return true
	}
	if rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) || filepath.IsAbs(rel) {
		return false
	}
	return true
}

func sameCanonicalPath(absTarget, canonTarget, allowed string) bool {
	absAllowed, err := filepath.Abs(filepath.Clean(allowed))
	if err != nil {
		return false
	}
	if absTarget == absAllowed {
		return true
	}
	return canonTarget == resolveCanonicalPath(absAllowed)
}

// ---------------- 收藏、历史、设置与脱敏日志 ----------------

func (s *HTTPServer) handleFavoritesList(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":    true,
		"items": s.app.favorites.GetAll(),
	})
}

func (s *HTTPServer) handleFavoritesAdd(w http.ResponseWriter, r *http.Request) {
	var entry appstore.FavoriteEntry
	if err := decodeJSON(w, r, &entry); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	added, err := s.app.favorites.Add(entry)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "added": added})
}

func (s *HTTPServer) handleFavoritesRename(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Entry   appstore.FavoriteEntry `json:"entry"`
		NewName string                 `json:"new_name"`
	}
	if err := decodeJSON(w, r, &body); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	changed, err := s.app.favorites.Rename(body.Entry, body.NewName)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "changed": changed})
}

func (s *HTTPServer) handleFavoritesDelete(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Entry appstore.FavoriteEntry `json:"entry"`
	}
	if err := decodeJSON(w, r, &body); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	removed, err := s.app.favorites.Remove(body.Entry)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "removed": removed})
}

func (s *HTTPServer) handleFavoritesProbe(w http.ResponseWriter, r *http.Request) {
	items := s.app.favorites.GetAll()
	results := make(map[string]int)
	seen := make(map[string]struct{})
	probedAny := false
	hasShareFavorites := false
	var firstAuthErr error

	for _, it := range items {
		if !it.PanKind.Valid() || strings.TrimSpace(it.ShareID) == "" {
			continue
		}
		hasShareFavorites = true
		vk := it.ValidityKey()
		if _, dup := seen[vk]; dup {
			continue
		}
		seen[vk] = struct{}{}

		prov, _, err := s.app.getProvider(it.PanKind, "")
		if err != nil {
			if firstAuthErr == nil {
				firstAuthErr = err
			}
			results[vk] = 0
			continue
		}
		probedAny = true
		res, _ := prov.ProbeShare(r.Context(), provider.ShareRef{
			Kind:     it.PanKind,
			ShareID:  it.ShareID,
			Passcode: it.Passcode,
		})
		switch res.Status {
		case provider.ShareProbeAlive:
			results[vk] = 1
		case provider.ShareProbeInvalid:
			results[vk] = 2
		default:
			results[vk] = 0
		}
	}

	if hasShareFavorites && !probedAny && firstAuthErr != nil {
		writeError(w, http.StatusUnauthorized, firstAuthErr.Error())
		return
	}
	_ = s.app.favorites.SetValidity(results)
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "results": results})
}

func (s *HTTPServer) handleHistoryList(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":        true,
		"shares":    s.app.history.GetShareHistory(),
		"downloads": s.app.history.GetHistory(),
	})
}

func (s *HTTPServer) handleHistoryPin(w http.ResponseWriter, r *http.Request) {
	var body struct {
		PanKind provider.PanKind `json:"pan_kind"`
		PwdID   string           `json:"pwd_id"`
		Pinned  bool             `json:"pinned"`
	}
	if err := decodeJSON(w, r, &body); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	if err := s.app.history.SetSharePinned(body.PanKind, body.PwdID, body.Pinned); err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (s *HTTPServer) handleHistoryDelete(w http.ResponseWriter, r *http.Request) {
	typ := strings.ToLower(strings.TrimSpace(r.URL.Query().Get("type")))
	switch typ {
	case "shares":
		_ = s.app.history.ClearShareHistory()
	case "downloads":
		_ = s.app.history.ClearHistory()
	case "share_one":
		kind := parseKindQuery(r.URL.Query().Get("kind"))
		pwdID := strings.TrimSpace(r.URL.Query().Get("pwd_id"))
		_ = s.app.history.RemoveShareHistory(kind, pwdID)
	default:
		_ = s.app.history.ClearHistory()
		_ = s.app.history.ClearShareHistory()
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (s *HTTPServer) handleSettingsGet(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":       true,
		"settings": s.app.settings.Get(),
	})
}

func (s *HTTPServer) handleSettingsPut(w http.ResponseWriter, r *http.Request) {
	var incoming appstore.Settings
	if err := decodeJSON(w, r, &incoming); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	if strings.TrimSpace(incoming.OutDir) != "" {
		if err := pathutil.PreflightWritable(filepath.Join(incoming.OutDir, ".gezi_probe")); err != nil {
			writeError(w, http.StatusBadRequest, "下载目录不可写："+err.Error())
			return
		}
	}
	oldSettings := s.app.settings.Get()
	saved, err := s.app.settings.Save(incoming)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "保存设置失败："+err.Error())
		return
	}
	s.app.reloadTransportIfProxyChanged(oldSettings.UseSystemProxy, saved.UseSystemProxy)
	s.app.logs.Info("已保存应用设置")
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":       true,
		"settings": saved,
	})
}

func (s *HTTPServer) handleLogsGet(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":      true,
		"entries": s.app.logs.Recent(500),
	})
}

func (s *HTTPServer) handleLogsClear(w http.ResponseWriter, r *http.Request) {
	if err := s.app.logs.Clear(); err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

// ---------------- 工具函数 ----------------

func mergeLinkHashes(entry *provider.FileEntry, dl provider.DownloadLink) {
	if dl.Size > 0 {
		entry.Size = dl.Size
	}
	if entry.MD5 == "" && dl.MD5 != "" {
		entry.MD5 = dl.MD5
	}
	if entry.SHA1 == "" && dl.SHA1 != "" {
		entry.SHA1 = dl.SHA1
	}
	if entry.SHA256 == "" && dl.SHA256 != "" {
		entry.SHA256 = dl.SHA256
	}
}

func splitRelDir(relPath string) string {
	dir := path.Dir(strings.ReplaceAll(relPath, "\\", "/"))
	if dir == "." || dir == "/" {
		return ""
	}
	return dir
}

func parseExportFormat(raw string) export.Format {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "plain":
		return export.FormatPlain
	case "labeled":
		return export.FormatLabeled
	case "curl":
		return export.FormatCurl
	case "motrix":
		return export.FormatMotrix
	default:
		return export.FormatAria2
	}
}
