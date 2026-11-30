// GeZi-Web —— 多网盘高并发下载器
// Copyright (C) 2026  GeZi contributors
// SPDX-License-Identifier: AGPL-3.0-or-later

package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"time"

	"gezi/core/accountstore"
	"gezi/core/budget"
	"gezi/core/cookie"
	"gezi/platform"
	"gezi/provider"
	"gezi/provider/aliyun"
	"gezi/provider/qr"
	"gezi/provider/xunlei"
)

// accountView 对外输出的脱敏账号视图（绝不返回 Cookie / Token 明文）。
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

type panAccountSummary struct {
	Accounts []accountView      `json:"accounts"`
	Primary  *accountView       `json:"primary"`
	Space    provider.SpaceInfo `json:"space"`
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

func (s *HTTPServer) tryFetchSpace(ctx context.Context, kind provider.PanKind) provider.SpaceInfo {
	prov, _, err := s.app.getProvider(kind, "")
	if err != nil {
		return provider.SpaceInfo{}
	}
	cctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	sp, err := prov.GetSpace(cctx)
	if err != nil {
		return provider.SpaceInfo{}
	}
	return sp
}

// GET /api/v1/bootstrap
func (s *HTTPServer) handleBootstrap(w http.ResponseWriter, r *http.Request) {
	kinds := provider.AllPanKinds()
	summaries := make(map[provider.PanKind]panAccountSummary, len(kinds))
	var (
		mu sync.Mutex
		wg sync.WaitGroup
	)
	for _, k := range kinds {
		k := k
		accounts, primary := s.listAccountViews(k)
		if primary != nil && !primary.CredentialUnreadable {
			wg.Add(1)
			go func() {
				defer wg.Done()
				sp := s.tryFetchSpace(r.Context(), k)
				mu.Lock()
				summaries[k] = panAccountSummary{
					Accounts: accounts,
					Primary:  primary,
					Space:    sp,
				}
				mu.Unlock()
			}()
		} else {
			mu.Lock()
			summaries[k] = panAccountSummary{
				Accounts: accounts,
				Primary:  primary,
			}
			mu.Unlock()
		}
	}
	wg.Wait()

	quarkSum := summaries[provider.PanQuark]
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":               true,
		"version":          s.app.version,
		"platform":         platform.DetectCapabilities(),
		"settings":         s.app.settings.Get(),
		"pans":             s.buildPanMetaList(),
		"accounts":         quarkSum.Accounts,
		"primary_account":  quarkSum.Primary,
		"space":            quarkSum.Space,
		"accounts_by_pan":  summaries,
		"tasks":            s.app.scheduler.List(),
		"favorites":        s.app.favorites.GetAll(),
		"share_history":    s.app.history.GetShareHistory(),
		"download_history": s.app.history.GetHistory(),
		"clipboard_share":  s.app.LatestClipboardShare(),
	})
}

