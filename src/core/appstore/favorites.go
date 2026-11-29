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
	"sort"
	"strings"
	"sync"
	"time"

	"gezi/core/secret"
	"gezi/provider"
)

const maxFavorites = 200

// FavoriteEntry 描述一条用户收藏（整条分享链接或分享内的具体文件）。
type FavoriteEntry struct {
	PanKind    provider.PanKind `json:"pan_kind"`
	ShareID    string           `json:"share_id"`
	Passcode   string           `json:"passcode,omitempty"`
	StartFID   string           `json:"start_fid,omitempty"`
	URL        string           `json:"url,omitempty"`
	Name       string           `json:"name"`
	IsFile     bool             `json:"is_file"`
	RelDir     string           `json:"rel_dir,omitempty"`
	FID        string           `json:"fid,omitempty"`
	Validity   int              `json:"validity,omitempty"` // 0=未知, 1=有效, 2=失效
	ValidityAt string           `json:"validity_at,omitempty"`
	Time       string           `json:"time"`
	TimeUnix   int64            `json:"time_unix"`
}

// ValidityKey 返回同一分享共享的有效性缓存键。
func (f FavoriteEntry) ValidityKey() string {
	return FavoriteValidityKey(f.PanKind, f.ShareID)
}

// FavoriteValidityKey 构造收藏有效性缓存键。
func FavoriteValidityKey(kind provider.PanKind, shareID string) string {
	return string(kind) + "|" + shareID
}

type favoriteFile struct {
	Items []FavoriteEntry `json:"items"`
}

// FavoriteStore 线程安全地管理 <dataDir>/favorites.json（独立于历史与任务状态存储）。
type FavoriteStore struct {
	mu        sync.Mutex
	path      string
	protector *secret.Protector
}

// NewFavoriteStore 创建收藏存储（protector 可选；传入时自动加密落盘提取码）。
func NewFavoriteStore(dataDir string, protector *secret.Protector) (*FavoriteStore, error) {
	dir := strings.TrimSpace(dataDir)
	if dir == "" {
		return nil, errors.New("appstore: dataDir must not be empty")
	}
	absDir, err := filepath.Abs(dir)
	if err != nil {
		return nil, fmt.Errorf("appstore: resolve dataDir: %w", err)
	}
	return &FavoriteStore{
		path:      filepath.Join(absDir, "favorites.json"),
		protector: protector,
	}, nil
}

// Path 返回收藏文件路径。
func (f *FavoriteStore) Path() string { return f.path }

// GetAll 返回全部收藏（按收藏时间正序）。
func (f *FavoriteStore) GetAll() []FavoriteEntry {
	f.mu.Lock()
	defer f.mu.Unlock()
	st := f.loadLocked()
	sort.Slice(st.Items, func(i, j int) bool {
		return st.Items[i].TimeUnix < st.Items[j].TimeUnix
	})
	return st.Items
}

// Count 返回收藏数量。
func (f *FavoriteStore) Count() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.loadLocked().Items)
}

// Add 新增一条收藏（同 PanKind + ShareID + IsFile + RelDir + Name 去重，返回 added=true 表示新加入）。
func (f *FavoriteStore) Add(entry FavoriteEntry) (bool, error) {
	if strings.TrimSpace(entry.ShareID) == "" {
		return false, nil
	}
	if !entry.PanKind.Valid() {
		entry.PanKind = provider.PanQuark
	}

	f.mu.Lock()
	defer f.mu.Unlock()

	st := f.loadLocked()
	for _, it := range st.Items {
		if sameFavorite(it, entry) {
			return false, nil
		}
	}
	now := time.Now()
	if entry.Time == "" {
		entry.Time = now.Format("2006-01-02 15:04:05")
	}
	if entry.TimeUnix == 0 {
		entry.TimeUnix = now.UnixNano()
	}
	st.Items = append(st.Items, entry)
	if len(st.Items) > maxFavorites {
		sort.Slice(st.Items, func(i, j int) bool {
			return st.Items[i].TimeUnix < st.Items[j].TimeUnix
		})
		st.Items = st.Items[len(st.Items)-maxFavorites:]
	}
	return true, f.saveLocked(st)
}

