// GeZi-Web —— 多网盘高并发下载器
// Copyright (C) 2026  GeZi contributors
// SPDX-License-Identifier: AGPL-3.0-or-later

package aliyun

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"time"
	"unicode/utf8"

	"gezi/core/tlstransport"
	"gezi/provider"
	"gezi/provider/qr"
)

// QRStage 表示阿里云盘网页扫码登录状态机阶段。
type QRStage string

const (
	QRStageWaiting   QRStage = "waiting_scan"
	QRStageScanned   QRStage = "scanned_wait_confirm"
	QRStageExpired   QRStage = "expired"
	QRStageConfirmed QRStage = "confirmed"
)

// QRLoginConfig 配置阿里云盘网页扫码登录服务。
type QRLoginConfig struct {
	Transport    *tlstransport.Transport
	PassportBase string
	Timeout      time.Duration
}

// QRSession 表示一次阿里云盘扫码会话。
type QRSession struct {
	T           string `json:"t"`
	CK          string `json:"ck"`
	CodeContent string `json:"code_content"`
	QRSVG       string `json:"qr_svg"`
}

// QRPollResult 表示一次扫码状态轮询结果。
type QRPollResult struct {
	Stage          QRStage `json:"stage"`
	RawStatus      string  `json:"raw_status"`
	RefreshToken   string  `json:"refresh_token,omitempty"`
	AccessToken    string  `json:"access_token,omitempty"`
	UserID         string  `json:"user_id,omitempty"`
	NickName       string  `json:"nick_name,omitempty"`
	Avatar         string  `json:"avatar,omitempty"`
	DefaultDriveID string  `json:"default_drive_id,omitempty"`
	Message        string  `json:"message,omitempty"`
}

// BizExtLoginResult 为扫码确认后从 base64 bizExt 中提取出的登录凭据与账号信息。
type BizExtLoginResult struct {
	RefreshToken   string
	AccessToken    string
	UserID         string
	NickName       string
	Avatar         string
	DefaultDriveID string
}

// QRLoginService 实现阿里云盘官方网页端扫码登录（passport.aliyundrive.com）。
type QRLoginService struct {
	transport    *tlstransport.Transport
	passportBase string
	timeout      time.Duration
}

// NewQRLoginService 创建阿里云盘网页扫码登录服务。
func NewQRLoginService(cfg QRLoginConfig) *QRLoginService {
	tr := cfg.Transport
	if tr == nil {
		tr = tlstransport.New(tlstransport.Config{})
	}
	base := strings.TrimRight(cfg.PassportBase, "/")
	if base == "" {
		base = PassportBase
	}
	to := cfg.Timeout
	if to <= 0 {
		to = 20 * time.Second
	}
	return &QRLoginService{
		transport:    tr,
		passportBase: base,
		timeout:      to,
	}
}

// Start 向 passport.aliyundrive.com 申请登录二维码并渲染为内联矢量 SVG。
func (s *QRLoginService) Start(ctx context.Context) (*QRSession, error) {
	u := s.passportBase + QRGeneratePath +
		"?appName=aliyun_drive&fromSite=52&appEntrance=web&isMobile=false&lang=zh_CN&returnUrl=&navlanguage=zh-CN&bizParams="

	resp, err := s.transport.Do(ctx, tlstransport.Request{
		Method: http.MethodGet,
		URL:    u,
		Headers: map[string]string{
			"User-Agent":      provider.ProfileFor(provider.PanAliyun).APIUserAgent,
			"Accept":          "application/json, text/plain, */*",
			"Accept-Language": "zh-CN,zh;q=0.9,en;q=0.8",
			"Referer":         APIReferer,
			"Origin":          APIOrigin,
		},
		Timeout: s.timeout,
	})
	if err != nil {
		return nil, fmt.Errorf("阿里云盘取登录二维码失败: %w", err)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, fmt.Errorf("阿里云盘取登录二维码返回 HTTP %d", resp.StatusCode)
	}

	var parsed map[string]any
	if err := json.Unmarshal(resp.Body, &parsed); err != nil {
		return nil, fmt.Errorf("阿里云盘二维码响应解析失败: %w", err)
	}
	data := asMap(asMap(parsed["content"])["data"])
	codeContent := strings.TrimSpace(asString(data["codeContent"]))
	tVal := strings.TrimSpace(asString(data["t"]))
	ckVal := strings.TrimSpace(asString(data["ck"]))
	if codeContent == "" || tVal == "" || ckVal == "" {
		return nil, errors.New("阿里云盘未返回有效的二维码参数 (codeContent/t/ck)")
	}

	svg, err := qr.EncodeSVG(codeContent, 4)
	if err != nil {
		return nil, fmt.Errorf("生成阿里云盘登录二维码 SVG 失败: %w", err)
	}
	return &QRSession{
		T:           tVal,
		CK:          ckVal,
		CodeContent: codeContent,
		QRSVG:       svg,
	}, nil
}

