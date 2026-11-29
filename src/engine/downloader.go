// GeZi-Web —— 多网盘高并发下载器
// Copyright (C) 2026  GeZi contributors
// SPDX-License-Identifier: AGPL-3.0-or-later

package engine

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"sync"
	"sync/atomic"
	"time"

	"gezi/core/budget"
	"gezi/core/link"
	"gezi/core/tlstransport"
	"gezi/provider"
)

const (
	defaultDownloadThreads   = 16
	defaultReadBufferSize    = 64 * 1024
	defaultChunkTimeout      = 15 * time.Second
	defaultSlowLimitDuration = 10 * time.Second
	defaultSlowCheckInterval = 2 * time.Second
	defaultMaxChunkRetries   = 5
	defaultMaxLinkRefreshes  = 5
	maxLinkRefreshesCap      = 400
	maxQuickFailStreak       = 3
	quickFailWindow          = 30 * time.Second
	assumedBytesPerSecond    = 2.0 * 1024 * 1024
)

// DownloadProgress 表示向调度器与 WebUI 上报的实时下载进度与连接车道快照。
type DownloadProgress struct {
	Done         int64   `json:"done"`
	Total        int64   `json:"total"`
	Speed        float64 `json:"speed"`
	DisplaySpeed float64 `json:"display_speed"`
	ActiveConns  int     `json:"active_conns"`
	Workers      int     `json:"workers"`
	Phase        string  `json:"phase"` // probing / downloading / verifying / paused
	Lanes        []uint8 `json:"lanes,omitempty"`
}

// DownloadResult 描述一次单文件下载执行的终态结果。
type DownloadResult struct {
	OK             bool
	Paused         bool
	Cancelled      bool
	Bytes          int64
	Total          int64
	AverageSpeed   float64
	Refreshes      int
	Steals         int
	MoovPrefetched bool
	Downgraded     bool
	Verify         VerifyOutcome
	Message        string
	Err            error
}

// DownloadJob 描述一个待执行的单文件下载作业。
type DownloadJob struct {
	ID           string
	Name         string
	URL          string
	Dest         string
	PanKind      provider.PanKind
	SourceKey    string
	ExpectedSize int64

	UserAgent    string
	Referer      string
	Origin       string
	Cookie       string
	ExtraHeaders map[string]string

	Threads      int
	StrictVerify bool
	ResumeDir    string // 默认 <dataDir>/resume，留空则落盘到 <Dest>.geziresume

	MD5    string
	SHA1   string
	SHA256 string

	// 可选策略调优（零值全部使用生产默认值，便于单测注入快速参数）
	SlowFloorBps      int64
	MinStealBytes     int64
	ChunkTimeout      time.Duration
	SlowLimitDuration time.Duration
	SlowCheckInterval time.Duration
	QuickFailWindow   time.Duration
	DisableMoov       bool

	// LinkRefresher 在遇到 401/403/410/412 或错误页长度不符时重新获取新鲜直链（300s 过期自愈）。
	LinkRefresher func(ctx context.Context) (string, error)
	// OnProgress 节流进度与连接车道回调。
	OnProgress func(DownloadProgress)
	// OnLog 结构化/文本诊断日志回调。
	OnLog func(string)
}

// DownloadController 提供对运行中下载任务的线程安全暂停、取消与边下边播优先级控制。
type DownloadController struct {
	mu        sync.Mutex
	paused    bool
	cancelled bool
	cancelFn  context.CancelFunc
	stopCh    chan struct{}
	stopOnce  sync.Once
	planner   *ChunkPlanner
	prioOff   int64
	prioLen   int64
}

// NewDownloadController 创建下载控制器。
func NewDownloadController() *DownloadController {
	return &DownloadController{
		stopCh:  make(chan struct{}),
		prioOff: -1,
	}
}

// Done 在收到 Pause 或 Cancel 信号时立即关闭（可用于即时打断重试等待）。
func (c *DownloadController) Done() <-chan struct{} {
	return c.stopCh
}

// Pause 请求暂停：立即中止在飞拉流、刷盘并保存 .geziresume，绝不删除已下载数据。
func (c *DownloadController) Pause() {
	c.mu.Lock()
	if c.cancelled {
		c.mu.Unlock()
		return
	}
	c.paused = true
	fn := c.cancelFn
	c.mu.Unlock()
	c.stopOnce.Do(func() { close(c.stopCh) })
	if fn != nil {
		fn()
	}
}

// Cancel 请求取消：立即中止在飞拉流并触发“取消即清理”，彻底删除目标文件与 .geziresume。
func (c *DownloadController) Cancel() {
	c.mu.Lock()
	c.cancelled = true
	c.paused = false
	fn := c.cancelFn
	c.mu.Unlock()
	c.stopOnce.Do(func() { close(c.stopCh) })
	if fn != nil {
		fn()
	}
}

// IsPaused 返回是否处于暂停请求状态。
func (c *DownloadController) IsPaused() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.paused
}

// IsCancelled 返回是否处于取消请求状态。
func (c *DownloadController) IsCancelled() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.cancelled
}

// SetPriorityWindow 设置边下边播优先级窗口（若规划器尚未创建则先缓存，就绪后自动生效）。
func (c *DownloadController) SetPriorityWindow(offset, length int64) {
	c.mu.Lock()
	c.prioOff = offset
	c.prioLen = length
	p := c.planner
	c.mu.Unlock()
	if p != nil {
		p.SetPriorityWindow(offset, length)
	}
}

