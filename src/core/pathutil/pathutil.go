// GeZi-Web —— 多网盘高并发下载器
// Copyright (C) 2026  GeZi contributors
// SPDX-License-Identifier: AGPL-3.0-or-later

// Package pathutil 提供面向 POSIX（macOS / Linux）的洁净文件路径工具：
//   - 文件名安全清理（过滤路径分隔符与控制字符、按 UTF-8 字节上限截断并保留扩展名）
//   - 严格防 ".." 目录穿越的安全拼接（SafeJoin）
//   - 重名文件自动避让（生成 "name (1).ext"，支持复合扩展名如 .tar.gz）
//   - 下载前目录可写性预检
package pathutil

import (
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"unicode/utf8"
)

const (
	// MaxSegmentBytes POSIX 单段文件/目录名最大字节数（APFS / ext4 / tmpfs）。
	MaxSegmentBytes = 255

	// DefaultFileName 清理后文件名为空时的回落名。
	DefaultFileName = "gezi_file"
)

var (
	// ErrEmptyPath 表示传入路径为空。
	ErrEmptyPath = errors.New("pathutil: empty path")
	// ErrPathTraversal 表示检测到路径穿越（如 ".." 或越出基目录）。
	ErrPathTraversal = errors.New("pathutil: path traversal rejected")
	// ErrSegmentTooLong 表示路径中某一段超过 255 字节上限。
	ErrSegmentTooLong = errors.New("pathutil: path segment exceeds 255 bytes")
)

var multiExtensions = []string{
	".tar.gz",
	".tar.bz2",
	".tar.xz",
	".tar.zst",
	".tar.lz",
	".tar.lzma",
}

// SanitizeFileName 将网盘原始文件名清理为当前操作系统安全的单段文件名。
// 绝不返回空串、"."、".." 或包含路径分隔符的字符串，且长度严格 <= 255 字节；
// 在 Windows 上额外过滤非法字符（: * ? " < > |）、末尾点号与保留设备名（CON/NUL/COM1 等）。
func SanitizeFileName(name string) string {
	if strings.TrimSpace(name) == "" {
		return DefaultFileName
	}

	isWin := runtime.GOOS == "windows"
	var b strings.Builder
	b.Grow(len(name))
	for _, r := range name {
		// 替换路径分隔符、反斜杠与 ASCII 控制字符（0x00~0x1F, 0x7F）
		if r == '/' || r == '\\' || r < 0x20 || r == 0x7F {
			b.WriteByte('_')
			continue
		}
		if isWin && (r == ':' || r == '*' || r == '?' || r == '"' || r == '<' || r == '>' || r == '|') {
			b.WriteByte('_')
			continue
		}
		b.WriteRune(r)
	}

	s := strings.TrimSpace(b.String())
	if isWin {
		s = strings.TrimRight(s, ". ")
	} else {
		s = strings.TrimRight(s, " ")
	}
	if s == "" || s == "." || s == ".." {
		return DefaultFileName
	}
	if isWin && isWindowsReservedName(s) {
		s = "_" + s
	}
	if len(s) > MaxSegmentBytes {
		s = truncateFileNameUTF8(s, MaxSegmentBytes)
	}
	s = strings.TrimSpace(s)
	if isWin {
		s = strings.TrimRight(s, ". ")
	}
	if s == "" || s == "." || s == ".." {
		return DefaultFileName
	}
	return s
}

func isWindowsReservedName(name string) bool {
	base := name
	if dot := strings.IndexByte(base, '.'); dot >= 0 {
		base = base[:dot]
	}
	base = strings.ToUpper(strings.TrimSpace(base))
	switch base {
	case "CON", "PRN", "AUX", "NUL",
		"COM1", "COM2", "COM3", "COM4", "COM5", "COM6", "COM7", "COM8", "COM9",
		"LPT1", "LPT2", "LPT3", "LPT4", "LPT5", "LPT6", "LPT7", "LPT8", "LPT9":
		return true
	default:
		return false
	}
}

// truncateFileNameUTF8 按 UTF-8 字节数截断文件名，优先保留扩展名且不切断多字节字符。
func truncateFileNameUTF8(name string, maxBytes int) string {
	if len(name) <= maxBytes {
		return name
	}
	stem, ext := splitBaseExt(name)
	// 扩展名本身过长时，直接整体截断
	if len(ext) >= maxBytes-1 {
		return truncateUTF8(name, maxBytes)
	}
	keepStem := truncateUTF8(stem, maxBytes-len(ext))
	if keepStem == "" {
		return truncateUTF8(name, maxBytes)
	}
	return keepStem + ext
}

func truncateUTF8(s string, maxBytes int) string {
	if len(s) <= maxBytes {
		return s
	}
	end := maxBytes
	for end > 0 && !utf8.RuneStart(s[end]) {
		end--
	}
	return s[:end]
}

