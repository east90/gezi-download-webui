// GeZi-Web —— 多网盘高并发下载器
// Copyright (C) 2026  GeZi contributors
// SPDX-License-Identifier: AGPL-3.0-or-later

package uc

import "gezi/provider"

// 编译期断言 *Client 完整实现 provider.Provider 接口。
var _ provider.Provider = (*Client)(nil)

// RegisterInto 将 UC 网盘 Provider 工厂注册到多网盘注册表中。
func RegisterInto(reg *provider.Registry, baseOpts ClientOptions) {
	if reg == nil {
		return
	}
	reg.Register(provider.PanUC, func(cred provider.Credential) (provider.Provider, error) {
		opts := baseOpts
		opts.Cookie = cred.UCCookie
		return NewClient(opts), nil
	})
}