func (c *DownloadController) bindCancel(fn context.CancelFunc) {
	c.mu.Lock()
	c.cancelFn = fn
	shouldStop := c.paused || c.cancelled
	c.mu.Unlock()
	if shouldStop && fn != nil {
		fn()
	}
}

func (c *DownloadController) bindPlanner(p *ChunkPlanner) {
	c.mu.Lock()
	c.planner = p
	off, length := c.prioOff, c.prioLen
	c.mu.Unlock()
	if p != nil && off >= 0 && length > 0 {
		p.SetPriorityWindow(off, length)
	}
}

// Downloader 为融合分片下载器（共享传输层连接池与全局慢重连节流器）。
type Downloader struct {
	trMu         sync.RWMutex
	transport    *tlstransport.Transport
	reconnectGov *SpeedReconnectGovernor
}

// NewDownloader 创建下载器实例。tr 为 nil 时自动创建默认 PQ-TLS 传输层。
func NewDownloader(tr *tlstransport.Transport) *Downloader {
	if tr == nil {
		tr = tlstransport.New(tlstransport.Config{})
	}
	return &Downloader{
		transport:    tr,
		reconnectGov: NewSpeedReconnectGovernor(ReconnectWindow, MaxReconnectsPerWindow),
	}
}

// SetTransport 热替换后续下载使用的底层传输层（如切换系统代理设置后立即生效）。
func (d *Downloader) SetTransport(tr *tlstransport.Transport) {
	if tr == nil {
		return
	}
	d.trMu.Lock()
	d.transport = tr
	d.trMu.Unlock()
}

func (d *Downloader) getTransport() *tlstransport.Transport {
	d.trMu.RLock()
	defer d.trMu.RUnlock()
	return d.transport
}

