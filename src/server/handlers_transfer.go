// GeZi-Web —— 多网盘高并发下载器
// Copyright (C) 2026  GeZi contributors
// SPDX-License-Identifier: AGPL-3.0-or-later

package server

import (
	"context"
	"fmt"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"strings"

	"gezi/core/appstore"
	"gezi/core/export"
	"gezi/core/pathutil"
	"gezi/engine"
	"gezi/platform"
	"gezi/provider"
	"gezi/provider/quark"
)

// ---------------- 分享解析、目录浏览、下载与导出 ----------------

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
		writeError(w, http.StatusBadRequest, "未识别到有效的网盘分享链接（请检查链接是否完整）")
		return
	}
	if strings.TrimSpace(body.Passcode) != "" {
		ref.Passcode = strings.TrimSpace(body.Passcode)
	}
	if ref.Kind != provider.PanQuark {
		writeError(w, http.StatusBadRequest, fmt.Sprintf("已识别为 %s 链接，当前版本优先开放夸克网盘，其他网盘协议适配层后续接入", ref.Kind.DisplayName()))
		return
	}

	cl, _, err := s.app.getQuarkClient("")
	if err != nil {
		writeError(w, http.StatusUnauthorized, err.Error())
		return
	}
	stoken, err := cl.GetStoken(r.Context(), ref.ShareID, ref.Passcode)
	if err != nil {
		writeError(w, http.StatusBadGateway, err.Error())
		return
	}
	if stoken == "" {
		writeError(w, http.StatusBadRequest, "分享链接已失效或提取码错误")
		return
	}
	startFID := ref.StartFID
	if startFID == "" {
		startFID = "0"
	}
	items, err := cl.ShareDetail(r.Context(), ref.ShareID, stoken, startFID)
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
	s.app.logs.Info(fmt.Sprintf("解析夸克分享 %s 成功，共 %d 项", ref.ShareID, len(items)))

	writeJSON(w, http.StatusOK, map[string]any{
		"ok":     true,
		"ref":    ref,
		"stoken": stoken,
		"items":  items,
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
	cl, _, err := s.app.getQuarkClient("")
	if err != nil {
		writeError(w, http.StatusUnauthorized, err.Error())
		return
	}
	stoken := strings.TrimSpace(body.Stoken)
	if stoken == "" {
		stoken, err = cl.GetStoken(r.Context(), body.Ref.ShareID, body.Ref.Passcode)
		if err != nil {
			writeError(w, http.StatusBadGateway, err.Error())
			return
		}
	}
	items, err := cl.ShareDetail(r.Context(), body.Ref.ShareID, stoken, body.ParentFID)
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
		Ref     provider.ShareRef    `json:"ref"`
		Stoken  string               `json:"stoken"`
		Entries []provider.FileEntry `json:"entries"`
		Mode    string               `json:"mode"` // auto / transfer_free / save
	}
	if err := decodeJSON(w, r, &body); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	if len(body.Entries) == 0 {
		writeError(w, http.StatusBadRequest, "请至少选择一个文件或文件夹")
		return
	}
	cl, accKey, err := s.app.getQuarkClient("")
	if err != nil {
		writeError(w, http.StatusUnauthorized, err.Error())
		return
	}
	stoken := strings.TrimSpace(body.Stoken)
	if stoken == "" {
		stoken, err = cl.GetStoken(r.Context(), body.Ref.ShareID, body.Ref.Passcode)
		if err != nil || stoken == "" {
			if err == nil {
				err = fmt.Errorf("未取到分享凭证")
			}
			writeError(w, http.StatusBadGateway, err.Error())
			return
		}
	}

	// 递归展开所有选中的文件夹，生成带相对目录路径的扁平文件清单
	expanded, err := cl.ExpandShareTree(r.Context(), body.Ref.ShareID, stoken, body.Entries)
	if err != nil {
		writeError(w, http.StatusBadGateway, err.Error())
		return
	}
	if len(expanded) == 0 {
		writeError(w, http.StatusBadRequest, "所选文件夹下没有可下载的文件")
		return
	}

	mode := strings.ToLower(strings.TrimSpace(body.Mode))
	if mode == "" {
		mode = "auto"
	}

	prof := provider.ProfileFor(provider.PanQuark)
	extra := make(map[string]string)
	prof.ApplyHeaders(extra)

	enqueued := make([]engine.TaskRecord, 0, len(expanded))
	for _, ef := range expanded {
		var (
			dlURL    string
			storedID string
			source   engine.TaskSource
			entry    = ef.Entry
		)

		tryFree := mode == "transfer_free" || (mode == "auto" && entry.Size > 0 && entry.Size <= TransferFreeMaxBytes)
		if tryFree {
			if links, ferr := cl.GetShareDownload(r.Context(), []string{entry.FID}, []string{entry.Token}, body.Ref.ShareID, stoken); ferr == nil && len(links) > 0 && links[0].DownloadURL != "" {
				dlURL = links[0].DownloadURL
				source = engine.SourceShareFree
				mergeLinkHashes(&entry, links[0])
			} else if mode == "transfer_free" {
				msg := "免转存取链失败（夸克通常仅允许 ≤10MB 文件免转存，请尝试智能下载或转存下载）"
				if ferr != nil {
					msg += "：" + ferr.Error()
				}
				writeError(w, http.StatusBadGateway, msg)
				return
			}
		}

		if dlURL == "" {
			saved, serr := cl.SaveAndGetLinks(r.Context(), body.Ref, []provider.FileEntry{entry})
			if serr != nil {
				writeError(w, http.StatusBadGateway, serr.Error())
				return
			}
			if len(saved.Links) == 0 || saved.Links[0].DownloadURL == "" {
				writeError(w, http.StatusBadGateway, fmt.Sprintf("文件 %s 转存后未返回有效直链", entry.Name))
				return
			}
			dlURL = saved.Links[0].DownloadURL
			storedID = saved.Links[0].StoredID
			source = engine.SourceShareSaved
			mergeLinkHashes(&entry, saved.Links[0])
		}

		relDir := splitRelDir(ef.RelPath)
		rec, qerr := s.app.scheduler.Enqueue(engine.EnqueueRequest{
			Name:         entry.Name,
			RelDir:       relDir,
			PanKind:      provider.PanQuark,
			AccountKey:   accKey,
			Source:       source,
			ShareRef:     body.Ref,
			File:         entry,
			StoredID:     storedID,
			DirectURL:    dlURL,
			Cookie:       cl.CookieString(),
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

	s.app.logs.Info(fmt.Sprintf("已入队 %d 个夸克分享下载任务（mode=%s）", len(enqueued), mode))
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":    true,
		"count": len(enqueued),
		"tasks": enqueued,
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
	cl, _, err := s.app.getQuarkClient("")
	if err != nil {
		writeError(w, http.StatusUnauthorized, err.Error())
		return
	}
	stoken := strings.TrimSpace(body.Stoken)
	if stoken == "" {
		stoken, err = cl.GetStoken(r.Context(), body.Ref.ShareID, body.Ref.Passcode)
		if err != nil {
			writeError(w, http.StatusBadGateway, err.Error())
			return
		}
	}
	expanded, err := cl.ExpandShareTree(r.Context(), body.Ref.ShareID, stoken, body.Entries)
	if err != nil {
		writeError(w, http.StatusBadGateway, err.Error())
		return
	}

	items := make([]export.Item, 0, len(expanded))
	for _, ef := range expanded {
		var u string
		if ef.Entry.Size > 0 && ef.Entry.Size <= TransferFreeMaxBytes {
			if links, err := cl.GetShareDownload(r.Context(), []string{ef.Entry.FID}, []string{ef.Entry.Token}, body.Ref.ShareID, stoken); err == nil && len(links) > 0 {
				u = links[0].DownloadURL
			}
		}
		if u == "" {
			if saved, err := cl.SaveAndGetLinks(r.Context(), body.Ref, []provider.FileEntry{ef.Entry}); err == nil && len(saved.Links) > 0 {
				u = saved.Links[0].DownloadURL
			}
		}
		if u != "" {
			items = append(items, export.Item{URL: u, OutputPath: ef.RelPath})
		}
	}

	content := export.Build(items, export.Options{
		Kind:         provider.PanQuark,
		Cookie:       cl.CookieString(),
		RedactCookie: body.RedactCookie,
	}, parseExportFormat(body.Format))
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":      true,
		"count":   len(items),
		"content": content,
	})
}

// ---------------- 我的网盘浏览、下载与导出 ----------------

// GET /api/v1/drive/list?kind=quark&parent_id=0
func (s *HTTPServer) handleDriveList(w http.ResponseWriter, r *http.Request) {
	kind := parseKindQuery(r.URL.Query().Get("kind"))
	if kind != provider.PanQuark {
		writeError(w, http.StatusBadRequest, fmt.Sprintf("%s 协议底座已预留，当前版本开放夸克网盘浏览", kind.DisplayName()))
		return
	}
	parentID := strings.TrimSpace(r.URL.Query().Get("parent_id"))
	if parentID == "" {
		parentID = "0"
	}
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
		"items": items,
		"space": sp,
	})
}

