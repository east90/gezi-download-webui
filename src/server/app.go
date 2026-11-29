// GeZi-Web —— 多网盘高并发下载器
// Copyright (C) 2026  GeZi contributors
// SPDX-License-Identifier: AGPL-3.0-or-later

// Package server 实现 GeZi-Web 的服务编排层（AppService）、跨源 CSRF 防护、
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
	"gezi/provider/qr"
	"gezi/provider/quark"
)

const (
	// TransferFreeMaxBytes 夸克免转存单文件建议上限（10 MB）；超过则自动走转存 /GeZi 下载。
	TransferFreeMaxBytes int64 = 10 * 1024 * 1024
	qrSessionTTL               = 5 * time.Minute
)

// AppConfig 配置 AppService 的运行目录、版本及可选测试注入项。
type AppConfig struct {
	Version           string
	DataDir           string
	Transport         *tlstransport.Transport
	QuarkOpts         quark.ClientOptions
	QRConfig          qr.LoginConfig
	DisableSleepGuard bool
	DisableKeepAlive  bool
	DisableMoov       bool
	MinStealBytes     int64
}

type qrSession struct {
	ID        string
	Token     string
	QRURL     string
	QRSVG     string
	CreatedAt time.Time
	Exchanged bool
}

// sseEvent 为广播给所有 SSE 连接的结构化事件。
type sseEvent struct {
	Event string
	Data  any
}

// AppService 聚合配置、账号库、直链缓存、日志、夸克客户端池、下载调度器与本机防休眠守卫。
type AppService struct {
	version          string
	dataDir          string
	baseQuarkOpts    quark.ClientOptions
	baseQRConfig     qr.LoginConfig
	disableKeepAlive bool

	protector  *secret.Protector
	logs       *logstore.Store
	settings   *appstore.SettingsStore
	accounts   *accountstore.Store
	history    *appstore.HistoryStore
	favorites  *appstore.FavoriteStore
	linkCache  *link.Cache
	registry   *provider.Registry
	sleepGuard *platform.SleepGuard

	trMu         sync.RWMutex
	transport    *tlstransport.Transport
	customTr     bool
	downloader   *engine.Downloader
	scheduler    *engine.Scheduler

	clientMu sync.Mutex
	clients  map[string]*quark.Client // key = "<panKind>:<accountKey>"

	qrMu       sync.Mutex
	qrSessions map[string]*qrSession

	// SSE 广播中心（汇总任务事件、日志行与登录失效告警）
	sseMu     sync.RWMutex
	sseSubs   map[uint64]chan sseEvent
	sseNextID uint64

	stopOnce   sync.Once
	stopCh     chan struct{}
	unsubTasks func()
	unsubLogs  func()
	bgWG       sync.WaitGroup
}

