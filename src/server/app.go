// GeZi-Web —— 多网盘高并发下载器
// Copyright (C) 2026  GeZi contributors
// SPDX-License-Identifier: AGPL-3.0-or-later

// Package server 实现 GeZi-Web 的四网盘服务编排层（AppService）、跨源 CSRF 防护、
// 完整 REST API 与 SSE 实时事件流，并统一挂载内嵌 WebUI。
package server

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"gezi/core/accountstore"
	"gezi/core/appstore"
	"gezi/core/link"
	"gezi/core/logstore"
	"gezi/core/secret"
	"gezi/core/tlstransport"
	"gezi/engine"
	"gezi/platform"
	"gezi/provider"
	"gezi/provider/aliyun"
	"gezi/provider/qr"
	"gezi/provider/quark"
	"gezi/provider/uc"
	"gezi/provider/xunlei"
)

const (
	// TransferFreeMaxBytes 夸克免转存单文件建议上限（10 MB）；超过则自动走转存 /GeZi 下载。
	TransferFreeMaxBytes int64 = 10 * 1024 * 1024
	qrSessionTTL               = 5 * time.Minute
	smsSessionTTL              = 10 * time.Minute
	maxAuthSessions            = 64
)

// AppConfig 配置 AppService 的运行目录、版本及可选测试注入项。
type AppConfig struct {
	Version           string
	DataDir           string
	Transport         *tlstransport.Transport
	QuarkOpts         quark.ClientOptions
	UCOpts            uc.ClientOptions
	AliyunOpts        aliyun.ClientOptions
	AliyunQRConfig    aliyun.QRLoginConfig
	XunleiOpts        xunlei.ClientOptions
	XunleiLoginConfig xunlei.LoginConfig
	QRConfig          qr.LoginConfig
	DisableSleepGuard bool
	DisableKeepAlive  bool
	DisableMoov       bool
	MinStealBytes     int64
}

type qrExchangeResult struct {
	Kind    provider.PanKind
	Account accountView
	Space   provider.SpaceInfo
}

type qrSession struct {
	ID         string
	Kind       provider.PanKind
	Token      string // 夸克扫码 token
	AliT       string // 阿里扫码 t
	AliCK      string // 阿里扫码 ck
	QRURL      string
	QRSVG      string
	CreatedAt  time.Time
	Exchanging bool
	Exchanged  bool
	Result     *qrExchangeResult
}

type xunleiSMSSession struct {
	ID        string
	Session   *xunlei.SMSSession
	CreatedAt time.Time
	Verifying bool
}

// sseEvent 为广播给所有 SSE 连接的结构化事件。
type sseEvent struct {
	Event string
	Data  any
}

// AppService 聚合配置、四网盘账号库、直链缓存、日志、四网盘活跃客户端池、下载调度器与本机防休眠守卫。
type AppService struct {
	version           string
	dataDir           string
	baseQuarkOpts     quark.ClientOptions
	baseUCOpts        uc.ClientOptions
	baseAliyunOpts    aliyun.ClientOptions
	baseAliyunQRCfg   aliyun.QRLoginConfig
	baseXunleiOpts    xunlei.ClientOptions
	baseXunleiLoginCf xunlei.LoginConfig
	baseQRConfig      qr.LoginConfig
	disableKeepAlive  bool

	protector  *secret.Protector
	logs       *logstore.Store
	settings   *appstore.SettingsStore
	accounts   *accountstore.Store
	history    *appstore.HistoryStore
	favorites  *appstore.FavoriteStore
	linkCache  *link.Cache
	registry   *provider.Registry
	sleepGuard *platform.SleepGuard

	trMu       sync.RWMutex
	transport  *tlstransport.Transport
	customTr   bool
	downloader *engine.Downloader
	scheduler  *engine.Scheduler

	clientMu sync.Mutex
	clients  map[string]provider.Provider // key = "<panKind>:<accountKey>"

	qrMu       sync.Mutex
	qrSessions map[string]*qrSession

	smsMu       sync.Mutex
	smsSessions map[string]*xunleiSMSSession

	// SSE 广播中心（汇总任务事件、日志行与登录失效告警）
	sseMu     sync.RWMutex
	sseSubs   map[uint64]chan sseEvent
	sseNextID uint64

	// 可选桌面壳回调与剪贴板静默解析缓存（无头/Docker 模式为空，零开销）
	desktopMu        sync.Mutex
	activateFn       func()
	notifyFn         func(title, body string)
	settingsChangeFn func(oldSettings, newSettings appstore.Settings)
	clipLastKey      string
	clipSeq          int64
	latestClip       *ClipboardShareResult

	beginStopOnce sync.Once
	stopOnce      sync.Once
	stopCh        chan struct{}
	unsubTasks    func()
	unsubLogs     func()
	bgWG          sync.WaitGroup
}