// POST /api/v1/drive/download
func (s *HTTPServer) handleDriveDownload(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Kind    string               `json:"kind"`
		Entries []provider.FileEntry `json:"entries"`
	}
	if err := decodeJSON(w, r, &body); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	if len(body.Entries) == 0 {
		writeError(w, http.StatusBadRequest, "请至少选择一个文件或文件夹")
		return
	}
	cl, accKey, err := s.app.getQuarkClient("")
	if err != nil {
		writeError(w, http.StatusUnauthorized, err.Error())
		return
	}
	expanded, err := cl.ExpandOwnTree(r.Context(), body.Entries)
	if err != nil {
		writeError(w, http.StatusBadGateway, err.Error())
		return
	}
	if len(expanded) == 0 {
		writeError(w, http.StatusBadRequest, "所选文件夹下没有文件")
		return
	}

	prof := provider.ProfileFor(provider.PanQuark)
	extra := make(map[string]string)
	prof.ApplyHeaders(extra)

	enqueued := make([]engine.TaskRecord, 0, len(expanded))
	for _, ef := range expanded {
		links, err := cl.GetDownload(r.Context(), []string{ef.Entry.FID})
		if err != nil || len(links) == 0 || links[0].DownloadURL == "" {
			if err == nil {
				err = fmt.Errorf("文件 %s 未返回有效直链", ef.Entry.Name)
			}
			writeError(w, http.StatusBadGateway, err.Error())
			return
		}
		entry := ef.Entry
		mergeLinkHashes(&entry, links[0])
		rec, qerr := s.app.scheduler.Enqueue(engine.EnqueueRequest{
			Name:         entry.Name,
			RelDir:       splitRelDir(ef.RelPath),
			PanKind:      provider.PanQuark,
			AccountKey:   accKey,
			Source:       engine.SourceOwn,
			File:         entry,
			DirectURL:    links[0].DownloadURL,
			Cookie:       cl.CookieString(),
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
	s.app.logs.Info(fmt.Sprintf("已入队 %d 个我的网盘下载任务", len(enqueued)))
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":    true,
		"count": len(enqueued),
		"tasks": enqueued,
	})
}

