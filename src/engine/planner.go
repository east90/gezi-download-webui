// GeZi-Web —— 多网盘高并发下载器
// Copyright (C) 2026  GeZi contributors
// SPDX-License-Identifier: AGPL-3.0-or-later

package engine

import (
	"sort"
	"sync"
	"time"

	"gezi/core/budget"
)

const (
	// DefaultMinStealBytes 空闲连接从最慢在飞分片对半窃取的默认最小剩余字节门槛（1 MB）。
	DefaultMinStealBytes int64 = 1 * 1024 * 1024
	// DefaultLaneBuckets 面向 WebUI 连接车道条的进度分桶数。
	DefaultLaneBuckets = 64
)

type chunkState uint8

const (
	chunkPending chunkState = iota
	chunkActive
	chunkDone
)

// Chunk 表示规划器维护的单个下载区间（支持运行期安全缩短 End 以被空闲连接窃取后半段）。
type Chunk struct {
	ID         int
	Start      int64
	End        int64
	Pos        int64 // 已通过 WriteAt 落盘的字节数（单调递增，用于续传快照）
	inFlightTo int64 // 当前正在执行 WriteAt 的最高绝对字节偏移（-1 表示无在途写盘），供窃取避让
	state      chunkState
	speedBps   float64
	lastActive time.Time
}

// Length 返回该分片当前负责的总字节数。
func (c *Chunk) Length() int64 {
	if c.End < c.Start {
		return 0
	}
	return c.End - c.Start + 1
}

// ChunkPlanner 管理单次下载的自适应分片队列、边下边播优先级窗口与动态对半工作窃取（Work-Stealing）。
type ChunkPlanner struct {
	mu            sync.Mutex
	totalBytes    int64
	minStealBytes int64
	nextID        int
	chunks        []*Chunk

	// 边下边播优先级窗口 [prioStart, prioEnd]（prioStart < 0 表示未启用）
	prioStart int64
	prioEnd   int64

	// 统计指标（便于测试与诊断面板观测窃取效果）
	stealCount int
}

// NewChunkPlannerFromSplit 按 budget.SplitChunks（含头部 1MB 变长分片）初始化新分片规划器。
func NewChunkPlannerFromSplit(totalBytes int64, threads int, minStealBytes int64) *ChunkPlanner {
	ranges := budget.SplitChunks(totalBytes, threads)
	chunks := make([]*Chunk, 0, len(ranges))
	for i, r := range ranges {
		chunks = append(chunks, &Chunk{
			ID:         i,
			Start:      r.Start,
			End:        r.End,
			inFlightTo: -1,
			state:      chunkPending,
		})
	}
	return newPlanner(totalBytes, chunks, minStealBytes)
}

// NewChunkPlannerFromResume 从已校验可用的 ResumeState 恢复规划器（已完成片直接跳过，未完成片从断点续传）。
func NewChunkPlannerFromResume(state *ResumeState, minStealBytes int64) *ChunkPlanner {
	chunks := make([]*Chunk, 0, len(state.Chunks))
	for i, rc := range state.Chunks {
		st := chunkPending
		if rc.IsComplete() {
			st = chunkDone
		}
		chunks = append(chunks, &Chunk{
			ID:         i,
			Start:      rc.Start,
			End:        rc.End,
			Pos:        rc.Position,
			inFlightTo: -1,
			state:      st,
		})
	}
	return newPlanner(state.TotalBytes, chunks, minStealBytes)
}

func newPlanner(totalBytes int64, chunks []*Chunk, minStealBytes int64) *ChunkPlanner {
	if minStealBytes <= 0 {
		minStealBytes = DefaultMinStealBytes
	}
	return &ChunkPlanner{
		totalBytes:    totalBytes,
		minStealBytes: minStealBytes,
		nextID:        len(chunks),
		chunks:        chunks,
		prioStart:     -1,
		prioEnd:       -1,
	}
}

// SetPriorityWindow 设置边下边播优先级窗口 [offset, offset+length-1]。
// offset < 0 表示清除优先级，恢复从头到尾顺序领取。
func (p *ChunkPlanner) SetPriorityWindow(offset, length int64) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if offset < 0 || length <= 0 {
		p.prioStart = -1
		p.prioEnd = -1
		return
	}
	p.prioStart = offset
	p.prioEnd = offset + length - 1
}