// Remove 删除匹配的收藏条目。
func (f *FavoriteStore) Remove(entry FavoriteEntry) (bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()

	st := f.loadLocked()
	filtered := make([]FavoriteEntry, 0, len(st.Items))
	removed := false
	for _, it := range st.Items {
		if sameFavorite(it, entry) {
			removed = true
			continue
		}
		filtered = append(filtered, it)
	}
	if !removed {
		return false, nil
	}
	st.Items = filtered
	return true, f.saveLocked(st)
}

// Rename 修改指定收藏的展示名称（严格匹配原 Name 以避免误改同分享下其他条目）。
func (f *FavoriteStore) Rename(entry FavoriteEntry, newName string) (bool, error) {
	newName = strings.TrimSpace(newName)
	if newName == "" {
		return false, nil
	}
	f.mu.Lock()
	defer f.mu.Unlock()

	st := f.loadLocked()
	changed := false
	for i := range st.Items {
		if sameFavorite(st.Items[i], entry) {
			st.Items[i].Name = newName
			changed = true
		}
	}
	if !changed {
		return false, nil
	}
	return true, f.saveLocked(st)
}

// SetValidity 批量更新分享有效性结论（results 键为 FavoriteValidityKey）。
func (f *FavoriteStore) SetValidity(results map[string]int) error {
	if len(results) == 0 {
		return nil
	}
	f.mu.Lock()
	defer f.mu.Unlock()

	st := f.loadLocked()
	now := time.Now().Format("2006-01-02 15:04:05")
	changed := false
	for i := range st.Items {
		v, ok := results[st.Items[i].ValidityKey()]
		if !ok {
			continue
		}
		if st.Items[i].Validity == v && st.Items[i].ValidityAt != "" {
			continue
		}
		st.Items[i].Validity = v
		st.Items[i].ValidityAt = now
		changed = true
	}
	if !changed {
		return nil
	}
	return f.saveLocked(st)
}

// Clear 清空全部收藏。
func (f *FavoriteStore) Clear() error {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.saveLocked(favoriteFile{})
}

func sameFavorite(a, b FavoriteEntry) bool {
	return a.PanKind == b.PanKind &&
		a.ShareID == b.ShareID &&
		a.IsFile == b.IsFile &&
		a.RelDir == b.RelDir &&
		a.Name == b.Name
}

func (f *FavoriteStore) loadLocked() favoriteFile {
	raw, err := os.ReadFile(f.path)
	if err != nil {
		return favoriteFile{}
	}
	var st favoriteFile
	if err := json.Unmarshal(raw, &st); err != nil {
		_ = quarantineBroken(f.path)
		return favoriteFile{}
	}
	if f.protector != nil {
		for i := range st.Items {
			if st.Items[i].Passcode != "" {
				if plain, ok := f.protector.Unprotect(st.Items[i].Passcode); ok {
					st.Items[i].Passcode = plain
				} else {
					st.Items[i].Passcode = ""
				}
			}
		}
	}
	return st
}

func (f *FavoriteStore) saveLocked(st favoriteFile) error {
	disk := favoriteFile{Items: make([]FavoriteEntry, len(st.Items))}
	copy(disk.Items, st.Items)
	if f.protector != nil {
		for i := range disk.Items {
			if disk.Items[i].Passcode == "" {
				continue
			}
			enc, err := f.protector.Protect(disk.Items[i].Passcode)
			if err != nil {
				return fmt.Errorf("appstore: encrypt favorite passcode: %w", err)
			}
			disk.Items[i].Passcode = enc
		}
	}
	return writeAtomicJSON(f.path, disk)
}
