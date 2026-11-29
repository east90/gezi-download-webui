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
	"time"

	"gezi/core/secret"
	"gezi/provider"
)

const (
	maxHistoryRecords = 200
	maxShareHistory   = 50
)

// DownloadRecord 表示一条已完成/终态的下载历史记录。
type DownloadRecord struct {
	Name     string           `json:"name"`
	Size     int64            `json:"size"`
	SizeText string           `json:"size_text,omitempty"`
	Path     string           `json:"path"`
	PanKind  provider.PanKind `json:"pan_kind,omitempty"`
	Status   string           `json:"status"`
	Time     string           `json:"time"`
}

// ShareHistoryEntry 表示一条最近解析过的分享记录（支持置顶与有效性结论缓存）。
type ShareHistoryEntry struct {
	PwdID      string           `json:"pwd_id"`
	Passcode   string           `json:"passcode,omitempty"`
	StartFID   string           `json:"start_fid"`
	Name       string           `json:"name"`
	IsFolder   bool             `json:"is_folder"`
	PanKind    provider.PanKind `json:"pan_kind"`
	Pinned     bool             `json:"pinned,omitempty"`
	Validity   int              `json:"validity,omitempty"` // 0=未知, 1=有效, 2=失效
	ValidityAt string           `json:"validity_at,omitempty"`
	Time       string           `json:"time"`
}

type historyFile struct {
	Records []DownloadRecord    `json:"records"`
	Shares  []ShareHistoryEntry `json:"shares"`
}

// HistoryStore 管理 <dataDir>/history.json（含下载历史与分享解析历史）。
type HistoryStore struct {
	mu        sync.Mutex
	path      string
	protector *secret.Protector
}

// NewHistoryStore 创建历史记录存储（protector 可选；传入时自动加密落盘分享提取码）。
func NewHistoryStore(dataDir string, protector *secret.Protector) (*HistoryStore, error) {
	dir := strings.TrimSpace(dataDir)
	if dir == "" {
		return nil, errors.New("appstore: dataDir must not be empty")
	}
	absDir, err := filepath.Abs(dir)
	if err != nil {
		return nil, fmt.Errorf("appstore: resolve dataDir: %w", err)
	}
	return &HistoryStore{
		path:      filepath.Join(absDir, "history.json"),
		protector: protector,
	}, nil
}

// Path 返回历史文件路径。
func (h *HistoryStore) Path() string { return h.path }

// GetHistory 返回下载历史（新的在前）。
func (h *HistoryStore) GetHistory() []DownloadRecord {
	h.mu.Lock()
	defer h.mu.Unlock()
	st := h.loadLocked()
	out := make([]DownloadRecord, len(st.Records))
	for i := range st.Records {
		out[i] = st.Records[len(st.Records)-1-i]
	}
	return out
}

// AddHistory 追加一条下载历史（超出 200 条淘汰最旧记录）。
func (h *HistoryStore) AddHistory(rec DownloadRecord) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	st := h.loadLocked()
	if rec.Time == "" {
		rec.Time = time.Now().Format("2006-01-02 15:04:05")
	}
	st.Records = append(st.Records, rec)
	if len(st.Records) > maxHistoryRecords {
		st.Records = st.Records[len(st.Records)-maxHistoryRecords:]
	}
	return h.saveLocked(st)
}

// ClearHistory 清空全部下载历史。
func (h *HistoryStore) ClearHistory() error {
	h.mu.Lock()
	defer h.mu.Unlock()
	st := h.loadLocked()
	st.Records = nil
	return h.saveLocked(st)
}

// GetShareHistory 返回分享解析历史（置顶项在最前，两段内部均按最新在前排序）。
func (h *HistoryStore) GetShareHistory() []ShareHistoryEntry {
	h.mu.Lock()
	defer h.mu.Unlock()
	st := h.loadLocked()
	pinned := make([]ShareHistoryEntry, 0, len(st.Shares))
	normal := make([]ShareHistoryEntry, 0, len(st.Shares))
	for i := len(st.Shares) - 1; i >= 0; i-- {
		if st.Shares[i].Pinned {
			pinned = append(pinned, st.Shares[i])
		} else {
			normal = append(normal, st.Shares[i])
		}
	}
	return append(pinned, normal...)
}