// Poll 轮询阿里云盘扫码状态（NEW / SCANED / EXPIRED / CONFIRMED）。
func (s *QRLoginService) Poll(ctx context.Context, tVal, ckVal string) (*QRPollResult, error) {
	if strings.TrimSpace(tVal) == "" || strings.TrimSpace(ckVal) == "" {
		return nil, errors.New("阿里云盘扫码参数 t / ck 不能为空")
	}

	u := s.passportBase + QRQueryPath + "?appName=aliyun_drive&fromSite=52"
	form := url.Values{
		"t":           {tVal},
		"ck":          {ckVal},
		"appName":     {"aliyun_drive"},
		"appEntrance": {"web"},
		"isMobile":    {"false"},
		"lang":        {"zh_CN"},
		"returnUrl":   {""},
		"fromSite":    {"52"},
		"bizParams":   {""},
		"navlanguage": {"zh-CN"},
		"navPlatform": {"MacIntel"},
	}

	resp, err := s.transport.Do(ctx, tlstransport.Request{
		Method: http.MethodPost,
		URL:    u,
		Headers: map[string]string{
			"User-Agent":      provider.ProfileFor(provider.PanAliyun).APIUserAgent,
			"Accept":          "application/json, text/plain, */*",
			"Accept-Language": "zh-CN,zh;q=0.9,en;q=0.8",
			"Content-Type":    "application/x-www-form-urlencoded",
			"Referer":         APIReferer,
			"Origin":          APIOrigin,
		},
		Body:    []byte(form.Encode()),
		Timeout: s.timeout,
	})
	if err != nil {
		return nil, fmt.Errorf("查询阿里云盘扫码状态失败: %w", err)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, fmt.Errorf("查询阿里云盘扫码状态返回 HTTP %d", resp.StatusCode)
	}

	var parsed map[string]any
	if err := json.Unmarshal(resp.Body, &parsed); err != nil {
		return nil, fmt.Errorf("解析阿里云盘扫码状态失败: %w", err)
	}
	data := asMap(asMap(parsed["content"])["data"])
	status := strings.ToUpper(strings.TrimSpace(asString(data["qrCodeStatus"])))

	switch status {
	case "", "NEW":
		return &QRPollResult{
			Stage:     QRStageWaiting,
			RawStatus: status,
			Message:   "请使用阿里云盘 App 扫一扫",
		}, nil
	case "SCANED", "SCANNED":
		return &QRPollResult{
			Stage:     QRStageScanned,
			RawStatus: status,
			Message:   "已扫码，请在手机端点击确认登录",
		}, nil
	case "EXPIRED", "CANCELED", "CANCELLED":
		return &QRPollResult{
			Stage:     QRStageExpired,
			RawStatus: status,
			Message:   "二维码已过期或取消，请刷新重试",
		}, nil
	case "CONFIRMED":
		bizExt := strings.TrimSpace(asString(data["bizExt"]))
		if bizExt == "" {
			return nil, errors.New("阿里云盘扫码已确认，但未返回 bizExt 凭据")
		}
		info, err := ParseBizExt(bizExt)
		if err != nil {
			return nil, err
		}
		return &QRPollResult{
			Stage:          QRStageConfirmed,
			RawStatus:      status,
			RefreshToken:   info.RefreshToken,
			AccessToken:    info.AccessToken,
			UserID:         info.UserID,
			NickName:       info.NickName,
			Avatar:         info.Avatar,
			DefaultDriveID: info.DefaultDriveID,
			Message:        "扫码登录成功",
		}, nil
	default:
		return &QRPollResult{
			Stage:     QRStageWaiting,
			RawStatus: status,
			Message:   "等待扫码确认 (" + status + ")",
		}, nil
	}
}

