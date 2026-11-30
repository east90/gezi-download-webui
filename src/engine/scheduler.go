// GeZi-Web —— 多网盘高并发下载器
// Copyright (C) 2026  GeZi contributors
// SPDX-License-Identifier: AGPL-3.0-or-later

package engine

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"gezi/core/appstore"
	"gezi/core/budget"
	"gezi/core/link"
	"gezi/core/pathutil"
	"gezi/core/secret"
	"gezi/provider"
)

// TaskState 表示下载任务的完整状态机。
type TaskState string

const (
	StateQueued      TaskState = "queued"
	StateDownloading TaskState = "downloading"
	StatePaused      TaskState = "paused"
	StateCompleted   TaskState = "completed"
	StateFailed      TaskState = "failed"
	StateCancelling  TaskState = "cancelling"
	StateCancelled   TaskState = "cancelled"
)

// TaskSource 标明下载任务的来源，用于跨重启或过期后决定如何重新取链。
type TaskSource string

const (
	SourceOwn        TaskSource = "own"         // 我的网盘自有文件
	SourceShareFree  TaskSource = "share_free"  // 分享免转存（<=10MB）
	SourceShareSaved TaskSource = "share_saved" // 分享先转存到 /GeZi 后取链
)

// ResolvedLink 为 TaskResolver 返回的新鲜下载直链与对应请求身份。
type ResolvedLink struct {
	URL          string
	Cookie       string
	UserAgent    string
	Referer      string
	Origin       string
	ExtraHeaders map[string]string
	Size         int64
	MD5          string
	SHA1         string
	SHA256       string
	StoredID     string
}

// TaskResolver 由上层（M4 服务编排层或测试 Mock）注入，负责按任务来源取链/续链与终态清理转存副本。
type TaskResolver interface {
	ResolveLink(ctx context.Context, task TaskRecord) (ResolvedLink, error)
	CleanupStored(ctx context.Context, kind provider.PanKind, accountKey string, storedIDs []string) error
}

// TaskRecord 是持久化到 <dataDir>/tasks.json 并通过 API/SSE 输出的完整任务状态。
type TaskRecord struct {
	ID           string             `json:"id"`
	GroupID      string             `json:"group_id,omitempty"`
	GroupName    string             `json:"group_name,omitempty"`
	Name         string             `json:"name"`
	Dest         string             `json:"dest"`
	RelDir       string             `json:"rel_dir,omitempty"`
	PanKind      provider.PanKind   `json:"pan_kind"`
	AccountKey   string             `json:"account_key,omitempty"`
	Source       TaskSource         `json:"source"`
	ShareRef     provider.ShareRef  `json:"share_ref,omitempty"`
	File         provider.FileEntry `json:"file"`
	StoredID     string             `json:"stored_id,omitempty"`
	DirectURL    string             `json:"direct_url,omitempty"`
	Cookie       string             `json:"-"` // 运行期缓存，绝不直接明文写入 tasks.json
	UserAgent    string             `json:"-"`
	Referer      string             `json:"-"`
	Origin       string             `json:"-"`
	ExtraHeaders map[string]string  `json:"-"`
	URLFetchedAt time.Time          `json:"url_fetched_at,omitempty"`

	State        TaskState `json:"state"`
	Phase        string    `json:"phase,omitempty"`
	Total        int64     `json:"total"`
	Done         int64     `json:"done"`
	Speed        float64   `json:"speed"`
	DisplaySpeed float64   `json:"display_speed"`
	ActiveConns  int       `json:"active_conns"`
	Workers      int       `json:"workers"`
	Lanes        []uint8   `json:"lanes,omitempty"`
	Error        string    `json:"error,omitempty"`
	Cleaned      bool      `json:"cleaned,omitempty"`
	CreatedAt    time.Time `json:"created_at"`
	UpdatedAt    time.Time `json:"updated_at"`

	// 仅内存态标记：跨重启恢复的任务首次恢复时强制重取新鲜直链
	needsFreshLink bool
}

// EnqueueRequest 描述一次任务入队请求。
type EnqueueRequest struct {
	GroupID      string // 可选批次分组 ID（同一次提交的文件共享同一批次）
	GroupName    string // 可选批次显示名（用于任务页二维折叠分组）
	Name         string
	RelDir       string // 可选相对子目录（安全拼接在 OutDir 下）
	OutDir       string // 可选覆盖输出目录（留空取 Settings.OutDir）
	PanKind      provider.PanKind
	AccountKey   string
	Source       TaskSource
	ShareRef     provider.ShareRef
	File         provider.FileEntry
	StoredID     string
	DirectURL    string
	Cookie       string
	UserAgent    string
	Referer      string
	Origin       string
	ExtraHeaders map[string]string
	Threads      int // 可选单任务线程覆盖（<=0 走 Settings.ThreadsFor）
}

// TaskEvent 表示推送给 SSE 订阅者的任务状态或进度变更事件。
type TaskEvent struct {
	Type string     `json:"type"` // enqueued / updated / progress / removed / cleared
	Task TaskRecord `json:"task,omitempty"`
}

// SchedulerConfig 配置多任务下载调度器。
type SchedulerConfig struct {
	DataDir         string
	Downloader      *Downloader
	Settings        *appstore.SettingsStore
	History         *appstore.HistoryStore
	Protector       *secret.Protector
	Resolver        TaskResolver
	OnLog           func(string)
	MinStealBytes   int64
	DisableMoov     bool
	CleanupTimeout  time.Duration
	MaxAutoRetries  int // 任务级短暂网络失败自动重试上限（默认 2）
	AutoRetryDelay  time.Duration
}