// NewAppService 初始化全部核心模块并注册夸克/UC/阿里云盘/迅雷云盘四家 Provider。
func NewAppService(cfg AppConfig) (*AppService, error) {
	dir := strings.TrimSpace(cfg.DataDir)
	if dir == "" {
		return nil, errors.New("server: dataDir must not be empty")
	}
	absDir, err := filepath.Abs(dir)
	if err != nil {
		return nil, fmt.Errorf("server: resolve dataDir: %w", err)
	}
	if err := os.MkdirAll(absDir, 0o700); err != nil {
		return nil, fmt.Errorf("server: create dataDir: %w", err)
	}

	prot, err := secret.New(absDir)
	if err != nil {
		return nil, err
	}
	if err := prot.EnsureKey(); err != nil {
		return nil, err
	}

	logs, err := logstore.New(absDir, logstore.DefaultCapacity)
	if err != nil {
		return nil, err
	}

	settings, err := appstore.NewSettingsStore(absDir)
	if err != nil {
		_ = logs.Close()
		return nil, err
	}
	_ = os.MkdirAll(settings.Get().OutDir, 0o755)

	accounts, err := accountstore.New(absDir, prot)
	if err != nil {
		_ = logs.Close()
		return nil, err
	}
	_ = accounts.EnsureAllPrimaries()

	history, err := appstore.NewHistoryStore(absDir, prot)
	if err != nil {
		_ = logs.Close()
		return nil, err
	}
	favorites, err := appstore.NewFavoriteStore(absDir, prot)
	if err != nil {
		_ = logs.Close()
		return nil, err
	}

	tr := cfg.Transport
	customTr := tr != nil
	if tr == nil {
		tr = tlstransport.New(tlstransport.Config{
			UseSystemProxy: settings.Get().UseSystemProxy,
		})
	}

	reg := provider.NewRegistry()
	qOpts := cfg.QuarkOpts
	qOpts.Transport = tr
	quark.RegisterInto(reg, qOpts)

	uOpts := cfg.UCOpts
	uOpts.Transport = tr
	uc.RegisterInto(reg, uOpts)

	aOpts := cfg.AliyunOpts
	aOpts.Transport = tr
	aliyun.RegisterInto(reg, aOpts)

	xOpts := cfg.XunleiOpts
	xOpts.Transport = tr
	xunlei.RegisterInto(reg, xOpts)

	dl := engine.NewDownloader(tr)

	app := &AppService{
		version:           cfg.Version,
		dataDir:           absDir,
		baseQuarkOpts:     cfg.QuarkOpts,
		baseUCOpts:        cfg.UCOpts,
		baseAliyunOpts:    cfg.AliyunOpts,
		baseAliyunQRCfg:   cfg.AliyunQRConfig,
		baseXunleiOpts:    cfg.XunleiOpts,
		baseXunleiLoginCf: cfg.XunleiLoginConfig,
		baseQRConfig:      cfg.QRConfig,
		disableKeepAlive:  cfg.DisableKeepAlive,
		protector:         prot,
		logs:              logs,
		settings:          settings,
		accounts:          accounts,
		history:           history,
		favorites:         favorites,
		linkCache:         link.NewCache(0),
		registry:          reg,
		sleepGuard:        platform.NewSleepGuard(cfg.DisableSleepGuard),
		transport:         tr,
		customTr:          customTr,
		downloader:        dl,
		clients:           make(map[string]provider.Provider),
		qrSessions:        make(map[string]*qrSession),
		smsSessions:       make(map[string]*xunleiSMSSession),
		sseSubs:           make(map[uint64]chan sseEvent),
		stopCh:            make(chan struct{}),
	}

	sched, err := engine.NewScheduler(engine.SchedulerConfig{
		DataDir:       absDir,
		Downloader:    dl,
		Settings:      settings,
		History:       history,
		Protector:     prot,
		Resolver:      app,
		MinStealBytes: cfg.MinStealBytes,
		DisableMoov:   cfg.DisableMoov,
		OnLog: func(msg string) {
			app.logs.Info(msg)
		},
	})
	if err != nil {
		_ = logs.Close()
		return nil, err
	}
	app.scheduler = sched

	taskEvCh, unsubTasks := sched.Subscribe()
	app.unsubTasks = unsubTasks
	app.bgWG.Add(1)
	go app.bridgeTaskEvents(taskEvCh)

	app.unsubLogs = logs.Subscribe(func(entry logstore.Entry) {
		app.broadcastSSE("log", entry)
	})

	logs.Info(fmt.Sprintf("GeZi-Web %s 四网盘服务已初始化 (data-dir=%s, tls=%s)",
		cfg.Version, absDir, tr.Backend()))
	return app, nil
}

// Version 返回当前版本号。
func (a *AppService) Version() string { return a.version }

// DataDir 返回运行数据根目录。
func (a *AppService) DataDir() string { return a.dataDir }

// Scheduler 返回底层多任务调度器。
func (a *AppService) Scheduler() *engine.Scheduler { return a.scheduler }

// Accounts 返回多网盘加密账号库。
func (a *AppService) Accounts() *accountstore.Store { return a.accounts }

// Settings 返回配置存储器。
func (a *AppService) Settings() *appstore.SettingsStore { return a.settings }

// Logs 返回脱敏日志库。
func (a *AppService) Logs() *logstore.Store { return a.logs }

