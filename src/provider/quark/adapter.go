// GeZi-Web —— 多网盘高并发下载器
// Copyright (C) 2026  GeZi contributors
// SPDX-License-Identifier: AGPL-3.0-or-later

package quark

import (
	"context"
	"errors"

	"gezi/provider"
)

// ProviderAdapter 将 QuarkClient 适配为统一的 provider.Provider 接口（对照 QuarkProviderAdapter.cs）。
type ProviderAdapter struct {
	client *Client
}

// 编译期断言实现 provider.Provider 接口。
var _ provider.Provider = (*ProviderAdapter)(nil)

// NewProviderAdapter 用现有 QuarkClient 构造统一 Provider 适配器。
func NewProviderAdapter(client *Client) *ProviderAdapter {
	return &ProviderAdapter{client: client}
}

// RegisterInto 将夸克 Provider 工厂注册到多网盘注册表中（支持传入共享的 Transport/回调模板）。
func RegisterInto(reg *provider.Registry, baseOpts ClientOptions) {
	if reg == nil {
		return
	}
	reg.Register(provider.PanQuark, func(cred provider.Credential) (provider.Provider, error) {
		opts := baseOpts
		opts.Kind = provider.PanQuark
		opts.Cookie = cred.QuarkCookie
		return NewProviderAdapter(NewClient(opts)), nil
	})
}

// Inner 返回底层夸克客户端，便于上层调用夸克特有能力（如双模式 SaveAndGetLinks / 分页）。
func (a *ProviderAdapter) Inner() *Client { return a.client }

func (a *ProviderAdapter) Kind() provider.PanKind           { return a.client.Kind() }
func (a *ProviderAdapter) DisplayName() string              { return a.client.Kind().DisplayName() }
func (a *ProviderAdapter) Capabilities() provider.Capabilities { return provider.CapabilitiesOf(a.client.Kind()) }
func (a *ProviderAdapter) IsLoggedIn() bool                 { return a.client.CookieString() != "" }
func (a *ProviderAdapter) AccountName() string              { return a.client.AccountName() }
func (a *ProviderAdapter) AvatarURL() string                { return a.client.AvatarURL() }
func (a *ProviderAdapter) LastError() string                { return a.client.LastError() }

func (a *ProviderAdapter) Validate(ctx context.Context) (bool, string, error) {
	return a.client.Validate(ctx)
}

func (a *ProviderAdapter) GetSpace(ctx context.Context) (provider.SpaceInfo, error) {
	return a.client.GetCapacity(ctx)
}

func (a *ProviderAdapter) ListOwnDir(ctx context.Context, parentID string) ([]provider.FileEntry, error) {
	if parentID == "" {
		parentID = "0"
	}
	return a.client.ListDir(ctx, parentID, 40)
}

func (a *ProviderAdapter) ListShare(ctx context.Context, ref provider.ShareRef, parentFID string) ([]provider.FileEntry, error) {
	stoken, err := a.client.GetStoken(ctx, ref.ShareID, ref.Passcode)
	if err != nil {
		return nil, err
	}
	if stoken == "" {
		return nil, &APIError{Message: "分享链接无效或提取码错误（未取到分享凭证）"}
	}
	if parentFID == "" {
		parentFID = "0"
	}
	return a.client.ShareDetail(ctx, ref.ShareID, stoken, parentFID)
}

func (a *ProviderAdapter) ProbeShare(ctx context.Context, ref provider.ShareRef) (provider.ShareProbeResult, error) {
	return a.client.ProbeShare(ctx, ref), nil
}

// GetShareDownloadLinks 免转存取分享直链（不写网盘，适合 <=10MB 小文件）。
// 需要转存的大文件请调用 Inner().SaveAndGetLinks。
func (a *ProviderAdapter) GetShareDownloadLinks(ctx context.Context, ref provider.ShareRef, files []provider.FileEntry) ([]provider.DownloadLink, error) {
	if len(files) == 0 {
		return nil, nil
	}
	stoken, err := a.client.GetStoken(ctx, ref.ShareID, ref.Passcode)
	if err != nil {
		return nil, err
	}
	if stoken == "" {
		return nil, &APIError{Message: "分享链接无效或提取码错误（未取到分享凭证）"}
	}
	fids := make([]string, len(files))
	tokens := make([]string, len(files))
	for i, f := range files {
		fids[i] = f.FID
		tokens[i] = f.Token
	}
	return a.client.GetShareDownload(ctx, fids, tokens, ref.ShareID, stoken)
}

func (a *ProviderAdapter) GetOwnDownloadLinks(ctx context.Context, files []provider.FileEntry) ([]provider.DownloadLink, error) {
	if len(files) == 0 {
		return nil, nil
	}
	fids := make([]string, len(files))
	for i, f := range files {
		fids[i] = f.FID
	}
	return a.client.GetDownload(ctx, fids)
}

// CleanupStored 清理下载结束后不再需要的临时转存副本（删除并尝试清理回收站，绝不提前在下载中调用）。
func (a *ProviderAdapter) CleanupStored(ctx context.Context, storedIDs []string) error {
	if len(storedIDs) == 0 {
		return nil
	}
	if err := a.client.Delete(ctx, storedIDs); err != nil {
		return err
	}
	_ = a.client.PurgeRecycle(ctx, storedIDs)
	return nil
}

// DeleteFiles 主动删除用户网盘文件并清理回收站。
func (a *ProviderAdapter) DeleteFiles(ctx context.Context, fileIDs []string) error {
	if len(fileIDs) == 0 {
		return nil
	}
	if a.client == nil {
		return errors.New("quark: client not initialized")
	}
	if err := a.client.Delete(ctx, fileIDs); err != nil {
		return err
	}
	_ = a.client.PurgeRecycle(ctx, fileIDs)
	return nil
}

func (a *ProviderAdapter) Close() error {
	return a.client.Close()
}