// Download 执行单个文件的完整下载生命周期：探测 -> 预分配 -> 续传加载/MP4 moov 预取 ->
// 多连接并发 + 动态窃取 + 300s 过期自愈 + 降级保护 -> 长度/哈希校验 -> 清理快照。
func (d *Downloader) Download(ctx context.Context, job DownloadJob, ctrl *DownloadController) DownloadResult {
	if job.URL == "" {
		return DownloadResult{OK: false, Message: "下载地址为空", Err: errors.New("empty download URL")}
	}
	if job.Dest == "" {
		return DownloadResult{OK: false, Message: "目标路径为空", Err: errors.New("empty dest path")}
	}
	if ctrl == nil {
		ctrl = NewDownloadController()
	}

	effThreads := job.Threads
	if effThreads <= 0 {
		effThreads = defaultDownloadThreads
	}
	if effThreads > budget.MaxRealConcurrency {
		effThreads = budget.MaxRealConcurrency
	}

	chunkTimeout := job.ChunkTimeout
	if chunkTimeout <= 0 {
		chunkTimeout = defaultChunkTimeout
	}
	slowLimit := job.SlowLimitDuration
	if slowLimit <= 0 {
		slowLimit = defaultSlowLimitDuration
	}
	slowCheckInt := job.SlowCheckInterval
	if slowCheckInt <= 0 {
		slowCheckInt = defaultSlowCheckInterval
	}
	qfWindow := job.QuickFailWindow
	if qfWindow <= 0 {
		qfWindow = quickFailWindow
	}

	resumeStore := NewFileResumeStore(job.ResumeDir)
	rangeGate := NewRangeDowngradeGate(DefaultRangeDowngradeTolerance, DefaultRangeDowngradeWindow)

	runCtx, runCancel := context.WithCancel(ctx)
	defer runCancel()
	ctrl.bindCancel(runCancel)

	logf := func(format string, args ...any) {
		if job.OnLog != nil {
			job.OnLog(fmt.Sprintf(format, args...))
		}
	}
	emitProgress := func(p DownloadProgress) {
		if job.OnProgress != nil {
			job.OnProgress(p)
		}
	}

	startedAt := time.Now()
	currentURL := job.URL
	expectedTotal := job.ExpectedSize
	maxRefreshes := defaultMaxLinkRefreshes
	maxRefreshesSized := false
	refreshes := 0
	quickFailStreak := 0
	totalSteals := 0
	moovPrefetched := false
	downgraded := false
	forceSingleStream := false
	var lastKnownDone int64

	for {
		if ctrl.IsPaused() {
			return DownloadResult{
				OK:      false,
				Paused:  true,
				Bytes:   lastKnownDone,
				Total:   expectedTotal,
				Message: "已暂停",
			}
		}
		if ctrl.IsCancelled() || ctx.Err() != nil {
			CleanupArtifacts(job.Dest, job.ResumeDir)
			return DownloadResult{OK: false, Cancelled: true, Message: "已取消"}
		}

		attemptStart := time.Now()
		emitProgress(DownloadProgress{
			Done:    lastKnownDone,
			Total:   expectedTotal,
			Workers: effThreads,
			Phase:   "probing",
		})

		// 1) 探测总长、Range 支持度与强 ETag / Last-Modified
		probe, perr := d.probeURL(runCtx, job, currentURL, chunkTimeout)
		if perr != nil {
			if ctrl.IsPaused() {
				return DownloadResult{OK: false, Paused: true, Bytes: lastKnownDone, Total: expectedTotal, Message: "已暂停"}
			}
			if ctrl.IsCancelled() || ctx.Err() != nil {
				CleanupArtifacts(job.Dest, job.ResumeDir)
				return DownloadResult{OK: false, Cancelled: true, Message: "已取消"}
			}
			if shouldHeal, fresh := d.tryHealLink(ctx, runCtx, job, perr, attemptStart, qfWindow, expectedTotal, lastKnownDone, startedAt, &maxRefreshes, &maxRefreshesSized, &refreshes, &quickFailStreak, logf); shouldHeal {
				currentURL = fresh
				continue
			}
			return DownloadResult{
				OK:        false,
				Bytes:     lastKnownDone,
				Total:     expectedTotal,
				Refreshes: refreshes,
				Message:   describeDownloadError(perr),
				Err:       perr,
			}
		}

		totalBytes := probe.TotalBytes
		if totalBytes <= 0 && expectedTotal > 0 {
			totalBytes = expectedTotal
		}
		// 续链后大小一致性硬校验：防止换链后服务端指向了截然不同的文件
		if expectedTotal > 0 && totalBytes > 0 && totalBytes != expectedTotal {
			mismatchErr := &linkError{
				Kind:    linkErrLengthMismatch,
				Message: fmt.Sprintf("直链刷新后文件大小变化（期望 %d 字节，返回 %d 字节）", expectedTotal, totalBytes),
			}
			if shouldHeal, fresh := d.tryHealLink(ctx, runCtx, job, mismatchErr, attemptStart, qfWindow, expectedTotal, lastKnownDone, startedAt, &maxRefreshes, &maxRefreshesSized, &refreshes, &quickFailStreak, logf); shouldHeal {
				currentURL = fresh
				continue
			}
			return DownloadResult{OK: false, Total: expectedTotal, Refreshes: refreshes, Message: mismatchErr.Message, Err: mismatchErr}
		}
		if totalBytes > 0 {
			expectedTotal = totalBytes
		}

		// 在 OpenSharedFileStorage / EnsureLength 之前读取磁盘现有尺寸，
		// 防止目标文件被用户删除后预分配出的全零文件误命中旧 .geziresume 快照！
		preOpenSize := fileLengthOrNeg(job.Dest)

		// 打开共享随机写存储
		storage, serr := OpenSharedFileStorage(job.Dest)
		if serr != nil {
			return DownloadResult{OK: false, Total: expectedTotal, Message: "打开目标文件失败：" + serr.Error(), Err: serr}
		}

		// 空文件快速完成
		if totalBytes == 0 && probe.KnownZero {
			_ = storage.TruncateExact(0)
			_ = storage.Sync()
			_ = storage.Close()
			resumeStore.Clear(job.Dest)
			return DownloadResult{OK: true, Bytes: 0, Total: 0, Refreshes: refreshes}
		}

		var attemptErr error
		useRange := probe.SupportsRange && totalBytes > 0 && !forceSingleStream

		if useRange {
			// 2) 首秒预分配完整文件长度，使播放器从第 1 秒起可见全尺寸与尾部 moov
			if err := storage.EnsureLength(totalBytes); err != nil {
				logf("预分配文件长度失败（继续下载）：%v", err)
			}

			// 3) 加载并校验 .geziresume（使用打开前的真实磁盘尺寸校验）
			planner, resumed := loadOrCreatePlanner(resumeStore, job, totalBytes, preOpenSize, probe.Validator, effThreads, refreshes > 0)
			ctrl.bindPlanner(planner)

			done0, _, _, _ := planner.Stats()
			lastKnownDone = done0
			if resumed {
				logf("命中续传快照：已落盘 %d / %d 字节", done0, totalBytes)
			}

			// 4) 非 faststart MP4 尾部 moov 优先预取（仅首次全新分片下载时执行，严格限时）
			if !resumed && !moovPrefetched && !job.DisableMoov &&
				totalBytes > int64(MP4HeadProbeBytes) &&
				(LooksLikeMP4(job.Name) || LooksLikeMP4(job.Dest) || LooksLikeMP4(currentURL)) {
				baseReq := buildChunkReq(job, currentURL, probe.Validator, chunkTimeout)
				if info, ok := PrefetchMP4Moov(runCtx, d.getTransport(), baseReq, totalBytes, storage, defaultMoovTimeout); ok {
					moovPrefetched = true
					logf("MP4 尾部 moov 预取成功：%s", info.String())
				}
			}

			// 5) 启动多并发工作协程 + 动态工作窃取 + 看门狗 + 定期保存快照
			attemptSteals, downgradedNow, runErr := d.runChunkedAttempt(
				runCtx, job, ctrl, currentURL, probe.Validator, totalBytes,
				effThreads, chunkTimeout, slowLimit, slowCheckInt,
				storage, planner, resumeStore, rangeGate, emitProgress, logf,
			)
			totalSteals += attemptSteals
			doneNow, _, _, _ := planner.Stats()
			lastKnownDone = doneNow
			attemptErr = runErr

			// 无论成功、暂停还是出错，先同步刷盘与保存快照（取消除外）
			if ctrl.IsPaused() {
				_ = storage.Sync()
				_ = resumeStore.Save(job.Dest, planner.Snapshot(probe.Validator, job.SourceKey))
				_ = storage.Close()
				emitProgress(DownloadProgress{
					Done:    doneNow,
					Total:   totalBytes,
					Workers: effThreads,
					Phase:   "paused",
					Lanes:   planner.LaneProgress(DefaultLaneBuckets),
				})
				return DownloadResult{
					OK:             false,
					Paused:         true,
					Bytes:          doneNow,
					Total:          totalBytes,
					Refreshes:      refreshes,
					Steals:         totalSteals,
					MoovPrefetched: moovPrefetched,
					Message:        "已暂停",
				}
			}
			if ctrl.IsCancelled() || ctx.Err() != nil {
				_ = storage.Close()
				CleanupArtifacts(job.Dest, job.ResumeDir)
				return DownloadResult{OK: false, Cancelled: true, Message: "已取消"}
			}

			if downgradedNow {
				// Range 降级闸门触发：清空快照并安全退回单流从 0 重下
				downgraded = true
				forceSingleStream = true
				_ = storage.Close()
				resumeStore.Clear(job.Dest)
				logf("服务端连续忽略 Range（HTTP 200 超容忍阈值），安全降级为单流下载")
				continue
			}

			if attemptErr != nil {
				_ = storage.Sync()
				_ = resumeStore.Save(job.Dest, planner.Snapshot(probe.Validator, job.SourceKey))
				_ = storage.Close()
			} else {
				_ = storage.Sync()
				_ = storage.Close()
			}
		} else {
			// 单流顺序下载（不支持 Range 或被 RangeDowngradeGate 安全降级）
			_ = storage.TruncateExact(0)
			written, runErr := d.runSingleStreamAttempt(
				runCtx, job, ctrl, currentURL, totalBytes, chunkTimeout, storage, emitProgress,
			)
			lastKnownDone = written
			attemptErr = runErr

			if ctrl.IsPaused() {
				_ = storage.Sync()
				_ = storage.Close()
				return DownloadResult{
					OK:         false,
					Paused:     true,
					Bytes:      written,
					Total:      totalBytes,
					Refreshes:  refreshes,
					Downgraded: downgraded,
					Message:    "已暂停",
				}
			}
			if ctrl.IsCancelled() || ctx.Err() != nil {
				_ = storage.Close()
				CleanupArtifacts(job.Dest, job.ResumeDir)
				return DownloadResult{OK: false, Cancelled: true, Message: "已取消"}
			}
			_ = storage.Sync()
			_ = storage.Close()
		}

		// 若本次尝试无错，执行收尾长度硬校验
		if attemptErr == nil {
			actualLen := fileLengthOrNeg(job.Dest)
			if expectedTotal > 0 && actualLen >= 0 && actualLen != expectedTotal {
				attemptErr = &linkError{
					Kind:    linkErrLengthMismatch,
					Message: fmt.Sprintf("下载完成但文件长度不符（期望 %d 字节，实际 %d 字节），疑似直链过期返回错误页", expectedTotal, actualLen),
				}
			}
		}

		if attemptErr != nil {
			if shouldHeal, fresh := d.tryHealLink(ctx, runCtx, job, attemptErr, attemptStart, qfWindow, expectedTotal, lastKnownDone, startedAt, &maxRefreshes, &maxRefreshesSized, &refreshes, &quickFailStreak, logf); shouldHeal {
				currentURL = fresh
				continue
			}
			return DownloadResult{
				OK:             false,
				Bytes:          lastKnownDone,
				Total:          expectedTotal,
				Refreshes:      refreshes,
				Steals:         totalSteals,
				MoovPrefetched: moovPrefetched,
				Downgraded:     downgraded,
				Message:        describeDownloadError(attemptErr),
				Err:            attemptErr,
			}
		}

		// 6) 可选严格哈希校验（上报 Phase="verifying"）
		actualLen := fileLengthOrNeg(job.Dest)
		if actualLen < 0 {
			actualLen = lastKnownDone
		}
		verifyRes := VerifyOutcome{Status: VerifySkipped, Message: "快速校验通过"}
		expect := HashExpectation{SHA256: job.SHA256, SHA1: job.SHA1, MD5: job.MD5}
		if job.StrictVerify && !expect.IsEmpty() {
			emitProgress(DownloadProgress{
				Done:    actualLen,
				Total:   expectedTotal,
				Workers: effThreads,
				Phase:   "verifying",
			})
			verifyRes = VerifyFileHash(runCtx, job.Dest, expect)
			if ctrl.IsCancelled() || ctx.Err() != nil {
				CleanupArtifacts(job.Dest, job.ResumeDir)
				return DownloadResult{OK: false, Cancelled: true, Message: "已取消"}
			}
			if verifyRes.Status == VerifyFailed && budget.TrustsExpectedHash(job.PanKind) {
				return DownloadResult{
					OK:        false,
					Bytes:     actualLen,
					Total:     expectedTotal,
					Refreshes: refreshes,
					Steals:    totalSteals,
					Verify:    verifyRes,
					Message:   "内容校验失败：" + verifyRes.Message,
					Err:       errors.New(verifyRes.Message),
				}
			}
		}

		// 7) 下载圆满完成：清除续传快照
		resumeStore.Clear(job.Dest)
		secs := time.Since(startedAt).Seconds()
		avgSpd := 0.0
		msg := ""
		if secs > 0.05 && actualLen > 0 {
			avgSpd = float64(actualLen) / secs
			msg = fmt.Sprintf("平均 %.2f MB/s", avgSpd/1048576.0)
		}
		if verifyRes.Status == VerifyPassed && verifyRes.Message != "" {
			if msg != "" {
				msg += " · " + verifyRes.Message
			} else {
				msg = verifyRes.Message
			}
		}

		emitProgress(DownloadProgress{
			Done:         actualLen,
			Total:        actualLen,
			Speed:        0,
			DisplaySpeed: 0,
			ActiveConns:  0,
			Workers:      effThreads,
			Phase:        "completed",
			Lanes:        fullLanes(DefaultLaneBuckets),
		})
		return DownloadResult{
			OK:             true,
			Bytes:          actualLen,
			Total:          actualLen,
			AverageSpeed:   avgSpd,
			Refreshes:      refreshes,
			Steals:         totalSteals,
			MoovPrefetched: moovPrefetched,
			Downgraded:     downgraded,
			Verify:         verifyRes,
			Message:        msg,
		}
	}
}