// GET /api/v1/accounts?kind=quark|uc|aliyun|xunlei
func (s *HTTPServer) handleAccountsList(w http.ResponseWriter, r *http.Request) {
	kind := parseKindQuery(r.URL.Query().Get("kind"))
	accounts, primary := s.listAccountViews(kind)
	var sp provider.SpaceInfo
	if primary != nil && !primary.CredentialUnreadable {
		sp = s.tryFetchSpace(r.Context(), kind)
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
// 支持夸克网盘（默认）与阿里云盘官方网页端扫码登录。
func (s *HTTPServer) handleQRStart(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Kind string `json:"kind"`
	}
	if err := decodeJSON(w, r, &body); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	kind := parseKindQuery(body.Kind)

	switch kind {
	case provider.PanQuark:
		svc := s.app.newQRLoginService()
		res, err := svc.GetQRCode(r.Context())
		if err != nil {
			writeError(w, http.StatusBadGateway, err.Error())
			return
		}
		sess := &qrSession{
			ID:        randomSessionID("qr"),
			Kind:      provider.PanQuark,
			Token:     res.Token,
			QRURL:     res.QRURL,
			QRSVG:     res.QRSVG,
			CreatedAt: time.Now(),
		}
		s.app.saveQRSession(sess)
		s.app.logs.Info("已申请夸克扫码登录二维码")
		writeJSON(w, http.StatusOK, map[string]any{
			"ok":         true,
			"kind":       provider.PanQuark,
			"session_id": sess.ID,
			"token":      sess.Token,
			"qr_url":     sess.QRURL,
			"qr_svg":     sess.QRSVG,
		})

	case provider.PanAliyun:
		svc := s.app.newAliyunQRLoginService()
		res, err := svc.Start(r.Context())
		if err != nil {
			writeError(w, http.StatusBadGateway, err.Error())
			return
		}
		sess := &qrSession{
			ID:        randomSessionID("qr"),
			Kind:      provider.PanAliyun,
			AliT:      res.T,
			AliCK:     res.CK,
			QRURL:     res.CodeContent,
			QRSVG:     res.QRSVG,
			CreatedAt: time.Now(),
		}
		s.app.saveQRSession(sess)
		s.app.logs.Info("已申请阿里云盘扫码登录二维码")
		writeJSON(w, http.StatusOK, map[string]any{
			"ok":         true,
			"kind":       provider.PanAliyun,
			"session_id": sess.ID,
			"qr_url":     sess.QRURL,
			"qr_svg":     sess.QRSVG,
		})

	default:
		writeError(w, http.StatusBadRequest, fmt.Sprintf("%s不支持扫码登录，请使用对应登录方式", kind.DisplayName()))
	}
}

// GET /api/v1/accounts/qr/poll?session_id=...
func (s *HTTPServer) handleQRPoll(w http.ResponseWriter, r *http.Request) {
	sid := strings.TrimSpace(r.URL.Query().Get("session_id"))
	sess, ok := s.app.getQRSessionSnapshot(sid)
	if !ok {
		writeJSON(w, http.StatusOK, map[string]any{
			"ok":      true,
			"stage":   qr.StageExpired,
			"message": "登录会话已过期，请刷新二维码",
		})
		return
	}

	// 若同一 session_id 已经完成兑换或正在兑换中，直接幂等返回或提示等待，杜绝并发双次换票落盘
	if sess.Exchanged && sess.Result != nil {
		writeJSON(w, http.StatusOK, map[string]any{
			"ok":        true,
			"kind":      sess.Result.Kind,
			"stage":     qr.StageGotTicket,
			"logged_in": true,
			"account":   sess.Result.Account,
			"space":     sess.Result.Space,
		})
		return
	}
	if sess.Exchanging {
		writeJSON(w, http.StatusOK, map[string]any{
			"ok":      true,
			"kind":    sess.Kind,
			"stage":   qr.StageScannedWaitConfirm,
			"message": "正在完成登录，请稍候…",
		})
		return
	}

	if sess.Kind == provider.PanAliyun {
		s.handleAliyunQRPoll(w, r, sess)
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
			"kind":    provider.PanQuark,
			"stage":   pollRes.Stage,
			"status":  pollRes.Status,
			"message": pollRes.Message,
		})
		return
	}

	// 原子抢占兑换权（防止扫码确认瞬间多次并发轮询同时调用 ExchangeTicket / Save）
	claimed, inProgress, done := s.app.tryBeginQRExchange(sess.ID)
	if done != nil {
		writeJSON(w, http.StatusOK, map[string]any{
			"ok":        true,
			"kind":      done.Kind,
			"stage":     qr.StageGotTicket,
			"logged_in": true,
			"account":   done.Account,
			"space":     done.Space,
		})
		return
	}
	if inProgress {
		writeJSON(w, http.StatusOK, map[string]any{
			"ok":      true,
			"kind":    provider.PanQuark,
			"stage":   qr.StageScannedWaitConfirm,
			"message": "正在完成登录，请稍候…",
		})
		return
	}
	if !claimed {
		writeJSON(w, http.StatusOK, map[string]any{
			"ok":      true,
			"stage":   qr.StageExpired,
			"message": "登录会话已过期，请刷新二维码",
		})
		return
	}
	exchangedOK := false
	defer func() {
		if !exchangedOK {
			s.app.abortQRExchange(sess.ID)
		}
	}()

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
	s.app.invalidatePanClients(provider.PanQuark)
	sp := s.tryFetchSpace(r.Context(), provider.PanQuark)
	accView := toAccountView(*saved)
	s.app.finishQRExchange(sess.ID, qrExchangeResult{
		Kind:    provider.PanQuark,
		Account: accView,
		Space:   sp,
	})
	exchangedOK = true
	s.app.logs.Info(fmt.Sprintf("夸克扫码登录成功：%s (key=%s)", saved.Nick, saved.Key))

	writeJSON(w, http.StatusOK, map[string]any{
		"ok":        true,
		"kind":      provider.PanQuark,
		"stage":     qr.StageGotTicket,
		"logged_in": true,
		"account":   accView,
		"space":     sp,
	})
}