// Acquire 供空闲下载协程领取下一片任务：
//  1. 优先领取命中边下边播优先级窗口的 pending 分片；
//  2. 否则领取起点最靠前的 pending 分片；
//  3. 若无 pending 分片但存在剩余 >= minStealBytes 的 active 慢分片，自动从中间对半窃取后半段！
//
// 返回 (chunk, reqStart, reqEnd, ok)。ok == false 表示已无更多可领任务。
func (p *ChunkPlanner) Acquire() (*Chunk, int64, int64, bool) {
	p.mu.Lock()
	defer p.mu.Unlock()

	now := time.Now()

	// 1) 优先级窗口内的 pending 分片
	if p.prioStart >= 0 {
		bestIdx := -1
		for i, c := range p.chunks {
			if c.state != chunkPending {
				continue
			}
			cur := c.Start + c.Pos
			if cur <= p.prioEnd && c.End >= p.prioStart {
				if bestIdx < 0 || c.Start < p.chunks[bestIdx].Start {
					bestIdx = i
				}
			}
		}
		if bestIdx >= 0 {
			c := p.chunks[bestIdx]
			c.state = chunkActive
			c.lastActive = now
			return c, c.Start + c.Pos, c.End, true
		}
	}

	// 2) 起点最靠前的 pending 分片
	bestIdx := -1
	for i, c := range p.chunks {
		if c.state != chunkPending {
			continue
		}
		if bestIdx < 0 || c.Start < p.chunks[bestIdx].Start {
			bestIdx = i
		}
	}
	if bestIdx >= 0 {
		c := p.chunks[bestIdx]
		c.state = chunkActive
		c.lastActive = now
		return c, c.Start + c.Pos, c.End, true
	}

	// 3) 动态工作窃取（Work-Stealing）：挑出安全未写余量最大的在飞分片，从中间对半切分
	var (
		victim        *Chunk
		victimSafePos int64
		maxRemain     int64
	)
	for _, c := range p.chunks {
		if c.state != chunkActive {
			continue
		}
		safeStart := c.Start + c.Pos
		if c.inFlightTo >= safeStart {
			safeStart = c.inFlightTo + 1
		}
		rem := c.End - safeStart + 1
		if rem >= p.minStealBytes && rem > maxRemain {
			maxRemain = rem
			victim = c
			victimSafePos = safeStart
		}
	}
	if victim == nil {
		return nil, 0, 0, false
	}

	mid := victimSafePos + maxRemain/2
	if mid <= victimSafePos || mid > victim.End {
		return nil, 0, 0, false
	}

	oldEnd := victim.End
	victim.End = mid - 1 // 原连接写到 mid-1 即自然完成，与窃取片零重叠

	stolen := &Chunk{
		ID:         p.nextID,
		Start:      mid,
		End:        oldEnd,
		Pos:        0,
		inFlightTo: -1,
		state:      chunkActive,
		lastActive: now,
	}
	p.nextID++
	p.chunks = append(p.chunks, stolen)
	p.stealCount++
	return stolen, stolen.Start, stolen.End, true
}

// BeginWrite 在真正调用 storage.WriteAt 之前校验当前分片边界（防止与并发工作窃取重叠写盘），
// 返回本次允许写入的精确 (offset, allowedBytes)。allowedBytes == 0 表示分片已缩界完成。
func (p *ChunkPlanner) BeginWrite(c *Chunk, wantBytes int) (offset int64, allowed int) {
	if c == nil || wantBytes <= 0 {
		return 0, 0
	}
	p.mu.Lock()
	defer p.mu.Unlock()

	offset = c.Start + c.Pos
	remain := c.End - offset + 1
	if remain <= 0 {
		return offset, 0
	}
	n := int64(wantBytes)
	if n > remain {
		n = remain
	}
	c.inFlightTo = offset + n - 1
	return offset, int(n)
}

// CommitWrite 在 storage.WriteAt 成功落盘后推进分片的可靠进度 Pos，并返回该分片是否已完成。
func (p *ChunkPlanner) CommitWrite(c *Chunk, written int, chunkBps float64) (done bool, remaining int64) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if written > 0 {
		c.Pos += int64(written)
	}
	c.inFlightTo = -1
	c.speedBps = chunkBps
	c.lastActive = time.Now()
	remaining = c.Length() - c.Pos
	if remaining <= 0 {
		c.Pos = c.Length()
		return true, 0
	}
	return false, remaining
}

// AbortWrite 在 WriteAt 失败时清除在途写标记，不推进 Pos。
func (p *ChunkPlanner) AbortWrite(c *Chunk) {
	p.mu.Lock()
	defer p.mu.Unlock()
	c.inFlightTo = -1
}

