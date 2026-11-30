// GeZi-Web —— 多网盘高并发下载器
// Copyright (C) 2026  GeZi contributors
// SPDX-License-Identifier: AGPL-3.0-or-later

package provider

import (
	"net/url"
	"regexp"
	"strings"
	"unicode"
)

const (
	// MaxCommandLength 口令文本长度上限，超过则不当作分享口令处理。
	MaxCommandLength = 120
	// MaxClipboardShareLength 剪贴板自动识别允许扫描的最大文本字节长度。
	MaxClipboardShareLength = 20000
)

var (
	// 严格域名匹配：拒绝 "quark.cn.evil.com" 等域名伪装。
	quarkHostRe  = regexp.MustCompile(`(?i)^(?:[\w-]+\.)*quark\.cn$`)
	ucHostRe     = regexp.MustCompile(`(?i)^(?:[\w-]+\.)*uc\.cn$`)
	aliyunHostRe = regexp.MustCompile(`(?i)^(?:[\w-]+\.)*(?:aliyundrive\.com|alipan\.com)$`)
	xunleiHostRe = regexp.MustCompile(`(?i)^(?:[\w-]+\.)*xunlei\.com$`)

	// URL 提取（支持完整 http(s) 与无协议头的裸域名）
	firstHTTPURLRe = regexp.MustCompile(`(?i)https?://[^\s"'<>，。；、）】]+`)
	barePanURLRe   = regexp.MustCompile(`(?i)(?:[\w-]+\.)*(?:quark\.cn|uc\.cn|aliyundrive\.com|alipan\.com|xunlei\.com)/[^\s"'<>，。；、）】]+`)

	// 分享 ID 与子目录 FID
	shareIDRe  = regexp.MustCompile(`/s/([A-Za-z0-9_-]{4,64})`)
	startFIDRe = regexp.MustCompile(`/s/[A-Za-z0-9_-]{4,64}/([A-Za-z0-9]{16,64})`)
	fid32Re    = regexp.MustCompile(`/([A-Za-z0-9]{32})(?:-[^/?#]*)?`)

	// 查询参数提取码
	passcodeQueryRe = regexp.MustCompile(`(?i)[?&](?:pwd|password|passcode|code)=([A-Za-z0-9]{1,16})`)

	// 中文文案提取码（RE2 安全前导边界，避免把 "/s/pwd1234" 误判为提取码 "1234"）
	passcodeCNRe = regexp.MustCompile(
		`(?:^|[^/A-Za-z0-9])(?:提取码|提取碼|密码|密碼|访问码|訪問碼|分享码|口令)\s*[=:：]?\s*([A-Za-z0-9]{1,16})`,
	)

	// 夸克 PC 客户端口令形态：/~469d3M9zTu~:/
	quarkKoulingRe      = regexp.MustCompile(`^/~([A-Za-z0-9]{4,32})~:?/?$`)
	quarkKoulingEmbedRe = regexp.MustCompile(`(?:\s|^)/~([A-Za-z0-9]{4,32})~:?/?`)

	commandKeywordsRe = regexp.MustCompile(
		`(?i)提取码|提取碼|访问码|訪問碼|分享码|口令|密码|密碼|链接|連結|pan\.|quark|uc\.cn|aliyundrive|alipan|xunlei|夸克|阿里|阿里云|迅雷|UC`,
	)
)

// ShareParseResult 统一封装分享链接或口令的解析结果。
type ShareParseResult struct {
	Ref       *ShareRef `json:"ref,omitempty"`
	Kouling   string    `json:"kouling,omitempty"`
	IsKouling bool      `json:"is_kouling"`
}

// DetectKind 根据主机名判断网盘类型（自动去掉端口）。不认识或伪装域名返回 ("", false)。
func DetectKind(host string) (PanKind, bool) {
	h := strings.TrimSpace(host)
	if h == "" {
		return "", false
	}
	// 去除可能的 :port
	if idx := strings.LastIndexByte(h, ':'); idx > 0 {
		h = h[:idx]
	}
	switch {
	case quarkHostRe.MatchString(h):
		return PanQuark, true
	case ucHostRe.MatchString(h):
		return PanUC, true
	case aliyunHostRe.MatchString(h):
		return PanAliyun, true
	case xunleiHostRe.MatchString(h):
		return PanXunlei, true
	default:
		return "", false
	}
}