// ComputeMaxLinkRefreshes 按文件总长与实测速率计算合理的直链最大自愈次数（对照 FusionDownloader.cs）。
func ComputeMaxLinkRefreshes(totalBytes int64, bytesPerSecond float64) int {
	if totalBytes <= 0 {
		return defaultMaxLinkRefreshes
	}
	spd := bytesPerSecond
	if spd <= 0 {
		spd = assumedBytesPerSecond
	}
	bytesPerRefresh := spd * float64(link.ServerSeconds) * link.UsableRatio
	if bytesPerRefresh < 1 {
		bytesPerRefresh = 1
	}
	need := int(float64(totalBytes)/bytesPerRefresh) + 1
	if need < defaultMaxLinkRefreshes {
		need = defaultMaxLinkRefreshes
	}
	if need > maxLinkRefreshesCap {
		need = maxLinkRefreshesCap
	}
	return need
}

// ---------------- 探测与单次下载尝试实现 ----------------

type probeResult struct {
	TotalBytes    int64
	SupportsRange bool
	KnownZero     bool
	Validator     string
}

func (d *Downloader) probeURL(ctx context.Context, job DownloadJob, rawURL string, timeout time.Duration) (probeResult, error) {
	req := buildChunkReq(job, rawURL, "", timeout)
	req.Start = 0
	req.End = 0
	resp, err := d.getTransport().OpenChunk(ctx, req)
	if err != nil {
		return probeResult{}, err
	}
	defer resp.Body.Close()

	if isLinkExpiredStatus(resp.StatusCode) {
		return probeResult{}, &linkError{
			Kind:       linkErrHTTP,
			StatusCode: resp.StatusCode,
			Message:    fmt.Sprintf("HTTP %d：直链已失效或没有权限", resp.StatusCode),
		}
	}
	if resp.StatusCode == http.StatusRequestedRangeNotSatisfiable {
		// 416：可能是 0 字节空文件
		if resp.ContentRangeTotal == 0 {
			return probeResult{TotalBytes: 0, KnownZero: true}, nil
		}
		return probeResult{}, fmt.Errorf("HTTP 416：服务端拒绝范围请求")
	}
	if resp.StatusCode == http.StatusPartialContent {
		total := resp.ContentRangeTotal
		if total <= 0 && job.ExpectedSize > 0 {
			total = job.ExpectedSize
		}
		return probeResult{
			TotalBytes:    total,
			SupportsRange: total > 0,
			KnownZero:     total == 0,
			Validator:     CaptureValidator(resp),
		}, nil
	}
	if resp.StatusCode == http.StatusOK {
		total := resp.ContentLength
		if total < 0 {
			total = job.ExpectedSize
		}
		return probeResult{
			TotalBytes:    total,
			SupportsRange: false,
			KnownZero:     resp.ContentLength == 0,
			Validator:     CaptureValidator(resp),
		}, nil
	}
	return probeResult{}, fmt.Errorf("HTTP %d：探测下载资源失败", resp.StatusCode)
}