// BeginShutdown 幂等关闭 stopCh，令所有在途 SSE 长连接在毫秒级内立即返回，
// 避免 http.Server.Shutdown 死等活跃 SSE Handler 直到超时。
func (a *AppService) BeginShutdown() {
	a.beginStopOnce.Do(func() {
		close(a.stopCh)
	})
}

// Shutdown 优雅停机：保存下载断点与 tasks.json、停止保活协程、释放防休眠守卫与文件句柄。
func (a *AppService) Shutdown(ctx context.Context) {
	a.stopOnce.Do(func() {
		a.BeginShutdown()
		if a.scheduler != nil {
			a.scheduler.Shutdown(ctx)
		}
		if a.unsubTasks != nil {
			a.unsubTasks()
		}
		if a.unsubLogs != nil {
			a.unsubLogs()
		}
		a.bgWG.Wait()

		a.clientMu.Lock()
		for _, cl := range a.clients {
			_ = cl.Close()
		}
		clear(a.clients)
		a.clientMu.Unlock()

		if a.sleepGuard != nil {
			a.sleepGuard.Stop()
		}
		if tr := a.currentTransport(); tr != nil {
			tr.CloseIdleConnections()
		}
		if a.logs != nil {
			a.logs.Info("GeZi-Web 已优雅停机")
			_ = a.logs.Close()
		}
	})
}

func (a *AppService) currentTransport() *tlstransport.Transport {
	a.trMu.RLock()
	defer a.trMu.RUnlock()
	return a.transport
}

func (a *AppService) reloadTransportIfProxyChanged(oldProxy, newProxy bool) {
	if oldProxy == newProxy || a.customTr {
		return
	}
	fresh := tlstransport.New(tlstransport.Config{UseSystemProxy: newProxy})
	a.trMu.Lock()
	old := a.transport
	a.transport = fresh
	a.trMu.Unlock()
	if a.downloader != nil {
		a.downloader.SetTransport(fresh)
	}
	if old != nil {
		old.CloseIdleConnections()
	}
	a.invalidateAllClients()
	a.logs.Info(fmt.Sprintf("传输层系统代理设置已切换为 %v，新请求将立即生效", newProxy))
}

func (a *AppService) invalidateAllClients() {
	a.clientMu.Lock()
	for _, cl := range a.clients {
		_ = cl.Close()
	}
	clear(a.clients)
	a.clientMu.Unlock()
	a.linkCache.Clear()
}

// invalidatePanClients 清理指定网盘的所有活跃客户端与直链缓存（对齐 InvalidateAccountCaches，互不影响其他三家）。
func (a *AppService) invalidatePanClients(kind provider.PanKind) {
	prefix := string(kind) + ":"
	a.clientMu.Lock()
	for k, cl := range a.clients {
		if strings.HasPrefix(k, prefix) {
			_ = cl.Close()
			delete(a.clients, k)
		}
	}
	a.clientMu.Unlock()
	a.linkCache.Clear()
}

func (a *AppService) invalidateClient(kind provider.PanKind, accountKey string) {
	a.clientMu.Lock()
	k := string(kind) + ":" + accountKey
	if cl, ok := a.clients[k]; ok {
		_ = cl.Close()
		delete(a.clients, k)
	}
	a.clientMu.Unlock()
	a.linkCache.Clear()
}

// ---------------- 四网盘活跃客户端池 ----------------

func (a *AppService) getProvider(kind provider.PanKind, accountKey string) (provider.Provider, string, error) {
	var (
		prof *accountstore.Profile
		err  error
	)
	if strings.TrimSpace(accountKey) != "" {
		prof, err = a.accounts.Get(kind, accountKey)
	} else {
		prof, err = a.accounts.GetPrimary(kind)
	}
	if err != nil {
		if errors.Is(err, accountstore.ErrNotFound) {
			return nil, "", fmt.Errorf("尚未登录%s账号，请前往「账号管理」完成登录", kind.DisplayName())
		}
		return nil, "", err
	}
	if prof.CredentialUnreadable || (!prof.Credential.HasFor(kind) && strings.TrimSpace(prof.Cookie) == "") {
		return nil, prof.Key, fmt.Errorf("当前%s账号凭据无法解密或为空，请重新登录", kind.DisplayName())
	}

	cacheKey := string(kind) + ":" + prof.Key
	a.clientMu.Lock()
	defer a.clientMu.Unlock()
	if existing, ok := a.clients[cacheKey]; ok {
		return existing, prof.Key, nil
	}

	var prov provider.Provider
	switch kind {
	case provider.PanQuark:
		ck := prof.Credential.QuarkCookie
		if ck == "" {
			ck = prof.Cookie
		}
		prov = quark.NewProviderAdapter(a.newQuarkClient(prof.Key, ck, true))
	case provider.PanUC:
		ck := prof.Credential.UCCookie
		if ck == "" {
			ck = prof.Cookie
		}
		prov = a.newUCClient(prof.Key, ck, true)
	case provider.PanAliyun:
		prov = a.newAliyunClient(prof.Key, prof.Credential)
	case provider.PanXunlei:
		prov = a.newXunleiClient(prof.Key, prof.Credential)
	default:
		return nil, "", fmt.Errorf("不支持的网盘类型: %s", kind)
	}

	a.clients[cacheKey] = prov
	return prov, prof.Key, nil
}