func (s *HTTPServer) handleAliyunQRPoll(w http.ResponseWriter, r *http.Request, sess qrSession) {
	svc := s.app.newAliyunQRLoginService()
	pollRes, err := svc.Poll(r.Context(), sess.AliT, sess.AliCK)
	if err != nil {
		writeError(w, http.StatusBadGateway, "轮询阿里云盘扫码状态失败: "+err.Error())
		return
	}
	if pollRes.Stage != aliyun.QRStageConfirmed {
		writeJSON(w, http.StatusOK, map[string]any{
			"ok":      true,
			"kind":    provider.PanAliyun,
			"stage":   pollRes.Stage,
			"status":  pollRes.RawStatus,
			"message": pollRes.Message,
		})
		return
	}

	// 原子抢占兑换权（防止阿里云盘扫码确认瞬间并发双次 SaveCredential）
	claimed, inProgress, done := s.app.tryBeginQRExchange(sess.ID)
	if done != nil {
		writeJSON(w, http.StatusOK, map[string]any{
			"ok":        true,
			"kind":      done.Kind,
			"stage":     qr.StageGotTicket,
			"logged_in": true,
			"account":   done.Account,
			"space":     done.Space,
		})
		return
	}
	if inProgress {
		writeJSON(w, http.StatusOK, map[string]any{
			"ok":      true,
			"kind":    provider.PanAliyun,
			"stage":   aliyun.QRStageScanned,
			"message": "正在完成登录，请稍候…",
		})
		return
	}
	if !claimed {
		writeJSON(w, http.StatusOK, map[string]any{
			"ok":      true,
			"stage":   qr.StageExpired,
			"message": "登录会话已过期，请刷新二维码",
		})
		return
	}
	exchangedOK := false
	defer func() {
		if !exchangedOK {
			s.app.abortQRExchange(sess.ID)
		}
	}()

	initCred := provider.Credential{
		AliyunRefreshToken: pollRes.RefreshToken,
		AliyunAccessToken:  pollRes.AccessToken,
		AliyunUserID:       pollRes.UserID,
	}
	tmpClient := s.app.newAliyunClient("", initCred)
	defer tmpClient.Close()

	nick := strings.TrimSpace(pollRes.NickName)
	avatar := strings.TrimSpace(pollRes.Avatar)
	if ok, vn, verr := tmpClient.Validate(r.Context()); ok && verr == nil {
		if vn != "" {
			nick = vn
		}
		if tmpClient.AvatarURL() != "" {
			avatar = tmpClient.AvatarURL()
		}
	} else if verr != nil && !initCred.HasFor(provider.PanAliyun) {
		writeError(w, http.StatusBadGateway, "阿里云盘扫码后校验登录态失败: "+verr.Error())
		return
	}

	finalCred := tmpClient.CredentialSnapshot()
	if finalCred.AliyunRefreshToken == "" {
		finalCred.AliyunRefreshToken = initCred.AliyunRefreshToken
	}
	if finalCred.AliyunAccessToken == "" {
		finalCred.AliyunAccessToken = initCred.AliyunAccessToken
	}
	if finalCred.AliyunUserID == "" {
		finalCred.AliyunUserID = initCred.AliyunUserID
	}

	key := strings.TrimSpace(finalCred.AliyunUserID)
	if key == "" {
		key = nick
	}
	if key == "" {
		key = fmt.Sprintf("aliyun_%d", time.Now().Unix())
	}
	if nick == "" {
		nick = "阿里云盘用户"
	}

	saved, err := s.app.accounts.SaveCredential(provider.PanAliyun, key, nick, finalCred, avatar)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "加密保存阿里云盘账号失败: "+err.Error())
		return
	}
	_ = s.app.accounts.SetPrimary(provider.PanAliyun, saved.Key)
	s.app.invalidatePanClients(provider.PanAliyun)
	sp := s.tryFetchSpace(r.Context(), provider.PanAliyun)
	accView := toAccountView(*saved)
	s.app.finishQRExchange(sess.ID, qrExchangeResult{
		Kind:    provider.PanAliyun,
		Account: accView,
		Space:   sp,
	})
	exchangedOK = true
	s.app.logs.Info(fmt.Sprintf("阿里云盘扫码登录成功：%s (key=%s)", saved.Nick, saved.Key))

	writeJSON(w, http.StatusOK, map[string]any{
		"ok":        true,
		"kind":      provider.PanAliyun,
		"stage":     qr.StageGotTicket,
		"logged_in": true,
		"account":   accView,
		"space":     sp,
	})
}

