// GeZi-Web —— 多网盘高并发下载器
// Copyright (C) 2026  GeZi contributors
// SPDX-License-Identifier: AGPL-3.0-or-later

package qr

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"gezi/core/tlstransport"
	"gezi/provider"
)

const (
	defaultUOPBaseURL  = "https://uop.quark.cn"
	defaultScanBaseURL = "https://su.quark.cn/4_eMHBJ"

	qrClientID = "532"
	qrVersion  = "1.2"

	// 夸克扫码轮询官方状态码（实测确认）
	StatusOK           int64 = 2000000
	StatusWaitingScan  int64 = 50004001 // Query result is empty
	StatusTokenMissing int64 = 50004002 // Token Not Found
	StatusTokenExpired int64 = 50004003 // Token Expired

	defaultPollInterval = 2 * time.Second
	defaultPollTimeout  = 180 * time.Second
)

// Stage 表示夸克扫码登录的四个明确阶段。
type Stage string

const (
	StageWaitingScan        Stage = "waiting_scan"
	StageScannedWaitConfirm Stage = "scanned_wait_confirm"
	StageExpired            Stage = "expired"
	StageGotTicket          Stage = "got_ticket"
)

// QRCodeResult 为申请登录二维码的返回结果（含可直接内联展示的 SVG）。
type QRCodeResult struct {
	Token string `json:"token"`
	QRURL string `json:"qr_url"`
	QRSVG string `json:"qr_svg"`
}

// PollResult 表示单次扫码状态轮询的解析结果（保留原始 status 与 message，不吞信息）。
type PollResult struct {
	Stage   Stage  `json:"stage"`
	Status  int64  `json:"status"`
	Message string `json:"message,omitempty"`
	Ticket  string `json:"ticket,omitempty"`
}

// LoginConfig 配置夸克扫码登录服务（零值全部回落官方端点与 2 秒轮询周期）。
type LoginConfig struct {
	Transport    *tlstransport.Transport
	Bridge       *AccountBridge
	UOPBaseURL   string        // 默认 https://uop.quark.cn
	ScanBaseURL  string        // 默认 https://su.quark.cn/4_eMHBJ
	PollInterval time.Duration // 默认 2s（与官网 setInterval 2e3 一致）
	Timeout      time.Duration // 单次 HTTP 请求超时，默认 15s
}

// LoginService 负责夸克扫码登录：取码 -> 轮询状态机 -> ticket 换 Cookie。
type LoginService struct {
	transport    *tlstransport.Transport
	bridge       *AccountBridge
	uopBaseURL   string
	scanBaseURL  string
	pollInterval time.Duration
	timeout      time.Duration
}

// NewLoginService 创建夸克扫码登录服务。
func NewLoginService(cfg LoginConfig) *LoginService {
	tr := cfg.Transport
	if tr == nil {
		tr = tlstransport.New(tlstransport.Config{})
	}
	bridge := cfg.Bridge
	if bridge == nil {
		bridge = NewAccountBridge(BridgeConfig{Transport: tr})
	}
	uop := strings.TrimRight(cfg.UOPBaseURL, "/")
	if uop == "" {
		uop = defaultUOPBaseURL
	}
	scanBase := strings.TrimRight(cfg.ScanBaseURL, "/")
	if scanBase == "" {
		scanBase = defaultScanBaseURL
	}
	interval := cfg.PollInterval
	if interval <= 0 {
		interval = defaultPollInterval
	}
	timeout := cfg.Timeout
	if timeout <= 0 {
		timeout = 15 * time.Second
	}
	return &LoginService{
		transport:    tr,
		bridge:       bridge,
		uopBaseURL:   uop,
		scanBaseURL:  scanBase,
		pollInterval: interval,
		timeout:      timeout,
	}
}

// GetQRCode 向夸克 uop 申请新的扫码 token，并生成扫码 URL 与内联 SVG。
func (s *LoginService) GetQRCode(ctx context.Context) (*QRCodeResult, error) {
	reqID := randomHex16()
	target := fmt.Sprintf("%s/cas/ajax/getTokenForQrcodeLogin?client_id=%s&v=%s&request_id=%s",
		s.uopBaseURL, qrClientID, qrVersion, reqID)

	root, err := s.getJSON(ctx, target)
	if err != nil {
		return nil, fmt.Errorf("扫码登录接口连接失败: %w", err)
	}

	status := anyInt64(root["status"])
	token := extractMemberString(root, "token")
	if status != StatusOK || token == "" {
		msg := anyStr(root["message"])
		if msg == "" {
			msg = "无 token"
		}
		return nil, fmt.Errorf("获取扫码登录二维码失败: %s (status=%d)", msg, status)
	}

	qrURL := s.scanBaseURL +
		"?token=" + url.QueryEscape(token) +
		"&client_id=" + qrClientID +
		"&ssb=weblogin&uc_param_str=" +
		"&uc_biz_str=S:custom|OPT:SAREA@0|OPT:IMMERSIVE@1|OPT:BACK_BTN_STYLE@0"

	svg, err := EncodeSVG(qrURL, 4)
	if err != nil {
		return nil, fmt.Errorf("生成登录二维码 SVG 失败: %w", err)
	}

	return &QRCodeResult{
		Token: token,
		QRURL: qrURL,
		QRSVG: svg,
	}, nil
}

