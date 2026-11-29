// GeZi-Web —— 多网盘高并发下载器
// Copyright (C) 2026  GeZi contributors
// SPDX-License-Identifier: AGPL-3.0-or-later

package engine

import (
	"encoding/base64"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"gezi/provider"
)

const (
	resumeMagic         = "GZRESUME"
	ResumeFormatVersion = 1
	DefaultMaxGapBytes  = int64(16 * 1024 * 1024)
)

// BuildSourceKey 构造本地源文件指纹：<size|?>|<panKind>|<fid>（对照 SourceKey.cs）。
// 用于防止不同来源的同名同尺寸文件误用旧续传进度，拼出“长度对、内容坏”的损坏文件。
func BuildSourceKey(size int64, kind provider.PanKind, fid string) string {
	sizePart := "?"
	if size > 0 {
		sizePart = strconv.FormatInt(size, 10)
	}
	return sizePart + "|" + string(kind) + "|" + fid
}

// ResumeChunk 表示续传分片表中的单个区间 [Start, End] 及已可靠落盘的字节数 Position。
type ResumeChunk struct {
	Start    int64
	End      int64
	Position int64
}

// Length 返回本分片覆盖的总字节数（含首尾）。
func (c ResumeChunk) Length() int64 {
	if c.End < c.Start {
		return 0
	}
	return c.End - c.Start + 1
}

// IsComplete 返回该分片是否已完整落盘。
func (c ResumeChunk) IsComplete() bool {
	l := c.Length()
	return l > 0 && c.Position >= l
}

// ResumeState 表示一次下载任务的完整续传状态快照（对照 IResumeStore.cs）。
type ResumeState struct {
	Version    int
	TotalBytes int64
	Validator  string
	SourceKey  string
	SavedAtUTC time.Time
	Chunks     []ResumeChunk
}

// ReceivedBytes 返回全部已落盘字节总和。
func (s *ResumeState) ReceivedBytes() int64 {
	if s == nil {
		return 0
	}
	var sum int64
	for _, c := range s.Chunks {
		if c.Position > 0 {
			sum += c.Position
		}
	}
	return sum
}

// IsUsable 严格校验分片表是否完整可用：
// 版本号为 1、TotalBytes > 0、按 Start 升序且首尾无缝覆盖 [0, TotalBytes)、
// 且每片均满足 0 <= Position <= Length（即 Start <= Start+Position <= End+1）。
// 任何一项不满足都宁可作废重下，绝不拼出坏文件。
func (s *ResumeState) IsUsable() bool {
	if s == nil || s.Version != ResumeFormatVersion || s.TotalBytes <= 0 || len(s.Chunks) == 0 {
		return false
	}
	var expected int64
	for _, c := range s.Chunks {
		length := c.Length()
		if length <= 0 || c.Start != expected {
			return false
		}
		if c.Position < 0 || c.Position > length {
			return false
		}
		expected = c.End + 1
	}
	return expected == s.TotalBytes
}

// CoversAll 检查分片表是否覆盖首尾 [0, TotalBytes-1]（允许中间有可补齐的小空洞）。
func (s *ResumeState) CoversAll() bool {
	if s == nil || s.Version != ResumeFormatVersion || s.TotalBytes <= 0 || len(s.Chunks) == 0 {
		return false
	}
	minStart := int64(1<<62 - 1)
	maxEnd := int64(-1)
	for _, c := range s.Chunks {
		length := c.Length()
		if length <= 0 || c.Start < 0 || c.Position < 0 || c.Position > length {
			return false
		}
		if c.Start < minStart {
			minStart = c.Start
		}
		if c.End > maxEnd {
			maxEnd = c.End
		}
	}
	return minStart == 0 && maxEnd == s.TotalBytes-1
}