// SafeJoin 将一个或多个相对路径段安全地拼接到 baseDir 下。
//
// 安全保证：
//   - 拒绝任意含绝对路径前缀、".." 段或空字符（\x00）的输入；
//   - 拼接结果经 Clean 与 Abs 规整后，必须严格位于 baseDir 之内。
func SafeJoin(baseDir string, relParts ...string) (string, error) {
	if strings.TrimSpace(baseDir) == "" {
		return "", ErrEmptyPath
	}
	absBase, err := filepath.Abs(filepath.Clean(baseDir))
	if err != nil {
		return "", fmt.Errorf("pathutil: resolve baseDir: %w", err)
	}

	cleanedSegments := make([]string, 0, len(relParts))
	for _, part := range relParts {
		if strings.ContainsRune(part, '\x00') {
			return "", ErrPathTraversal
		}
		if filepath.IsAbs(part) || filepath.VolumeName(part) != "" || strings.HasPrefix(part, "/") || strings.HasPrefix(part, "\\") {
			return "", ErrPathTraversal
		}
		// 同时按 '/' 和 '\' 切分以防跨平台混合分隔符绕过
		rawSegs := strings.FieldsFunc(part, func(r rune) bool {
			return r == '/' || r == '\\'
		})
		for _, seg := range rawSegs {
			if seg == "" || seg == "." {
				continue
			}
			if seg == ".." {
				return "", ErrPathTraversal
			}
			cleanedSegments = append(cleanedSegments, seg)
		}
	}

	parts := make([]string, 0, 1+len(cleanedSegments))
	parts = append(parts, absBase)
	parts = append(parts, cleanedSegments...)
	joined := filepath.Clean(filepath.Join(parts...))

	rel, err := filepath.Rel(absBase, joined)
	if err != nil {
		return "", ErrPathTraversal
	}
	if rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return "", ErrPathTraversal
	}
	return joined, nil
}

// UniquePath 在磁盘上和可选 taken 集合中避免重名冲突，生成 "name (1).ext" 形式路径。
// taken 若非 nil，返回前会自动将选中的路径登记进 taken。
func UniquePath(path string, taken map[string]struct{}) string {
	exists := func(p string) bool {
		if taken != nil {
			if _, ok := taken[p]; ok {
				return true
			}
		}
		_, err := os.Stat(p)
		return err == nil
	}

	if !exists(path) {
		if taken != nil {
			taken[path] = struct{}{}
		}
		return path
	}

	dir := filepath.Dir(path)
	base := filepath.Base(path)
	stem, ext := splitBaseExt(base)

	for i := 1; ; i++ {
		cand := filepath.Join(dir, fmt.Sprintf("%s (%d)%s", stem, i, ext))
		if !exists(cand) {
			if taken != nil {
				taken[cand] = struct{}{}
			}
			return cand
		}
	}
}

// splitBaseExt 将文件名拆成（主干, 扩展名），复合扩展名（如 .tar.gz）整体保留。
func splitBaseExt(base string) (stem, ext string) {
	lower := strings.ToLower(base)
	for _, multi := range multiExtensions {
		if len(base) > len(multi) && strings.HasSuffix(lower, multi) {
			return base[:len(base)-len(multi)], base[len(base)-len(multi):]
		}
	}
	ext = filepath.Ext(base)
	// 以 "." 开头的隐藏文件如 ".bashrc" 不应被拆成 ("", ".bashrc")
	if ext == base {
		return base, ""
	}
	return strings.TrimSuffix(base, ext), ext
}

// PreflightWritable 在下载前预检目标文件路径：检查段长度、创建父目录并探测可写性。
func PreflightWritable(dest string) error {
	if strings.TrimSpace(dest) == "" {
		return ErrEmptyPath
	}
	abs, err := filepath.Abs(dest)
	if err != nil {
		return fmt.Errorf("pathutil: invalid path: %w", err)
	}

	// 检查每一段字节数（同时考虑引擎续传后缀 .geziresume = 11 字节）
	base := filepath.Base(abs)
	if len(base)+12 > MaxSegmentBytes {
		return fmt.Errorf("%w: %s", ErrSegmentTooLong, base)
	}
	for _, seg := range strings.Split(abs, string(filepath.Separator)) {
		if len(seg) > MaxSegmentBytes {
			return fmt.Errorf("%w: %s", ErrSegmentTooLong, seg)
		}
	}

	dir := filepath.Dir(abs)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return fmt.Errorf("pathutil: create directory: %w", err)
	}

	var rnd [8]byte
	_, _ = rand.Read(rnd[:])
	probe := filepath.Join(dir, ".gezi_write_probe_"+hex.EncodeToString(rnd[:]))
	f, err := os.OpenFile(probe, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return fmt.Errorf("pathutil: directory not writable: %w", err)
	}
	_ = f.Close()
	_ = os.Remove(probe)
	return nil
}