// PollOnce 执行单次扫码状态轮询。
// 严格携带 client_id=532&v=1.2（缺失会导致 uop 误判 50004002 Token Not Found）。
func (s *LoginService) PollOnce(ctx context.Context, token string) (PollResult, error) {
	token = strings.TrimSpace(token)
	if token == "" {
		return PollResult{}, errors.New("qr: token must not be empty")
	}

	target := fmt.Sprintf("%s/cas/ajax/getServiceTicketByQrcodeToken?token=%s&client_id=%s&v=%s",
		s.uopBaseURL, url.QueryEscape(token), qrClientID, qrVersion)

	root, err := s.getJSON(ctx, target)
	if err != nil {
		return PollResult{}, err
	}

	status := anyInt64(root["status"])
	message := anyStr(root["message"])
	ticket := extractMemberString(root, "service_ticket")

	if ticket != "" {
		return PollResult{
			Stage:   StageGotTicket,
			Status:  status,
			Message: message,
			Ticket:  ticket,
		}, nil
	}
	if status == StatusTokenMissing || status == StatusTokenExpired {
		return PollResult{
			Stage:   StageExpired,
			Status:  status,
			Message: message,
		}, nil
	}
	if status == StatusWaitingScan {
		return PollResult{
			Stage:   StageWaitingScan,
			Status:  status,
			Message: message,
		}, nil
	}
	// 非 50004001 且非失效码且尚无 ticket：视作已扫码待手机确认，并原样透出 status/message
	return PollResult{
		Stage:   StageScannedWaitConfirm,
		Status:  status,
		Message: message,
	}, nil
}

// PollLoop 按 PollInterval 轮询直到拿到 service_ticket、二维码失效、超时或 ctx 取消。
// onStage 仅在状态码变化或进入终态时回调一次，避免前端无谓抖动。
func (s *LoginService) PollLoop(
	ctx context.Context,
	token string,
	timeout time.Duration,
	onStage func(PollResult),
) (PollResult, error) {
	if timeout <= 0 {
		timeout = defaultPollTimeout
	}
	deadline := time.Now().Add(timeout)
	var lastStatus int64 = -1 << 62
	reported := false

	emit := func(r PollResult) {
		if onStage != nil {
			onStage(r)
		}
	}

	ticker := time.NewTicker(s.pollInterval)
	defer ticker.Stop()

	for time.Now().Before(deadline) {
		select {
		case <-ctx.Done():
			return PollResult{}, ctx.Err()
		case <-ticker.C:
		}

		res, err := s.PollOnce(ctx, token)
		if err != nil {
			if ctx.Err() != nil {
				return PollResult{}, ctx.Err()
			}
			// 单次网络抖动不终止整轮轮询
			continue
		}

		if res.Stage == StageGotTicket || res.Stage == StageExpired {
			emit(res)
			return res, nil
		}
		if !reported || res.Status != lastStatus {
			reported = true
			lastStatus = res.Status
			emit(res)
		}
	}

	exp := PollResult{Stage: StageExpired, Status: -1, Message: "超时"}
	emit(exp)
	return exp, nil
}

// ExchangeTicket 通过 AccountBridge 用 service_ticket 换取登录态 Cookie 与账号昵称/头像。
func (s *LoginService) ExchangeTicket(ctx context.Context, ticket string) ExchangeOutcome {
	return s.bridge.Exchange(ctx, ticket)
}

func (s *LoginService) getJSON(ctx context.Context, target string) (map[string]any, error) {
	prof := provider.ProfileFor(provider.PanQuark)
	resp, err := s.transport.Do(ctx, tlstransport.Request{
		Method: http.MethodGet,
		URL:    target,
		Headers: map[string]string{
			"User-Agent":      prof.APIUserAgent,
			"Referer":         prof.Referer,
			"Accept":          "application/json, text/plain, */*",
			"Accept-Language": "zh-CN,zh;q=0.9",
		},
		Timeout: s.timeout,
	})
	if err != nil {
		return nil, err
	}
	var root map[string]any
	if err := json.Unmarshal(resp.Body, &root); err != nil {
		return nil, fmt.Errorf("解析响应 JSON 失败 (HTTP %d): %w", resp.StatusCode, err)
	}
	return root, nil
}

func extractMemberString(root map[string]any, key string) string {
	data, _ := root["data"].(map[string]any)
	if data == nil {
		return ""
	}
	members, _ := data["members"].(map[string]any)
	if members == nil {
		return ""
	}
	return strings.TrimSpace(anyStr(members[key]))
}

func anyInt64(v any) int64 {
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

func randomHex16() string {
	var b [16]byte
	_, _ = rand.Read(b[:])
	return hex.EncodeToString(b[:])
}
