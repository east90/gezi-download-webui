// GeZi-Web —— 多网盘高并发下载器
// Copyright (C) 2026  GeZi contributors
// SPDX-License-Identifier: AGPL-3.0-or-later

package provider

import (
	"fmt"
	"sync"
)

// Credential 承载各网盘独立的凭证字段，用强类型防止夸克/UC 等同名 Cookie 混用。
type Credential struct {
	QuarkCookie         string `json:"quark_cookie,omitempty"`
	UCCookie            string `json:"uc_cookie,omitempty"`
	AliyunRefreshToken  string `json:"aliyun_refresh_token,omitempty"`
	AliyunAccessToken   string `json:"aliyun_access_token,omitempty"`
	AliyunDeviceID      string `json:"aliyun_device_id,omitempty"`
	AliyunDevicePrivKey string `json:"aliyun_device_private_key,omitempty"`
	AliyunUserID        string `json:"aliyun_user_id,omitempty"`
	XunleiPanToken      string `json:"xunlei_pan_token,omitempty"`
	XunleiRefreshToken  string `json:"xunlei_refresh_token,omitempty"`
	XunleiCaptchaToken  string `json:"xunlei_captcha_token,omitempty"`
	XunleiDeviceID      string `json:"xunlei_device_id,omitempty"`
	XunleiAltDeviceID   string `json:"xunlei_alt_device_id,omitempty"`
	XunleiUserID        string `json:"xunlei_user_id,omitempty"`
}

// HasAny 返回是否包含任一网盘凭证。
func (c Credential) HasAny() bool {
	return c.QuarkCookie != "" ||
		c.UCCookie != "" ||
		c.AliyunRefreshToken != "" ||
		c.AliyunAccessToken != "" ||
		c.XunleiPanToken != "" ||
		c.XunleiRefreshToken != ""
}

// HasFor 返回是否包含指定网盘的有效登录凭证。
func (c Credential) HasFor(kind PanKind) bool {
	switch kind {
	case PanQuark:
		return c.QuarkCookie != ""
	case PanUC:
		return c.UCCookie != ""
	case PanAliyun:
		return c.AliyunRefreshToken != "" || c.AliyunAccessToken != ""
	case PanXunlei:
		return c.XunleiPanToken != "" || c.XunleiRefreshToken != ""
	default:
		return false
	}
}

// Factory 按网盘凭证创建对应的 Provider 实例。
type Factory func(cred Credential) (Provider, error)

// Registry 维护网盘类型到 Provider 工厂的插拔式注册表（支持未来扩展 UC / 阿里 / 迅雷）。
type Registry struct {
	mu        sync.RWMutex
	factories map[PanKind]Factory
}

// NewRegistry 创建空注册表。
func NewRegistry() *Registry {
	return &Registry{
		factories: make(map[PanKind]Factory),
	}
}

// Register 注册指定网盘的构造工厂。
func (r *Registry) Register(kind PanKind, factory Factory) {
	if !kind.Valid() || factory == nil {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.factories[kind] = factory
}

// Has 判断某网盘是否已注册实现。
func (r *Registry) Has(kind PanKind) bool {
	r.mu.RLock()
	defer r.mu.RUnlock()
	_, ok := r.factories[kind]
	return ok
}

// RegisteredKinds 返回当前已注册的网盘列表（按 AllPanKinds 固定顺序）。
func (r *Registry) RegisteredKinds() []PanKind {
	r.mu.RLock()
	defer r.mu.RUnlock()
	var out []PanKind
	for _, k := range AllPanKinds() {
		if _, ok := r.factories[k]; ok {
			out = append(out, k)
		}
	}
	return out
}

// Create 根据网盘类型与凭证实例化 Provider。
func (r *Registry) Create(kind PanKind, cred Credential) (Provider, error) {
	r.mu.RLock()
	fn, ok := r.factories[kind]
	r.mu.RUnlock()
	if !ok {
		return nil, fmt.Errorf("provider: %s (%s) not registered", kind, kind.DisplayName())
	}
	return fn(cred)
}

// CapabilitiesOf 返回各网盘的静态能力声明（无需创建客户端即可查询）。
func CapabilitiesOf(kind PanKind) Capabilities {
	switch kind {
	case PanQuark:
		return Capabilities{
			TransferFree:      true,
			NeedsCaptcha:      false,
			NeedsSignature:    false,
			SupportsPasscode:  true,
			SupportsSubFolder: true,
			RequiresLogin:     true,
			Note:              "主力网盘，支持扫码登录、免转存（≤10MB）与转存自动清理全链路。",
		}
	case PanUC:
		return Capabilities{
			TransferFree:      true,
			NeedsCaptcha:      false,
			NeedsSignature:    false,
			SupportsPasscode:  true,
			SupportsSubFolder: true,
			RequiresLogin:     true,
			Note:              "与夸克同源 ucpro 后端，免转存取链无 10MB 限制，支持 __pus+__puus Cookie 鉴权与静默续期。",
		}
	case PanAliyun:
		return Capabilities{
			TransferFree:      true,
			NeedsCaptcha:      false,
			NeedsSignature:    true,
			SupportsPasscode:  true,
			SupportsSubFolder: true,
			RequiresLogin:     true,
			Note:              "支持扫码/令牌登录、OAuth 单飞轮换、secp256k1 设备会话签名、免转存与转存 /GeZi 自动兜底。",
		}
	case PanXunlei:
		return Capabilities{
			TransferFree:      false,
			NeedsCaptcha:      true,
			NeedsSignature:    false,
			SupportsPasscode:  true,
			SupportsSubFolder: true,
			RequiresLogin:     true,
			Note:              "支持账号短信登录与自动 captcha/init 申请。",
		}
	default:
		return Capabilities{}
	}
}

// CredentialHint 返回面向用户的凭证获取指引。
func CredentialHint(kind PanKind) string {
	switch kind {
	case PanQuark:
		return "支持夸克 App 扫码登录，或粘贴含 __puus / __pus 的 Cookie"
	case PanUC:
		return "粘贴含 __pus 与 __puus 的 UC 网盘 Cookie"
	case PanAliyun:
		return "支持阿里云盘 App 扫码登录，或粘贴 refresh_token / access_token / localStorage JSON"
	case PanXunlei:
		return "支持手机号短信登录、账号密码登录，或粘贴 pan_token / xlrec: 凭据"
	default:
		return ""
	}
}