func (a *AppService) getQuarkClient(accountKey string) (*quark.Client, string, error) {
	prov, accKey, err := a.getProvider(provider.PanQuark, accountKey)
	if err != nil {
		return nil, accKey, err
	}
	adapter, ok := prov.(*quark.ProviderAdapter)
	if !ok {
		return nil, accKey, errors.New("server: unexpected quark provider type")
	}
	return adapter.Inner(), accKey, nil
}

func (a *AppService) getUCClient(accountKey string) (*uc.Client, string, error) {
	prov, accKey, err := a.getProvider(provider.PanUC, accountKey)
	if err != nil {
		return nil, accKey, err
	}
	cl, ok := prov.(*uc.Client)
	if !ok {
		return nil, accKey, errors.New("server: unexpected uc provider type")
	}
	return cl, accKey, nil
}

func (a *AppService) getAliyunClient(accountKey string) (*aliyun.Client, string, error) {
	prov, accKey, err := a.getProvider(provider.PanAliyun, accountKey)
	if err != nil {
		return nil, accKey, err
	}
	cl, ok := prov.(*aliyun.Client)
	if !ok {
		return nil, accKey, errors.New("server: unexpected aliyun provider type")
	}
	return cl, accKey, nil
}

func (a *AppService) getXunleiClient(accountKey string) (*xunlei.Client, string, error) {
	prov, accKey, err := a.getProvider(provider.PanXunlei, accountKey)
	if err != nil {
		return nil, accKey, err
	}
	cl, ok := prov.(*xunlei.Client)
	if !ok {
		return nil, accKey, errors.New("server: unexpected xunlei provider type")
	}
	return cl, accKey, nil
}

func (a *AppService) newQuarkClient(accountKey, cookieStr string, enableKeepAlive bool) *quark.Client {
	opts := a.baseQuarkOpts
	opts.Kind = provider.PanQuark
	opts.Cookie = cookieStr
	opts.Transport = a.currentTransport()

	if accountKey != "" {
		accKey := accountKey
		opts.OnCookieChanged = func(newCookie string) {
			if err := a.accounts.UpdateCookieByKey(provider.PanQuark, accKey, newCookie); err != nil {
				a.logs.Warn(fmt.Sprintf("静默续期回写夸克账号 %s 失败: %v", accKey, err))
			} else {
				a.logs.Detail(fmt.Sprintf("夸克账号 %s 的 __puus 已自动续期并加密持久化", accKey))
			}
		}
		opts.OnLoginExpired = func() {
			a.emitAuthExpired(provider.PanQuark, accKey, fmt.Sprintf("夸克账号 %s 登录态已失效，请重新扫码登录", accKey))
		}
	}

	cl := quark.NewClient(opts)
	if enableKeepAlive && !a.disableKeepAlive {
		cl.StartKeepAlive(5 * time.Minute)
	}
	return cl
}

func (a *AppService) newUCClient(accountKey, cookieStr string, enableKeepAlive bool) *uc.Client {
	opts := a.baseUCOpts
	opts.Cookie = cookieStr
	opts.Transport = a.currentTransport()

	if accountKey != "" {
		accKey := accountKey
		opts.OnCookieChanged = func(newCookie string) {
			if err := a.accounts.UpdateCookieByKey(provider.PanUC, accKey, newCookie); err != nil {
				a.logs.Warn(fmt.Sprintf("静默续期回写 UC 账号 %s 失败: %v", accKey, err))
			} else {
				a.logs.Detail(fmt.Sprintf("UC 网盘账号 %s 的 __puus 已自动续期并加密持久化", accKey))
			}
		}
		opts.OnLoginExpired = func() {
			a.emitAuthExpired(provider.PanUC, accKey, fmt.Sprintf("UC 网盘账号 %s 登录态已失效，请重新更新 Cookie", accKey))
		}
	}

	cl := uc.NewClient(opts)
	if enableKeepAlive && !a.disableKeepAlive {
		cl.StartKeepAlive(5 * time.Minute)
	}
	return cl
}

func (a *AppService) newAliyunClient(accountKey string, cred provider.Credential) *aliyun.Client {
	opts := a.baseAliyunOpts
	opts.RefreshToken = cred.AliyunRefreshToken
	opts.AccessToken = cred.AliyunAccessToken
	opts.DeviceID = cred.AliyunDeviceID
	opts.DevicePrivateKey = cred.AliyunDevicePrivKey
	opts.UserID = cred.AliyunUserID
	opts.Transport = a.currentTransport()

	if accountKey != "" {
		accKey := accountKey
		opts.OnCredentialChanged = func(next provider.Credential) {
			if _, err := a.accounts.UpdateCredentialByKey(provider.PanAliyun, accKey, func(dst *provider.Credential) {
				if next.AliyunRefreshToken != "" {
					dst.AliyunRefreshToken = next.AliyunRefreshToken
				}
				if next.AliyunAccessToken != "" {
					dst.AliyunAccessToken = next.AliyunAccessToken
				}
				if next.AliyunDeviceID != "" {
					dst.AliyunDeviceID = next.AliyunDeviceID
				}
				if next.AliyunDevicePrivKey != "" {
					dst.AliyunDevicePrivKey = next.AliyunDevicePrivKey
				}
				if next.AliyunUserID != "" {
					dst.AliyunUserID = next.AliyunUserID
				}
			}); err != nil {
				a.logs.Warn(fmt.Sprintf("阿里云盘账号 %s 凭据回写失败: %v", accKey, err))
			} else {
				a.logs.Detail(fmt.Sprintf("阿里云盘账号 %s 令牌与设备密钥已加密持久化", accKey))
			}
		}
	}
	return aliyun.NewClient(opts)
}