// ParseBizExt 容错解析阿里云盘扫码确认返回的 base64 bizExt。
// 特别处理阿里 passport 历史遗留的 GBK / Latin1 编码字节流（包括 GBK 尾字节为 0x5C 反斜杠导致
// 原生 json.Unmarshal 误判转义引号的极端坑点），保证稳定提取 refreshToken / accessToken / userId / nickName。
func ParseBizExt(bizExtB64 string) (*BizExtLoginResult, error) {
	cleaned := strings.TrimSpace(bizExtB64)
	if cleaned == "" {
		return nil, errors.New("aliyun: empty bizExt")
	}
	cleaned = strings.NewReplacer("\r", "", "\n", "", " ", "").Replace(cleaned)

	raw, err := decodeBase64Flexible(cleaned)
	if err != nil {
		return nil, fmt.Errorf("aliyun: decode bizExt base64: %w", err)
	}

	// 1) 若为合法 UTF-8，直接标准 JSON 解析（完整保留中文 UTF-8 昵称）
	if utf8.Valid(raw) {
		var obj map[string]any
		if err := json.Unmarshal(raw, &obj); err == nil {
			if res := bizExtFromMap(obj); res.RefreshToken != "" || res.AccessToken != "" {
				return res, nil
			}
		}
	}

	// 2) 非 UTF-8（GBK / Latin1）：按 GBK 双字节对边界清洗为合法 UTF-8，
	//    避免 GBK 尾字节 0x5C ('\') 或 0x22 ('"') 破坏 JSON 字符串定界。
	sanitized := sanitizeGBKBytesToUTF8(raw)
	var obj map[string]any
	if err := json.Unmarshal(sanitized, &obj); err == nil {
		if res := bizExtFromMap(obj); res.RefreshToken != "" || res.AccessToken != "" {
			return res, nil
		}
	}

	// 3) 最终正则兜底：直接从清洗后的字节流提取 ASCII 令牌与标识字段
	res := extractBizExtRegex(string(sanitized))
	if res.RefreshToken != "" || res.AccessToken != "" {
		return res, nil
	}
	return nil, errors.New("aliyun: failed to extract refreshToken/accessToken from bizExt")
}

func decodeBase64Flexible(s string) ([]byte, error) {
	if b, err := base64.StdEncoding.DecodeString(s); err == nil {
		return b, nil
	}
	if b, err := base64.RawStdEncoding.DecodeString(strings.TrimRight(s, "=")); err == nil {
		return b, nil
	}
	return base64.RawURLEncoding.DecodeString(strings.TrimRight(s, "="))
}

func bizExtFromMap(obj map[string]any) *BizExtLoginResult {
	p := extractFromJSONMap(obj)
	return &BizExtLoginResult{
		RefreshToken:   p.RefreshToken,
		AccessToken:    p.AccessToken,
		UserID:         p.UserID,
		NickName:       p.NickName,
		Avatar:         p.Avatar,
		DefaultDriveID: p.DefaultDriveID,
	}
}

// sanitizeGBKBytesToUTF8 扫描非 UTF-8 字节流：识别 GBK 双字节序列（[0x81..0xFE][0x40..0xFE, !=0x7F]）
// 并整体替换为 U+FFFD，从而防止 GBK 汉字尾字节为 0x5C（反斜杠）时误转义后续的 JSON 引号。
func sanitizeGBKBytesToUTF8(raw []byte) []byte {
	out := make([]byte, 0, len(raw)+16)
	for i := 0; i < len(raw); {
		b := raw[i]
		if b < 0x80 {
			out = append(out, b)
			i++
			continue
		}
		if b >= 0x81 && b <= 0xFE && i+1 < len(raw) {
			b2 := raw[i+1]
			if b2 >= 0x40 && b2 <= 0xFE && b2 != 0x7F {
				out = utf8.AppendRune(out, utf8.RuneError)
				i += 2
				continue
			}
		}
		out = utf8.AppendRune(out, utf8.RuneError)
		i++
	}
	return out
}

var (
	reBizRefresh = regexp.MustCompile(`(?i)"refresh_?token"\s*:\s*"([^"]+)"`)
	reBizAccess  = regexp.MustCompile(`(?i)"access_?token"\s*:\s*"([^"]+)"`)
	reBizUserID  = regexp.MustCompile(`(?i)"user_?id"\s*:\s*"([^"]+)"`)
	reBizNick    = regexp.MustCompile(`(?i)"nick_?name"\s*:\s*"([^"]*)"`)
	reBizAvatar  = regexp.MustCompile(`(?i)"avatar(?:_?url)?"\s*:\s*"([^"]*)"`)
	reBizDrive   = regexp.MustCompile(`(?i)"default_?drive_?id"\s*:\s*"([^"]+)"`)
)

func extractBizExtRegex(s string) *BizExtLoginResult {
	pick := func(re *regexp.Regexp) string {
		if m := re.FindStringSubmatch(s); len(m) >= 2 {
			return strings.TrimSpace(m[1])
		}
		return ""
	}
	return &BizExtLoginResult{
		RefreshToken:   pick(reBizRefresh),
		AccessToken:    pick(reBizAccess),
		UserID:         pick(reBizUserID),
		NickName:       pick(reBizNick),
		Avatar:         pick(reBizAvatar),
		DefaultDriveID: pick(reBizDrive),
	}
}