// POST /api/v1/accounts/cookie
// 统一四网盘手动导入入口：支持 Quark/UC Cookie（原始头或 Cookie-Editor JSON）、
// 阿里云盘 refresh_token / access_token / localStorage JSON、
// 迅雷云盘 xlrec: / localStorage JSON / pan_token。
func (s *HTTPServer) handleAccountImportCookie(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Kind       string `json:"kind"`
		Cookie     string `json:"cookie"`
		Credential string `json:"credential"`
		Remark     string `json:"remark"`
		Key        string `json:"key"`
	}
	if err := decodeJSON(w, r, &body); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	kind := parseKindQuery(body.Kind)
	rawInput := strings.TrimSpace(body.Credential)
	if rawInput == "" {
		rawInput = strings.TrimSpace(body.Cookie)
	}
	if rawInput == "" {
		writeError(w, http.StatusBadRequest, "请输入登录凭据")
		return
	}

	switch kind {
	case provider.PanQuark:
		s.importQuarkCookie(w, r, rawInput, body.Key, body.Remark)
	case provider.PanUC:
		s.importUCCookie(w, r, rawInput, body.Key, body.Remark)
	case provider.PanAliyun:
		s.importAliyunCredential(w, r, rawInput, body.Key, body.Remark)
	case provider.PanXunlei:
		s.importXunleiCredential(w, r, rawInput, body.Key, body.Remark)
	default:
		writeError(w, http.StatusBadRequest, fmt.Sprintf("不支持的网盘类型: %s", kind))
	}
}

func (s *HTTPServer) importQuarkCookie(w http.ResponseWriter, r *http.Request, rawInput, reqKey, remark string) {
	parsedCookie := cookie.Parse(rawInput)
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
	key := strings.TrimSpace(reqKey)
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
	if rm := strings.TrimSpace(remark); rm != "" {
		_ = s.app.accounts.SetRemark(provider.PanQuark, saved.Key, rm)
		saved.Remark = rm
	}
	_ = s.app.accounts.SetPrimary(provider.PanQuark, saved.Key)
	s.app.invalidatePanClients(provider.PanQuark)
	sp := s.tryFetchSpace(r.Context(), provider.PanQuark)
	s.app.logs.Info(fmt.Sprintf("已通过 Cookie 导入并激活夸克账号：%s (key=%s)", saved.Nick, saved.Key))

	writeJSON(w, http.StatusOK, map[string]any{
		"ok":      true,
		"kind":    provider.PanQuark,
		"account": toAccountView(*saved),
		"space":   sp,
	})
}