// Scheduler 实现多网盘独立连接预算的任务调度、跨重启断点续传、终态转存清理与 SSE 事件广播。
type Scheduler struct {
	dataDir        string
	tasksPath      string
	resumeDir      string
	downloader     *Downloader
	settings       *appstore.SettingsStore
	history        *appstore.HistoryStore
	protector      *secret.Protector
	resolver       TaskResolver
	onLog          func(string)
	minStealBytes  int64
	disableMoov    bool
	cleanupTimeout time.Duration
	maxAutoRetries int
	autoRetryDelay time.Duration

	mu          sync.Mutex
	tasks       map[string]*TaskRecord
	order       []string
	controllers map[string]*DownloadController
	threadsOv   map[string]int
	activeDests map[string]struct{}
	running     int
	panRunning  map[provider.PanKind]int
	panLease    map[provider.PanKind]chan struct{}
	closed      bool

	// 事件广播订阅表
	subMu  sync.RWMutex
	subs   map[uint64]chan TaskEvent
	nextID uint64

	wakeCh    chan struct{}
	rootCtx   context.Context
	rootStop  context.CancelFunc
	loopDone  chan struct{}
	workerWG  sync.WaitGroup
	cleanupWG sync.WaitGroup
}

type tasksFile struct {
	Tasks []TaskRecord `json:"tasks"`
}

// NewScheduler 创建并启动多任务调度器，自动加载 <dataDir>/tasks.json 中的跨重启断点任务。
func NewScheduler(cfg SchedulerConfig) (*Scheduler, error) {
	dir := strings.TrimSpace(cfg.DataDir)
	if dir == "" {
		return nil, errors.New("engine: scheduler dataDir must not be empty")
	}
	absDir, err := filepath.Abs(dir)
	if err != nil {
		return nil, fmt.Errorf("engine: resolve dataDir: %w", err)
	}

	dl := cfg.Downloader
	if dl == nil {
		dl = NewDownloader(nil)
	}
	settings := cfg.Settings
	if settings == nil {
		settings, err = appstore.NewSettingsStore(absDir)
		if err != nil {
			return nil, err
		}
	}
	cleanupTimeout := cfg.CleanupTimeout
	if cleanupTimeout <= 0 {
		cleanupTimeout = 20 * time.Second
	}
	maxRetries := cfg.MaxAutoRetries
	if maxRetries < 0 {
		maxRetries = 0
	} else if maxRetries == 0 {
		maxRetries = 2
	}
	retryDelay := cfg.AutoRetryDelay
	if retryDelay <= 0 {
		retryDelay = 2 * time.Second
	}

	// 四网盘独立连接预算信号量池（互不抢占）
	leases := make(map[provider.PanKind]chan struct{}, 4)
	for _, k := range provider.AllPanKinds() {
		capVal := budget.DefaultPanBudget(k)
		if k == provider.PanQuark && budget.OverloadCeiling > capVal {
			// 允许夸克在输出/超载档最高使用到档位上限，常规标准档由 SoftCap 与 Settings.ThreadsFor 约束
			capVal = budget.OverloadCeiling
		}
		leases[k] = make(chan struct{}, capVal)
	}

	rootCtx, rootStop := context.WithCancel(context.Background())
	s := &Scheduler{
		dataDir:        absDir,
		tasksPath:      filepath.Join(absDir, "tasks.json"),
		resumeDir:      filepath.Join(absDir, "resume"),
		downloader:     dl,
		settings:       settings,
		history:        cfg.History,
		protector:      cfg.Protector,
		resolver:       cfg.Resolver,
		onLog:          cfg.OnLog,
		minStealBytes:  cfg.MinStealBytes,
		disableMoov:    cfg.DisableMoov,
		cleanupTimeout: cleanupTimeout,
		maxAutoRetries: maxRetries,
		autoRetryDelay: retryDelay,
		tasks:          make(map[string]*TaskRecord),
		controllers:    make(map[string]*DownloadController),
		threadsOv:      make(map[string]int),
		activeDests:    make(map[string]struct{}),
		panRunning:     make(map[provider.PanKind]int),
		panLease:       leases,
		subs:           make(map[uint64]chan TaskEvent),
		wakeCh:         make(chan struct{}, 1),
		rootCtx:        rootCtx,
		rootStop:       rootStop,
		loopDone:       make(chan struct{}),
	}

	s.loadPersistedTasks()
	go s.dispatchLoop()
	return s, nil
}

// ResumeDir 返回集中存放 .geziresume 快照的目录路径（<dataDir>/resume）。
func (s *Scheduler) ResumeDir() string { return s.resumeDir }

// TasksPath 返回持久化任务列表路径（<dataDir>/tasks.json）。
func (s *Scheduler) TasksPath() string { return s.tasksPath }

// SetResolver 允许在初始化后动态更新链接解析器与清理器。
func (s *Scheduler) SetResolver(r TaskResolver) {
	s.mu.Lock()
	s.resolver = r
	s.mu.Unlock()
}

// Subscribe 订阅任务状态与实时进度事件流（供 WebUI SSE 推送）。返回事件通道与取消订阅函数。
func (s *Scheduler) Subscribe() (<-chan TaskEvent, func()) {
	ch := make(chan TaskEvent, 64)
	s.subMu.Lock()
	s.nextID++
	id := s.nextID
	s.subs[id] = ch
	s.subMu.Unlock()

	unsub := func() {
		s.subMu.Lock()
		if existing, ok := s.subs[id]; ok {
			delete(s.subs, id)
			close(existing)
		}
		s.subMu.Unlock()
	}
	return ch, unsub
}

