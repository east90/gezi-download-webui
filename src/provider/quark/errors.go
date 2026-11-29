// GeZi-Web —— 多网盘高并发下载器
// Copyright (C) 2026  GeZi contributors
// SPDX-License-Identifier: AGPL-3.0-or-later

// Package quark 实现夸克网盘（及同源 ucpro 协议）的会话管理、全功能 API 客户端与 Provider 适配器。
package quark

import (
	"fmt"
	"strings"
)

const (
	// 夸克业务错误码（对照 QuarkErrorCode.cs）
	CodeCapacityInsufficient     int64 = 32003 // 异步转存任务轮询结果里的容量不足码
	CodeShareSaveCapacity        int64 = 23017 // sharepage/save 同步响应里的空间不足码
	CodeShareSaveCapacityAlt     int64 = 23018 // sharepage/save 同步响应里的空间不足备用码
	TaskStatusSuccess            int64 = 2     // /1/clouddrive/task 成功终态
	DefaultSaveDir                     = "/GeZi"
	CookieKeyPus                       = "__pus"
	CookieKeyPuus                      = "__puus"
	QuarkAPIBase                       = "https://drive-pc.quark.cn"
	QuarkAccountURL                    = "https://pan.quark.cn/account/info"
	QuarkConfigURL                     = "https://drive-pc.quark.cn/1/clouddrive/config?pr=ucpro&fr=pc"
	UCAPIBase                          = "https://pc-api.uc.cn"
	UCAccountURL                       = "https://drive.uc.cn/account/info"
	UCConfigURL                        = "https://pc-api.uc.cn/1/clouddrive/config?pr=UCBrowser&fr=pc"
	DefaultPuusRefreshIntervalMS       = 90 * 60 * 1000 // 90 分钟预防性续期
)

// APIError 表示夸克接口返回的业务错误或鉴权错误（与底层网络故障区分，供 ProbeShare 精确判定三态）。
type APIError struct {
	Message    string
	Code       int64
	Status     int64
	HTTPStatus int
	IsCapacity bool
}

func (e *APIError) Error() string {
	if e == nil {
		return ""
	}
	if e.Message != "" {
		return e.Message
	}
	return fmt.Sprintf("quark api error (http=%d, status=%d, code=%d)", e.HTTPStatus, e.Status, e.Code)
}

// IsAuthError 判断是否为 401/412 鉴权或风控拦截状态。
func (e *APIError) IsAuthError() bool {
	return e != nil && (e.HTTPStatus == 401 || e.HTTPStatus == 412)
}

// IsCapacityMessage 判断接口错误文案是否属于“网盘容量不足”。
func IsCapacityMessage(msg string) bool {
	if msg == "" {
		return false
	}
	lower := strings.ToLower(msg)
	return strings.Contains(msg, "容量") ||
		strings.Contains(lower, "capacity") ||
		strings.Contains(lower, "storage is full") ||
		strings.Contains(lower, "not enough space") ||
		strings.Contains(lower, "space limit")
}

// IsCapacityCode 判断业务错误码是否属于夸克容量不足码族。
func IsCapacityCode(code int64) bool {
	return code == CodeCapacityInsufficient ||
		code == CodeShareSaveCapacity ||
		code == CodeShareSaveCapacityAlt
}

func authHint(httpStatus int) string {
	switch httpStatus {
	case 401:
		return "登录态已失效(401)，请重新登录"
	case 403:
		return "访问被拒绝(403)，可能是登录态失效或该操作需要更高权限"
	case 412:
		return "请求被拦截(412)，请稍后重试；若持续出现请重新登录"
	case 429:
		return "请求过于频繁(429)，已自动退避，请稍后再试"
	default:
		return ""
	}
}
