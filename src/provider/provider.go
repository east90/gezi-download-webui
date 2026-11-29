// GeZi-Web —— 多网盘高并发下载器
// Copyright (C) 2026  GeZi contributors
// SPDX-License-Identifier: AGPL-3.0-or-later

// Package provider 定义跨多网盘（夸克 / UC / 阿里云盘 / 迅雷云盘）的统一数据模型、
// 客户端身份档案、分享链接解析与 Provider 扩展接口。
package provider

import (
	"context"
	"net/url"
	"sort"
	"strings"
)

// PanKind 标识受支持的网盘类型。
type PanKind string

const (
	PanQuark  PanKind = "quark"
	PanUC     PanKind = "uc"
	PanAliyun PanKind = "aliyun"
	PanXunlei PanKind = "xunlei"
)

// AllPanKinds 返回所有已定义的网盘枚举（按固定顺序）。
func AllPanKinds() []PanKind {
	return []PanKind{PanQuark, PanUC, PanAliyun, PanXunlei}
}

// Valid 判断是否为受支持的网盘类型。
func (k PanKind) Valid() bool {
	switch k {
	case PanQuark, PanUC, PanAliyun, PanXunlei:
		return true
	default:
		return false
	}
}

// DisplayName 返回面向用户的中文网盘名称。
func (k PanKind) DisplayName() string {
	switch k {
	case PanQuark:
		return "夸克网盘"
	case PanUC:
		return "UC网盘"
	case PanAliyun:
		return "阿里云盘"
	case PanXunlei:
		return "迅雷云盘"
	default:
		return string(k)
	}
}

// ParsePanKind 将字符串（不区分大小写）归一为 PanKind。
func ParsePanKind(s string) (PanKind, bool) {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case "quark", "夸克", "夸克网盘":
		return PanQuark, true
	case "uc", "uc网盘":
		return PanUC, true
	case "aliyun", "alipan", "阿里", "阿里云盘":
		return PanAliyun, true
	case "xunlei", "迅雷", "迅雷云盘":
		return PanXunlei, true
	default:
		return "", false
	}
}

// ShareRef 从分享链接或文案中解析出的统一引用。
type ShareRef struct {
	Kind     PanKind `json:"kind"`
	ShareID  string  `json:"share_id"`
	Passcode string  `json:"passcode,omitempty"`
	StartFID string  `json:"start_fid"`
	RawURL   string  `json:"raw_url,omitempty"`
}

// HasPasscode 返回是否包含提取码。
func (r ShareRef) HasPasscode() bool {
	return r.Passcode != ""
}

// FileEntry 归一化后的网盘文件或目录条目。
type FileEntry struct {
	FID    string `json:"fid"`
	Name   string `json:"name"`
	Size   int64  `json:"size"`
	IsDir  bool   `json:"is_dir"`
	Token  string `json:"token,omitempty"`
	MD5    string `json:"md5,omitempty"`
	SHA1   string `json:"sha1,omitempty"`
	SHA256 string `json:"sha256,omitempty"`
}

// DownloadLink 取直链接口返回的单条下载记录。
type DownloadLink struct {
	FID         string `json:"fid"`
	DownloadURL string `json:"download_url"`
	Name        string `json:"name"`
	Size        int64  `json:"size"`
	MD5         string `json:"md5,omitempty"`
	SHA1        string `json:"sha1,omitempty"`
	SHA256      string `json:"sha256,omitempty"`
	// StoredID 为"先转存后取链"产生的临时副本 ID，必须在下载任务终态后再清理。
	StoredID string `json:"stored_id,omitempty"`
}

// Capabilities 描述某个网盘 Provider 的协议能力边界。
type Capabilities struct {
	TransferFree      bool   `json:"transfer_free"`
	NeedsCaptcha      bool   `json:"needs_captcha"`
	NeedsSignature    bool   `json:"needs_signature"`
	SupportsPasscode  bool   `json:"supports_passcode"`
	SupportsSubFolder bool   `json:"supports_sub_folder"`
	RequiresLogin     bool   `json:"requires_login"`
	Note              string `json:"note,omitempty"`
}

// SpaceInfo 表示自有网盘容量用量（字节）。
type SpaceInfo struct {
	Total int64 `json:"total"`
	Used  int64 `json:"used"`
}

// ShareProbeStatus 表示轻量分享有效性探测的三态结论（绝不把网络故障误判为链接失效）。
type ShareProbeStatus string

const (
	ShareProbeUnknown ShareProbeStatus = "unknown"
	ShareProbeAlive   ShareProbeStatus = "alive"
	ShareProbeInvalid ShareProbeStatus = "invalid"
)

// ShareProbeResult 一次分享探测的结果。
type ShareProbeResult struct {
	Status ShareProbeStatus `json:"status"`
	Reason string           `json:"reason,omitempty"`
}

// Provider 为各网盘实现的统一扩展契约（只负责账号/目录/取直链，与下载引擎解耦）。
type Provider interface {
	Kind() PanKind
	DisplayName() string
	Capabilities() Capabilities
	IsLoggedIn() bool
	AccountName() string
	AvatarURL() string
	LastError() string

	Validate(ctx context.Context) (ok bool, nick string, err error)
	GetSpace(ctx context.Context) (SpaceInfo, error)
	ListOwnDir(ctx context.Context, parentID string) ([]FileEntry, error)
	ListShare(ctx context.Context, ref ShareRef, parentFID string) ([]FileEntry, error)
	ProbeShare(ctx context.Context, ref ShareRef) (ShareProbeResult, error)
	GetShareDownloadLinks(ctx context.Context, ref ShareRef, files []FileEntry) ([]DownloadLink, error)
	GetOwnDownloadLinks(ctx context.Context, files []FileEntry) ([]DownloadLink, error)
	CleanupStored(ctx context.Context, storedIDs []string) error
	DeleteFiles(ctx context.Context, fileIDs []string) error
	Close() error
}