// POST /api/v1/drive/export
func (s *HTTPServer) handleDriveExport(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Kind         string               `json:"kind"`
		Entries      []provider.FileEntry `json:"entries"`
		Format       string               `json:"format"`
		RedactCookie bool                 `json:"redact_cookie"`
	}
	if err := decodeJSON(w, r, &body); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	cl, _, err := s.app.getQuarkClient("")
	if err != nil {
		writeError(w, http.StatusUnauthorized, err.Error())
		return
	}
	expanded, err := cl.ExpandOwnTree(r.Context(), body.Entries)
	if err != nil {
		writeError(w, http.StatusBadGateway, err.Error())
		return
	}
	items := make([]export.Item, 0, len(expanded))
	for _, ef := range expanded {
		if links, err := cl.GetDownload(r.Context(), []string{ef.Entry.FID}); err == nil && len(links) > 0 && links[0].DownloadURL != "" {
			items = append(items, export.Item{URL: links[0].DownloadURL, OutputPath: ef.RelPath})
		}
	}
	content := export.Build(items, export.Options{
		Kind:         provider.PanQuark,
		Cookie:       cl.CookieString(),
		RedactCookie: body.RedactCookie,
	}, parseExportFormat(body.Format))
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":      true,
		"count":   len(items),
		"content": content,
	})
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
	if err := platform.RevealInFinder(body.Path); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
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
	cl, _, err := s.app.getQuarkClient("")
	if err != nil {
		writeError(w, http.StatusUnauthorized, err.Error())
		return
	}
	items := s.app.favorites.GetAll()
	results := make(map[string]int)
	seen := make(map[string]struct{})
	for _, it := range items {
		if it.PanKind != provider.PanQuark || it.ShareID == "" {
			continue
		}
		vk := it.ValidityKey()
		if _, dup := seen[vk]; dup {
			continue
		}
		seen[vk] = struct{}{}
		res := cl.ProbeShare(r.Context(), provider.ShareRef{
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
	case "labeled":
		return export.FormatLabeled
	case "curl":
		return export.FormatCurl
	case "aria2", "aria2c":
		return export.FormatAria2
	case "motrix":
		return export.FormatMotrix
	default:
		return export.FormatPlain
	}
}

// 编译期确保 quark 与 context 被使用且接口契合。
var _ = (*quark.Client)(nil)
var _ context.Context