// NewAppService 初始化全部核心模块并启动后台调度与事件桥接。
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

	dl := engine.NewDownloader(tr)

	app := &AppService{
		version:          cfg.Version,
		dataDir:          absDir,
		baseQuarkOpts:    cfg.QuarkOpts,
		baseQRConfig:     cfg.QRConfig,
		disableKeepAlive: cfg.DisableKeepAlive,
		protector:        prot,
		logs:             logs,
		settings:         settings,
		accounts:         accounts,
		history:          history,
		favorites:        favorites,
		linkCache:        link.NewCache(0),
		registry:         reg,
		sleepGuard:       platform.NewSleepGuard(cfg.DisableSleepGuard),
		transport:        tr,
		customTr:         customTr,
		downloader:       dl,
		clients:          make(map[string]*quark.Client),
		qrSessions:       make(map[string]*qrSession),
		sseSubs:          make(map[uint64]chan sseEvent),
		stopCh:           make(chan struct{}),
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

	// 启动任务事件 -> SleepGuard + SSE 节流广播桥接
	taskEvCh, unsubTasks := sched.Subscribe()
	app.unsubTasks = unsubTasks
	app.bgWG.Add(1)
	go app.bridgeTaskEvents(taskEvCh)

	// 启动脱敏日志 -> SSE 广播桥接
	app.unsubLogs = logs.Subscribe(func(entry logstore.Entry) {
		app.broadcastSSE("log", entry)
	})

	logs.Info(fmt.Sprintf("GeZi-Web %s 服务已初始化 (data-dir=%s, tls=%s)",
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

// Shutdown 优雅停机：保存下载断点与 tasks.json、停止保活协程、释放防休眠守卫与文件句柄。
func (a *AppService) Shutdown(ctx context.Context) {
	a.stopOnce.Do(func() {
		close(a.stopCh)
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

// reloadTransportIfProxyChanged 在用户切换系统代理设置时热更新新建连接所使用的传输层。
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
	// 重置活跃客户端以应用新传输层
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

// getQuarkClient 获取或复用指定夸克账号的活跃 *quark.Client，自动绑定 OnCookieChanged 加密回写与保活。
func (a *AppService) getQuarkClient(accountKey string) (*quark.Client, string, error) {
	var (
		prof *accountstore.Profile
		err  error
	)
	if strings.TrimSpace(accountKey) != "" {
		prof, err = a.accounts.Get(provider.PanQuark, accountKey)
	} else {
		prof, err = a.accounts.GetPrimary(provider.PanQuark)
	}
	if err != nil {
		if errors.Is(err, accountstore.ErrNotFound) {
			return nil, "", errors.New("尚未登录夸克账号，请先扫码登录或导入 Cookie")
		}
		return nil, "", err
	}
	if prof.CredentialUnreadable || strings.TrimSpace(prof.Cookie) == "" {
		return nil, prof.Key, errors.New("当前夸克账号凭据无法解密或为空，请重新扫码登录")
	}

	cacheKey := string(provider.PanQuark) + ":" + prof.Key
	a.clientMu.Lock()
	defer a.clientMu.Unlock()
	if existing, ok := a.clients[cacheKey]; ok {
		return existing, prof.Key, nil
	}

	cl := a.newQuarkClient(prof.Key, prof.Cookie, true)
	a.clients[cacheKey] = cl
	return cl, prof.Key, nil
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
				a.logs.Warn(fmt.Sprintf("静默续期回写账号 %s 失败: %v", accKey, err))
			} else {
				a.logs.Detail(fmt.Sprintf("夸克账号 %s 的 __puus 已自动续期并加密持久化", accKey))
			}
		}
		opts.OnLoginExpired = func() {
			msg := fmt.Sprintf("夸克账号 %s 登录态已失效，请重新扫码登录", accKey)
			a.logs.Warn(msg)
			a.broadcastSSE("auth_expired", map[string]any{
				"pan_kind":    provider.PanQuark,
				"account_key": accKey,
				"message":     msg,
			})
		}
	}

	cl := quark.NewClient(opts)
	if enableKeepAlive && !a.disableKeepAlive {
		cl.StartKeepAlive(5 * time.Minute)
	}
	return cl
}

func (a *AppService) newQRLoginService() *qr.LoginService {
	cfg := a.baseQRConfig
	cfg.Transport = a.currentTransport()
	return qr.NewLoginService(cfg)
}

// ---------------- engine.TaskResolver 实现 ----------------

// ResolveLink 按任务来源（自有网盘 / 分享免转存 / 分享转存）重新拉取新鲜直链与对应请求头。
func (a *AppService) ResolveLink(ctx context.Context, task engine.TaskRecord) (engine.ResolvedLink, error) {
	if task.PanKind != provider.PanQuark {
		return engine.ResolvedLink{}, fmt.Errorf("当前版本尚未开放 %s 协议取链", task.PanKind.DisplayName())
	}
	cl, _, err := a.getQuarkClient(task.AccountKey)
	if err != nil {
		return engine.ResolvedLink{}, err
	}

	var (
		dl       provider.DownloadLink
		storedID = task.StoredID
	)

	switch task.Source {
	case engine.SourceOwn:
		links, err := cl.GetDownload(ctx, []string{task.File.FID})
		if err != nil || len(links) == 0 || links[0].DownloadURL == "" {
			if err == nil {
				err = errors.New("未返回有效网盘直链")
			}
			return engine.ResolvedLink{}, err
		}
		dl = links[0]

	case engine.SourceShareFree:
		stoken, err := cl.GetStoken(ctx, task.ShareRef.ShareID, task.ShareRef.Passcode)
		if err != nil || stoken == "" {
			if err == nil {
				err = errors.New("获取分享凭证失败")
			}
			return engine.ResolvedLink{}, err
		}
		links, err := cl.GetShareDownload(ctx, []string{task.File.FID}, []string{task.File.Token}, task.ShareRef.ShareID, stoken)
		if err != nil || len(links) == 0 || links[0].DownloadURL == "" {
			// 免转存不可用时回退转存到 /GeZi 取链
			saved, serr := cl.SaveAndGetLinks(ctx, task.ShareRef, []provider.FileEntry{task.File})
			if serr != nil || len(saved.Links) == 0 || saved.Links[0].DownloadURL == "" {
				if serr != nil {
					return engine.ResolvedLink{}, serr
				}
				return engine.ResolvedLink{}, errors.New("免转存与转存取链均未返回有效直链")
			}
			dl = saved.Links[0]
			if dl.StoredID != "" {
				storedID = dl.StoredID
			}
		} else {
			dl = links[0]
		}

	case engine.SourceShareSaved:
		if storedID != "" {
			if links, err := cl.GetDownload(ctx, []string{storedID}); err == nil && len(links) > 0 && links[0].DownloadURL != "" {
				dl = links[0]
			}
		}
		if dl.DownloadURL == "" {
			saved, err := cl.SaveAndGetLinks(ctx, task.ShareRef, []provider.FileEntry{task.File})
			if err != nil || len(saved.Links) == 0 || saved.Links[0].DownloadURL == "" {
				if err == nil {
					err = errors.New("转存后未返回有效直链")
				}
				return engine.ResolvedLink{}, err
			}
			dl = saved.Links[0]
			if dl.StoredID != "" {
				storedID = dl.StoredID
			}
		}

	default:
		return engine.ResolvedLink{}, fmt.Errorf("未知任务来源: %s", task.Source)
	}

	prof := provider.ProfileFor(task.PanKind)
	extra := make(map[string]string)
	prof.ApplyHeaders(extra)
	return engine.ResolvedLink{
		URL:          dl.DownloadURL,
		Cookie:       cl.CookieString(),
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

// CleanupStored 在下载完成或取消终态后自动删除网盘 /GeZi 临时转存副本并清理回收站。
func (a *AppService) CleanupStored(ctx context.Context, kind provider.PanKind, accountKey string, storedIDs []string) error {
	if kind != provider.PanQuark || len(storedIDs) == 0 {
		return nil
	}
	cl, _, err := a.getQuarkClient(accountKey)
	if err != nil {
		return err
	}
	if err := cl.Delete(ctx, storedIDs); err != nil {
		return err
	}
	if err := cl.PurgeRecycle(ctx, storedIDs); err != nil {
		a.logs.Warn(fmt.Sprintf("已删除转存副本 %v，但清理回收站失败: %v", storedIDs, err))
		return nil
	}
	a.logs.Info(fmt.Sprintf("已自动清理网盘临时转存副本并释放回收站空间 (%d 项)", len(storedIDs)))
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
			// 慢客户端丢弃旧事件，绝不反压引擎
		}
	}
}

func (a *AppService) bridgeTaskEvents(ch <-chan engine.TaskEvent) {
	defer a.bgWG.Done()
	lastProgressAt := make(map[string]time.Time)

	for ev := range ch {
		// 状态变化时立即同步 macOS 防休眠守卫
		if ev.Type != "progress" {
			active := 0
			for _, t := range a.scheduler.List() {
				if t.State == engine.StateDownloading {
					active++
				}
			}
			a.sleepGuard.SetActiveCount(active)
			delete(lastProgressAt, ev.Task.ID)
			a.broadcastSSE("task", ev)
			continue
		}

		// 进度事件按每任务 250ms 节流，避免压垮浏览器主线程
		now := time.Now()
		if prev, ok := lastProgressAt[ev.Task.ID]; ok && now.Sub(prev) < 250*time.Millisecond {
			continue
		}
		lastProgressAt[ev.Task.ID] = now
		a.broadcastSSE("task", ev)
	}
}

// ---------------- QR 登录会话管理 ----------------

func (a *AppService) saveQRSession(sess *qrSession) {
	a.qrMu.Lock()
	defer a.qrMu.Unlock()
	now := time.Now()
	for id, s := range a.qrSessions {
		if now.Sub(s.CreatedAt) > qrSessionTTL {
			delete(a.qrSessions, id)
		}
	}
	a.qrSessions[sess.ID] = sess
}

func (a *AppService) getQRSession(id string) (*qrSession, bool) {
	a.qrMu.Lock()
	defer a.qrMu.Unlock()
	s, ok := a.qrSessions[id]
	if !ok {
		return nil, false
	}
	if time.Since(s.CreatedAt) > qrSessionTTL {
		delete(a.qrSessions, id)
		return nil, false
	}
	return s, true
}

func randomSessionID() string {
	var b [12]byte
	_, _ = rand.Read(b[:])
	return "qr_" + hex.EncodeToString(b[:])
}