func (a *AppService) newXunleiClient(accountKey string, cred provider.Credential) *xunlei.Client {
	opts := a.baseXunleiOpts
	opts.PanToken = cred.XunleiPanToken
	opts.RefreshToken = cred.XunleiRefreshToken
	opts.CaptchaToken = cred.XunleiCaptchaToken
	opts.DeviceID = cred.XunleiDeviceID
	opts.AltDeviceID = cred.XunleiAltDeviceID
	opts.UserID = cred.XunleiUserID
	opts.Transport = a.currentTransport()

	if accountKey != "" {
		accKey := accountKey
		opts.OnCredentialChanged = func(next provider.Credential) {
			if _, err := a.accounts.UpdateCredentialByKey(provider.PanXunlei, accKey, func(dst *provider.Credential) {
				if next.XunleiPanToken != "" {
					dst.XunleiPanToken = next.XunleiPanToken
				}
				if next.XunleiRefreshToken != "" {
					dst.XunleiRefreshToken = next.XunleiRefreshToken
				}
				if next.XunleiCaptchaToken != "" {
					dst.XunleiCaptchaToken = next.XunleiCaptchaToken
				}
				if next.XunleiDeviceID != "" {
					dst.XunleiDeviceID = next.XunleiDeviceID
				}
				if next.XunleiAltDeviceID != "" {
					dst.XunleiAltDeviceID = next.XunleiAltDeviceID
				}
				if next.XunleiUserID != "" {
					dst.XunleiUserID = next.XunleiUserID
				}
			}); err != nil {
				a.logs.Warn(fmt.Sprintf("迅雷云盘账号 %s 凭据回写失败: %v", accKey, err))
			} else {
				a.logs.Detail(fmt.Sprintf("迅雷云盘账号 %s 令牌/验证码已加密持久化", accKey))
			}
		}
	}
	return xunlei.NewClient(opts)
}

func (a *AppService) emitAuthExpired(kind provider.PanKind, accKey, msg string) {
	a.logs.Warn(msg)
	a.broadcastSSE("auth_expired", map[string]any{
		"pan_kind":    kind,
		"account_key": accKey,
		"message":     msg,
	})
	a.notifyDesktop("账号登录态已失效", msg)
}

func (a *AppService) newQRLoginService() *qr.LoginService {
	cfg := a.baseQRConfig
	cfg.Transport = a.currentTransport()
	return qr.NewLoginService(cfg)
}

func (a *AppService) newAliyunQRLoginService() *aliyun.QRLoginService {
	cfg := a.baseAliyunQRCfg
	cfg.Transport = a.currentTransport()
	return aliyun.NewQRLoginService(cfg)
}

func (a *AppService) newXunleiLoginService(deviceID string) *xunlei.LoginService {
	cfg := a.baseXunleiLoginCf
	cfg.Transport = a.currentTransport()
	if strings.TrimSpace(deviceID) != "" {
		cfg.DeviceID = deviceID
	}
	return xunlei.NewLoginService(cfg)
}

// ---------------- engine.TaskResolver 四网盘全量实现 ----------------

// ResolveLink 按任务所属网盘与来源（自有网盘 / 分享免转存 / 分享转存）重新拉取新鲜直链与请求头。
func (a *AppService) ResolveLink(ctx context.Context, task engine.TaskRecord) (engine.ResolvedLink, error) {
	var (
		dl       provider.DownloadLink
		storedID = task.StoredID
		ckStr    string
		err      error
	)

	switch task.PanKind {
	case provider.PanQuark:
		cl, _, gerr := a.getQuarkClient(task.AccountKey)
		if gerr != nil {
			return engine.ResolvedLink{}, gerr
		}
		ckStr = cl.CookieString()
		dl, storedID, err = resolveQuarkLikeLink(ctx, cl, task)

	case provider.PanUC:
		cl, _, gerr := a.getUCClient(task.AccountKey)
		if gerr != nil {
			return engine.ResolvedLink{}, gerr
		}
		ckStr = cl.CookieString()
		dl, storedID, err = resolveQuarkLikeLink(ctx, cl.Inner(), task)

	case provider.PanAliyun:
		cl, _, gerr := a.getAliyunClient(task.AccountKey)
		if gerr != nil {
			return engine.ResolvedLink{}, gerr
		}
		dl, storedID, err = resolveAliyunLink(ctx, cl, task)

	case provider.PanXunlei:
		cl, _, gerr := a.getXunleiClient(task.AccountKey)
		if gerr != nil {
			return engine.ResolvedLink{}, gerr
		}
		dl, storedID, err = resolveXunleiLink(ctx, cl, task)

	default:
		return engine.ResolvedLink{}, fmt.Errorf("不支持的网盘类型: %s", task.PanKind)
	}

	if err != nil {
		return engine.ResolvedLink{}, err
	}

	prof := provider.ProfileFor(task.PanKind)
	extra := make(map[string]string)
	prof.ApplyHeaders(extra)
	return engine.ResolvedLink{
		URL:          dl.DownloadURL,
		Cookie:       ckStr,
		UserAgent:    prof.DownloadUserAgent,
		Referer:      prof.Referer,
		Origin:       prof.Origin,
		ExtraHeaders: extra,
		Size:         dl.Size,
		MD5:          dl.MD5,
		SHA1:         dl.SHA1,
		SHA256:       dl.SHA256,
		StoredID:     storedID,
	}, nil
}