func (s *HTTPServer) importUCCookie(w http.ResponseWriter, r *http.Request, rawInput, reqKey, remark string) {
	parsedCookie := cookie.Parse(rawInput)
	if parsedCookie == "" {
		writeError(w, http.StatusBadRequest, "UC 网盘 Cookie 解析失败，请粘贴完整的请求头 Cookie 或 Cookie-Editor JSON")
		return
	}
	tmpClient := s.app.newUCClient("", parsedCookie, false)
	defer tmpClient.Close()
	ok, nick, err := tmpClient.Validate(r.Context())
	if !ok || err != nil {
		msg := "UC 网盘 Cookie 校验失败（请确认同时包含非空的 __pus 与 __puus）"
		if err != nil {
			msg = err.Error()
		}
		writeError(w, http.StatusUnauthorized, msg)
		return
	}
	finalCookie := tmpClient.CookieString()
	key := strings.TrimSpace(reqKey)
	if key == "" {
		key = strings.TrimSpace(tmpClient.AccountSig())
	}
	if key == "" {
		key = strings.TrimSpace(nick)
	}
	if key == "" {
		key = fmt.Sprintf("uc_%d", time.Now().Unix())
	}

	saved, err := s.app.accounts.Save(provider.PanUC, key, nick, finalCookie, tmpClient.AvatarURL())
	if err != nil {
		writeError(w, http.StatusInternalServerError, "加密保存 UC 账号失败: "+err.Error())
		return
	}
	if rm := strings.TrimSpace(remark); rm != "" {
		_ = s.app.accounts.SetRemark(provider.PanUC, saved.Key, rm)
		saved.Remark = rm
	}
	_ = s.app.accounts.SetPrimary(provider.PanUC, saved.Key)
	s.app.invalidatePanClients(provider.PanUC)
	sp := s.tryFetchSpace(r.Context(), provider.PanUC)
	s.app.logs.Info(fmt.Sprintf("已通过 Cookie 导入并激活 UC 网盘账号：%s (key=%s)", saved.Nick, saved.Key))

	writeJSON(w, http.StatusOK, map[string]any{
		"ok":      true,
		"kind":    provider.PanUC,
		"account": toAccountView(*saved),
		"space":   sp,
	})
}

func (s *HTTPServer) importAliyunCredential(w http.ResponseWriter, r *http.Request, rawInput, reqKey, remark string) {
	parsed := aliyun.ParseCredentialInput(rawInput)
	if !parsed.HasAny() {
		writeError(w, http.StatusBadRequest, "无法识别阿里云盘凭据：请粘贴 localStorage token JSON、refresh_token 或 access_token")
		return
	}
	initCred := provider.Credential{
		AliyunRefreshToken: parsed.RefreshToken,
		AliyunAccessToken:  parsed.AccessToken,
		AliyunUserID:       parsed.UserID,
	}
	tmpClient := s.app.newAliyunClient("", initCred)
	defer tmpClient.Close()

	ok, nick, err := tmpClient.Validate(r.Context())
	if !ok || err != nil {
		msg := "阿里云盘凭据校验失败，令牌可能已过期或无效"
		if err != nil {
			msg = err.Error()
		}
		writeError(w, http.StatusUnauthorized, msg)
		return
	}

	finalCred := tmpClient.CredentialSnapshot()
	if nick == "" {
		nick = parsed.NickName
	}
	if nick == "" {
		nick = "阿里云盘用户"
	}
	avatar := tmpClient.AvatarURL()
	if avatar == "" {
		avatar = parsed.Avatar
	}
	key := strings.TrimSpace(reqKey)
	if key == "" {
		key = strings.TrimSpace(finalCred.AliyunUserID)
	}
	if key == "" {
		key = nick
	}
	if key == "" {
		key = fmt.Sprintf("aliyun_%d", time.Now().Unix())
	}

	saved, err := s.app.accounts.SaveCredential(provider.PanAliyun, key, nick, finalCred, avatar)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "加密保存阿里云盘账号失败: "+err.Error())
		return
	}
	if rm := strings.TrimSpace(remark); rm != "" {
		_ = s.app.accounts.SetRemark(provider.PanAliyun, saved.Key, rm)
		saved.Remark = rm
	}
	_ = s.app.accounts.SetPrimary(provider.PanAliyun, saved.Key)
	s.app.invalidatePanClients(provider.PanAliyun)
	sp := s.tryFetchSpace(r.Context(), provider.PanAliyun)
	s.app.logs.Info(fmt.Sprintf("已导入并激活阿里云盘账号：%s (key=%s)", saved.Nick, saved.Key))

	writeJSON(w, http.StatusOK, map[string]any{
		"ok":          true,
		"kind":        provider.PanAliyun,
		"short_lived": tmpClient.IsShortLivedOnly(),
		"account":     toAccountView(*saved),
		"space":       sp,
	})
}