// Enqueue 将新任务加入队列，自动通过 pathutil.UniquePath 避免与磁盘及队列中已有任务重名冲突。
func (s *Scheduler) Enqueue(req EnqueueRequest) (TaskRecord, error) {
	kind := req.PanKind
	if !kind.Valid() {
		kind = provider.PanQuark
	}
	name := strings.TrimSpace(req.Name)
	if name == "" {
		name = strings.TrimSpace(req.File.Name)
	}
	name = pathutil.SanitizeFileName(name)

	source := req.Source
	if source == "" {
		if req.ShareRef.ShareID != "" {
			if req.StoredID != "" {
				source = SourceShareSaved
			} else {
				source = SourceShareFree
			}
		} else {
			source = SourceOwn
		}
	}

	outDir := strings.TrimSpace(req.OutDir)
	if outDir == "" {
		outDir = s.settings.Get().OutDir
	}
	if outDir == "" {
		outDir = filepath.Join(s.dataDir, "downloads")
	}

	targetDir := outDir
	if rel := strings.TrimSpace(req.RelDir); rel != "" {
		joined, err := pathutil.SafeJoin(outDir, rel)
		if err != nil {
			return TaskRecord{}, fmt.Errorf("engine: invalid rel_dir %q: %w", rel, err)
		}
		targetDir = joined
	}

	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return TaskRecord{}, errors.New("engine: scheduler closed")
	}

	taken := make(map[string]struct{}, len(s.tasks))
	for _, existing := range s.tasks {
		if existing.State == StateCancelled {
			continue
		}
		taken[existing.Dest] = struct{}{}
	}
	dest := pathutil.UniquePath(filepath.Join(targetDir, name), taken)
	finalName := filepath.Base(dest)

	now := time.Now().UTC()
	rec := &TaskRecord{
		ID:           newTaskID(),
		GroupID:      strings.TrimSpace(req.GroupID),
		GroupName:    strings.TrimSpace(req.GroupName),
		Name:         finalName,
		Dest:         dest,
		RelDir:       req.RelDir,
		PanKind:      kind,
		AccountKey:   req.AccountKey,
		Source:       source,
		ShareRef:     req.ShareRef,
		File:         req.File,
		StoredID:     req.StoredID,
		DirectURL:    req.DirectURL,
		Cookie:       req.Cookie,
		UserAgent:    req.UserAgent,
		Referer:      req.Referer,
		Origin:       req.Origin,
		ExtraHeaders: cloneStringMap(req.ExtraHeaders),
		State:        StateQueued,
		Total:        req.File.Size,
		CreatedAt:    now,
		UpdatedAt:    now,
	}
	if rec.DirectURL != "" {
		rec.URLFetchedAt = now
	}
	if rec.File.Name == "" {
		rec.File.Name = finalName
	}

	s.tasks[rec.ID] = rec
	s.order = append(s.order, rec.ID)
	if req.Threads > 0 {
		s.threadsOv[rec.ID] = req.Threads
	}
	snap := *rec
	s.persistLocked()
	s.mu.Unlock()

	s.emit(TaskEvent{Type: "enqueued", Task: snap})
	s.wake()
	return snap, nil
}

// List 返回全部任务快照（按入队顺序）。
func (s *Scheduler) List() []TaskRecord {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]TaskRecord, 0, len(s.order))
	for _, id := range s.order {
		if rec, ok := s.tasks[id]; ok {
			out = append(out, cloneTaskRecord(*rec))
		}
	}
	return out
}

// Get 查询单个任务快照。
func (s *Scheduler) Get(id string) (TaskRecord, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	rec, ok := s.tasks[id]
	if !ok {
		return TaskRecord{}, false
	}
	return cloneTaskRecord(*rec), true
}

// Pause 暂停指定任务（运行中则停止拉流、刷盘并保留 .geziresume，同时释放并发槽与连接租约）。
func (s *Scheduler) Pause(id string) error {
	s.mu.Lock()
	rec, ok := s.tasks[id]
	if !ok {
		s.mu.Unlock()
		return errors.New("engine: task not found")
	}
	switch rec.State {
	case StateQueued:
		rec.State = StatePaused
		rec.Phase = "paused"
		rec.Speed = 0
		rec.DisplaySpeed = 0
		rec.ActiveConns = 0
		rec.UpdatedAt = time.Now().UTC()
		snap := cloneTaskRecord(*rec)
		s.persistLocked()
		s.mu.Unlock()
		s.emit(TaskEvent{Type: "updated", Task: snap})
		return nil
	case StateDownloading:
		ctrl := s.controllers[id]
		s.mu.Unlock()
		if ctrl != nil {
			ctrl.Pause()
		}
		return nil
	default:
		s.mu.Unlock()
		return nil
	}
}

// Resume 将暂停或失败的任务重新加入排队以续传。
func (s *Scheduler) Resume(id string) error {
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return errors.New("engine: scheduler closed")
	}
	rec, ok := s.tasks[id]
	if !ok {
		s.mu.Unlock()
		return errors.New("engine: task not found")
	}
	if rec.State != StatePaused && rec.State != StateFailed {
		s.mu.Unlock()
		return nil
	}
	rec.State = StateQueued
	rec.Phase = ""
	rec.Error = ""
	rec.UpdatedAt = time.Now().UTC()
	snap := cloneTaskRecord(*rec)
	s.persistLocked()
	s.mu.Unlock()

	s.emit(TaskEvent{Type: "updated", Task: snap})
	s.wake()
	return nil
}