func loadOrCreatePlanner(
	store *FileResumeStore,
	job DownloadJob,
	totalBytes int64,
	preOpenSize int64,
	validator string,
	threads int,
	allowValidatorDrift bool,
) (*ChunkPlanner, bool) {
	state := store.Load(job.Dest)
	if state != nil && state.TotalBytes == totalBytes {
		sourceOK := true
		if job.SourceKey != "" && state.SourceKey != "" && job.SourceKey != state.SourceKey {
			sourceOK = false
		}
		validatorOK := true
		if !allowValidatorDrift && validator != "" && state.Validator != "" && validator != state.Validator {
			validatorOK = false
		}
		var maxWritten int64
		for _, c := range state.Chunks {
			if c.Position > 0 {
				endPos := c.Start + c.Position
				if endPos > maxWritten {
					maxWritten = endPos
				}
			}
		}
		diskOK := preOpenSize > 0 && preOpenSize >= maxWritten
		if maxWritten == 0 {
			diskOK = preOpenSize >= 0
		}
		if sourceOK && validatorOK && diskOK {
			return NewChunkPlannerFromResume(state, job.MinStealBytes), true
		}
	}
	return NewChunkPlannerFromSplit(totalBytes, threads, job.MinStealBytes), false
}

func (d *Downloader) runChunkedAttempt(
	parentCtx context.Context,
	job DownloadJob,
	ctrl *DownloadController,
	currentURL string,
	validator string,
	totalBytes int64,
	effThreads int,
	chunkTimeout time.Duration,
	slowLimit time.Duration,
	slowCheckInt time.Duration,
	storage *SharedFileStorage,
	planner *ChunkPlanner,
	resumeStore *FileResumeStore,
	rangeGate *RangeDowngradeGate,
	emitProgress func(DownloadProgress),
	logf func(string, ...any),
) (steals int, downgraded bool, err error) {
	attemptCtx, attemptCancel := context.WithCancel(parentCtx)
	defer attemptCancel()

	bw := NewBandwidth()
	climber := NewConnectionClimber(effThreads)

	var (
		failMu          sync.Mutex
		firstErr        error
		needDowngrade   bool
		dynamicFloorBps atomic.Int64
	)
	setFailure := func(e error, downgrade bool) {
		failMu.Lock()
		if firstErr == nil {
			firstErr = e
			needDowngrade = downgrade
		}
		failMu.Unlock()
		attemptCancel()
	}

	// 监控与快照定时协程：进度节流、中位数慢连接线更新、爬坡评估、定期落盘 .geziresume
	monitorDone := make(chan struct{})
	go func() {
		defer close(monitorDone)
		progTicker := time.NewTicker(200 * time.Millisecond)
		defer progTicker.Stop()
		lastSaveAt := time.Now()
		var lastSavedBytes int64 = -1
		for {
			select {
			case <-attemptCtx.Done():
				return
			case now := <-progTicker.C:
				inst, disp := bw.Sample()
				doneBytes, activeConns, speeds, _ := planner.Stats()
				if len(speeds) >= MinMedianSamples {
					med := MedianSpeed(speeds)
					dynamicFloorBps.Store(DynamicFloorFromMedian(med, 0.5))
				}
				climber.Evaluate(now.UnixMilli(), int64(inst), effThreads, activeConns)
				emitProgress(DownloadProgress{
					Done:         doneBytes,
					Total:        totalBytes,
					Speed:        inst,
					DisplaySpeed: disp,
					ActiveConns:  activeConns,
					Workers:      effThreads,
					Phase:        "downloading",
					Lanes:        planner.LaneProgress(DefaultLaneBuckets),
				})
				if doneBytes > lastSavedBytes && now.Sub(lastSaveAt) >= 2*time.Second {
					_ = resumeStore.Save(job.Dest, planner.Snapshot(validator, job.SourceKey))
					lastSaveAt = now
					lastSavedBytes = doneBytes
				}
			}
		}
	}()

	// 启动工作协程池（单文件分片数少于线程数时按需启动，避免空转）
	workers := effThreads
	if workers < 1 {
		workers = 1
	}

	var wg sync.WaitGroup
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			buf := make([]byte, defaultReadBufferSize)
			chunkRetries := make(map[int]int)

			for {
				if attemptCtx.Err() != nil {
					return
				}
				c, reqStart, reqEnd, ok := planner.Acquire()
				if !ok {
					return
				}

				outcome, cerr := d.downloadOneChunk(
					attemptCtx, job, currentURL, validator, totalBytes,
					chunkTimeout, slowLimit, slowCheckInt,
					storage, planner, c, reqStart, reqEnd, buf, bw,
					&dynamicFloorBps, rangeGate,
				)
				planner.FinishOrRequeue(c)

				switch outcome {
				case chunkOutcomeDone:
					delete(chunkRetries, c.ID)
					continue
				case chunkOutcomeCancelled:
					return
				case chunkOutcomeSlowReconnect:
					// 因慢重连不计入硬错误重试次数，立即重新领片
					continue
				case chunkOutcomeRangeDowngrade:
					setFailure(cerr, true)
					return
				case chunkOutcomeLinkExpired:
					setFailure(cerr, false)
					return
				case chunkOutcomeFatal:
					setFailure(cerr, false)
					return
				case chunkOutcomeRetry:
					chunkRetries[c.ID]++
					if chunkRetries[c.ID] > defaultMaxChunkRetries {
						setFailure(cerr, false)
						return
					}
					backoff := time.Duration(chunkRetries[c.ID]*200) * time.Millisecond
					if backoff > 2*time.Second {
						backoff = 2 * time.Second
					}
					timer := time.NewTimer(backoff)
					select {
					case <-attemptCtx.Done():
						timer.Stop()
						return
					case <-timer.C:
					}
				}
			}
		}()
	}

	wg.Wait()
	attemptCancel()
	<-monitorDone

	_, _, _, stealCnt := planner.Stats()
	failMu.Lock()
	defer failMu.Unlock()
	if needDowngrade {
		return stealCnt, true, firstErr
	}
	if firstErr != nil {
		return stealCnt, false, firstErr
	}
	if parentCtx.Err() != nil {
		return stealCnt, false, parentCtx.Err()
	}
	if !planner.AllDone() {
		logf("分片下载提前结束但存在未完成区间")
		return stealCnt, false, errors.New("分片未全部完成")
	}
	return stealCnt, false, nil
}