func (s *HTTPServer) importXunleiCredential(w http.ResponseWriter, r *http.Request, rawInput, reqKey, remark string) {
	parsed := xunlei.ParseCredentialInput(rawInput)
	if !parsed.HasAny() {
		writeError(w, http.StatusBadRequest, "无法识别迅雷云盘凭据：请粘贴 xlrec: 打包串、网页 DevTools localStorage JSON 或 pan_token")
		return
	}
	initCred := provider.Credential{
		XunleiPanToken:     parsed.PanToken,
		XunleiRefreshToken: parsed.RefreshToken,
		XunleiCaptchaToken: parsed.CaptchaToken,
		XunleiDeviceID:     parsed.DeviceID,
		XunleiAltDeviceID:  parsed.AltDeviceID,
		XunleiUserID:       parsed.UserID,
	}
	tmpClient := s.app.newXunleiClient("", initCred)
	defer tmpClient.Close()

	ok, nick, err := tmpClient.Validate(r.Context())
	if !ok || err != nil {
		msg := "迅雷云盘凭据校验失败，令牌可能已过期"
		if err != nil {
			msg = err.Error()
		}
		writeError(w, http.StatusUnauthorized, msg)
		return
	}

	finalCred := tmpClient.CredentialSnapshot()
	if nick == "" {
		nick = "迅雷云盘用户"
	}
	key := strings.TrimSpace(reqKey)
	if key == "" {
		key = strings.TrimSpace(finalCred.XunleiUserID)
	}
	if key == "" {
		key = nick
	}
	if key == "" {
		key = fmt.Sprintf("xunlei_%d", time.Now().Unix())
	}

	saved, err := s.app.accounts.SaveCredential(provider.PanXunlei, key, nick, finalCred, tmpClient.AvatarURL())
	if err != nil {
		writeError(w, http.StatusInternalServerError, "加密保存迅雷账号失败: "+err.Error())
		return
	}
	if rm := strings.TrimSpace(remark); rm != "" {
		_ = s.app.accounts.SetRemark(provider.PanXunlei, saved.Key, rm)
		saved.Remark = rm
	}
	_ = s.app.accounts.SetPrimary(provider.PanXunlei, saved.Key)
	s.app.invalidatePanClients(provider.PanXunlei)
	sp := s.tryFetchSpace(r.Context(), provider.PanXunlei)
	s.app.logs.Info(fmt.Sprintf("已导入并激活迅雷云盘账号：%s (key=%s)", saved.Nick, saved.Key))

	writeJSON(w, http.StatusOK, map[string]any{
		"ok":      true,
		"kind":    provider.PanXunlei,
		"account": toAccountView(*saved),
		"space":   sp,
	})
}

// POST /api/v1/accounts/xunlei/sms/send
func (s *HTTPServer) handleXunleiSMSSend(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Mobile string `json:"mobile"`
	}
	if err := decodeJSON(w, r, &body); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	svc := s.app.newXunleiLoginService("")
	smsSess, err := svc.SendSMS(r.Context(), body.Mobile)
	if err != nil {
		var verErr *xunlei.VerificationRequiredError
		if errors.As(err, &verErr) {
			writeJSON(w, http.StatusForbidden, map[string]any{
				"ok":                    false,
				"verification_required": true,
				"error":                 verErr.Error(),
			})
			return
		}
		status := http.StatusBadRequest
		var apiErr *xunlei.APIError
		if errors.As(err, &apiErr) {
			status = http.StatusBadGateway
		}
		writeError(w, status, err.Error())
		return
	}

	sid := randomSessionID("sms")
	s.app.saveSMSSession(&xunleiSMSSession{
		ID:        sid,
		Session:   smsSess,
		CreatedAt: time.Now(),
	})
	s.app.logs.Info("已向迅雷账号发送登录短信验证码")
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":         true,
		"session_id": sid,
		"mobile":     smsSess.Mobile,
	})
}