// Cancel 取消指定任务（严格遵循“取消即清理”：彻底删除目标文件与 .geziresume，并触发转存副本清理）。
func (s *Scheduler) Cancel(id string) error {
	s.mu.Lock()
	rec, ok := s.tasks[id]
	if !ok {
		s.mu.Unlock()
		return errors.New("engine: task not found")
	}
	switch rec.State {
	case StateCompleted, StateCancelled:
		s.mu.Unlock()
		return nil
	case StateDownloading, StateCancelling:
		rec.State = StateCancelling
		rec.UpdatedAt = time.Now().UTC()
		ctrl := s.controllers[id]
		snap := cloneTaskRecord(*rec)
		s.persistLocked()
		s.mu.Unlock()
		s.emit(TaskEvent{Type: "updated", Task: snap})
		if ctrl != nil {
			ctrl.Cancel()
		}
		return nil
	default:
		// Queued / Paused / Failed：没有在跑协程，立即就地清理文件与快照并转终态
		dest := rec.Dest
		rec.State = StateCancelled
		rec.Phase = ""
		rec.Speed = 0
		rec.DisplaySpeed = 0
		rec.ActiveConns = 0
		rec.Error = "已取消"
		rec.UpdatedAt = time.Now().UTC()
		snap := cloneTaskRecord(*rec)
		s.persistLocked()
		s.mu.Unlock()

		CleanupArtifacts(dest, s.resumeDir)
		s.emit(TaskEvent{Type: "updated", Task: snap})
		s.maybeCleanupStored(id)
		return nil
	}
}

// Remove 移除指定任务记录（若仍在下载则先取消清理；若有未清理的转存副本则确保后台清理）。
func (s *Scheduler) Remove(id string) error {
	_ = s.Cancel(id)
	s.mu.Lock()
	rec, ok := s.tasks[id]
	if !ok {
		s.mu.Unlock()
		return nil
	}
	var cleanupKind provider.PanKind
	var cleanupAcc, cleanupStored string
	if rec.StoredID != "" && !rec.Cleaned && s.resolver != nil && s.settings.Get().AutoClean {
		rec.Cleaned = true
		cleanupKind = rec.PanKind
		cleanupAcc = rec.AccountKey
		cleanupStored = rec.StoredID
	}
	snap := cloneTaskRecord(*rec)
	delete(s.tasks, id)
	delete(s.threadsOv, id)
	filtered := make([]string, 0, len(s.order))
	for _, oid := range s.order {
		if oid != id {
			filtered = append(filtered, oid)
		}
	}
	s.order = filtered
	s.persistLocked()
	s.mu.Unlock()

	if cleanupStored != "" {
		s.spawnCleanupStored(cleanupKind, cleanupAcc, cleanupStored)
	}
	s.emit(TaskEvent{Type: "removed", Task: snap})
	return nil
}

// PauseAll 暂停全部排队中与下载中的任务。
func (s *Scheduler) PauseAll() {
	s.mu.Lock()
	var runningCtrls []*DownloadController
	var changed []TaskRecord
	now := time.Now().UTC()
	for _, id := range s.order {
		rec := s.tasks[id]
		if rec == nil {
			continue
		}
		if rec.State == StateQueued {
			rec.State = StatePaused
			rec.Phase = "paused"
			rec.Speed = 0
			rec.DisplaySpeed = 0
			rec.ActiveConns = 0
			rec.UpdatedAt = now
			changed = append(changed, cloneTaskRecord(*rec))
		} else if rec.State == StateDownloading {
			if ctrl := s.controllers[id]; ctrl != nil {
				runningCtrls = append(runningCtrls, ctrl)
			}
		}
	}
	if len(changed) > 0 {
		s.persistLocked()
	}
	s.mu.Unlock()

	for _, snap := range changed {
		s.emit(TaskEvent{Type: "updated", Task: snap})
	}
	for _, ctrl := range runningCtrls {
		ctrl.Pause()
	}
}

// ResumeAll 恢复全部已暂停或失败的任务重新排队下载。
func (s *Scheduler) ResumeAll() {
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return
	}
	var changed []TaskRecord
	now := time.Now().UTC()
	for _, id := range s.order {
		rec := s.tasks[id]
		if rec == nil {
			continue
		}
		if rec.State == StatePaused || rec.State == StateFailed {
			rec.State = StateQueued
			rec.Phase = ""
			rec.Error = ""
			rec.UpdatedAt = now
			changed = append(changed, cloneTaskRecord(*rec))
		}
	}
	if len(changed) > 0 {
		s.persistLocked()
	}
	s.mu.Unlock()

	for _, snap := range changed {
		s.emit(TaskEvent{Type: "updated", Task: snap})
	}
	if len(changed) > 0 {
		s.wake()
	}
}

// ClearCompleted 清空所有已完成和已取消的任务记录，返回清除条数。
func (s *Scheduler) ClearCompleted() int {
	s.mu.Lock()
	removed := 0
	kept := make([]string, 0, len(s.order))
	for _, id := range s.order {
		rec := s.tasks[id]
		if rec == nil {
			continue
		}
		if rec.State == StateCompleted || rec.State == StateCancelled {
			delete(s.tasks, id)
			delete(s.threadsOv, id)
			removed++
			continue
		}
		kept = append(kept, id)
	}
	s.order = kept
	if removed > 0 {
		s.persistLocked()
	}
	s.mu.Unlock()

	if removed > 0 {
		s.emit(TaskEvent{Type: "cleared"})
	}
	return removed
}

// SetPriorityWindow 设置运行中任务的边下边播优先级窗口。
func (s *Scheduler) SetPriorityWindow(id string, offset, length int64) bool {
	s.mu.Lock()
	ctrl := s.controllers[id]
	s.mu.Unlock()
	if ctrl == nil {
		return false
	}
	ctrl.SetPriorityWindow(offset, length)
	return true
}