func resolveQuarkLikeLink(ctx context.Context, cl *quark.Client, task engine.TaskRecord) (provider.DownloadLink, string, error) {
	storedID := task.StoredID
	switch task.Source {
	case engine.SourceOwn:
		links, err := cl.GetDownload(ctx, []string{task.File.FID})
		if err != nil || len(links) == 0 || links[0].DownloadURL == "" {
			if err == nil {
				err = errors.New("未返回有效网盘直链")
			}
			return provider.DownloadLink{}, storedID, err
		}
		return links[0], storedID, nil

	case engine.SourceShareFree:
		stoken, err := cl.GetStoken(ctx, task.ShareRef.ShareID, task.ShareRef.Passcode)
		if err != nil || stoken == "" {
			if err == nil {
				err = errors.New("获取分享凭证失败")
			}
			return provider.DownloadLink{}, storedID, err
		}
		links, err := cl.GetShareDownload(ctx, []string{task.File.FID}, []string{task.File.Token}, task.ShareRef.ShareID, stoken)
		if err == nil && len(links) > 0 && links[0].DownloadURL != "" {
			return links[0], storedID, nil
		}
		saved, serr := cl.SaveAndGetLinks(ctx, task.ShareRef, []provider.FileEntry{task.File})
		if serr != nil || len(saved.Links) == 0 || saved.Links[0].DownloadURL == "" {
			if serr != nil {
				return provider.DownloadLink{}, storedID, serr
			}
			return provider.DownloadLink{}, storedID, errors.New("免转存与转存取链均未返回有效直链")
		}
		if saved.Links[0].StoredID != "" {
			storedID = saved.Links[0].StoredID
		}
		return saved.Links[0], storedID, nil

	case engine.SourceShareSaved:
		if storedID != "" {
			if links, err := cl.GetDownload(ctx, []string{storedID}); err == nil && len(links) > 0 && links[0].DownloadURL != "" {
				return links[0], storedID, nil
			}
		}
		saved, err := cl.SaveAndGetLinks(ctx, task.ShareRef, []provider.FileEntry{task.File})
		if err != nil || len(saved.Links) == 0 || saved.Links[0].DownloadURL == "" {
			if err == nil {
				err = errors.New("转存后未返回有效直链")
			}
			return provider.DownloadLink{}, storedID, err
		}
		if saved.Links[0].StoredID != "" {
			storedID = saved.Links[0].StoredID
		}
		return saved.Links[0], storedID, nil

	default:
		return provider.DownloadLink{}, storedID, fmt.Errorf("未知任务来源: %s", task.Source)
	}
}

func resolveAliyunLink(ctx context.Context, cl *aliyun.Client, task engine.TaskRecord) (provider.DownloadLink, string, error) {
	storedID := task.StoredID
	switch task.Source {
	case engine.SourceOwn:
		var (
			links []provider.DownloadLink
			err   error
		)
		if strings.TrimSpace(task.File.Token) != "" {
			links, err = cl.GetOwnDownloadLinksInDrive(ctx, task.File.Token, []provider.FileEntry{task.File})
		} else {
			links, err = cl.GetOwnDownloadLinks(ctx, []provider.FileEntry{task.File})
		}
		if err != nil || len(links) == 0 || links[0].DownloadURL == "" {
			if err == nil {
				err = errors.New("阿里云盘未返回有效直链")
			}
			return provider.DownloadLink{}, storedID, err
		}
		return links[0], storedID, nil

	case engine.SourceShareFree:
		links, err := cl.GetShareDownloadLinks(ctx, task.ShareRef, []provider.FileEntry{task.File})
		if err != nil || len(links) == 0 || links[0].DownloadURL == "" {
			if err == nil {
				err = errors.New("阿里云盘分享未返回有效直链")
			}
			return provider.DownloadLink{}, storedID, err
		}
		if links[0].StoredID != "" {
			storedID = links[0].StoredID
		}
		return links[0], storedID, nil

	case engine.SourceShareSaved:
		// 阿里云盘 StoredID 为临时子目录 ID，若原文件还在其中直接重取直链，否则重新转存
		if storedID != "" {
			if items, err := cl.ListOwnDir(ctx, storedID); err == nil {
				for _, it := range items {
					if !it.IsDir {
						if links, lerr := cl.GetOwnDownloadLinks(ctx, []provider.FileEntry{it}); lerr == nil && len(links) > 0 && links[0].DownloadURL != "" {
							return links[0], storedID, nil
						}
					}
				}
			}
		}
		links, err := cl.SaveAndGetLinks(ctx, task.ShareRef, []provider.FileEntry{task.File})
		if err != nil || len(links) == 0 || links[0].DownloadURL == "" {
			if err == nil {
				err = errors.New("阿里云盘转存后未返回有效直链")
			}
			return provider.DownloadLink{}, storedID, err
		}
		if links[0].StoredID != "" {
			storedID = links[0].StoredID
		}
		return links[0], storedID, nil

	default:
		return provider.DownloadLink{}, storedID, fmt.Errorf("未知任务来源: %s", task.Source)
	}
}