type chunkOutcome uint8

const (
	chunkOutcomeDone chunkOutcome = iota
	chunkOutcomeRetry
	chunkOutcomeSlowReconnect
	chunkOutcomeLinkExpired
	chunkOutcomeRangeDowngrade
	chunkOutcomeFatal
	chunkOutcomeCancelled
)

func (d *Downloader) downloadOneChunk(
	ctx context.Context,
	job DownloadJob,
	currentURL string,
	validator string,
	totalBytes int64,
	chunkTimeout time.Duration,
	slowLimit time.Duration,
	slowCheckInt time.Duration,
	storage *SharedFileStorage,
	planner *ChunkPlanner,
	c *Chunk,
	reqStart int64,
	reqEnd int64,
	buf []byte,
	bw *Bandwidth,
	dynamicFloorBps *atomic.Int64,
	rangeGate *RangeDowngradeGate,
) (chunkOutcome, error) {
	req := buildChunkReq(job, currentURL, validator, chunkTimeout)
	req.Start = reqStart
	req.End = reqEnd

	resp, err := d.getTransport().OpenChunk(ctx, req)
	if err != nil {
		if ctx.Err() != nil {
			return chunkOutcomeCancelled, ctx.Err()
		}
		return chunkOutcomeRetry, err
	}
	defer resp.Body.Close()

	if isLinkExpiredStatus(resp.StatusCode) {
		return chunkOutcomeLinkExpired, &linkError{
			Kind:       linkErrHTTP,
			StatusCode: resp.StatusCode,
			Message:    fmt.Sprintf("HTTP %d：直链已失效或没有权限", resp.StatusCode),
		}
	}

	guard := GuardChunkResponse(reqStart, reqEnd, totalBytes, resp)
	switch guard {
	case GuardResourceChanged:
		// 服务端忽略 Range 返回 200：经 RangeDowngradeGate 区分偶发与真不支持
		if rangeGate.Observe(time.Now()) {
			return chunkOutcomeRangeDowngrade, errors.New("HTTP 200：服务端持续忽略 Range，降级单流")
		}
		return chunkOutcomeRetry, errors.New("HTTP 200：偶发忽略 Range，重试单分片")
	case GuardStartMismatch:
		return chunkOutcomeRetry, fmt.Errorf("Content-Range 起点不符（期望 %d，实际 %d）", reqStart, resp.ContentRangeStart)
	case GuardTotalMismatch:
		return chunkOutcomeLinkExpired, &linkError{
			Kind:    linkErrLengthMismatch,
			Message: fmt.Sprintf("Content-Range 总长变化（期望 %d，实际 %d）", totalBytes, resp.ContentRangeTotal),
		}
	}

	if resp.StatusCode != http.StatusPartialContent {
		if resp.StatusCode == http.StatusNotFound {
			return chunkOutcomeFatal, errors.New("HTTP 404：文件在服务器上已不存在")
		}
		return chunkOutcomeRetry, fmt.Errorf("HTTP %d：分片响应状态异常", resp.StatusCode)
	}

	// 读取响应流 -> BeginWrite(避让工作窃取) -> WriteAt -> CommitWrite
	winStart := time.Now()
	var winBytes int64
	var slowSince time.Time
	absFloor := job.SlowFloorBps
	if absFloor <= 0 {
		absFloor = 16 * 1024
	}

	for {
		if ctx.Err() != nil {
			return chunkOutcomeCancelled, ctx.Err()
		}
		if planner.CurrentRemaining(c) <= 0 {
			return chunkOutcomeDone, nil
		}

		n, rerr := resp.Body.Read(buf)
		if n > 0 {
			offset, allowed := planner.BeginWrite(c, n)
			if allowed <= 0 {
				// 已被空闲连接窃取并收口，当前分片圆满完成
				return chunkOutcomeDone, nil
			}
			written, werr := storage.WriteAt(offset, buf[:allowed])
			if werr != nil {
				planner.AbortWrite(c)
				if errors.Is(werr, ErrStorageClosed) || ctx.Err() != nil {
					return chunkOutcomeCancelled, ctx.Err()
				}
				return chunkOutcomeFatal, fmt.Errorf("写盘失败：%w", werr)
			}

			winBytes += int64(written)
			bw.Add(int64(written))
			elapsed := time.Since(winStart)
			chunkBps := 0.0
			if elapsed > 0 {
				chunkBps = float64(winBytes) / elapsed.Seconds()
			}
			done, rem := planner.CommitWrite(c, written, chunkBps)
			if done {
				return chunkOutcomeDone, nil
			}

			// 慢连接看门狗检测（仅与同伴中位数及死亡底线比，且受 SpeedReconnectGovernor 节流）
			if elapsed >= slowCheckInt {
				floor := EffectiveSlowFloor(dynamicFloorBps.Load(), absFloor, DeathFloorBps)
				if chunkBps < float64(floor) {
					if slowSince.IsZero() {
						slowSince = time.Now()
					} else if time.Since(slowSince) >= slowLimit &&
						ShouldReconnectSlow(chunkBps, rem, ReconnectCostMs) &&
						d.reconnectGov.TryAcquire() {
						return chunkOutcomeSlowReconnect, nil
					}
				} else {
					slowSince = time.Time{}
				}
				winStart = time.Now()
				winBytes = 0
			}
		}

		if rerr == io.EOF {
			if planner.CurrentRemaining(c) <= 0 {
				return chunkOutcomeDone, nil
			}
			return chunkOutcomeRetry, io.ErrUnexpectedEOF
		}
		if rerr != nil {
			if ctx.Err() != nil {
				return chunkOutcomeCancelled, ctx.Err()
			}
			return chunkOutcomeRetry, rerr
		}
	}
}