// Shutdown 优雅停机：先暂停所有在跑任务（刷盘并保留 .geziresume），等待工作协程与清理任务落幕后持久化 tasks.json。
func (s *Scheduler) Shutdown(ctx context.Context) {
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return
	}
	s.closed = true
	var ctrls []*DownloadController
	for _, ctrl := range s.controllers {
		ctrls = append(ctrls, ctrl)
	}
	s.mu.Unlock()

	// 先发 Pause（而非 Cancel），保证优雅退出时所有进度刷盘留存，绝不删用户半截文件
	for _, ctrl := range ctrls {
		ctrl.Pause()
	}
	s.rootStop()

	done := make(chan struct{})
	go func() {
		<-s.loopDone
		s.workerWG.Wait()
		s.cleanupWG.Wait()
		close(done)
	}()

	select {
	case <-done:
	case <-ctx.Done():
	}

	s.mu.Lock()
	s.persistLocked()
	s.mu.Unlock()
}

// ---------------- 内部调度循环与单任务执行 ----------------

func (s *Scheduler) wake() {
	select {
	case s.wakeCh <- struct{}{}:
	default:
	}
}

func (s *Scheduler) dispatchLoop() {
	defer close(s.loopDone)
	for {
		s.dispatchOnce()
		select {
		case <-s.rootCtx.Done():
			return
		case <-s.wakeCh:
		}
	}
}

func (s *Scheduler) dispatchOnce() {
	maxConcurrent := s.settings.Get().ConcurrentTasks
	if maxConcurrent < 1 {
		maxConcurrent = 1
	}

	for {
		s.mu.Lock()
		if s.closed || s.running >= maxConcurrent {
			s.mu.Unlock()
			return
		}
		var picked *TaskRecord
		for _, id := range s.order {
			rec := s.tasks[id]
			if rec != nil && rec.State == StateQueued {
				picked = rec
				break
			}
		}
		if picked == nil {
			s.mu.Unlock()
			return
		}

		// 同路径互斥检查
		absDest, err := filepath.Abs(picked.Dest)
		if err != nil {
			absDest = picked.Dest
		}
		if _, busy := s.activeDests[absDest]; busy {
			picked.State = StateFailed
			picked.Error = "已跳过：同一路径正在下载中"
			picked.UpdatedAt = time.Now().UTC()
			snap := cloneTaskRecord(*picked)
			s.persistLocked()
			s.mu.Unlock()
			s.emit(TaskEvent{Type: "updated", Task: snap})
			continue
		}

		ctrl := NewDownloadController()
		picked.State = StateDownloading
		picked.Phase = "probing"
		picked.Error = ""
		picked.UpdatedAt = time.Now().UTC()
		s.running++
		s.panRunning[picked.PanKind]++
		s.activeDests[absDest] = struct{}{}
		s.controllers[picked.ID] = ctrl
		snap := cloneTaskRecord(*picked)
		threadsOverride := s.threadsOv[picked.ID]
		s.persistLocked()
		s.workerWG.Add(1)
		s.mu.Unlock()

		s.emit(TaskEvent{Type: "updated", Task: snap})
		go s.runTask(snap.ID, absDest, ctrl, threadsOverride)
	}
}

