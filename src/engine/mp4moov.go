// GeZi-Web —— 多网盘高并发下载器
// Copyright (C) 2026  GeZi contributors
// SPDX-License-Identifier: AGPL-3.0-or-later

package engine

import (
	"context"
	"encoding/binary"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"gezi/core/tlstransport"
)

const (
	// MP4HeadProbeBytes 探测文件头 box 链所需字节数（64 KB）。
	MP4HeadProbeBytes = 64 * 1024
	// MP4TailProbeBytes 从 mdat 末尾往后探测 moov box 所需字节数（128 KB）。
	MP4TailProbeBytes = 128 * 1024
	// maxMoovPrefetchBytes 安全上限：单个 moov 超过 16MB 时放弃阻塞式预取，交由常规分片下载。
	maxMoovPrefetchBytes = 16 * 1024 * 1024
	// defaultMoovTimeout moov 预取默认总时限（尽力而为，绝不拖慢主下载启动）。
	defaultMoovTimeout = 5 * time.Second
)

// MP4MoovInfo 记录非 faststart MP4 文件中 moov 索引表的位置与尺寸。
type MP4MoovInfo struct {
	Offset   int64
	Size     int64
	IsAtTail bool
}

func (m MP4MoovInfo) String() string {
	pos := "head"
	if m.IsAtTail {
		pos = "tail"
	}
	return fmt.Sprintf("moov@%d size=%d (%s)", m.Offset, m.Size, pos)
}

// LooksLikeMP4 根据文件名或 URL 扩展名判断是否值得执行 MP4 moov 预取（.mp4 / .m4v / .mov）。
func LooksLikeMP4(fileNameOrURL string) bool {
	if fileNameOrURL == "" {
		return false
	}
	s := fileNameOrURL
	if q := strings.IndexByte(s, '?'); q >= 0 {
		s = s[:q]
	}
	dot := strings.LastIndexByte(s, '.')
	if dot < 0 || dot == len(s)-1 {
		return false
	}
	switch strings.ToLower(s[dot+1:]) {
	case "mp4", "m4v", "mov":
		return true
	default:
		return false
	}
}

// TryFindMdatEnd 从文件头部字节解析 ISO-BMFF box 链，返回 mdat 结束处的绝对偏移（对照 Mp4Moov.cs）。
//   - 若头部已出现 moov（已是 faststart）或 mdat 延伸至文件尾（size==0）或结构不认识，返回 (0, false)。
//   - 支持 32 位 size 与 size==1 时的 64 位 largesize。
func TryFindMdatEnd(head []byte, totalSize int64) (int64, bool) {
	if len(head) < 8 || totalSize <= 0 {
		return 0, false
	}
	var pos int64
	for guard := 0; guard < 16; guard++ {
		if pos+8 > int64(len(head)) {
			return 0, false
		}
		size := int64(binary.BigEndian.Uint32(head[pos : pos+4]))
		boxType := string(head[pos+4 : pos+8])
		headerLen := int64(8)

		if size == 1 {
			if pos+16 > int64(len(head)) {
				return 0, false
			}
			u64 := binary.BigEndian.Uint64(head[pos+8 : pos+16])
			if u64 > uint64(1<<62) {
				return 0, false
			}
			size = int64(u64)
			headerLen = 16
		} else if size == 0 {
			return 0, false
		}

		if size < headerLen {
			return 0, false
		}
		boxEnd := pos + size
		if boxEnd > totalSize {
			return 0, false
		}

		if boxType == "moov" {
			// 头部已有 moov，已是 faststart，无需尾部预取
			return 0, false
		}
		if boxType == "mdat" {
			if boxEnd < totalSize {
				return boxEnd, true
			}
			return 0, false
		}

		pos = boxEnd
		if pos >= totalSize {
			return 0, false
		}
	}
	return 0, false
}

// TryFindMoovInTail 在从 tailStartOffset 开始的尾部字节流中定位 moov box。
// 先按 box 链精确解析（支持 32/64 位 size），失败时退回逐字节搜索 "moov" 并做越界校验。
func TryFindMoovInTail(tail []byte, tailStartOffset, totalSize int64) (*MP4MoovInfo, bool) {
	if len(tail) < 8 || totalSize <= 0 {
		return nil, false
	}

	// 1) 标准 box 链解析
	var pos int64
	for guard := 0; guard < 64; guard++ {
		if pos+8 > int64(len(tail)) {
			break
		}
		size := int64(binary.BigEndian.Uint32(tail[pos : pos+4]))
		boxType := string(tail[pos+4 : pos+8])
		headerLen := int64(8)

		if size == 1 {
			if pos+16 > int64(len(tail)) {
				break
			}
			u64 := binary.BigEndian.Uint64(tail[pos+8 : pos+16])
			if u64 > uint64(1<<62) {
				break
			}
			size = int64(u64)
			headerLen = 16
		} else if size == 0 {
			break
		}

		if size < headerLen {
			break
		}
		boxEnd := pos + size

		if boxType == "moov" {
			absOffset := tailStartOffset + pos
			if absOffset >= 0 && absOffset+size <= totalSize {
				return &MP4MoovInfo{
					Offset:   absOffset,
					Size:     size,
					IsAtTail: true,
				}, true
			}
			return nil, false
		}
		if boxEnd > int64(len(tail)) {
			break
		}
		pos = boxEnd
	}

	// 2) 兜底逐字节扫描 "moov"
	for i := 0; i+8 <= len(tail); i++ {
		if tail[i+4] != 'm' || tail[i+5] != 'o' || tail[i+6] != 'o' || tail[i+7] != 'v' {
			continue
		}
		size := int64(binary.BigEndian.Uint32(tail[i : i+4]))
		if size == 1 {
			if i+16 > len(tail) {
				continue
			}
			u64 := binary.BigEndian.Uint64(tail[i+8 : i+16])
			if u64 < 16 || u64 > uint64(1<<62) {
				continue
			}
			size = int64(u64)
		} else if size < 8 {
			continue
		}
		absOffset := tailStartOffset + int64(i)
		if absOffset < 0 || absOffset+size > totalSize {
			continue
		}
		return &MP4MoovInfo{
			Offset:   absOffset,
			Size:     size,
			IsAtTail: true,
		}, true
	}
	return nil, false
}