// POST /api/v1/accounts/xunlei/sms/verify
func (s *HTTPServer) handleXunleiSMSVerify(w http.ResponseWriter, r *http.Request) {
	var body struct {
		SessionID string `json:"session_id"`
		Code      string `json:"code"`
		Remark    string `json:"remark"`
	}
	if err := decodeJSON(w, r, &body); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	sid := strings.TrimSpace(body.SessionID)
	smsSess, status := s.app.tryBeginSMSVerify(sid)
	switch status {
	case "not_found":
		writeError(w, http.StatusBadRequest, "短信验证会话已过期，请重新发送验证码")
		return
	case "busy":
		writeError(w, http.StatusConflict, "短信验证码正在校验中，请勿重复提交")
		return
	}
	verifiedOK := false
	defer func() {
		s.app.endSMSVerify(sid, verifiedOK)
	}()

	svc := s.app.newXunleiLoginService(smsSess.DeviceID)
	res, err := svc.VerifySMS(r.Context(), smsSess, body.Code)
	if err != nil {
		var verErr *xunlei.VerificationRequiredError
		if errors.As(err, &verErr) {
			writeJSON(w, http.StatusForbidden, map[string]any{
				"ok":                    false,
				"verification_required": true,
				"error":                 verErr.Error(),
			})
			return
		}
		writeError(w, http.StatusUnauthorized, err.Error())
		return
	}
	verifiedOK = true
	s.finalizeXunleiLogin(w, r, res, body.Remark, "短信验证")
}

// POST /api/v1/accounts/xunlei/password
func (s *HTTPServer) handleXunleiPasswordLogin(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Username string `json:"username"`
		Password string `json:"password"`
		Remark   string `json:"remark"`
	}
	if err := decodeJSON(w, r, &body); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	svc := s.app.newXunleiLoginService("")
	res, err := svc.LoginWithPassword(r.Context(), body.Username, body.Password)
	if err != nil {
		var verErr *xunlei.VerificationRequiredError
		if errors.As(err, &verErr) {
			writeJSON(w, http.StatusForbidden, map[string]any{
				"ok":                    false,
				"verification_required": true,
				"error":                 verErr.Error(),
			})
			return
		}
		writeError(w, http.StatusUnauthorized, err.Error())
		return
	}
	s.finalizeXunleiLogin(w, r, res, body.Remark, "账号密码")
}