func (s *Scheduler) runTask(id, absDest string, ctrl *DownloadController, threadsOverride int) {
	defer s.workerWG.Done()

	var (
		leased  int
		panKind provider.PanKind
	)
	defer func() {
		if leased > 0 {
			s.releasePanLease(panKind, leased)
		}
		s.mu.Lock()
		delete(s.controllers, id)
		delete(s.activeDests, absDest)
		s.running--
		if s.running < 0 {
			s.running = 0
		}
		if panKind != "" {
			s.panRunning[panKind]--
			if s.panRunning[panKind] < 0 {
				s.panRunning[panKind] = 0
			}
		}
		s.mu.Unlock()
		s.wake()
	}()

	s.mu.Lock()
	rec, ok := s.tasks[id]
	if !ok {
		s.mu.Unlock()
		return
	}
	taskSnap := cloneTaskRecord(*rec)
	panKind = taskSnap.PanKind
	panRunning := s.panRunning[panKind]
	resolver := s.resolver
	s.mu.Unlock()

	st := s.settings.Get()
	wantThreads := threadsOverride
	if wantThreads <= 0 {
		wantThreads = st.ThreadsFor(panKind)
	}
	panBudget := budget.DefaultPanBudget(panKind)
	if panKind == provider.PanQuark {
		if tc := budget.TierCeiling(budget.NormalizeTier(budget.SpeedTier(st.SpeedTier))); tc > panBudget {
			panBudget = tc
		}
	}
	softCap := budget.SoftCap(panBudget, panRunning)
	if wantThreads > softCap {
		wantThreads = softCap
	}
	if wantThreads < 1 {
		wantThreads = 1
	}

	// 申请本网盘独立连接租约（阻塞拿保底数，其余非阻塞拿空闲配额）
	blockingFloor := budget.BlockingMinimum(panBudget, panRunning)
	if blockingFloor > wantThreads {
		blockingFloor = wantThreads
	}
	leased = s.acquirePanLease(s.rootCtx, panKind, wantThreads, blockingFloor)
	if leased <= 0 {
		s.markTaskPaused(id, taskSnap.Done, taskSnap.Total)
		return
	}

	// 若尚未取链、跨重启恢复、或直链已临近过期，先经 Resolver 刷出新鲜直链
	needResolve := taskSnap.DirectURL == "" ||
		taskSnap.needsFreshLink ||
		link.IsNearExpiry(taskSnap.DirectURL, time.Now(), link.DefaultLeadDuration) ||
		(!taskSnap.URLFetchedAt.IsZero() && time.Since(taskSnap.URLFetchedAt) > time.Duration(link.CacheSeconds)*time.Second)

	if needResolve && resolver != nil {
		resolved, err := resolver.ResolveLink(s.rootCtx, taskSnap)
		if err != nil {
			if ctrl.IsPaused() || s.rootCtx.Err() != nil {
				s.markTaskPaused(id, taskSnap.Done, taskSnap.Total)
				return
			}
			if ctrl.IsCancelled() {
				CleanupArtifacts(taskSnap.Dest, s.resumeDir)
				s.markTaskCancelled(id)
				s.maybeCleanupStored(id)
				return
			}
			s.markTaskFailed(id, "获取下载直链失败："+err.Error())
			return
		}
		taskSnap = s.applyResolvedLink(id, resolved)
	}

	if taskSnap.DirectURL == "" {
		s.markTaskFailed(id, "缺少有效下载直链且未配置链接解析器")
		return
	}

	// 组装 DownloadJob 与直链自愈回调
	sourceKey := BuildSourceKey(taskSnap.Total, taskSnap.PanKind, taskSnap.File.FID)
	job := DownloadJob{
		ID:            taskSnap.ID,
		Name:          taskSnap.Name,
		URL:           taskSnap.DirectURL,
		Dest:          taskSnap.Dest,
		PanKind:       taskSnap.PanKind,
		SourceKey:     sourceKey,
		ExpectedSize:  taskSnap.Total,
		UserAgent:     taskSnap.UserAgent,
		Referer:       taskSnap.Referer,
		Origin:        taskSnap.Origin,
		Cookie:        taskSnap.Cookie,
		ExtraHeaders:  cloneStringMap(taskSnap.ExtraHeaders),
		Threads:       leased,
		StrictVerify:  st.StrictVerify,
		ResumeDir:     s.resumeDir,
		MD5:           taskSnap.File.MD5,
		SHA1:          taskSnap.File.SHA1,
		SHA256:        taskSnap.File.SHA256,
		MinStealBytes: s.minStealBytes,
		DisableMoov:   s.disableMoov,
		OnLog:         s.onLog,
		OnProgress: func(p DownloadProgress) {
			s.updateTaskProgress(id, p)
		},
	}
	if resolver != nil {
		job.LinkRefresher = func(rctx context.Context) (string, error) {
			cur, ok := s.Get(id)
			if !ok {
				return "", errors.New("task removed")
			}
			res, err := resolver.ResolveLink(rctx, cur)
			if err != nil {
				return "", err
			}
			updated := s.applyResolvedLink(id, res)
			return updated.DirectURL, nil
		}
	}

	var res DownloadResult
retryLoop:
	for attempt := 0; ; attempt++ {
		if latest, ok := s.Get(id); ok && latest.DirectURL != "" {
			job.URL = latest.DirectURL
			if latest.Cookie != "" {
				job.Cookie = latest.Cookie
			}
		}
		res = s.downloader.Download(s.rootCtx, job, ctrl)
		if res.OK || res.Paused || res.Cancelled {
			break retryLoop
		}
		if attempt >= s.maxAutoRetries || !isRetryableTaskError(res.Message) {
			break retryLoop
		}
		timer := time.NewTimer(s.autoRetryDelay)
		select {
		case <-s.rootCtx.Done():
			timer.Stop()
			res.Paused = true
			break retryLoop
		case <-ctrl.Done():
			timer.Stop()
			if ctrl.IsCancelled() {
				res.Cancelled = true
			} else {
				res.Paused = true
			}
			break retryLoop
		case <-timer.C:
		}
		if ctrl.IsPaused() || ctrl.IsCancelled() {
			break retryLoop
		}
	}

	switch {
	case res.OK:
		s.markTaskCompleted(id, res)
		s.maybeCleanupStored(id)
	case res.Cancelled || ctrl.IsCancelled():
		CleanupArtifacts(taskSnap.Dest, s.resumeDir)
		s.markTaskCancelled(id)
		s.maybeCleanupStored(id)
	case res.Paused || ctrl.IsPaused():
		s.markTaskPaused(id, res.Bytes, res.Total)
	default:
		s.markTaskFailed(id, res.Message)
	}
}

func (s *Scheduler) acquirePanLease(ctx context.Context, kind provider.PanKind, want, blockingFloor int) int {
	ch := s.panLease[kind]
	if ch == nil {
		ch = s.panLease[provider.PanQuark]
	}
	leased := 0
	for i := 0; i < want; i++ {
		if i < blockingFloor {
			select {
			case ch <- struct{}{}:
				leased++
			case <-ctx.Done():
				return leased
			}
			continue
		}
		select {
		case ch <- struct{}{}:
			leased++
		default:
			return leased
		}
	}
	return leased
}

func (s *Scheduler) releasePanLease(kind provider.PanKind, count int) {
	ch := s.panLease[kind]
	if ch == nil {
		ch = s.panLease[provider.PanQuark]
	}
	for i := 0; i < count; i++ {
		select {
		case <-ch:
		default:
			return
		}
	}
}

func (s *Scheduler) applyResolvedLink(id string, r ResolvedLink) TaskRecord {
	s.mu.Lock()
	defer s.mu.Unlock()
	rec, ok := s.tasks[id]
	if !ok {
		return TaskRecord{}
	}
	if r.URL != "" {
		rec.DirectURL = r.URL
		rec.URLFetchedAt = time.Now().UTC()
		rec.needsFreshLink = false
	}
	if r.Cookie != "" {
		rec.Cookie = r.Cookie
	}
	if r.UserAgent != "" {
		rec.UserAgent = r.UserAgent
	}
	if r.Referer != "" {
		rec.Referer = r.Referer
	}
	if r.Origin != "" {
		rec.Origin = r.Origin
	}
	if len(r.ExtraHeaders) > 0 {
		rec.ExtraHeaders = cloneStringMap(r.ExtraHeaders)
	}
	if r.Size > 0 {
		rec.Total = r.Size
		rec.File.Size = r.Size
	}
	if r.MD5 != "" {
		rec.File.MD5 = r.MD5
	}
	if r.SHA1 != "" {
		rec.File.SHA1 = r.SHA1
	}
	if r.SHA256 != "" {
		rec.File.SHA256 = r.SHA256
	}
	if r.StoredID != "" {
		rec.StoredID = r.StoredID
	}
	rec.UpdatedAt = time.Now().UTC()
	s.persistLocked()
	return cloneTaskRecord(*rec)
}