// AddShareHistory 记录一次分享解析（按 PanKind+PwdID 去重并保留原置顶状态）。
func (h *HistoryStore) AddShareHistory(entry ShareHistoryEntry) error {
	if strings.TrimSpace(entry.PwdID) == "" {
		return nil
	}
	if !entry.PanKind.Valid() {
		entry.PanKind = provider.PanQuark
	}
	if entry.StartFID == "" {
		entry.StartFID = "0"
	}
	h.mu.Lock()
	defer h.mu.Unlock()

	st := h.loadLocked()
	wasPinned := entry.Pinned
	filtered := make([]ShareHistoryEntry, 0, len(st.Shares)+1)
	for _, s := range st.Shares {
		if s.PwdID == entry.PwdID && s.PanKind == entry.PanKind {
			wasPinned = wasPinned || s.Pinned
			continue
		}
		filtered = append(filtered, s)
	}
	entry.Pinned = wasPinned
	if entry.Time == "" {
		entry.Time = time.Now().Format("2006-01-02 15:04:05")
	}
	filtered = append(filtered, entry)
	if len(filtered) > maxShareHistory {
		filtered = filtered[len(filtered)-maxShareHistory:]
	}
	st.Shares = filtered
	return h.saveLocked(st)
}

// SetSharePinned 置顶或取消置顶某条解析历史。
func (h *HistoryStore) SetSharePinned(kind provider.PanKind, pwdID string, pinned bool) error {
	if pwdID == "" {
		return nil
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	st := h.loadLocked()
	changed := false
	for i := range st.Shares {
		if st.Shares[i].PwdID == pwdID && (kind == "" || st.Shares[i].PanKind == kind) {
			st.Shares[i].Pinned = pinned
			changed = true
		}
	}
	if !changed {
		return nil
	}
	return h.saveLocked(st)
}

// SetShareValidity 批量更新解析历史的有效性探测结论（一次写盘）。
func (h *HistoryStore) SetShareValidity(results map[string]int) error {
	if len(results) == 0 {
		return nil
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	st := h.loadLocked()
	now := time.Now().Format("2006-01-02 15:04:05")
	changed := false
	for i := range st.Shares {
		v, ok := results[st.Shares[i].PwdID]
		if !ok {
			continue
		}
		if st.Shares[i].Validity == v && st.Shares[i].ValidityAt != "" {
			continue
		}
		st.Shares[i].Validity = v
		st.Shares[i].ValidityAt = now
		changed = true
	}
	if !changed {
		return nil
	}
	return h.saveLocked(st)
}

// RenameShareHistory 仅修改分享解析历史的展示名，不触碰标识字段。
func (h *HistoryStore) RenameShareHistory(kind provider.PanKind, pwdID, newName string) (bool, error) {
	newName = strings.TrimSpace(newName)
	if pwdID == "" || newName == "" {
		return false, nil
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	st := h.loadLocked()
	changed := false
	for i := range st.Shares {
		if st.Shares[i].PwdID == pwdID && (kind == "" || st.Shares[i].PanKind == kind) {
			st.Shares[i].Name = newName
			changed = true
		}
	}
	if !changed {
		return false, nil
	}
	return true, h.saveLocked(st)
}

// RemoveShareHistory 删除指定分享解析历史。
func (h *HistoryStore) RemoveShareHistory(kind provider.PanKind, pwdID string) error {
	if pwdID == "" {
		return nil
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	st := h.loadLocked()
	filtered := make([]ShareHistoryEntry, 0, len(st.Shares))
	for _, s := range st.Shares {
		if s.PwdID == pwdID && (kind == "" || s.PanKind == kind) {
			continue
		}
		filtered = append(filtered, s)
	}
	st.Shares = filtered
	return h.saveLocked(st)
}

// ClearShareHistory 清空全部分享解析历史。
func (h *HistoryStore) ClearShareHistory() error {
	h.mu.Lock()
	defer h.mu.Unlock()
	st := h.loadLocked()
	st.Shares = nil
	return h.saveLocked(st)
}

func (h *HistoryStore) loadLocked() historyFile {
	raw, err := os.ReadFile(h.path)
	if err != nil {
		return historyFile{}
	}
	var st historyFile
	if err := json.Unmarshal(raw, &st); err != nil {
		_ = quarantineBroken(h.path)
		return historyFile{}
	}
	if h.protector != nil {
		for i := range st.Shares {
			if st.Shares[i].Passcode != "" {
				if plain, ok := h.protector.Unprotect(st.Shares[i].Passcode); ok {
					st.Shares[i].Passcode = plain
				} else {
					st.Shares[i].Passcode = ""
				}
			}
		}
	}
	return st
}

func (h *HistoryStore) saveLocked(st historyFile) error {
	disk := historyFile{
		Records: st.Records,
		Shares:  make([]ShareHistoryEntry, len(st.Shares)),
	}
	copy(disk.Shares, st.Shares)
	if h.protector != nil {
		for i := range disk.Shares {
			if disk.Shares[i].Passcode == "" {
				continue
			}
			enc, err := h.protector.Protect(disk.Shares[i].Passcode)
			if err != nil {
				return fmt.Errorf("appstore: encrypt share passcode: %w", err)
			}
			disk.Shares[i].Passcode = enc
		}
	}
	return writeAtomicJSON(h.path, disk)
}