func (s *HTTPServer) finalizeXunleiLogin(w http.ResponseWriter, r *http.Request, res *xunlei.LoginResult, remark, methodLabel string) {
	if res == nil || !res.OK() {
		writeError(w, http.StatusBadGateway, "迅雷登录未返回有效访问令牌")
		return
	}
	initCred := provider.Credential{
		XunleiPanToken:     res.AccessToken,
		XunleiRefreshToken: res.RefreshToken,
		XunleiCaptchaToken: res.CaptchaToken,
		XunleiDeviceID:     res.DeviceID,
		XunleiUserID:       res.UserID,
	}
	tmpClient := s.app.newXunleiClient("", initCred)
	defer tmpClient.Close()

	nick := strings.TrimSpace(res.NickName)
	avatar := ""
	if ok, vn, verr := tmpClient.Validate(r.Context()); ok && verr == nil {
		if vn != "" {
			nick = vn
		}
		avatar = tmpClient.AvatarURL()
	}

	finalCred := tmpClient.CredentialSnapshot()
	if finalCred.XunleiPanToken == "" {
		finalCred.XunleiPanToken = initCred.XunleiPanToken
	}
	if finalCred.XunleiRefreshToken == "" {
		finalCred.XunleiRefreshToken = initCred.XunleiRefreshToken
	}
	if finalCred.XunleiDeviceID == "" {
		finalCred.XunleiDeviceID = initCred.XunleiDeviceID
	}
	if finalCred.XunleiUserID == "" {
		finalCred.XunleiUserID = initCred.XunleiUserID
	}

	if nick == "" {
		nick = "迅雷云盘用户"
	}
	key := strings.TrimSpace(finalCred.XunleiUserID)
	if key == "" {
		key = nick
	}
	if key == "" {
		key = fmt.Sprintf("xunlei_%d", time.Now().Unix())
	}

	saved, err := s.app.accounts.SaveCredential(provider.PanXunlei, key, nick, finalCred, avatar)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "加密保存迅雷账号失败: "+err.Error())
		return
	}
	if rm := strings.TrimSpace(remark); rm != "" {
		_ = s.app.accounts.SetRemark(provider.PanXunlei, saved.Key, rm)
		saved.Remark = rm
	}
	_ = s.app.accounts.SetPrimary(provider.PanXunlei, saved.Key)
	s.app.invalidatePanClients(provider.PanXunlei)
	sp := s.tryFetchSpace(r.Context(), provider.PanXunlei)
	s.app.logs.Info(fmt.Sprintf("迅雷云盘%s登录成功：%s (key=%s)", methodLabel, saved.Nick, saved.Key))

	writeJSON(w, http.StatusOK, map[string]any{
		"ok":      true,
		"kind":    provider.PanXunlei,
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
	s.app.invalidatePanClients(kind)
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
	kind := parseKindQuery(body.Kind)
	prov, accKey, err := s.app.getProvider(kind, body.Key)
	if err != nil {
		writeJSON(w, http.StatusOK, map[string]any{"ok": false, "kind": kind, "error": err.Error()})
		return
	}
	valid, nick, verr := prov.Validate(r.Context())
	if !valid || verr != nil {
		msg := "登录态已失效"
		if verr != nil {
			msg = verr.Error()
		}
		writeJSON(w, http.StatusOK, map[string]any{"ok": false, "kind": kind, "error": msg})
		return
	}
	sp, _ := prov.GetSpace(r.Context())
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":          true,
		"kind":        kind,
		"account_key": accKey,
		"nick":        nick,
		"avatar_url":  prov.AvatarURL(),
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

	switch kind {
	case provider.PanQuark, provider.PanUC:
		ck, err := s.app.accounts.ExportCookie(kind, body.Key)
		if err != nil {
			writeError(w, http.StatusBadRequest, err.Error())
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{
			"ok":         true,
			"kind":       kind,
			"cookie":     ck,
			"credential": ck,
		})

	case provider.PanAliyun:
		cred, err := s.app.accounts.ExportCredential(kind, body.Key)
		if err != nil {
			writeError(w, http.StatusBadRequest, err.Error())
			return
		}
		payload, _ := json.Marshal(map[string]string{
			"refresh_token": cred.AliyunRefreshToken,
			"access_token":  cred.AliyunAccessToken,
			"user_id":       cred.AliyunUserID,
		})
		out := string(payload)
		writeJSON(w, http.StatusOK, map[string]any{
			"ok":         true,
			"kind":       kind,
			"cookie":     out,
			"credential": out,
		})

	case provider.PanXunlei:
		cred, err := s.app.accounts.ExportCredential(kind, body.Key)
		if err != nil {
			writeError(w, http.StatusBadRequest, err.Error())
			return
		}
		out := xunlei.BuildRecord(
			cred.XunleiPanToken,
			cred.XunleiRefreshToken,
			cred.XunleiUserID,
			cred.XunleiDeviceID,
			cred.XunleiCaptchaToken,
		)
		writeJSON(w, http.StatusOK, map[string]any{
			"ok":         true,
			"kind":       kind,
			"cookie":     out,
			"credential": out,
		})

	default:
		writeError(w, http.StatusBadRequest, fmt.Sprintf("不支持的网盘类型: %s", kind))
	}
}

func parseKindQuery(raw string) provider.PanKind {
	if k, ok := provider.ParsePanKind(raw); ok {
		return k
	}
	return provider.PanQuark
}