func (d *Downloader) runSingleStreamAttempt(
	ctx context.Context,
	job DownloadJob,
	ctrl *DownloadController,
	currentURL string,
	expectedTotal int64,
	timeout time.Duration,
	storage *SharedFileStorage,
	emitProgress func(DownloadProgress),
) (int64, error) {
	req := buildChunkReq(job, currentURL, "", timeout)
	req.Start = 0
	req.End = -1 // 不发送 Range 头

	resp, err := d.getTransport().OpenChunk(ctx, req)
	if err != nil {
		return 0, err
	}
	defer resp.Body.Close()

	if isLinkExpiredStatus(resp.StatusCode) {
		return 0, &linkError{
			Kind:       linkErrHTTP,
			StatusCode: resp.StatusCode,
			Message:    fmt.Sprintf("HTTP %d：直链已失效或没有权限", resp.StatusCode),
		}
	}
	if resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusPartialContent {
		return 0, fmt.Errorf("HTTP %d：单流下载失败", resp.StatusCode)
	}
	total := expectedTotal
	if total <= 0 && resp.ContentLength > 0 {
		total = resp.ContentLength
	}

	bw := NewBandwidth()
	buf := make([]byte, defaultReadBufferSize)
	var offset int64
	lastEmit := time.Now()

	for {
		if ctx.Err() != nil {
			return offset, ctx.Err()
		}
		n, rerr := resp.Body.Read(buf)
		if n > 0 {
			written, werr := storage.WriteAt(offset, buf[:n])
			if werr != nil {
				return offset, fmt.Errorf("写盘失败：%w", werr)
			}
			offset += int64(written)
			bw.Add(int64(written))
			if time.Since(lastEmit) >= 200*time.Millisecond {
				inst, disp := bw.Sample()
				emitProgress(DownloadProgress{
					Done:         offset,
					Total:        total,
					Speed:        inst,
					DisplaySpeed: disp,
					ActiveConns:  1,
					Workers:      1,
					Phase:        "downloading",
				})
				lastEmit = time.Now()
			}
		}
		if rerr == io.EOF {
			return offset, nil
		}
		if rerr != nil {
			return offset, rerr
		}
	}
}