// NormalizeGaps 合并相邻/重叠分片并修补 <= maxGapBytes 的小空洞（对照 ResumeState.NormalizeGaps）。
// 只把前一片延伸跨过空洞而不吞并后一片，且 Position 只保留空洞前已完成部分。
func (s *ResumeState) NormalizeGaps(maxGapBytes int64) int {
	if s == nil || len(s.Chunks) < 2 {
		return 0
	}
	if maxGapBytes <= 0 {
		maxGapBytes = DefaultMaxGapBytes
	}

	sorted := make([]ResumeChunk, len(s.Chunks))
	copy(sorted, s.Chunks)
	sort.Slice(sorted, func(i, j int) bool {
		if sorted[i].Start != sorted[j].Start {
			return sorted[i].Start < sorted[j].Start
		}
		return sorted[i].End < sorted[j].End
	})

	merged := make([]ResumeChunk, 0, len(sorted))
	filled := 0
	for i, c := range sorted {
		if i == 0 {
			merged = append(merged, c)
			continue
		}
		prev := &merged[len(merged)-1]
		expect := prev.End + 1
		if c.Start <= expect {
			if c.End > prev.End {
				// 若出现重叠且前片未完全写满，只保留连续安全边界
				overlap := expect - c.Start
				newDone := prev.Position
				if prev.Position >= prev.Length() {
					cRemDone := c.Position - overlap
					if cRemDone > 0 {
						newDone += cRemDone
					}
				}
				prev.End = c.End
				if newDone > prev.Length() {
					newDone = prev.Length()
				}
				prev.Position = newDone
			}
			continue
		}
		gap := c.Start - expect
		if gap <= maxGapBytes {
			prevLenBefore := prev.Length()
			prev.End = c.Start - 1
			if prev.Position > prevLenBefore {
				prev.Position = prevLenBefore
			}
			filled++
			merged = append(merged, c)
			continue
		}
		merged = append(merged, c)
	}
	if filled > 0 || len(merged) != len(s.Chunks) {
		s.Chunks = merged
	}
	return filled
}

// FillGapsWithPendingChunks 将分片表中的所有空洞补入 Position=0 的待下载分片，使全区间无遗漏。
func (s *ResumeState) FillGapsWithPendingChunks() int {
	if s == nil || len(s.Chunks) == 0 {
		return 0
	}
	sorted := make([]ResumeChunk, len(s.Chunks))
	copy(sorted, s.Chunks)
	sort.Slice(sorted, func(i, j int) bool {
		if sorted[i].Start != sorted[j].Start {
			return sorted[i].Start < sorted[j].Start
		}
		return sorted[i].End < sorted[j].End
	})

	out := make([]ResumeChunk, 0, len(sorted)+4)
	inserted := 0
	var expect int64
	for _, c := range sorted {
		if c.Start > expect {
			out = append(out, ResumeChunk{Start: expect, End: c.Start - 1, Position: 0})
			inserted++
		}
		out = append(out, c)
		if next := c.End + 1; next > expect {
			expect = next
		}
	}
	if inserted > 0 {
		s.Chunks = out
	}
	return inserted
}

// FileResumeStore 将续传状态以紧凑可读的 GZRESUME 1 文本格式原子持久化到磁盘（对照 FileResumeStore.cs）。
// 指定 ResumeDir（如 <dataDir>/resume）时，downloads/ 目录保持零附属文件。
type FileResumeStore struct {
	ResumeDir string
}

// NewFileResumeStore 创建续传快照存取器。resumeDir 推荐传入 <dataDir>/resume。
func NewFileResumeStore(resumeDir string) *FileResumeStore {
	return &FileResumeStore{ResumeDir: strings.TrimSpace(resumeDir)}
}

// StatePath 返回 destPath 对应的快照文件路径。
func (f *FileResumeStore) StatePath(destPath string) string {
	return ResumePath(f.ResumeDir, destPath)
}

// Load 读取并校验续传状态。不存在、损坏或不满足 IsUsable 一律返回 nil（绝不阻断下载）。
func (f *FileResumeStore) Load(destPath string) *ResumeState {
	path := f.StatePath(destPath)
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil
	}
	return ParseResumeText(string(raw))
}

// Save 以“写临时文件 -> 0600 -> Sync -> 原子 Rename”保存 GZRESUME 1 快照。
func (f *FileResumeStore) Save(destPath string, state *ResumeState) error {
	if state == nil || len(state.Chunks) == 0 {
		return errors.New("engine: cannot save empty resume state")
	}
	if state.Version == 0 {
		state.Version = ResumeFormatVersion
	}
	if state.SavedAtUTC.IsZero() {
		state.SavedAtUTC = time.Now().UTC()
	}

	path := f.StatePath(destPath)
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return fmt.Errorf("engine: mkdir resume dir: %w", err)
	}

	text := FormatResumeText(state)
	tmp, err := os.CreateTemp(dir, ".gzresume.*.tmp")
	if err != nil {
		return fmt.Errorf("engine: create resume temp: %w", err)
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
	if _, err := tmp.WriteString(text); err != nil {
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
		return fmt.Errorf("engine: atomic rename resume: %w", err)
	}
	cleanup = false
	_ = os.Chmod(path, 0o600)
	return nil
}