func (s *Scheduler) updateTaskProgress(id string, p DownloadProgress) {
	s.mu.Lock()
	rec, ok := s.tasks[id]
	if !ok || rec.State != StateDownloading {
		s.mu.Unlock()
		return
	}
	rec.Done = p.Done
	if p.Total > 0 {
		rec.Total = p.Total
	}
	rec.Speed = p.Speed
	rec.DisplaySpeed = p.DisplaySpeed
	rec.ActiveConns = p.ActiveConns
	rec.Workers = p.Workers
	rec.Phase = p.Phase
	if len(p.Lanes) > 0 {
		rec.Lanes = append(rec.Lanes[:0], p.Lanes...)
	}
	rec.UpdatedAt = time.Now().UTC()
	snap := cloneTaskRecord(*rec)
	s.mu.Unlock()

	s.emit(TaskEvent{Type: "progress", Task: snap})
}

func (s *Scheduler) markTaskCompleted(id string, res DownloadResult) {
	s.mu.Lock()
	rec, ok := s.tasks[id]
	if !ok {
		s.mu.Unlock()
		return
	}
	rec.State = StateCompleted
	rec.Phase = "completed"
	rec.Done = res.Bytes
	if res.Total > 0 {
		rec.Total = res.Total
	} else {
		rec.Total = res.Bytes
	}
	rec.Speed = 0
	rec.DisplaySpeed = 0
	rec.ActiveConns = 0
	rec.Error = res.Message
	rec.Lanes = fullLanes(DefaultLaneBuckets)
	rec.UpdatedAt = time.Now().UTC()
	snap := cloneTaskRecord(*rec)
	s.persistLocked()
	s.mu.Unlock()

	s.emit(TaskEvent{Type: "updated", Task: snap})
	if s.history != nil {
		_ = s.history.AddHistory(appstore.DownloadRecord{
			Name:    snap.Name,
			Size:    snap.Total,
			Path:    snap.Dest,
			PanKind: snap.PanKind,
			Status:  "完成",
		})
	}
}

func (s *Scheduler) markTaskPaused(id string, done, total int64) {
	s.mu.Lock()
	rec, ok := s.tasks[id]
	if !ok {
		s.mu.Unlock()
		return
	}
	rec.State = StatePaused
	rec.Phase = "paused"
	if done >= 0 {
		rec.Done = done
	}
	if total > 0 {
		rec.Total = total
	}
	rec.Speed = 0
	rec.DisplaySpeed = 0
	rec.ActiveConns = 0
	rec.UpdatedAt = time.Now().UTC()
	snap := cloneTaskRecord(*rec)
	s.persistLocked()
	s.mu.Unlock()

	s.emit(TaskEvent{Type: "updated", Task: snap})
}

func (s *Scheduler) markTaskCancelled(id string) {
	s.mu.Lock()
	rec, ok := s.tasks[id]
	if !ok {
		s.mu.Unlock()
		return
	}
	rec.State = StateCancelled
	rec.Phase = ""
	rec.Speed = 0
	rec.DisplaySpeed = 0
	rec.ActiveConns = 0
	rec.Error = "已取消"
	rec.UpdatedAt = time.Now().UTC()
	snap := cloneTaskRecord(*rec)
	s.persistLocked()
	s.mu.Unlock()

	s.emit(TaskEvent{Type: "updated", Task: snap})
}

func (s *Scheduler) markTaskFailed(id, msg string) {
	s.mu.Lock()
	rec, ok := s.tasks[id]
	if !ok {
		s.mu.Unlock()
		return
	}
	rec.State = StateFailed
	rec.Phase = ""
	rec.Speed = 0
	rec.DisplaySpeed = 0
	rec.ActiveConns = 0
	rec.Error = msg
	rec.UpdatedAt = time.Now().UTC()
	snap := cloneTaskRecord(*rec)
	s.persistLocked()
	s.mu.Unlock()

	s.emit(TaskEvent{Type: "updated", Task: snap})
	if s.history != nil {
		_ = s.history.AddHistory(appstore.DownloadRecord{
			Name:    snap.Name,
			Size:    snap.Total,
			Path:    snap.Dest,
			PanKind: snap.PanKind,
			Status:  "失败",
		})
	}
}

// maybeCleanupStored 在转存任务进入 completed / cancelled 终态且开启 AutoClean 时自动清理网盘临时副本。
func (s *Scheduler) maybeCleanupStored(id string) {
	if !s.settings.Get().AutoClean {
		return
	}
	s.mu.Lock()
	rec, ok := s.tasks[id]
	if !ok || rec.StoredID == "" || rec.Cleaned || s.resolver == nil {
		s.mu.Unlock()
		return
	}
	if rec.State != StateCompleted && rec.State != StateCancelled {
		s.mu.Unlock()
		return
	}
	rec.Cleaned = true
	kind := rec.PanKind
	accKey := rec.AccountKey
	storedID := rec.StoredID
	s.persistLocked()
	s.mu.Unlock()

	s.spawnCleanupStored(kind, accKey, storedID)
}

