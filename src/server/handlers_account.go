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

	"gezi/core/accountstore"
	"gezi/core/budget"
	"gezi/core/cookie"
	"gezi/platform"
	"gezi/provider"
	"gezi/provider/qr"
)

// accountView 对外输出的脱敏账号视图（绝不返回 Cookie 明文）。
type accountView struct {
	Key                  string           `json:"key"`
	Nick                 string           `json:"nick"`
	AvatarURL            string           `json:"avatar_url,omitempty"`
	PanKind              provider.PanKind `json:"pan_kind"`
	IsPrimary            bool             `json:"is_primary"`
	Remark               string           `json:"remark,omitempty"`
	LastUsedUTC          time.Time        `json:"last_used_utc"`
	CredentialUnreadable bool             `json:"credential_unreadable"`
}

func toAccountView(p accountstore.Profile) accountView {
	return accountView{
		Key:                  p.Key,
		Nick:                 p.Nick,
		AvatarURL:            p.AvatarURL,
		PanKind:              p.PanKind,
		IsPrimary:            p.IsPrimary,
		Remark:               p.Remark,
		LastUsedUTC:          p.LastUsedUTC,
		CredentialUnreadable: p.CredentialUnreadable,
	}
}

type panMetaView struct {
	Kind           provider.PanKind      `json:"kind"`
	Name           string                `json:"name"`
	Registered     bool                  `json:"registered"`
	DefaultBudget  int                   `json:"default_budget"`
	Capabilities   provider.Capabilities `json:"capabilities"`
	CredentialHint string                `json:"credential_hint"`
}

func (s *HTTPServer) buildPanMetaList() []panMetaView {
	kinds := provider.AllPanKinds()
	out := make([]panMetaView, 0, len(kinds))
	for _, k := range kinds {
		out = append(out, panMetaView{
			Kind:           k,
			Name:           k.DisplayName(),
			Registered:     s.app.registry.Has(k),
			DefaultBudget:  budget.DefaultPanBudget(k),
			Capabilities:   provider.CapabilitiesOf(k),
			CredentialHint: provider.CredentialHint(k),
		})
	}
	return out
}

func (s *HTTPServer) listAccountViews(kind provider.PanKind) ([]accountView, *accountView) {
	list, _ := s.app.accounts.List(kind)
	views := make([]accountView, 0, len(list))
	var primary *accountView
	for _, p := range list {
		v := toAccountView(p)
		views = append(views, v)
		if p.IsPrimary && primary == nil {
			cp := v
			primary = &cp
		}
	}
	if primary == nil && len(views) > 0 {
		cp := views[0]
		primary = &cp
	}
	return views, primary
}

func (s *HTTPServer) tryFetchSpace(ctx context.Context) provider.SpaceInfo {
	cl, _, err := s.app.getQuarkClient("")
	if err != nil {
		return provider.SpaceInfo{}
	}
	cctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	sp, err := cl.GetCapacity(cctx)
	if err != nil {
		return provider.SpaceInfo{}
	}
	return sp
}

// GET /api/v1/bootstrap
func (s *HTTPServer) handleBootstrap(w http.ResponseWriter, r *http.Request) {
	accounts, primary := s.listAccountViews(provider.PanQuark)
	var sp provider.SpaceInfo
	if primary != nil && !primary.CredentialUnreadable {
		sp = s.tryFetchSpace(r.Context())
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":               true,
		"version":          s.app.version,
		"platform":         platform.DetectCapabilities(),
		"settings":         s.app.settings.Get(),
		"pans":             s.buildPanMetaList(),
		"accounts":         accounts,
		"primary_account":  primary,
		"space":            sp,
		"tasks":            s.app.scheduler.List(),
		"favorites":        s.app.favorites.GetAll(),
		"share_history":    s.app.history.GetShareHistory(),
		"download_history": s.app.history.GetHistory(),
	})
}

// GET /api/v1/accounts?kind=quark
func (s *HTTPServer) handleAccountsList(w http.ResponseWriter, r *http.Request) {
	kind := parseKindQuery(r.URL.Query().Get("kind"))
	accounts, primary := s.listAccountViews(kind)
	var sp provider.SpaceInfo
	if kind == provider.PanQuark && primary != nil && !primary.CredentialUnreadable {
		sp = s.tryFetchSpace(r.Context())
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":       true,
		"kind":     kind,
		"accounts": accounts,
		"primary":  primary,
		"space":    sp,
	})
}