// Clear 删除指定目标文件的续传快照。
func (f *FileResumeStore) Clear(destPath string) {
	if destPath == "" {
		return
	}
	_ = os.Remove(f.StatePath(destPath))
}

// FormatResumeText 将 ResumeState 序列化为 GZRESUME 1 行文本。
func FormatResumeText(state *ResumeState) string {
	var b strings.Builder
	b.Grow(96 + len(state.Chunks)*40)
	ver := state.Version
	if ver == 0 {
		ver = ResumeFormatVersion
	}
	fmt.Fprintf(&b, "%s %d\n", resumeMagic, ver)
	fmt.Fprintf(&b, "total %d\n", state.TotalBytes)
	fmt.Fprintf(&b, "validator %s\n", encodeB64(state.Validator))
	fmt.Fprintf(&b, "sourcekey %s\n", encodeB64(state.SourceKey))
	fmt.Fprintf(&b, "saved %d\n", state.SavedAtUTC.UTC().UnixNano())
	for _, c := range state.Chunks {
		fmt.Fprintf(&b, "chunk %d %d %d\n", c.Start, c.End, c.Position)
	}
	return b.String()
}

// ParseResumeText 解析 GZRESUME 1 文本并执行 IsUsable 严格校验。
func ParseResumeText(content string) *ResumeState {
	lines := strings.Split(strings.ReplaceAll(content, "\r\n", "\n"), "\n")
	if len(lines) < 3 {
		return nil
	}
	head := strings.Fields(strings.TrimSpace(lines[0]))
	if len(head) < 2 || head[0] != resumeMagic {
		return nil
	}
	ver, err := strconv.Atoi(head[1])
	if err != nil || ver != ResumeFormatVersion {
		return nil
	}

	st := &ResumeState{
		Version: ver,
		Chunks:  make([]ResumeChunk, 0, len(lines)),
	}
	for _, raw := range lines[1:] {
		line := strings.TrimSpace(raw)
		if line == "" {
			continue
		}
		tag, rest, ok := strings.Cut(line, " ")
		if !ok {
			// 允许 validator / sourcekey 后面为空（如 "validator " 被 TrimSpace 变成 "validator"）
			if line == "validator" || line == "sourcekey" {
				continue
			}
			return nil
		}
		rest = strings.TrimSpace(rest)
		switch tag {
		case "total":
			v, err := strconv.ParseInt(rest, 10, 64)
			if err != nil {
				return nil
			}
			st.TotalBytes = v
		case "validator":
			st.Validator = decodeB64(rest)
		case "sourcekey":
			st.SourceKey = decodeB64(rest)
		case "saved":
			if ns, err := strconv.ParseInt(rest, 10, 64); err == nil && ns > 0 {
				st.SavedAtUTC = time.Unix(0, ns).UTC()
			}
		case "chunk":
			parts := strings.Fields(rest)
			if len(parts) < 3 {
				return nil
			}
			s, err1 := strconv.ParseInt(parts[0], 10, 64)
			e, err2 := strconv.ParseInt(parts[1], 10, 64)
			p, err3 := strconv.ParseInt(parts[2], 10, 64)
			if err1 != nil || err2 != nil || err3 != nil {
				return nil
			}
			st.Chunks = append(st.Chunks, ResumeChunk{Start: s, End: e, Position: p})
		}
	}

	if !st.IsUsable() {
		return nil
	}
	return st
}

func encodeB64(s string) string {
	if s == "" {
		return ""
	}
	return base64.StdEncoding.EncodeToString([]byte(s))
}

func decodeB64(s string) string {
	if s == "" {
		return ""
	}
	raw, err := base64.StdEncoding.DecodeString(s)
	if err != nil {
		return ""
	}
	return string(raw)
}