func (s *Scheduler) spawnCleanupStored(kind provider.PanKind, accKey, storedID string) {
	s.mu.Lock()
	resolver := s.resolver
	if resolver == nil || storedID == "" {
		s.mu.Unlock()
		return
	}
	s.cleanupWG.Add(1)
	s.mu.Unlock()

	go func() {
		defer s.cleanupWG.Done()
		cctx, cancel := context.WithTimeout(context.Background(), s.cleanupTimeout)
		defer cancel()
		if err := resolver.CleanupStored(cctx, kind, accKey, []string{storedID}); err != nil && s.onLog != nil {
			s.onLog(fmt.Sprintf("[清理] 转存临时副本 %s 清理失败：%v", storedID, err))
		}
	}()
}

// ---------------- tasks.json 持久化与跨重启恢复 ----------------

func (s *Scheduler) loadPersistedTasks() {
	raw, err := os.ReadFile(s.tasksPath)
	if err != nil {
		return
	}
	var file tasksFile
	if err := json.Unmarshal(raw, &file); err != nil {
		return
	}

	resumeStore := NewFileResumeStore(s.resumeDir)
	sort.SliceStable(file.Tasks, func(i, j int) bool {
		return file.Tasks[i].CreatedAt.Before(file.Tasks[j].CreatedAt)
	})

	for _, rec := range file.Tasks {
		if rec.ID == "" {
			continue
		}
		if s.protector != nil {
			if rec.DirectURL != "" {
				if p, ok := s.protector.Unprotect(rec.DirectURL); ok {
					rec.DirectURL = p
				} else {
					rec.DirectURL = ""
				}
			}
			if rec.ShareRef.Passcode != "" {
				if p, ok := s.protector.Unprotect(rec.ShareRef.Passcode); ok {
					rec.ShareRef.Passcode = p
				} else {
					rec.ShareRef.Passcode = ""
				}
			}
			if rec.File.Token != "" {
				if p, ok := s.protector.Unprotect(rec.File.Token); ok {
					rec.File.Token = p
				} else {
					rec.File.Token = ""
				}
			}
		}

		// 跨重启恢复：所有未终态任务一律恢复为 paused 并强制下次恢复时重取新鲜直链
		switch rec.State {
		case StateDownloading, StateQueued, StatePaused, StateCancelling:
			rec.State = StatePaused
			rec.Phase = "paused"
			rec.Speed = 0
			rec.DisplaySpeed = 0
			rec.ActiveConns = 0
			rec.needsFreshLink = true
			if rs := resumeStore.Load(rec.Dest); rs != nil {
				rec.Done = rs.ReceivedBytes()
				if rs.TotalBytes > 0 {
					rec.Total = rs.TotalBytes
				}
			}
		case StateFailed:
			rec.needsFreshLink = true
		}

		copyRec := rec
		s.tasks[copyRec.ID] = &copyRec
		s.order = append(s.order, copyRec.ID)
	}
}

func (s *Scheduler) persistLocked() {
	list := make([]TaskRecord, 0, len(s.order))
	for _, id := range s.order {
		rec, ok := s.tasks[id]
		if !ok {
			continue
		}
		diskRec := cloneTaskRecord(*rec)
		// 瞬时运行指标不落盘污染
		diskRec.Speed = 0
		diskRec.DisplaySpeed = 0
		diskRec.ActiveConns = 0
		if s.protector != nil {
			if diskRec.DirectURL != "" {
				if enc, err := s.protector.Protect(diskRec.DirectURL); err == nil {
					diskRec.DirectURL = enc
				} else {
					diskRec.DirectURL = "" // fail-closed
				}
			}
			if diskRec.ShareRef.Passcode != "" {
				if enc, err := s.protector.Protect(diskRec.ShareRef.Passcode); err == nil {
					diskRec.ShareRef.Passcode = enc
				} else {
					diskRec.ShareRef.Passcode = ""
				}
			}
			if diskRec.File.Token != "" {
				if enc, err := s.protector.Protect(diskRec.File.Token); err == nil {
					diskRec.File.Token = enc
				} else {
					diskRec.File.Token = ""
				}
			}
		}
		list = append(list, diskRec)
	}

	_ = writeTasksAtomic(s.tasksPath, tasksFile{Tasks: list})
}

func (s *Scheduler) emit(ev TaskEvent) {
	s.subMu.RLock()
	defer s.subMu.RUnlock()
	for _, ch := range s.subs {
		select {
		case ch <- ev:
		default:
			// 慢订阅者丢弃旧事件，绝不反压阻塞下载引擎
		}
	}
}

func writeTasksAtomic(path string, v tasksFile) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	data, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, ".tasks.*.tmp")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpName)
		}
	}()
	if err := tmp.Chmod(0o600); err != nil {
		_ = tmp.Close()
		return err
	}
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmpName, path); err != nil {
		return err
	}
	cleanup = false
	_ = os.Chmod(path, 0o600)
	return nil
}

func cloneTaskRecord(r TaskRecord) TaskRecord {
	if len(r.Lanes) > 0 {
		l := make([]uint8, len(r.Lanes))
		copy(l, r.Lanes)
		r.Lanes = l
	}
	r.ExtraHeaders = cloneStringMap(r.ExtraHeaders)
	return r
}

func cloneStringMap(m map[string]string) map[string]string {
	if len(m) == 0 {
		return nil
	}
	out := make(map[string]string, len(m))
	for k, v := range m {
		out[k] = v
	}
	return out
}

func isRetryableTaskError(msg string) bool {
	if msg == "" {
		return false
	}
	lower := strings.ToLower(msg)
	for _, fatal := range []string{"内容校验失败", "写盘失败", "404", "no space", "permission denied", "缺少有效下载直链"} {
		if strings.Contains(lower, fatal) || strings.Contains(msg, fatal) {
			return false
		}
	}
	return true
}

func newTaskID() string {
	var b [8]byte
	_, _ = rand.Read(b[:])
	return fmt.Sprintf("t_%d_%s", time.Now().UnixMilli(), hex.EncodeToString(b[:]))
}