// POST /api/v1/accounts/qr/start
func (s *HTTPServer) handleQRStart(w http.ResponseWriter, r *http.Request) {
	svc := s.app.newQRLoginService()
	res, err := svc.GetQRCode(r.Context())
	if err != nil {
		writeError(w, http.StatusBadGateway, err.Error())
		return
	}
	sess := &qrSession{
		ID:        randomSessionID(),
		Token:     res.Token,
		QRURL:     res.QRURL,
		QRSVG:     res.QRSVG,
		CreatedAt: time.Now(),
	}
	s.app.saveQRSession(sess)
	s.app.logs.Info("已申请夸克扫码登录二维码")
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":         true,
		"session_id": sess.ID,
		"token":      sess.Token,
		"qr_url":     sess.QRURL,
		"qr_svg":     sess.QRSVG,
	})
}

// GET /api/v1/accounts/qr/poll?session_id=...
func (s *HTTPServer) handleQRPoll(w http.ResponseWriter, r *http.Request) {
	sid := strings.TrimSpace(r.URL.Query().Get("session_id"))
	sess, ok := s.app.getQRSession(sid)
	if !ok {
		writeJSON(w, http.StatusOK, map[string]any{
			"ok":      true,
			"stage":   qr.StageExpired,
			"message": "登录会话已过期，请刷新二维码",
		})
		return
	}

	svc := s.app.newQRLoginService()
	pollRes, err := svc.PollOnce(r.Context(), sess.Token)
	if err != nil {
		writeError(w, http.StatusBadGateway, "轮询扫码状态失败: "+err.Error())
		return
	}
	if pollRes.Stage != qr.StageGotTicket {
		writeJSON(w, http.StatusOK, map[string]any{
			"ok":      true,
			"stage":   pollRes.Stage,
			"status":  pollRes.Status,
			"message": pollRes.Message,
		})
		return
	}

	// 扫码确认成功：自动用 service_ticket 换取完整 Cookie、保存账号并设为主账号
	outcome := svc.ExchangeTicket(r.Context(), pollRes.Ticket)
	if !outcome.OK {
		msg := outcome.Error
		if outcome.Detail != "" {
			msg += "（" + outcome.Detail + "）"
		}
		writeError(w, http.StatusBadGateway, msg)
		return
	}

	key := strings.TrimSpace(outcome.UID)
	nick := strings.TrimSpace(outcome.Nickname)
	avatar := strings.TrimSpace(outcome.Avatar)

	// 校验并补齐昵称/UID/空间容量
	tmpClient := s.app.newQuarkClient("", outcome.Cookie, false)
	defer tmpClient.Close()
	if n, av, id, ferr := tmpClient.FetchAccountInfo(r.Context()); ferr == nil {
		if nick == "" {
			nick = n
		}
		if avatar == "" {
			avatar = av
		}
		if key == "" {
			key = id
		}
	}
	if key == "" {
		key = nick
	}
	if key == "" {
		key = fmt.Sprintf("quark_%d", time.Now().Unix())
	}
	if nick == "" {
		nick = "夸克用户"
	}

	saved, err := s.app.accounts.Save(provider.PanQuark, key, nick, outcome.Cookie, avatar)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "保存账号失败: "+err.Error())
		return
	}
	_ = s.app.accounts.SetPrimary(provider.PanQuark, saved.Key)
	s.app.invalidateAllClients()
	sp := s.tryFetchSpace(r.Context())
	s.app.logs.Info(fmt.Sprintf("夸克扫码登录成功：%s (key=%s)", saved.Nick, saved.Key))

	writeJSON(w, http.StatusOK, map[string]any{
		"ok":        true,
		"stage":     qr.StageGotTicket,
		"logged_in": true,
		"account":   toAccountView(*saved),
		"space":     sp,
	})
}

