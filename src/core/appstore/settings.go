// GeZi-Web —— 多网盘高并发下载器
// Copyright (C) 2026  GeZi contributors
// SPDX-License-Identifier: AGPL-3.0-or-later

package appstore

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"

	"gezi/core/budget"
	"gezi/provider"
)

const (
	ThemeSystem = "system"
	ThemeLight  = "light"
	ThemeDark   = "dark"

	OnCloseAsk            = "ask"
	OnCloseMinimizeToTray = "minimize_to_tray"
	OnCloseExit           = "exit"

	defaultConcurrentTasks = 3
	maxConcurrentTasks     = 16
	defaultThreads         = 256
)

// Settings 保存用户可配置的应用设置（<dataDir>/config.json）。
type Settings struct {
	OutDir             string           `json:"out_dir"`
	ConcurrentTasks    int              `json:"concurrent_tasks"`
	SpeedTier          int              `json:"speed_tier"` // 0=标准(512), 1=输出(1024), 2=超载(3000)
	Threads            int              `json:"threads"`    // 回落基准并发（默认 256）
	ThreadsQuark       int              `json:"threads_quark"`
	ThreadsUC          int              `json:"threads_uc"`
	ThreadsAliyun      int              `json:"threads_aliyun"`
	ThreadsXunlei      int              `json:"threads_xunlei"`
	StrictVerify       bool             `json:"strict_verify"`
	AutoClean          bool             `json:"auto_clean"`
	UseSystemProxy     bool             `json:"use_system_proxy"`
	Theme              string           `json:"theme"`
	ActivePanKind      provider.PanKind `json:"active_pan_kind"`
	LastBrowsePanKind  provider.PanKind `json:"last_browse_pan_kind,omitempty"`
	ClipboardAutoParse bool             `json:"clipboard_auto_parse"`
	OnCloseAction      string           `json:"on_close_action"`
	MiniLeft           float64          `json:"mini_left,omitempty"`
	MiniTop            float64          `json:"mini_top,omitempty"`
	MiniPosSet         bool             `json:"mini_pos_set,omitempty"`
}

func defaultOutDir(dataDir string) string {
	if v := strings.TrimSpace(os.Getenv("GEZI_DOWNLOAD_DIR")); v != "" {
		return v
	}
	return filepath.Join(dataDir, "downloads")
}

// DefaultSettings 返回绑定到 dataDir 的安全默认配置。
func DefaultSettings(dataDir string) Settings {
	outDir := defaultOutDir(dataDir)
	return Settings{
		OutDir:             outDir,
		ConcurrentTasks:    defaultConcurrentTasks,
		SpeedTier:          int(budget.TierStandard),
		Threads:            defaultThreads,
		StrictVerify:       false,
		AutoClean:          true,
		UseSystemProxy:     false,
		Theme:              ThemeSystem,
		ActivePanKind:      provider.PanQuark,
		ClipboardAutoParse: true,
		OnCloseAction:      OnCloseAsk,
	}
}

// Normalize 规整越界字段并补齐缺省值。
func (s *Settings) Normalize(dataDir string) {
	if strings.TrimSpace(s.OutDir) == "" {
		s.OutDir = defaultOutDir(dataDir)
	}
	if s.ConcurrentTasks <= 0 {
		s.ConcurrentTasks = defaultConcurrentTasks
	}
	if s.ConcurrentTasks > maxConcurrentTasks {
		s.ConcurrentTasks = maxConcurrentTasks
	}
	tier := budget.NormalizeTier(budget.SpeedTier(s.SpeedTier))
	s.SpeedTier = int(tier)
	if s.Threads <= 0 {
		s.Threads = defaultThreads
	}
	if s.Threads > budget.MaxRealConcurrency {
		s.Threads = budget.MaxRealConcurrency
	}
	s.ThreadsQuark = clampOptionalThreads(s.ThreadsQuark, tier)
	s.ThreadsUC = clampOptionalThreads(s.ThreadsUC, tier)
	s.ThreadsAliyun = clampOptionalThreads(s.ThreadsAliyun, tier)
	s.ThreadsXunlei = clampOptionalThreads(s.ThreadsXunlei, tier)

	switch strings.ToLower(strings.TrimSpace(s.Theme)) {
	case ThemeLight:
		s.Theme = ThemeLight
	case ThemeDark:
		s.Theme = ThemeDark
	default:
		s.Theme = ThemeSystem
	}
	switch strings.ToLower(strings.TrimSpace(s.OnCloseAction)) {
	case OnCloseMinimizeToTray:
		s.OnCloseAction = OnCloseMinimizeToTray
	case OnCloseExit:
		s.OnCloseAction = OnCloseExit
	default:
		s.OnCloseAction = OnCloseAsk
	}
	if !s.ActivePanKind.Valid() {
		s.ActivePanKind = provider.PanQuark
	}
	if s.LastBrowsePanKind != "" && !s.LastBrowsePanKind.Valid() {
		s.LastBrowsePanKind = ""
	}
}

