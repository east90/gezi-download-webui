// GeZi-Web —— 多网盘高并发下载器
// Copyright (C) 2026  GeZi contributors
// SPDX-License-Identifier: AGPL-3.0-or-later

package aliyun

import "gezi/provider"

// 编译期断言 *Client 完整实现 provider.Provider 接口。
var _ provider.Provider = (*Client)(nil)

// RegisterInto 将阿里云盘 Provider 工厂注册到多网盘注册表中。
func RegisterInto(reg *provider.Registry, baseOpts ClientOptions) {
	if reg == nil {
		return
	}
	reg.Register(provider.PanAliyun, func(cred provider.Credential) (provider.Provider, error) {
		opts := baseOpts
		opts.RefreshToken = cred.AliyunRefreshToken
		opts.AccessToken = cred.AliyunAccessToken
		opts.DeviceID = cred.AliyunDeviceID
		opts.DevicePrivateKey = cred.AliyunDevicePrivKey
		opts.UserID = cred.AliyunUserID
		return NewClient(opts), nil
	})
}