func resolveXunleiLink(ctx context.Context, cl *xunlei.Client, task engine.TaskRecord) (provider.DownloadLink, string, error) {
	storedID := task.StoredID
	switch task.Source {
	case engine.SourceOwn:
		links, err := cl.GetOwnDownloadLinks(ctx, []provider.FileEntry{task.File})
		if err != nil || len(links) == 0 || links[0].DownloadURL == "" {
			if err == nil {
				err = errors.New("迅雷云盘未返回有效直链")
			}
			return provider.DownloadLink{}, storedID, err
		}
		return links[0], storedID, nil

	case engine.SourceShareFree, engine.SourceShareSaved:
		if storedID != "" {
			entry := task.File
			entry.FID = storedID
			if links, err := cl.GetOwnDownloadLinks(ctx, []provider.FileEntry{entry}); err == nil && len(links) > 0 && links[0].DownloadURL != "" {
				return links[0], storedID, nil
			}
		}
		links, err := cl.SaveAndGetLinks(ctx, task.ShareRef, []provider.FileEntry{task.File})
		if err != nil || len(links) == 0 || links[0].DownloadURL == "" {
			if err == nil {
				err = errors.New("迅雷云盘转存后未返回有效直链")
			}
			return provider.DownloadLink{}, storedID, err
		}
		if links[0].StoredID != "" {
			storedID = links[0].StoredID
		}
		return links[0], storedID, nil

	default:
		return provider.DownloadLink{}, storedID, fmt.Errorf("未知任务来源: %s", task.Source)
	}
}

// CleanupStored 在下载完成或取消终态后自动清理四家网盘的 /GeZi 临时转存副本。
func (a *AppService) CleanupStored(ctx context.Context, kind provider.PanKind, accountKey string, storedIDs []string) error {
	if len(storedIDs) == 0 || !kind.Valid() {
		return nil
	}
	prov, _, err := a.getProvider(kind, accountKey)
	if err != nil {
		return err
	}
	if err := prov.CleanupStored(ctx, storedIDs); err != nil {
		return err
	}
	a.logs.Info(fmt.Sprintf("已自动清理%s临时转存副本 (%d 项)", kind.DisplayName(), len(storedIDs)))
	return nil
}

// ---------------- SSE 事件桥接与 SleepGuard 联动 ----------------

func (a *AppService) subscribeSSE() (<-chan sseEvent, func()) {
	ch := make(chan sseEvent, 64)
	a.sseMu.Lock()
	a.sseNextID++
	id := a.sseNextID
	a.sseSubs[id] = ch
	a.sseMu.Unlock()

	return ch, func() {
		a.sseMu.Lock()
		if existing, ok := a.sseSubs[id]; ok {
			delete(a.sseSubs, id)
			close(existing)
		}
		a.sseMu.Unlock()
	}
}

func (a *AppService) broadcastSSE(eventName string, data any) {
	ev := sseEvent{Event: eventName, Data: data}
	a.sseMu.RLock()
	defer a.sseMu.RUnlock()
	for _, ch := range a.sseSubs {
		select {
		case ch <- ev:
		default:
		}
	}
}

func (a *AppService) bridgeTaskEvents(ch <-chan engine.TaskEvent) {
	defer a.bgWG.Done()
	lastProgressAt := make(map[string]time.Time)
	hadActive := false
	anyCompleted := false

	for ev := range ch {
		if ev.Type != "progress" {
			activeDownloading := 0
			activeQueuedOrRunning := 0
			for _, t := range a.scheduler.List() {
				if t.State == engine.StateDownloading {
					activeDownloading++
					activeQueuedOrRunning++
				} else if t.State == engine.StateQueued {
					activeQueuedOrRunning++
				}
			}
			a.sleepGuard.SetActiveCount(activeDownloading)
			delete(lastProgressAt, ev.Task.ID)
			a.broadcastSSE("task", ev)

			if ev.Task.State == engine.StateCompleted {
				anyCompleted = true
			}
			if activeQueuedOrRunning > 0 {
				hadActive = true
			} else if anyCompleted && (hadActive || ev.Task.State == engine.StateCompleted) {
				hadActive = false
				anyCompleted = false
				a.notifyDesktop("鸽子下载", "下载已完成")
			}
			continue
		}

		now := time.Now()
		if prev, ok := lastProgressAt[ev.Task.ID]; ok && now.Sub(prev) < 250*time.Millisecond {
			continue
		}
		lastProgressAt[ev.Task.ID] = now
		a.broadcastSSE("task", ev)
	}
}