// ClientProfile 描述各网盘取链与下载共用的客户端身份档案（对照 PanClientProfile.cs）。
// 保证取链时声明的客户端身份与实际下载时发送的请求头完全一致。
type ClientProfile struct {
	Kind              PanKind
	APIUserAgent      string
	DownloadUserAgent string
	Referer           string
	Origin            string
	Query             map[string]string
	CommonHeaders     map[string]string
	ForbiddenHeaders  map[string]struct{}
	UsePQTransport    bool
}

// QueryString 生成按 key 排序编码后的查询参数串（不含前导 '?'）。
func (p ClientProfile) QueryString() string {
	if len(p.Query) == 0 {
		return ""
	}
	keys := make([]string, 0, len(p.Query))
	for k := range p.Query {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	parts := make([]string, 0, len(keys))
	for _, k := range keys {
		parts = append(parts, url.QueryEscape(k)+"="+url.QueryEscape(p.Query[k]))
	}
	return strings.Join(parts, "&")
}

// ApplyHeaders 将公共头合并到目标 map（不覆盖调用方已显式设置的头，并过滤禁止头）。
func (p ClientProfile) ApplyHeaders(target map[string]string) {
	if target == nil {
		return
	}
	existing := make(map[string]struct{}, len(target))
	for k := range target {
		existing[strings.ToLower(k)] = struct{}{}
	}
	for k, v := range p.CommonHeaders {
		lk := strings.ToLower(k)
		if _, banned := p.ForbiddenHeaders[lk]; banned {
			continue
		}
		if _, present := existing[lk]; present {
			continue
		}
		target[k] = v
	}
}

// ProfileFor 返回指定网盘的客户端身份档案（未知类型回落夸克）。
func ProfileFor(kind PanKind) ClientProfile {
	switch kind {
	case PanUC:
		const ucUA = "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 " +
			"(KHTML, like Gecko) uc-cloud-drive/2.5.20 Chrome/100.0.4896.160 " +
			"Electron/18.3.5.4-b478491100 Safari/537.36 Channel/ucpan_other_ch"
		return ClientProfile{
			Kind:              PanUC,
			APIUserAgent:      ucUA,
			DownloadUserAgent: ucUA,
			Referer:           "https://drive.uc.cn/",
			Origin:            "https://drive.uc.cn",
			Query: map[string]string{
				"pr":  "UCBrowser",
				"fr":  "pc",
				"sys": "win32",
				"ve":  "1.8.8",
			},
			CommonHeaders: commonHeaders(
				"\"Not=A?Brand\";v=\"99\", \"Chromium\";v=\"100\", \"Google Chrome\";v=\"100\"",
			),
			ForbiddenHeaders: map[string]struct{}{},
			UsePQTransport:   true,
		}

	case PanAliyun:
		const aliUA = "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 " +
			"(KHTML, like Gecko) Chrome/120.0.0.0 Safari/537.36"
		return ClientProfile{
			Kind:              PanAliyun,
			APIUserAgent:      aliUA,
			DownloadUserAgent: aliUA,
			Referer:           "https://www.alipan.com/",
			Origin:            "https://www.alipan.com",
			Query:             map[string]string{},
			CommonHeaders:     commonHeaders(""),
			ForbiddenHeaders:  map[string]struct{}{},
			UsePQTransport:    false,
		}

	case PanXunlei:
		const xlUA = "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 " +
			"(KHTML, like Gecko) Chrome/120.0.0.0 Safari/537.36"
		return ClientProfile{
			Kind:              PanXunlei,
			APIUserAgent:      xlUA,
			DownloadUserAgent: xlUA,
			Referer:           "https://pan.xunlei.com/",
			Origin:            "https://pan.xunlei.com",
			Query:             map[string]string{},
			CommonHeaders:     commonHeaders(""),
			ForbiddenHeaders: map[string]struct{}{
				"sec-ch-ua":          {},
				"sec-ch-ua-mobile":   {},
				"sec-ch-ua-platform": {},
			},
			UsePQTransport: false,
		}

	default:
		const quarkUA = "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 " +
			"(KHTML, like Gecko) quark-cloud-drive/3.14.2 Chrome/112.0.5615.165 " +
			"Electron/24.1.3.8 Safari/537.36 Channel/pckk_other_ch"
		return ClientProfile{
			Kind:              PanQuark,
			APIUserAgent:      quarkUA,
			DownloadUserAgent: quarkUA,
			Referer:           "https://pan.quark.cn/",
			Origin:            "https://pan.quark.cn",
			Query: map[string]string{
				"pr":  "ucpro",
				"fr":  "pc",
				"sys": "win32",
				"ve":  "3.14.2",
			},
			CommonHeaders:    commonHeaders(""),
			ForbiddenHeaders: map[string]struct{}{},
			UsePQTransport:   false,
		}
	}
}

func commonHeaders(secChUA string) map[string]string {
	h := map[string]string{
		"Accept":          "application/json, text/plain, */*",
		"Accept-Language": "zh-CN,zh;q=0.9,en;q=0.8",
		"Cache-Control":   "no-cache",
		"Pragma":          "no-cache",
		"Sec-Fetch-Dest":  "empty",
		"Sec-Fetch-Mode":  "cors",
		"Sec-Fetch-Site":  "same-site",
	}
	if secChUA != "" {
		h["Sec-Ch-Ua"] = secChUA
	}
	return h
}
