// GeZi-Web —— 多网盘高并发下载器
// Copyright (C) 2026  GeZi contributors
// SPDX-License-Identifier: AGPL-3.0-or-later

// Package logstore 提供线程安全的内存环形日志缓冲与 <dataDir>/logs/gezi.log 落盘记录。
// 所有日志在写入内存与磁盘前均强制经过 redact.Redact 脱敏。
package logstore

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"gezi/core/redact"
)

const (
	// DefaultCapacity 默认内存环形缓冲条数。
	DefaultCapacity = 2000

	logDirName  = "logs"
	logFileName = "gezi.log"
)

// Level 日志级别。
type Level string

const (
	LevelInfo   Level = "INFO"
	LevelWarn   Level = "WARN"
	LevelError  Level = "ERROR"
	LevelDetail Level = "DETAIL"
)

// Entry 单条已脱敏的运行日志。
type Entry struct {
	Seq     uint64    `json:"seq"`
	Time    time.Time `json:"time"`
	Level   Level     `json:"level"`
	Message string    `json:"message"`
}

// FormatLine 格式化为单行落盘文本。
func (e Entry) FormatLine() string {
	return fmt.Sprintf("%s [%s] %s", e.Time.Format("2006-01-02 15:04:05.000"), e.Level, e.Message)
}

// Store 线程安全的内存环形缓冲 + 文件落盘日志器。
type Store struct {
	mu       sync.RWMutex
	ring     []Entry
	cap      int
	head     int // 下一次写入槽位
	count    int // 当前已存条数（<= cap）
	seq      uint64
	filePath string
	file     *os.File
	closed   bool

	subMu  sync.RWMutex
	nextID uint64
	subs   map[uint64]func(Entry)
}

// New 创建日志存储器。日志文件固定写入 <dataDir>/logs/gezi.log（权限 0600）。
// capacity <= 0 时使用 DefaultCapacity。
func New(dataDir string, capacity int) (*Store, error) {
	dir := strings.TrimSpace(dataDir)
	if dir == "" {
		return nil, errors.New("logstore: dataDir must not be empty")
	}
	if capacity <= 0 {
		capacity = DefaultCapacity
	}

	absDir, err := filepath.Abs(dir)
	if err != nil {
		return nil, fmt.Errorf("logstore: resolve dataDir: %w", err)
	}
	logsDir := filepath.Join(absDir, logDirName)
	if err := os.MkdirAll(logsDir, 0o700); err != nil {
		return nil, fmt.Errorf("logstore: create logs dir: %w", err)
	}

	filePath := filepath.Join(logsDir, logFileName)
	f, err := os.OpenFile(filePath, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		return nil, fmt.Errorf("logstore: open log file: %w", err)
	}
	_ = f.Chmod(0o600)

	return &Store{
		ring:     make([]Entry, capacity),
		cap:      capacity,
		filePath: filePath,
		file:     f,
		subs:     make(map[uint64]func(Entry)),
	}, nil
}

// FilePath 返回落盘日志文件路径。
func (s *Store) FilePath() string {
	return s.filePath
}

// Append 写入一条指定级别的日志（强制脱敏）。
func (s *Store) Append(level Level, message string) Entry {
	if level == "" {
		level = LevelInfo
	}
	sanitized := redact.Redact(message)
	// 单行规整，避免日志注入换行伪造记录
	sanitized = strings.ReplaceAll(sanitized, "\r\n", " ")
	sanitized = strings.ReplaceAll(sanitized, "\n", " ")
	sanitized = strings.ReplaceAll(sanitized, "\r", " ")

	s.mu.Lock()
	s.seq++
	entry := Entry{
		Seq:     s.seq,
		Time:    time.Now(),
		Level:   level,
		Message: sanitized,
	}

	s.ring[s.head] = entry
	s.head = (s.head + 1) % s.cap
	if s.count < s.cap {
		s.count++
	}

	if !s.closed && s.file != nil {
		_, _ = s.file.WriteString(entry.FormatLine() + "\n")
	}
	s.mu.Unlock()

	s.notify(entry)
	return entry
}

// Info 写入 INFO 级别日志。
func (s *Store) Info(message string) Entry {
	return s.Append(LevelInfo, message)
}

// Warn 写入 WARN 级别日志。
func (s *Store) Warn(message string) Entry {
	return s.Append(LevelWarn, message)
}

// Error 写入 ERROR 级别日志。
func (s *Store) Error(message string) Entry {
	return s.Append(LevelError, message)
}

// Detail 写入 DETAIL 级别日志。
func (s *Store) Detail(message string) Entry {
	return s.Append(LevelDetail, message)
}

// Recent 返回按时间升序排列的最近 limit 条日志；limit <= 0 返回缓冲中全部日志。
func (s *Store) Recent(limit int) []Entry {
	s.mu.RLock()
	defer s.mu.RUnlock()

	if s.count == 0 {
		return nil
	}
	n := s.count
	if limit > 0 && limit < n {
		n = limit
	}

	out := make([]Entry, n)
	// 最旧的一条位置
	oldest := (s.head - s.count + s.cap) % s.cap
	start := (oldest + (s.count - n)) % s.cap
	for i := 0; i < n; i++ {
		out[i] = s.ring[(start+i)%s.cap]
	}
	return out
}

// Subscribe 注册日志推送回调，返回取消订阅函数。
func (s *Store) Subscribe(fn func(Entry)) func() {
	if fn == nil {
		return func() {}
	}
	s.subMu.Lock()
	s.nextID++
	id := s.nextID
	s.subs[id] = fn
	s.subMu.Unlock()

	return func() {
		s.subMu.Lock()
		delete(s.subs, id)
		s.subMu.Unlock()
	}
}

func (s *Store) notify(e Entry) {
	s.subMu.RLock()
	if len(s.subs) == 0 {
		s.subMu.RUnlock()
		return
	}
	callbacks := make([]func(Entry), 0, len(s.subs))
	for _, fn := range s.subs {
		callbacks = append(callbacks, fn)
	}
	s.subMu.RUnlock()

	for _, fn := range callbacks {
		fn(e)
	}
}

// Clear 清空内存环形日志缓冲并截断磁盘日志文件（保留 0600 权限）。
func (s *Store) Clear() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	for i := range s.ring {
		s.ring[i] = Entry{}
	}
	s.head = 0
	s.count = 0
	if !s.closed && s.file != nil {
		_ = s.file.Close()
		f, err := os.OpenFile(s.filePath, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
		if err != nil {
			s.file = nil
			return err
		}
		_ = f.Chmod(0o600)
		s.file = f
	}
	return nil
}

// Close 刷新并关闭底层日志文件句柄。幂等。
func (s *Store) Close() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return nil
	}
	s.closed = true
	if s.file != nil {
		_ = s.file.Sync()
		err := s.file.Close()
		s.file = nil
		return err
	}
	return nil
}