// FinishOrRequeue 释放一个已结束的在飞分片：若已写满则标 done，否则退回 pending 供后续续传/重试。
func (p *ChunkPlanner) FinishOrRequeue(c *Chunk) {
	if c == nil {
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	c.inFlightTo = -1
	c.speedBps = 0
	if c.Pos >= c.Length() {
		c.Pos = c.Length()
		c.state = chunkDone
	} else {
		c.state = chunkPending
	}
}

// CurrentRemaining 返回分片当前剩余字节数（线程安全）。
func (p *ChunkPlanner) CurrentRemaining(c *Chunk) int64 {
	p.mu.Lock()
	defer p.mu.Unlock()
	rem := c.Length() - c.Pos
	if rem < 0 {
		return 0
	}
	return rem
}

// AllDone 检查所有分片是否全部完成且无待领/在飞任务。
func (p *ChunkPlanner) AllDone() bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	for _, c := range p.chunks {
		if c.state != chunkDone || c.Pos < c.Length() {
			return false
		}
	}
	return len(p.chunks) > 0
}

// Stats 返回当前已落盘总字节、在飞连接数、已完成分片数、总分片数、以及在飞连接速度样本列表。
func (p *ChunkPlanner) Stats() (doneBytes int64, activeCount int, activeSpeeds []float64, stealCount int) {
	p.mu.Lock()
	defer p.mu.Unlock()
	for _, c := range p.chunks {
		doneBytes += c.Pos
		if c.state == chunkActive {
			activeCount++
			if c.speedBps > 0 {
				activeSpeeds = append(activeSpeeds, c.speedBps)
			}
		}
	}
	return doneBytes, activeCount, activeSpeeds, p.stealCount
}

// Snapshot 生成按 Start 升序、首尾无缝覆盖的 ResumeState 快照（可直接交给 FileResumeStore.Save）。
func (p *ChunkPlanner) Snapshot(validator, sourceKey string) *ResumeState {
	p.mu.Lock()
	list := make([]ResumeChunk, len(p.chunks))
	for i, c := range p.chunks {
		pos := c.Pos
		length := c.Length()
		if pos > length {
			pos = length
		}
		list[i] = ResumeChunk{
			Start:    c.Start,
			End:      c.End,
			Position: pos,
		}
	}
	total := p.totalBytes
	p.mu.Unlock()

	sort.Slice(list, func(i, j int) bool {
		return list[i].Start < list[j].Start
	})
	return &ResumeState{
		Version:    ResumeFormatVersion,
		TotalBytes: total,
		Validator:  validator,
		SourceKey:  sourceKey,
		SavedAtUTC: time.Now().UTC(),
		Chunks:     list,
	}
}

// LaneProgress 将全文件分片进度压缩为 buckets 个 [0..100] 百分比槽位，供 WebUI 渲染连接车道条。
func (p *ChunkPlanner) LaneProgress(buckets int) []uint8 {
	if buckets <= 0 {
		buckets = DefaultLaneBuckets
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	out := make([]uint8, buckets)
	if p.totalBytes <= 0 {
		return out
	}

	bucketDone := make([]int64, buckets)
	bucketTotal := make([]int64, buckets)

	for i := 0; i < buckets; i++ {
		bStart := int64(i) * p.totalBytes / int64(buckets)
		bEnd := int64(i+1)*p.totalBytes/int64(buckets) - 1
		if i == buckets-1 {
			bEnd = p.totalBytes - 1
		}
		if bEnd >= bStart {
			bucketTotal[i] = bEnd - bStart + 1
		}
	}

	for _, c := range p.chunks {
		if c.Pos <= 0 {
			continue
		}
		doneStart := c.Start
		doneEnd := c.Start + c.Pos - 1
		if doneEnd > c.End {
			doneEnd = c.End
		}
		firstBucket := int(doneStart * int64(buckets) / p.totalBytes)
		lastBucket := int(doneEnd * int64(buckets) / p.totalBytes)
		if firstBucket < 0 {
			firstBucket = 0
		}
		if lastBucket >= buckets {
			lastBucket = buckets - 1
		}
		for bi := firstBucket; bi <= lastBucket; bi++ {
			bStart := int64(bi) * p.totalBytes / int64(buckets)
			bEnd := int64(bi+1)*p.totalBytes/int64(buckets) - 1
			if bi == buckets-1 {
				bEnd = p.totalBytes - 1
			}
			ovStart := doneStart
			if bStart > ovStart {
				ovStart = bStart
			}
			ovEnd := doneEnd
			if bEnd < ovEnd {
				ovEnd = bEnd
			}
			if ovEnd >= ovStart {
				bucketDone[bi] += ovEnd - ovStart + 1
			}
		}
	}

	for i := 0; i < buckets; i++ {
		if bucketTotal[i] <= 0 {
			continue
		}
		pct := bucketDone[i] * 100 / bucketTotal[i]
		if pct > 100 {
			pct = 100
		}
		out[i] = uint8(pct)
	}
	return out
}