func (d *Downloader) tryHealLink(
	outerCtx context.Context,
	runCtx context.Context,
	job DownloadJob,
	err error,
	attemptStart time.Time,
	qfWindow time.Duration,
	expectedTotal int64,
	doneBytes int64,
	startedAt time.Time,
	maxRefreshes *int,
	maxRefreshesSized *bool,
	refreshes *int,
	quickFailStreak *int,
	logf func(string, ...any),
) (bool, string) {
	if !isLinkExpiredError(err) || job.LinkRefresher == nil {
		return false, ""
	}
	if !*maxRefreshesSized {
		*maxRefreshesSized = true
		*maxRefreshes = ComputeMaxLinkRefreshes(expectedTotal, 0)
	} else {
		secs := time.Since(startedAt).Seconds()
		if secs > 5.0 && doneBytes > 0 {
			*maxRefreshes = ComputeMaxLinkRefreshes(expectedTotal, float64(doneBytes)/secs)
		}
	}
	if time.Since(attemptStart) < qfWindow {
		*quickFailStreak++
	} else {
		*quickFailStreak = 0
	}
	if *quickFailStreak >= maxQuickFailStreak || *refreshes >= *maxRefreshes {
		return false, ""
	}

	*refreshes++
	logf("直链失效（%v），触发自动续链（第 %d/%d 次）…", err, *refreshes, *maxRefreshes)
	freshURL, rerr := job.LinkRefresher(runCtx)
	if rerr != nil || freshURL == "" || outerCtx.Err() != nil {
		logf("重新取链失败：%v", rerr)
		return false, ""
	}
	return true, freshURL
}

func buildChunkReq(job DownloadJob, rawURL, validator string, timeout time.Duration) tlstransport.ChunkRequest {
	prof := provider.ProfileFor(job.PanKind)
	ua := job.UserAgent
	if ua == "" {
		ua = prof.DownloadUserAgent
	}
	ref := job.Referer
	if ref == "" {
		ref = prof.Referer
	}
	orig := job.Origin
	if orig == "" {
		orig = prof.Origin
	}
	extra := make(map[string]string)
	prof.ApplyHeaders(extra)
	for k, v := range job.ExtraHeaders {
		extra[k] = v
	}
	return tlstransport.ChunkRequest{
		URL:          rawURL,
		UserAgent:    ua,
		Referer:      ref,
		Origin:       orig,
		Cookie:       job.Cookie,
		IfRange:      validator,
		ExtraHeaders: extra,
		Timeout:      timeout,
	}
}

type linkErrKind uint8

const (
	linkErrHTTP linkErrKind = iota + 1
	linkErrLengthMismatch
)

type linkError struct {
	Kind       linkErrKind
	StatusCode int
	Message    string
}

func (e *linkError) Error() string { return e.Message }

func isLinkExpiredStatus(code int) bool {
	return code == http.StatusUnauthorized ||
		code == http.StatusForbidden ||
		code == http.StatusGone ||
		code == http.StatusPreconditionFailed
}

func isLinkExpiredError(err error) bool {
	var le *linkError
	return errors.As(err, &le)
}

func describeDownloadError(err error) string {
	if err == nil {
		return ""
	}
	return err.Error()
}

func fileLengthOrNeg(path string) int64 {
	info, err := os.Stat(path)
	if err != nil {
		return -1
	}
	return info.Size()
}

func fullLanes(buckets int) []uint8 {
	out := make([]uint8, buckets)
	for i := range out {
		out[i] = 100
	}
	return out
}
