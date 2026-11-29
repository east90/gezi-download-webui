// GeZi-Web —— 多网盘高并发下载器
// Copyright (C) 2026  GeZi contributors
// SPDX-License-Identifier: AGPL-3.0-or-later

package engine

import (
	"errors"
	"fmt"
	"hash/fnv"
	"os"
	"path/filepath"
	"strings"
	"sync"
)

const (
	// PendingDeleteSuffix 取消或删除失败时的临时标记后缀（对齐 PartsPaths.cs）。
	PendingDeleteSuffix = ".gezi-deleting"
	// ResumeExtension 续传状态文件后缀。
	ResumeExtension = ".geziresume"
)

// ErrStorageClosed 表示存储句柄已关闭后仍被写入。
var ErrStorageClosed = errors.New("engine: storage already closed")

// SharedFileStorage 提供基于 POSIX pwrite (os.File.WriteAt) 的并发无锁随机偏移共写存储。
//
// 并发模型：
//   - WriteAt 仅持读锁（RLock），数百路下载协程可真正并发地向互不重叠的偏移执行 pwrite；
//   - EnsureLength / Sync / Close 持写锁（Lock），确保关闭瞬间无在途写入竞态。
type SharedFileStorage struct {
	mu     sync.RWMutex
	path   string
	file   *os.File
	closed bool
}

// OpenSharedFileStorage 打开或创建目标下载文件（自动创建父目录）。
func OpenSharedFileStorage(destPath string) (*SharedFileStorage, error) {
	if strings.TrimSpace(destPath) == "" {
		return nil, errors.New("engine: destPath must not be empty")
	}
	dir := filepath.Dir(destPath)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, fmt.Errorf("engine: create dest parent dir: %w", err)
	}
	f, err := os.OpenFile(destPath, os.O_CREATE|os.O_RDWR, 0o644)
	if err != nil {
		return nil, fmt.Errorf("engine: open dest file: %w", err)
	}
	return &SharedFileStorage{
		path: destPath,
		file: f,
	}, nil
}

// Path 返回目标文件路径。
func (s *SharedFileStorage) Path() string { return s.path }

// EnsureLength 在首秒将文件预分配到完整长度（若当前尺寸不足），
// 使 VLC / mpv 等播放器拿到尾部 moov 后立即可播（对齐 SharedFileStorage.EnsureLength）。
func (s *SharedFileStorage) EnsureLength(totalBytes int64) error {
	if totalBytes <= 0 {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed || s.file == nil {
		return ErrStorageClosed
	}
	info, err := s.file.Stat()
	if err != nil {
		return fmt.Errorf("engine: stat dest file: %w", err)
	}
	if info.Size() >= totalBytes {
		return nil
	}
	if err := s.file.Truncate(totalBytes); err != nil {
		return fmt.Errorf("engine: preallocate %d bytes: %w", totalBytes, err)
	}
	return nil
}

// TruncateExact 精确调整文件长度（例如单流降级重下时截断旧内容）。
func (s *SharedFileStorage) TruncateExact(size int64) error {
	if size < 0 {
		size = 0
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed || s.file == nil {
		return ErrStorageClosed
	}
	return s.file.Truncate(size)
}

// WriteAt 在指定偏移并发写入数据（底层走 POSIX pwrite，不共享文件指针偏移，无写锁竞争）。
func (s *SharedFileStorage) WriteAt(offset int64, p []byte) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	if s.closed || s.file == nil {
		return 0, ErrStorageClosed
	}
	return s.file.WriteAt(p, offset)
}

// Sync 将已写入的页缓存刷新到持久化存储（暂停与完成时调用）。
func (s *SharedFileStorage) Sync() error {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if s.closed || s.file == nil {
		return ErrStorageClosed
	}
	return s.file.Sync()
}

// Size 返回目标文件当前在磁盘上的字节长度。
func (s *SharedFileStorage) Size() (int64, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if s.closed || s.file == nil {
		return 0, ErrStorageClosed
	}
	info, err := s.file.Stat()
	if err != nil {
		return 0, err
	}
	return info.Size(), nil
}

// Close 幂等关闭文件句柄。
func (s *SharedFileStorage) Close() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return nil
	}
	s.closed = true
	if s.file == nil {
		return nil
	}
	err := s.file.Close()
	s.file = nil
	return err
}

// ResumePath 推导某个目标文件对应的 .geziresume 快照路径。
//   - 当 resumeDir 非空（推荐默认：<dataDir>/resume）时，返回 <resumeDir>/<slug>_<fnv64>.geziresume，
//     让用户的 downloads/ 目录保持绝对洁净、零附属文件；
//   - 当 resumeDir 为空时，回退至与目标文件同级的 <destPath>.geziresume。
func ResumePath(resumeDir, destPath string) string {
	dir := strings.TrimSpace(resumeDir)
	if dir == "" {
		return destPath + ResumeExtension
	}
	absDest, err := filepath.Abs(destPath)
	if err != nil {
		absDest = destPath
	}
	slug := safeResumeSlug(filepath.Base(destPath))
	h := fnv.New64a()
	_, _ = h.Write([]byte(absDest))
	name := fmt.Sprintf("%s_%016x%s", slug, h.Sum64(), ResumeExtension)
	return filepath.Join(dir, name)
}

// CleanupArtifacts 在「取消任务」时彻底清除目标文件与全部续传/待删残骸（取消即清理铁律）。
// 暂停场景严禁调用本函数。
func CleanupArtifacts(destPath, resumeDir string) {
	candidates := make([]string, 0, 5)
	if destPath != "" {
		candidates = append(candidates,
			destPath,
			destPath+PendingDeleteSuffix,
			destPath+ResumeExtension,
			destPath+ResumeExtension+PendingDeleteSuffix,
		)
	}
	if resumeDir != "" && destPath != "" {
		rp := ResumePath(resumeDir, destPath)
		candidates = append(candidates, rp, rp+PendingDeleteSuffix)
	}
	seen := make(map[string]struct{}, len(candidates))
	for _, p := range candidates {
		if p == "" {
			continue
		}
		if _, dup := seen[p]; dup {
			continue
		}
		seen[p] = struct{}{}
		_ = os.Remove(p)
	}
}

func safeResumeSlug(name string) string {
	if strings.TrimSpace(name) == "" {
		return "file"
	}
	var b strings.Builder
	for _, r := range name {
		if r < 0x20 || r == 0x7F ||
			r == '/' || r == '\\' || r == ':' || r == '*' ||
			r == '?' || r == '"' || r == '<' || r == '>' || r == '|' {
			b.WriteByte('_')
			continue
		}
		b.WriteRune(r)
	}
	s := strings.Trim(strings.TrimSpace(b.String()), ". ")
	runes := []rune(s)
	if len(runes) > 40 {
		s = string(runes[:40])
		s = strings.Trim(strings.TrimSpace(s), ". ")
	}
	if s == "" {
		return "file"
	}
	return s
}