// POST /api/v1/accounts/cookie
func (s *HTTPServer) handleAccountImportCookie(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Kind   string `json:"kind"`
		Cookie string `json:"cookie"`
		Remark string `json:"remark"`
		Key    string `json:"key"`
	}
	if err := decodeJSON(w, r, &body); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	kind := parseKindQuery(body.Kind)
	if kind != provider.PanQuark {
		writeError(w, http.StatusBadRequest, fmt.Sprintf("当前版本仅开放夸克网盘账号校验，%s 协议后续接入", kind.DisplayName()))
		return
	}
	parsedCookie := cookie.Parse(body.Cookie)
	if parsedCookie == "" {
		writeError(w, http.StatusBadRequest, "Cookie 解析失败，请粘贴完整的请求头 Cookie 或 Cookie-Editor JSON")
		return
	}

	tmpClient := s.app.newQuarkClient("", parsedCookie, false)
	defer tmpClient.Close()
	ok, nick, err := tmpClient.Validate(r.Context())
	if !ok || err != nil {
		msg := "Cookie 校验失败，可能已过期"
		if err != nil {
			msg = err.Error()
		}
		writeError(w, http.StatusUnauthorized, msg)
		return
	}
	finalCookie := tmpClient.CookieString()
	key := strings.TrimSpace(body.Key)
	if key == "" {
		key = strings.TrimSpace(tmpClient.AccountSig())
	}
	if key == "" {
		key = strings.TrimSpace(nick)
	}
	if key == "" {
		key = fmt.Sprintf("quark_%d", time.Now().Unix())
	}

	saved, err := s.app.accounts.Save(provider.PanQuark, key, nick, finalCookie, tmpClient.AvatarURL())
	if err != nil {
		writeError(w, http.StatusInternalServerError, "加密保存账号失败: "+err.Error())
		return
	}
	if strings.TrimSpace(body.Remark) != "" {
		_ = s.app.accounts.SetRemark(provider.PanQuark, saved.Key, strings.TrimSpace(body.Remark))
		saved.Remark = strings.TrimSpace(body.Remark)
	}
	_ = s.app.accounts.SetPrimary(provider.PanQuark, saved.Key)
	s.app.invalidateAllClients()
	sp := s.tryFetchSpace(r.Context())
	s.app.logs.Info(fmt.Sprintf("已通过 Cookie 导入并激活夸克账号：%s (key=%s)", saved.Nick, saved.Key))

	writeJSON(w, http.StatusOK, map[string]any{
		"ok":      true,
		"account": toAccountView(*saved),
		"space":   sp,
	})
}

// POST /api/v1/accounts/switch
func (s *HTTPServer) handleAccountSwitch(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Kind string `json:"kind"`
		Key  string `json:"key"`
	}
	if err := decodeJSON(w, r, &body); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	kind := parseKindQuery(body.Kind)
	if err := s.app.accounts.SetPrimary(kind, body.Key); err != nil {
		writeError(w, http.StatusNotFound, err.Error())
		return
	}
	s.app.invalidateAllClients()
	s.app.logs.Info(fmt.Sprintf("已切换 %s 主账号为 %s", kind.DisplayName(), body.Key))
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

// POST /api/v1/accounts/validate
func (s *HTTPServer) handleAccountValidate(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Kind string `json:"kind"`
		Key  string `json:"key"`
	}
	_ = decodeJSON(w, r, &body)
	cl, accKey, err := s.app.getQuarkClient(body.Key)
	if err != nil {
		writeJSON(w, http.StatusOK, map[string]any{"ok": false, "error": err.Error()})
		return
	}
	valid, nick, verr := cl.Validate(r.Context())
	if !valid || verr != nil {
		msg := "登录态已失效"
		if verr != nil {
			msg = verr.Error()
		}
		writeJSON(w, http.StatusOK, map[string]any{"ok": false, "error": msg})
		return
	}
	sp, _ := cl.GetCapacity(r.Context())
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":          true,
		"account_key": accKey,
		"nick":        nick,
		"avatar_url":  cl.AvatarURL(),
		"space":       sp,
	})
}

// PATCH /api/v1/accounts/remark
func (s *HTTPServer) handleAccountRemark(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Kind   string `json:"kind"`
		Key    string `json:"key"`
		Remark string `json:"remark"`
	}
	if err := decodeJSON(w, r, &body); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	kind := parseKindQuery(body.Kind)
	if err := s.app.accounts.SetRemark(kind, body.Key, body.Remark); err != nil {
		writeError(w, http.StatusNotFound, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

// DELETE /api/v1/accounts?kind=quark&key=...
func (s *HTTPServer) handleAccountDelete(w http.ResponseWriter, r *http.Request) {
	kind := parseKindQuery(r.URL.Query().Get("kind"))
	key := strings.TrimSpace(r.URL.Query().Get("key"))
	if key == "" {
		writeError(w, http.StatusBadRequest, "缺少账号 key")
		return
	}
	if err := s.app.accounts.Remove(kind, key); err != nil {
		writeError(w, http.StatusNotFound, err.Error())
		return
	}
	s.app.invalidateClient(kind, key)
	s.app.logs.Info(fmt.Sprintf("已删除 %s 账号：%s", kind.DisplayName(), key))
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

// POST /api/v1/accounts/export
func (s *HTTPServer) handleAccountExport(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Kind string `json:"kind"`
		Key  string `json:"key"`
	}
	if err := decodeJSON(w, r, &body); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	kind := parseKindQuery(body.Kind)
	ck, err := s.app.accounts.ExportCookie(kind, body.Key)
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "cookie": ck})
}

func parseKindQuery(raw string) provider.PanKind {
	if k, ok := provider.ParsePanKind(raw); ok {
		return k
	}
	return provider.PanQuark
}
