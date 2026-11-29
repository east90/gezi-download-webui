// GeZi-Web —— 多网盘高并发下载器
// Copyright (C) 2026  GeZi contributors
// SPDX-License-Identifier: AGPL-3.0-or-later

// Package xunlei 实现迅雷云盘协议签名、原生账号登录（短信/密码）、双通道令牌刷新、
// captcha/init 单飞申请、分享双接口浏览、转存 /GeZi 取直链与终态清理全链路
// （对照 XunleiConstants.cs / XunleiProtocol.cs / XunleiLogin.cs / XunleiClient.cs）。
package xunlei

import (
	"encoding/json"
	"fmt"
	"strconv"
	"strings"

	"gezi/provider"
)

const (
	// 业务 API 与认证服务默认基址
	APIBase  = "https://api-pan.xunlei.com"
	AuthBase = "https://xluser-ssl.xunlei.com"

	Referer = "https://pan.xunlei.com/"
	Origin  = "https://pan.xunlei.com"

	// 网页版 client_id（pan.xunlei.com）
	WebClientID = "Xqp0kJBXWhwaTpB6"

	// 安卓客户端登录与 captcha/init 协议常量
	AppClientID        = "Xp6vsxz_7IYVw2BB"
	AppClientSecret    = "Xp6vsy4tN9toTVdMSpomVdXpRmES"
	AppVersion         = "8.31.0.9726"
	ClientVersion      = "8.31.0.9726"
	AppPackageName     = "com.xunlei.downloadprovider"
	DeviceSignSalt     = "4034a062aaa22f906fca4fefe9fb3a3021"
	SMSSdkVersion      = "231500"
	PasswordSdkVersion = "513006"

	AppUA = "ANDROID-com.xunlei.downloadprovider/8.31.0.9726 netWorkType/5G appid/40 " +
		"deviceName/Xiaomi_M2004j7ac deviceModel/M2004J7AC OSVersion/12 " +
		"protocolVersion/301 platformVersion/10 sdkVersion/512000 " +
		"Oauth2Client/0.9 (Linux 4_14_186-perf-gddfs8vbb238b) (JAVA 0)"
	SMSSdkUA      = "android-ok-http-client/xl-acc-sdk/version-5.0.12.512000"
	PasswordSdkUA = "android-ok-http-client/xl-acc-sdk/version-5.0.13.513006"

	// 网页令牌刷新（POST /v1/auth/token JSON）专用桌面指纹（必须同步 client hints）
	DesktopUA              = "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/131.0.0.0 Safari/537.36"
	DesktopSecChUA         = `"Google Chrome";v="131", "Chromium";v="131", "Not_A Brand";v="24"`
	DesktopSecChUAMobile   = "?0"
	DesktopSecChUAPlatform = `"Windows"`

	// 接口路径
	SendSMSPath      = "/xluser.core.login/v3/sendsms"
	SMSLoginPath     = "/xluser.core.login/v3/smslogin"
	PasswordPath     = "/xluser.core.login/v3/login"
	CaptchaInitPath  = "/v1/shield/captcha/init"
	SigninTokenPath  = "/v1/auth/signin/token"
	AuthTokenPath    = "/v1/auth/token"
	AboutPath        = "/drive/v1/about"
	FilesPath        = "/drive/v1/files"
	BatchDeletePath  = "/drive/v1/files:batchDelete"
	ShareRootPath    = "/drive/v1/share"
	ShareDetailPath  = "/drive/v1/share/detail"
	ShareRestorePath = "/drive/v1/share/restore"
	TasksPath        = "/drive/v1/tasks"

	// 请求头与查询参数名
	CaptchaTokenHeader = "x-captcha-token"
	DeviceIDParam      = "device_id"
	ClientIDParam      = "client_id"

	// 防幽灵文件过滤条件（只列未进回收站的文件）
	NotTrashedFilter = `{"trashed":{"eq":false}}`

	// 统一中转目录名
	TempFolderName = "GeZi"

	// 分页大小
	PageSize = 100
)

// CaptchaSalts 为 captcha_sign 的 10 个固定链式盐（顺序不可更改）。
var CaptchaSalts = []string{
	"9uJNVj/wLmdwKrJaVj/omlQ",
	"Oz64Lp0GigmChHMf/6TNfxx7O9PyopcczMsnf",
	"Eb+L7Ce+Ej48u",
	"jKY0",
	"ASr0zCl6v8W4aidjPK5KHd1Lq3t+vBFf41dqv5+fnOd",
	"wQlozdg6r1qxh0eRmt3QgNXOvSZO6q/GXK",
	"gmirk+ciAvIgA/cxUUCema47jr/YToixTT+Q6O",
	"5IiCoM9B1/788ntB",
	"P07JH0h6qoM6TSUAK2aL9T5s2QBVeY9JWvalf",
	"+oK0AN",
}

// APIError 表示迅雷云盘接口返回的业务或鉴权错误（与底层网络故障区分）。
type APIError struct {
	Message    string
	Code       string
	HTTPStatus int
}

func (e *APIError) Error() string {
	if e == nil {
		return ""
	}
	if e.Message != "" {
		return e.Message
	}
	if e.Code != "" {
		return fmt.Sprintf("迅雷云盘接口错误（%s, HTTP %d）", e.Code, e.HTTPStatus)
	}
	return fmt.Sprintf("迅雷云盘接口错误（HTTP %d）", e.HTTPStatus)
}

// VerificationRequiredError 表示服务端触发安全验证（review_panel / errorCode 1007 / verifyType）。
// 本项目严禁绕过人机验证，仅向用户返回清晰指引。
type VerificationRequiredError struct {
	Message string
}

func (e *VerificationRequiredError) Error() string {
	if e == nil || e.Message == "" {
		return "迅雷要求安全验证，请前往官方页面完成验证后再试，或改用粘贴网页 Token 登录"
	}
	return e.Message
}

// ExpandedFile 表示递归展开目录后的单个待下载文件及其相对子目录路径。
type ExpandedFile struct {
	Entry   provider.FileEntry `json:"entry"`
	RelPath string             `json:"rel_path"`
}

func asMap(v any) map[string]any {
	m, _ := v.(map[string]any)
	return m
}

func asSlice(v any) []any {
	s, _ := v.([]any)
	return s
}

func asString(v any) string {
	switch x := v.(type) {
	case string:
		return x
	case json.Number:
		return x.String()
	case float64:
		if x == float64(int64(x)) {
			return strconv.FormatInt(int64(x), 10)
		}
		return strconv.FormatFloat(x, 'f', -1, 64)
	case int64:
		return strconv.FormatInt(x, 10)
	case int:
		return strconv.Itoa(x)
	default:
		return ""
	}
}

func asInt64(v any) int64 {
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

func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if strings.TrimSpace(v) != "" {
			return strings.TrimSpace(v)
		}
	}
	return ""
}

func truncate(s string, max int) string {
	if len(s) <= max {
		return s
	}
	return s[:max] + "…"
}