// ThreadsFor 计算指定网盘当前生效的单文件目标并发数（per-pan 覆盖 -> Threads 基准 -> 受档位与网盘上限约束）。
func (s Settings) ThreadsFor(kind provider.PanKind) int {
	tier := budget.NormalizeTier(budget.SpeedTier(s.SpeedTier))
	override := 0
	switch kind {
	case provider.PanQuark:
		override = s.ThreadsQuark
	case provider.PanUC:
		override = s.ThreadsUC
	case provider.PanAliyun:
		override = s.ThreadsAliyun
	case provider.PanXunlei:
		override = s.ThreadsXunlei
	}
	want := override
	if want <= 0 {
		want = s.Threads
	}
	if want <= 0 {
		want = defaultThreads
	}
	// 受各网盘实测物理上限与当前性能档位天花板约束
	panCap := budget.DefaultPanBudget(kind)
	tierCap := budget.TierCeiling(tier)
	// 夸克在输出/超载档允许突破默认 512 上探至档位天花板；其余网盘按各自安全预算封顶
	effectiveMax := panCap
	if kind == provider.PanQuark && tierCap > effectiveMax {
		effectiveMax = tierCap
	}
	if effectiveMax > tierCap {
		effectiveMax = tierCap
	}
	if want > effectiveMax {
		want = effectiveMax
	}
	if want < 1 {
		want = 1
	}
	return want
}

func clampOptionalThreads(v int, tier budget.SpeedTier) int {
	if v <= 0 {
		return 0
	}
	return budget.ClampThreads(v, tier)
}

// SettingsStore 线程安全地管理 <dataDir>/config.json。
type SettingsStore struct {
	mu      sync.Mutex
	dataDir string
	path    string
	current Settings
}

// NewSettingsStore 创建配置管理器并立即加载（若不存在则使用默认值，若损坏则留档后回落默认值）。
func NewSettingsStore(dataDir string) (*SettingsStore, error) {
	dir := strings.TrimSpace(dataDir)
	if dir == "" {
		return nil, errors.New("appstore: dataDir must not be empty")
	}
	absDir, err := filepath.Abs(dir)
	if err != nil {
		return nil, fmt.Errorf("appstore: resolve dataDir: %w", err)
	}
	st := &SettingsStore{
		dataDir: absDir,
		path:    filepath.Join(absDir, "config.json"),
		current: DefaultSettings(absDir),
	}
	st.loadLocked()
	return st, nil
}

// Path 返回配置文件完整路径。
func (st *SettingsStore) Path() string { return st.path }

// Get 返回当前配置副本。
func (st *SettingsStore) Get() Settings {
	st.mu.Lock()
	defer st.mu.Unlock()
	return st.current
}

// Save 规整并原子保存配置到磁盘（0600）。
func (st *SettingsStore) Save(s Settings) (Settings, error) {
	st.mu.Lock()
	defer st.mu.Unlock()

	s.Normalize(st.dataDir)
	if err := writeAtomicJSON(st.path, s); err != nil {
		return st.current, err
	}
	st.current = s
	return s, nil
}

// Update 在持锁状态下读取-修改-保存配置，避免并发写入丢变更。
func (st *SettingsStore) Update(fn func(*Settings)) (Settings, error) {
	st.mu.Lock()
	defer st.mu.Unlock()

	next := st.current
	if fn != nil {
		fn(&next)
	}
	next.Normalize(st.dataDir)
	if err := writeAtomicJSON(st.path, next); err != nil {
		return st.current, err
	}
	st.current = next
	return next, nil
}

func (st *SettingsStore) loadLocked() {
	raw, err := os.ReadFile(st.path)
	if err != nil {
		st.current = DefaultSettings(st.dataDir)
		return
	}
	// 先用默认值打底，保证老配置缺少 auto_clean 时仍默认 true，而显式 false 会被覆盖
	s := DefaultSettings(st.dataDir)
	if err := json.Unmarshal(raw, &s); err != nil {
		_ = quarantineBroken(st.path)
		st.current = DefaultSettings(st.dataDir)
		return
	}
	s.Normalize(st.dataDir)
	st.current = s
}