// ---------------- QR 与迅雷短信会话管理（带容量上限与并发重入防护） ----------------

func (a *AppService) saveQRSession(sess *qrSession) {
	a.qrMu.Lock()
	defer a.qrMu.Unlock()
	now := time.Now()
	for id, s := range a.qrSessions {
		if now.Sub(s.CreatedAt) > qrSessionTTL {
			delete(a.qrSessions, id)
		}
	}
	for len(a.qrSessions) >= maxAuthSessions {
		var (
			oldestID string
			oldestAt time.Time
		)
		for id, s := range a.qrSessions {
			if oldestID == "" || s.CreatedAt.Before(oldestAt) {
				oldestID = id
				oldestAt = s.CreatedAt
			}
		}
		if oldestID == "" {
			break
		}
		delete(a.qrSessions, oldestID)
	}
	a.qrSessions[sess.ID] = sess
}

// getQRSessionSnapshot 持锁读取扫码会话的不可变快照（避免跨 goroutine 竞态读写会话状态）。
func (a *AppService) getQRSessionSnapshot(id string) (qrSession, bool) {
	a.qrMu.Lock()
	defer a.qrMu.Unlock()
	s, ok := a.qrSessions[id]
	if !ok {
		return qrSession{}, false
	}
	if time.Since(s.CreatedAt) > qrSessionTTL {
		delete(a.qrSessions, id)
		return qrSession{}, false
	}
	cp := *s
	if s.Result != nil {
		resCopy := *s.Result
		cp.Result = &resCopy
	}
	return cp, true
}

// tryBeginQRExchange 原子抢占扫码兑换权，保证同一 session_id 即使并发轮询也仅执行一次换票与落盘。
func (a *AppService) tryBeginQRExchange(id string) (claimed bool, inProgress bool, done *qrExchangeResult) {
	a.qrMu.Lock()
	defer a.qrMu.Unlock()
	s, ok := a.qrSessions[id]
	if !ok {
		return false, false, nil
	}
	if s.Exchanged && s.Result != nil {
		cp := *s.Result
		return false, false, &cp
	}
	if s.Exchanging {
		return false, true, nil
	}
	s.Exchanging = true
	return true, false, nil
}

// finishQRExchange 标记会话已完成兑换并缓存结果供同会话后续抖动轮询幂等返回。
func (a *AppService) finishQRExchange(id string, res qrExchangeResult) {
	a.qrMu.Lock()
	defer a.qrMu.Unlock()
	if s, ok := a.qrSessions[id]; ok {
		cp := res
		s.Exchanging = false
		s.Exchanged = true
		s.Result = &cp
	}
}

// abortQRExchange 在兑换遇上游临时错误时释放占位，允许后续轮询重试。
func (a *AppService) abortQRExchange(id string) {
	a.qrMu.Lock()
	defer a.qrMu.Unlock()
	if s, ok := a.qrSessions[id]; ok && !s.Exchanged {
		s.Exchanging = false
	}
}

func (a *AppService) saveSMSSession(sess *xunleiSMSSession) {
	a.smsMu.Lock()
	defer a.smsMu.Unlock()
	now := time.Now()
	for id, s := range a.smsSessions {
		if now.Sub(s.CreatedAt) > smsSessionTTL {
			delete(a.smsSessions, id)
		}
	}
	for len(a.smsSessions) >= maxAuthSessions {
		var (
			oldestID string
			oldestAt time.Time
		)
		for id, s := range a.smsSessions {
			if oldestID == "" || s.CreatedAt.Before(oldestAt) {
				oldestID = id
				oldestAt = s.CreatedAt
			}
		}
		if oldestID == "" {
			break
		}
		delete(a.smsSessions, oldestID)
	}
	a.smsSessions[sess.ID] = sess
}

// tryBeginSMSVerify 原子抢占短信验证码校验权，防止同一 session_id 并发重入。
// 返回 status 为 "ok" / "not_found" / "busy"。
func (a *AppService) tryBeginSMSVerify(id string) (*xunlei.SMSSession, string) {
	a.smsMu.Lock()
	defer a.smsMu.Unlock()
	s, ok := a.smsSessions[id]
	if !ok {
		return nil, "not_found"
	}
	if time.Since(s.CreatedAt) > smsSessionTTL {
		delete(a.smsSessions, id)
		return nil, "not_found"
	}
	if s.Verifying {
		return nil, "busy"
	}
	s.Verifying = true
	cp := *s.Session
	return &cp, "ok"
}

// endSMSVerify 结束一次短信校验：成功时彻底销毁会话，失败时释放占位允许重输验证码。
func (a *AppService) endSMSVerify(id string, remove bool) {
	a.smsMu.Lock()
	defer a.smsMu.Unlock()
	if remove {
		delete(a.smsSessions, id)
		return
	}
	if s, ok := a.smsSessions[id]; ok {
		s.Verifying = false
	}
}

func randomSessionID(prefix string) string {
	var b [12]byte
	_, _ = rand.Read(b[:])
	return prefix + "_" + hex.EncodeToString(b[:])
}