// ParseShareURL 从任意分享链接或整段分享文案中提取网盘类型、分享 ID、提取码与子目录 FID。
// 识别不出网盘或分享 ID 时返回 (nil, false)。
func ParseShareURL(text string) (*ShareRef, bool) {
	if strings.TrimSpace(text) == "" {
		return nil, false
	}
	rawURL := extractFirstURL(text)
	if rawURL == "" {
		return nil, false
	}
	u, err := url.Parse(rawURL)
	if err != nil || u.Host == "" {
		return nil, false
	}
	kind, ok := DetectKind(u.Hostname())
	if !ok {
		return nil, false
	}

	abs := u.String()
	m := shareIDRe.FindStringSubmatch(abs)
	if len(m) < 2 {
		return nil, false
	}

	ref := &ShareRef{
		Kind:     kind,
		ShareID:  m[1],
		StartFID: "0",
		RawURL:   text,
	}

	// 子目录 fid：优先匹配 /s/{shareId}/{fid}，再用 32 位 fid 兜底（排除等于 ShareID 本身）
	if fm := startFIDRe.FindStringSubmatch(abs); len(fm) >= 2 && fm[1] != ref.ShareID {
		ref.StartFID = fm[1]
	} else {
		for _, all := range fid32Re.FindAllStringSubmatch(abs, -1) {
			if len(all) >= 2 && all[1] != ref.ShareID {
				ref.StartFID = all[1]
			}
		}
	}

	// 提取码：先查 URL 查询参数，再查整段文案里的中文标签
	rawQuery := ""
	if u.RawQuery != "" {
		rawQuery = "?" + u.RawQuery
	}
	if pm := passcodeQueryRe.FindStringSubmatch(rawQuery); len(pm) >= 2 {
		ref.Passcode = pm[1]
	} else if cn := passcodeCNRe.FindStringSubmatch(text); len(cn) >= 2 {
		ref.Passcode = cn[1]
	}

	return ref, true
}

// ParseShareText 用于剪贴板等非受控文本入口：强制限制长度 <= 20000 后提取四网盘分享引用。
func ParseShareText(text string) (*ShareRef, bool) {
	if len(text) == 0 || len(text) > MaxClipboardShareLength {
		return nil, false
	}
	return ParseShareURL(text)
}

// ParseShareInput 解析用户输入：优先尝试解析标准分享链接，否则识别夸克口令形态（/~xxx~:/）。
func ParseShareInput(text string) ShareParseResult {
	if ref, ok := ParseShareURL(text); ok {
		return ShareParseResult{Ref: ref}
	}
	trimmed := strings.TrimSpace(text)
	if m := quarkKoulingRe.FindStringSubmatch(trimmed); len(m) >= 2 {
		return ShareParseResult{Kouling: m[1], IsKouling: true}
	}
	if m := quarkKoulingEmbedRe.FindStringSubmatch(trimmed); len(m) >= 2 {
		return ShareParseResult{Kouling: m[1], IsKouling: true}
	}
	return ShareParseResult{}
}

// LooksLikeCommand 判断一段不含 http(s) URL 的短文本是否像分享口令。
func LooksLikeCommand(text string) bool {
	t := strings.TrimSpace(text)
	if t == "" || len([]rune(t)) > MaxCommandLength {
		return false
	}
	lower := strings.ToLower(t)
	if strings.Contains(lower, "http://") || strings.Contains(lower, "https://") {
		return false
	}
	if quarkKoulingRe.MatchString(t) {
		return true
	}
	if looksLikeChineseCommand(t) {
		return true
	}
	if commandKeywordsRe.MatchString(t) {
		return true
	}
	// 长度 6~40 的纯字母数字短码
	if len(t) >= 6 && len(t) <= 40 {
		allAlnum := true
		for i := 0; i < len(t); i++ {
			c := t[i]
			if !((c >= '0' && c <= '9') || (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z')) {
				allAlnum = false
				break
			}
		}
		if allAlnum {
			return true
		}
	}
	return false
}

func looksLikeChineseCommand(t string) bool {
	const decorations = "「」『』【】《》〈〉“”‘’\"'`()（）[]{}<>.,。，;；:：!！?？、|"
	clean := strings.TrimFunc(t, func(r rune) bool {
		return unicode.IsSpace(r) || strings.ContainsRune(decorations, r)
	})
	runes := []rune(clean)
	if len(runes) < 2 || len(runes) > 64 {
		return false
	}
	hasHan := false
	for _, r := range runes {
		if unicode.Is(unicode.Han, r) {
			hasHan = true
			continue
		}
		if unicode.IsLetter(r) || unicode.IsDigit(r) {
			continue
		}
		return false
	}
	return hasHan
}

func extractFirstURL(text string) string {
	if m := firstHTTPURLRe.FindString(text); m != "" {
		return strings.TrimRight(m, ".,;)]}")
	}
	if bare := barePanURLRe.FindString(text); bare != "" {
		return "https://" + strings.TrimRight(bare, ".,;)]}")
	}
	return ""
}