// PrefetchMP4Moov 尽力而为地预取非 faststart MP4 的尾部 moov 并直接 WriteAt 到原偏移，
// 使播放器在下完前几 MB 视频数据时即可打开播放。严格限时，任何失败均静默放行，绝不阻塞主下载。
func PrefetchMP4Moov(
	ctx context.Context,
	tr *tlstransport.Transport,
	baseReq tlstransport.ChunkRequest,
	totalSize int64,
	storage *SharedFileStorage,
	timeout time.Duration,
) (*MP4MoovInfo, bool) {
	if tr == nil || storage == nil || totalSize <= 16 {
		return nil, false
	}
	if timeout <= 0 {
		timeout = defaultMoovTimeout
	}
	pctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	// 1) 抓取文件头（最多 64 KB）探测 mdat 末尾
	headEnd := int64(MP4HeadProbeBytes) - 1
	if headEnd >= totalSize {
		headEnd = totalSize - 1
	}
	headBuf, ok := fetchExactRange(pctx, tr, baseReq, 0, headEnd)
	if !ok || len(headBuf) < 8 {
		return nil, false
	}
	// 同时把文件头顺手写入磁盘偏移 0（ftyp 等头信息也有利于播放器识别）
	_, _ = storage.WriteAt(0, headBuf)

	mdatEnd, foundMdat := TryFindMdatEnd(headBuf, totalSize)
	if !foundMdat || mdatEnd >= totalSize {
		return nil, false
	}

	// 2) 从 mdat 末尾往后读 128 KB 探测 moov
	tailEnd := mdatEnd + int64(MP4TailProbeBytes) - 1
	if tailEnd >= totalSize {
		tailEnd = totalSize - 1
	}
	tailBuf, ok := fetchExactRange(pctx, tr, baseReq, mdatEnd, tailEnd)
	if !ok || len(tailBuf) < 8 {
		return nil, false
	}

	info, foundMoov := TryFindMoovInTail(tailBuf, mdatEnd, totalSize)
	if !foundMoov || info == nil || info.Size <= 0 || info.Size > maxMoovPrefetchBytes {
		return nil, false
	}

	// 3) 把已读到的 moov 前半部分写回精确偏移
	relStart := info.Offset - mdatEnd
	if relStart < 0 || relStart >= int64(len(tailBuf)) {
		return nil, false
	}
	avail := int64(len(tailBuf)) - relStart
	writeLen := info.Size
	if writeLen > avail {
		writeLen = avail
	}
	if _, err := storage.WriteAt(info.Offset, tailBuf[relStart:relStart+writeLen]); err != nil {
		return nil, false
	}

	// 4) 若 moov 比 128 KB 窗口更大，按精确区间补读剩余尾部
	if writeLen < info.Size {
		remStart := info.Offset + writeLen
		remEnd := info.Offset + info.Size - 1
		remBuf, ok := fetchExactRange(pctx, tr, baseReq, remStart, remEnd)
		if !ok || int64(len(remBuf)) < info.Size-writeLen {
			return nil, false
		}
		if _, err := storage.WriteAt(remStart, remBuf[:info.Size-writeLen]); err != nil {
			return nil, false
		}
	}
	return info, true
}

func fetchExactRange(
	ctx context.Context,
	tr *tlstransport.Transport,
	baseReq tlstransport.ChunkRequest,
	start, end int64,
) ([]byte, bool) {
	if end < start || start < 0 {
		return nil, false
	}
	req := baseReq
	req.Start = start
	req.End = end
	resp, err := tr.OpenChunk(ctx, req)
	if err != nil {
		return nil, false
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusPartialContent {
		return nil, false
	}
	if resp.ContentRangeStart >= 0 && resp.ContentRangeStart != start {
		return nil, false
	}
	want := end - start + 1
	buf, err := io.ReadAll(io.LimitReader(resp.Body, want))
	if err != nil || len(buf) == 0 {
		return nil, false
	}
	return buf, true
}
