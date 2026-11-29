// GeZi-Web —— 多网盘高并发下载器
// Copyright (C) 2026  GeZi contributors
// SPDX-License-Identifier: AGPL-3.0-or-later

package engine

import (
	"context"
	"crypto/md5"
	"crypto/sha1"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"hash"
	"io"
	"net/http"
	"os"
	"strings"

	"gezi/core/tlstransport"
)

// ChunkGuardResult 描述分片 HTTP 响应的安全校验结果（对照 IfRangeValidator.cs）。
type ChunkGuardResult int

const (
	GuardOK ChunkGuardResult = iota
	// GuardResourceChanged 带 Range 请求收到 200（资源变更或服务端忽略 Range）。
	GuardResourceChanged
	// GuardStartMismatch 206 响应的 Content-Range 起点与请求起点不符（写入必错位）。
	GuardStartMismatch
	// GuardTotalMismatch 206 响应的 Content-Range 总长与已知文件总长不符。
	GuardTotalMismatch
)

// CaptureValidator 从探测响应中提取强 ETag（忽略弱 ETag W/"..."），回退 Last-Modified。
func CaptureValidator(resp *tlstransport.ChunkResponse) string {
	if resp == nil {
		return ""
	}
	etag := strings.TrimSpace(resp.ETag)
	if etag != "" && !strings.HasPrefix(strings.ToUpper(etag), "W/") {
		return etag
	}
	lm := strings.TrimSpace(resp.LastModified)
	if lm != "" {
		return lm
	}
	return ""
}

// GuardChunkResponse 严格核验分片响应状态码与 Content-Range，防止错误页或错位偏移污染目标文件。
func GuardChunkResponse(reqStart, reqEnd, expectedTotal int64, resp *tlstransport.ChunkResponse) ChunkGuardResult {
	if resp == nil {
		return GuardOK
	}
	isRangeReq := reqEnd >= reqStart && reqEnd >= 0
	if isRangeReq && resp.StatusCode == http.StatusOK {
		return GuardResourceChanged
	}
	if resp.StatusCode == http.StatusPartialContent {
		if resp.ContentRangeStart >= 0 && resp.ContentRangeStart != reqStart {
			return GuardStartMismatch
		}
		if expectedTotal > 0 && resp.ContentRangeTotal > 0 && resp.ContentRangeTotal != expectedTotal {
			return GuardTotalMismatch
		}
	}
	return GuardOK
}

// HashExpectation 保存取链接口给出的可选期望哈希值。
type HashExpectation struct {
	SHA256 string
	SHA1   string
	MD5    string
}

// IsEmpty 判断是否未提供任何哈希。
func (h HashExpectation) IsEmpty() bool {
	return strings.TrimSpace(h.SHA256) == "" &&
		strings.TrimSpace(h.SHA1) == "" &&
		strings.TrimSpace(h.MD5) == ""
}

// VerifyStatus 描述完成后哈希校验的结论。
type VerifyStatus string

const (
	VerifySkipped VerifyStatus = "skipped"
	VerifyPassed  VerifyStatus = "passed"
	VerifyFailed  VerifyStatus = "failed"
)

// VerifyOutcome 封装内容哈希校验结果。
type VerifyOutcome struct {
	Status    VerifyStatus
	Algorithm string
	Message   string
}

// VerifyFileHash 按 SHA-256 -> SHA-1 -> MD5 顺序多算法校验本地文件，任一匹配即通过
// （对照 IfRangeValidator.cs 2026-11-14 多算法复核修复）。
func VerifyFileHash(ctx context.Context, path string, expect HashExpectation) VerifyOutcome {
	if expect.IsEmpty() {
		return VerifyOutcome{Status: VerifySkipped, Message: "未校验（未提供哈希）"}
	}

	type algSpec struct {
		name     string
		expected string
		newHash  func() hash.Hash
	}
	var attempts []algSpec
	if v := strings.TrimSpace(expect.SHA256); v != "" {
		attempts = append(attempts, algSpec{"SHA-256", v, sha256.New})
	}
	if v := strings.TrimSpace(expect.SHA1); v != "" {
		attempts = append(attempts, algSpec{"SHA-1", v, sha1.New})
	}
	if v := strings.TrimSpace(expect.MD5); v != "" {
		attempts = append(attempts, algSpec{"MD5", v, md5.New})
	}

	var mismatches []string
	for i, a := range attempts {
		if err := ctx.Err(); err != nil {
			return VerifyOutcome{Status: VerifyFailed, Algorithm: a.name, Message: "校验已取消"}
		}
		actual, err := hashFile(ctx, path, a.newHash())
		if err != nil {
			mismatches = append(mismatches, fmt.Sprintf("%s 计算失败：%v", a.name, err))
			continue
		}
		if strings.EqualFold(actual, a.expected) {
			msg := a.name + " 校验通过"
			if i > 0 {
				msg = a.name + " 校验通过（多算法复核）"
			}
			return VerifyOutcome{Status: VerifyPassed, Algorithm: a.name, Message: msg}
		}
		mismatches = append(mismatches, fmt.Sprintf("%s 不一致（期望 %s，实际 %s）", a.name, a.expected, actual))
	}

	return VerifyOutcome{
		Status:  VerifyFailed,
		Message: strings.Join(mismatches, "；"),
	}
}

func hashFile(ctx context.Context, path string, h hash.Hash) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()

	buf := make([]byte, 512*1024)
	for {
		if err := ctx.Err(); err != nil {
			return "", err
		}
		n, rerr := f.Read(buf)
		if n > 0 {
			_, _ = h.Write(buf[:n])
		}
		if rerr == io.EOF {
			break
		}
		if rerr != nil {
			return "", rerr
		}
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}
