// GeZi-Web —— 多网盘高并发下载器
// Copyright (C) 2026  GeZi contributors
// SPDX-License-Identifier: AGPL-3.0-or-later

// Package aliyun 实现阿里云盘（alipan.com / aliyundrive.com）全功能协议客户端、
// 纯 Go 标准库 secp256k1 设备会话签名、OAuth 单飞令牌轮换、官方网页扫码登录与 Provider 适配器。
package aliyun

import (
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
	"time"

	"gezi/provider"
)

const (
	// OAuth 与业务 API 默认基址（对照 AliyunConstants.cs）
	OpenAuthBase = "https://open.aliyundrive.com"
	AuthBase     = "https://auth.aliyundrive.com"
	APIBase      = "https://api.aliyundrive.com"
	UserBase     = "https://user.aliyundrive.com"
	PassportBase = "https://passport.aliyundrive.com"

	// 新版网页版 adrive 固定 OAuth client_id
	WebClientID = "abe7fc1e4df241678bf7d422e0d930da"

	// 业务 API 请求 Referer / Origin
	APIReferer = "https://www.aliyundrive.com/"
	APIOrigin  = "https://www.aliyundrive.com"

	// 🚨 OSS 下载直链必须发送此 Referer（x-oss-additional-headers=referer 签名校验）
	DownloadReferer = "https://www.alipan.com/"

	// 业务接口路径
	OpenOAuthTokenPath        = "/oauth/access_token"
	LegacyOAuthTokenPath      = "/v2/account/token"
	UserGetPath               = "/v2/user/get"
	DriveMigratePath          = "/v2/user/driveMigrate"
	DeviceSessionPath         = "/users/v1/users/device/create_session"
	SpaceInfoPath             = "/v2/databox/get_personal_info"
	OwnFileListPath           = "/adrive/v3/file/list"
	ShareTokenPath            = "/v2/share_link/get_share_token"
	ShareFileListPath         = "/adrive/v2/file/list_by_share"
	ShareDownloadURLPath      = "/v2/file/get_share_link_download_url"
	FileCreateWithFoldersPath = "/adrive/v2/file/createWithFolders"
	BatchPath                 = "/adrive/v4/batch"
	BatchInnerFileCopyPath    = "/file/copy"
	AsyncTaskGetPath          = "/v2/async_task/get"
	OwnDownloadURLPath        = "/v2/file/get_download_url"
	RecyclebinTrashPath       = "/v2/recyclebin/trash"

	// 网页扫码登录接口路径
	QRGeneratePath = "/newlogin/qrcode/generate.do"
	QRQueryPath    = "/newlogin/qrcode/query.do"

	// 请求头与业务常量
	ShareTokenHeader     = "x-share-token"
	Canary               = "client=web,app=adrive,version=v6.8.12"
	DeviceName           = "GeZi"
	DeviceModel          = "Windows网页版"
	TransitFolderName    = "GeZi"
	SharePageSize        = 100
	OwnPageSize          = 200
	DownloadURLExpireSec = 14400
	DeviceSessionTTL     = 25 * time.Minute
	DeviceSessionRenew   = 1 * time.Minute
	ShortLivedTokenTTL   = 90 * time.Minute
)

// APIError 表示阿里云盘接口返回的业务或鉴权错误（与底层网络故障区分，供 ProbeShare 精确判定三态）。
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
		return fmt.Sprintf("阿里云盘接口错误（%s, HTTP %d）", e.Code, e.HTTPStatus)
	}
	return fmt.Sprintf("阿里云盘接口错误（HTTP %d）", e.HTTPStatus)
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

func asBool(v any) bool {
	switch x := v.(type) {
	case bool:
		return x
	case string:
		return strings.EqualFold(strings.TrimSpace(x), "true") || strings.TrimSpace(x) == "1"
	default:
		return asInt64(v) != 0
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
