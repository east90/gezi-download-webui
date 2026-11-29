// GeZi-Web —— 多网盘高并发下载器
// Copyright (C) 2026  GeZi contributors
// SPDX-License-Identifier: AGPL-3.0-or-later

package xunlei

import "gezi/provider"

// 编译期断言 *Client 完整实现 provider.Provider 接口。
var _ provider.Provider = (*Client)(nil)

// RegisterInto 将迅雷云盘 Provider 工厂注册到多网盘注册表中。
func RegisterInto(reg *provider.Registry, baseOpts ClientOptions) {
	if reg == nil {
		return
	}
	reg.Register(provider.PanXunlei, func(cred provider.Credential) (provider.Provider, error) {
		opts := baseOpts
		opts.PanToken = cred.XunleiPanToken
		opts.RefreshToken = cred.XunleiRefreshToken
		opts.CaptchaToken = cred.XunleiCaptchaToken
		opts.DeviceID = cred.XunleiDeviceID
		opts.AltDeviceID = cred.XunleiAltDeviceID
		opts.UserID = cred.XunleiUserID
		return NewClient(opts), nil
	})
}
