package gezi_tests

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"unicode/utf8"

	"gezi/core/pathutil"
)

func TestSanitizeFileNamePOSIX(t *testing.T) {
	if got := pathutil.SanitizeFileName("  "); got != pathutil.DefaultFileName {
		t.Fatalf("empty sanitize = %q", got)
	}
	if got := pathutil.SanitizeFileName(".."); got != pathutil.DefaultFileName {
		t.Fatalf("dotdot sanitize = %q", got)
	}
	if got := pathutil.SanitizeFileName("a/b\\c\x00\n\t.mp4"); strings.ContainsAny(got, "/\\\x00\n\t") {
		t.Fatalf("sanitized still has unsafe chars: %q", got)
	}

	// POSIX 洁净版：不再改写 Windows 保留名 CON/NUL
	if got := pathutil.SanitizeFileName("CON.txt"); got != "CON.txt" {
		t.Fatalf("POSIX sanitize should keep CON.txt, got %q", got)
	}

	// 超长多字节中文名截断：<=255 字节、有效 UTF-8 且保留扩展名
	longCN := strings.Repeat("电影", 100) + ".mkv"
	got := pathutil.SanitizeFileName(longCN)
	if len(got) > pathutil.MaxSegmentBytes {
		t.Fatalf("truncated byte len = %d > %d", len(got), pathutil.MaxSegmentBytes)
	}
	if !utf8.ValidString(got) {
		t.Fatalf("truncated string is invalid UTF-8: %q", got)
	}
	if !strings.HasSuffix(got, ".mkv") {
		t.Fatalf("truncated filename lost extension: %q", got)
	}
}

func TestSafeJoinPreventsTraversal(t *testing.T) {
	base := t.TempDir()

	okPath, err := pathutil.SafeJoin(base, "movies", "2026", "clip.mp4")
	if err != nil {
		t.Fatalf("SafeJoin valid failed: %v", err)
	}
	if !strings.HasPrefix(okPath, base) {
		t.Fatalf("SafeJoin escaped base: %q not under %q", okPath, base)
	}

	badInputs := [][]string{
		{"../etc/passwd"},
		{"a", "../../outside"},
		{"/etc/passwd"},
		{`..\secret.txt`},
		{"a/b\x00/c"},
	}
	for _, parts := range badInputs {
		if p, err := pathutil.SafeJoin(base, parts...); err == nil || !errors.Is(err, pathutil.ErrPathTraversal) {
			t.Fatalf("SafeJoin(%v) should reject traversal, got (%q, %v)", parts, p, err)
		}
	}
}

func TestUniquePathMultiExtAndTaken(t *testing.T) {
	dir := t.TempDir()

	// 磁盘已存在普通文件
	f1 := filepath.Join(dir, "video.mp4")
	if err := os.WriteFile(f1, []byte("x"), 0o644); err != nil {
		t.Fatalf("write f1: %v", err)
	}
	got1 := pathutil.UniquePath(f1, nil)
	want1 := filepath.Join(dir, "video (1).mp4")
	if got1 != want1 {
		t.Fatalf("UniquePath = %q, want %q", got1, want1)
	}

	// 复合扩展名保留 .tar.gz
	tar := filepath.Join(dir, "backup.tar.gz")
	if err := os.WriteFile(tar, []byte("x"), 0o644); err != nil {
		t.Fatalf("write tar: %v", err)
	}
	gotTar := pathutil.UniquePath(tar, nil)
	wantTar := filepath.Join(dir, "backup (1).tar.gz")
	if gotTar != wantTar {
		t.Fatalf("UniquePath multi-ext = %q, want %q", gotTar, wantTar)
	}

	// taken 集合去重（批量尚未落盘时）
	taken := map[string]struct{}{}
	pA := pathutil.UniquePath(filepath.Join(dir, "doc.pdf"), taken)
	pB := pathutil.UniquePath(filepath.Join(dir, "doc.pdf"), taken)
	pC := pathutil.UniquePath(filepath.Join(dir, "doc.pdf"), taken)
	if pA != filepath.Join(dir, "doc.pdf") ||
		pB != filepath.Join(dir, "doc (1).pdf") ||
		pC != filepath.Join(dir, "doc (2).pdf") {
		t.Fatalf("taken dedup mismatch: %q, %q, %q", pA, pB, pC)
	}
}

func TestPreflightWritable(t *testing.T) {
	dir := t.TempDir()
	dest := filepath.Join(dir, "sub", "nested", "movie.mp4")
	if err := pathutil.PreflightWritable(dest); err != nil {
		t.Fatalf("PreflightWritable valid failed: %v", err)
	}

	tooLong := filepath.Join(dir, strings.Repeat("a", 250)+".mp4")
	if err := pathutil.PreflightWritable(tooLong); err == nil || !errors.Is(err, pathutil.ErrSegmentTooLong) {
		t.Fatalf("expected ErrSegmentTooLong, got %v", err)
	}
}
