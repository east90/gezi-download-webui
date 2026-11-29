// GeZi-Web —— 多网盘高并发下载器
// Copyright (C) 2026  GeZi contributors
// SPDX-License-Identifier: AGPL-3.0-or-later

// Package budget 实现多网盘独立连接预算、三档性能模式、按文件大小推荐连接与分片、
// 以及多任务比例分配算法（对照 PanConnBudget / SpeedTier / DownloadSizing / ChunkSplitter / ThreadAllocator）。
// 所有函数均为纯计算、无 I/O、无全局可变状态。
package budget

import (
	"math"

	"gezi/provider"
)

const (
	// 各网盘安全默认总连接预算（依据实测服务端拐点）。
	DefaultBudgetQuark  = 512
	DefaultBudgetUC     = 256
	DefaultBudgetAliyun = 64
	DefaultBudgetXunlei = 16

	// 引擎物理并发上限。
	MaxRealConcurrency = 4096

	// 单任务启动时默认阻塞下限。
	MinBlockingFloor = 16

	// 批量分配时单文件默认最低连接数。
	DefaultMinPerFile = 4

	// 速度自适应分片参数。
	TargetSliceSeconds = 5.0
	MaxElasticSlice    = int64(4 * 1024 * 1024) // 4 MB
	DefaultInflightCap = 512

	// 机械盘 / 固态盘写缓冲上限。
	HDDMemoryBufferBytes = int64(512 * 1024 * 1024)
	SSDMemoryBufferBytes = int64(256 * 1024 * 1024)

	// 机械盘写合并批次参数。
	HDDBatchMaxCount = 512
	HDDBatchMaxBytes = int64(64 * 1024 * 1024)
)

// SpeedTier 表示三档性能模式（单文件并发天花板）。
type SpeedTier int

const (
	TierStandard SpeedTier = 0 // 标准：512
	TierBoost    SpeedTier = 1 // 输出：1024
	TierOverload SpeedTier = 2 // 超载：3000

	StandardCeiling = 512
	BoostCeiling    = 1024
	OverloadCeiling = 3000
)

// NormalizeTier 将任意整数归一到合法档位 [TierStandard, TierOverload]。
func NormalizeTier(tier SpeedTier) SpeedTier {
	if tier < TierStandard {
		return TierStandard
	}
	if tier > TierOverload {
		return TierOverload
	}
	return tier
}

// TierCeiling 返回指定性能档位的单文件并发天花板。
func TierCeiling(tier SpeedTier) int {
	switch NormalizeTier(tier) {
	case TierBoost:
		return BoostCeiling
	case TierOverload:
		return OverloadCeiling
	default:
		return StandardCeiling
	}
}

// TierName 返回档位中文名。
func TierName(tier SpeedTier) string {
	switch NormalizeTier(tier) {
	case TierBoost:
		return "输出"
	case TierOverload:
		return "超载"
	default:
		return "标准"
	}
}

// ClampThreads 按当前档位天花板夹取期望线程数（<=0 原样返回交由上层走默认逻辑）。
func ClampThreads(threads int, tier SpeedTier) int {
	if threads <= 0 {
		return threads
	}
	ceiling := TierCeiling(tier)
	if threads > ceiling {
		return ceiling
	}
	return threads
}

// DefaultPanBudget 返回指定网盘的实测安全默认连接预算（未知网盘回落夸克）。
func DefaultPanBudget(kind provider.PanKind) int {
	switch kind {
	case provider.PanUC:
		return DefaultBudgetUC
	case provider.PanAliyun:
		return DefaultBudgetAliyun
	case provider.PanXunlei:
		return DefaultBudgetXunlei
	default:
		return DefaultBudgetQuark
	}
}

// EffectivePanCap 返回给定网盘与性能档位下的单文件实际并发上限。
// 若 customCap > 0 则优先采用 customCap，但始终受 TierCeiling 与 MaxRealConcurrency 约束。
func EffectivePanCap(kind provider.PanKind, tier SpeedTier, customCap int) int {
	base := DefaultPanBudget(kind)
	if customCap > 0 {
		base = customCap
	}
	ceiling := TierCeiling(tier)
	if base > ceiling {
		base = ceiling
	}
	if base > MaxRealConcurrency {
		base = MaxRealConcurrency
	}
	if base < 1 {
		base = 1
	}
	return base
}

// SoftCap 返回同网盘并发运行 panRunning 个任务时，单任务的连接软上限：
// min(panBudget, max(1, panBudget/panRunning) * 2)。
func SoftCap(panBudget, panRunning int) int {
	if panBudget <= 0 {
		return 1
	}
	running := panRunning
	if running < 1 {
		running = 1
	}
	share := panBudget / running
	if share < 1 {
		share = 1
	}
	soft := share * 2
	if soft > panBudget {
		soft = panBudget
	}
	return soft
}

// BlockingMinimum 返回单任务开始时阻塞等待的连接数下限（保证迅雷 16 预算跑双任务时不假死）。
func BlockingMinimum(panBudget, panRunning int) int {
	if panBudget <= 0 {
		return 1
	}
	running := panRunning
	if running < 1 {
		running = 1
	}
	share := panBudget / running
	if share < 1 {
		share = 1
	}
	if share < MinBlockingFloor {
		return share
	}
	return MinBlockingFloor
}

// TrustsExpectedHash 判断该网盘接口返回的哈希元数据是否可信。
// 夸克实测元数据 MD5 与文件内容不一致，默认不信任；其余网盘保持信任。
func TrustsExpectedHash(kind provider.PanKind) bool {
	return kind != provider.PanQuark
}

// MemoryBufferBytes 返回共写落盘时的写缓冲上限（机械盘 512MB / 固态盘 256MB）。
func MemoryBufferBytes(isHDD bool) int64 {
	if isHDD {
		return HDDMemoryBufferBytes
	}
	return SSDMemoryBufferBytes
}

// PlannedConcurrency 计算连接预算的批次分母（单文件强制按 1 算，避免单任务吃不满线程）。
func PlannedConcurrency(jobCount, maxConcurrent int) int {
	if jobCount == 1 {
		return 1
	}
	planned := maxConcurrent
	if jobCount < planned {
		planned = jobCount
	}
	if planned < 1 {
		return 1
	}
	return planned
}

// PanBucketBudget 计算混合网盘批次中某一桶按任务占比分摊到的连接预算。
func PanBucketBudget(totalBudget, bucketCount, totalCount, minPerFile int) int {
	floor := minPerFile
	if floor < 1 {
		floor = 1
	}
	if totalBudget <= 0 || totalCount <= 0 || bucketCount <= 0 {
		return floor
	}
	if bucketCount > totalCount {
		bucketCount = totalCount
	}
	b := int(int64(totalBudget) * int64(bucketCount) / int64(totalCount))
	if b < floor {
		b = floor
	}
	if b > totalBudget {
		b = totalBudget
	}
	return b
}

// AdaptiveSliceBytes 按当前单连接平均速率计算末段补片大小（约 5 秒下完一片），夹在 [minBytes, 4MB]。
// 速度测不出来（<=0）时返回 0。
func AdaptiveSliceBytes(avgPerConnBps float64, minBytes int64) int64 {
	if avgPerConnBps <= 0 || minBytes <= 0 {
		return 0
	}
	want := avgPerConnBps * TargetSliceSeconds
	if want < float64(minBytes) {
		return minBytes
	}
	if want > float64(MaxElasticSlice) {
		return MaxElasticSlice
	}
	return int64(want)
}

// TailShrink 尾部收缩：剩余字节不足 workers*baseSlice 时将分片压到 remaining/workers（夹在 [minBytes, baseSlice]）。
func TailShrink(remaining int64, workers int, baseSlice, minBytes int64) int64 {
	if remaining <= 0 || baseSlice <= 0 || minBytes <= 0 {
		return 0
	}
	w := workers
	if w < 1 {
		w = 1
	}
	// 防溢出
	if baseSlice > math.MaxInt64/int64(w) {
		res := remaining / int64(w)
		if res < minBytes {
			return minBytes
		}
		if res > baseSlice {
			return baseSlice
		}
		return res
	}
	limit := int64(w) * baseSlice
	if remaining <= limit {
		res := remaining / int64(w)
		if res < minBytes {
			res = minBytes
		}
		if res > baseSlice {
			res = baseSlice
		}
		return res
	}
	return baseSlice
}

// RecommendedThreadsForSize 根据文件大小、网盘上限与性能档位计算合适的并发连接数。
// 小文件按最小有效片长（512KB / 256KB / 128KB）约束，避免开出大量空闲连接。
func RecommendedThreadsForSize(totalBytes int64, kind provider.PanKind, tier SpeedTier, customCap int) int {
	capThreads := EffectivePanCap(kind, tier, customCap)
	if totalBytes <= 0 {
		return capThreads
	}
	minSeg := minSegmentBytesForSize(totalBytes)
	maxUseful := int((totalBytes + minSeg - 1) / minSeg)
	if maxUseful < 1 {
		maxUseful = 1
	}
	if maxUseful < capThreads {
		return maxUseful
	}
	return capThreads
}

func minSegmentBytesForSize(total int64) int64 {
	switch {
	case total < 8*1024*1024:
		return 512 * 1024 // <8MB -> 512KB
	case total < 64*1024*1024:
		return 256 * 1024 // 8~64MB -> 256KB
	default:
		return 128 * 1024 // >=64MB -> 128KB（硬底线）
	}
}

func maxSegmentBytesForSize(total int64) int64 {
	switch {
	case total < 32*1024*1024:
		return 1 * 1024 * 1024 // <32MB -> 1MB
	case total < 256*1024*1024:
		return 2 * 1024 * 1024 // <256MB -> 2MB
	case total < 2*1024*1024*1024:
		return 8 * 1024 * 1024 // <2GB -> 8MB
	default:
		return 16 * 1024 * 1024 // >=2GB -> 16MB
	}
}

// ChunkRange 描述文件中的一个闭区间分片 [Start, End]。
type ChunkRange struct {
	Start int64
	End   int64
}

// Length 返回该分片的字节长度。
func (c ChunkRange) Length() int64 {
	if c.End < c.Start {
		return 0
	}
	return c.End - c.Start + 1
}

// SplitChunks 按「先定片长、再算片数 + 头部 1MB 变长分片」算法切分文件（对照 ChunkSplitter.cs）。
// 保证返回的区间严格按起点升序、首尾相接、完整覆盖 [0, total-1]，无缺口无重叠。
func SplitChunks(total int64, threads int) []ChunkRange {
	if total <= 0 {
		return nil
	}
	eff := threads
	if eff > MaxRealConcurrency {
		eff = MaxRealConcurrency
	}
	if eff < 1 {
		eff = 1
	}

	minSeg := minSegmentBytesForSize(total)
	maxSeg := maxSegmentBytesForSize(total)
	const maxPartsGuard int64 = 65536

	seg := total / (int64(eff) * 8)
	if seg < minSeg {
		seg = minSeg
	}
	if seg > maxSeg {
		seg = maxSeg
	}
	if seg < 1 {
		seg = 1
	}

	n := (total + seg - 1) / seg
	if n < 1 {
		n = 1
	}
	if n > maxPartsGuard {
		n = maxPartsGuard
	}

	finalSeg := (total + n - 1) / n
	if finalSeg < 1 {
		finalSeg = 1
	}

	// 头部变长分片（>=8MB 启用，最多 64MB / 256 片，每片 1MB）加速起播与边下边播
	const (
		headZoneMinTotal int64 = 8 * 1024 * 1024
		headZoneBytes    int64 = 64 * 1024 * 1024
		headSegBytes     int64 = 1 * 1024 * 1024
		headMaxParts     int64 = 256
	)

	if total >= headZoneMinTotal {
		headZone := total / 4
		if headZone > headZoneBytes {
			headZone = headZoneBytes
		}
		headParts := headZone / headSegBytes
		if headParts > headMaxParts {
			headParts = headMaxParts
		}
		headEnd := headParts*headSegBytes - 1
		remainTotal := total - (headEnd + 1)
		if headParts >= 2 && remainTotal >= minSeg {
			out := make([]ChunkRange, 0, int(headParts+n))
			var s int64
			for i := int64(0); i < headParts; i++ {
				out = append(out, ChunkRange{Start: s, End: s + headSegBytes - 1})
				s += headSegBytes
			}
			for s < total {
				e := s + finalSeg - 1
				if e >= total {
					e = total - 1
				}
				out = append(out, ChunkRange{Start: s, End: e})
				s = e + 1
			}
			return out
		}
	}

	out := make([]ChunkRange, 0, int(n))
	for i := int64(0); i < n; i++ {
		s := i * finalSeg
		if s >= total {
			break
		}
		e := s + finalSeg - 1
		if e >= total {
			e = total - 1
		}
		out = append(out, ChunkRange{Start: s, End: e})
	}
	return out
}

// AllocateThreads 将总预算按文件大小比例分配给一批任务（含波次放大与水位填充，对照 ThreadAllocator.cs）。
func AllocateThreads(sizes []int64, perFileCap, totalBudget, minPerFile, concurrency int) []int {
	capVal := perFileCap
	if capVal < 1 {
		capVal = 1
	}
	minVal := minPerFile
	if minVal < 1 {
		minVal = 1
	}
	if minVal > capVal {
		minVal = capVal
	}

	n := len(sizes)
	result := make([]int, n)
	if n == 0 {
		return result
	}
	if n == 1 {
		result[0] = capVal
		return result
	}

	k := concurrency
	if k < 1 {
		k = 1
	}
	waves := (n + k - 1) / k
	if waves < 1 {
		waves = 1
	}
	effBudget := int64(totalBudget) * int64(waves)

	var totalSize int64
	for _, sz := range sizes {
		if sz > 0 {
			totalSize += sz
		}
	}

	// 大小全部未知 -> 退回均分
	if totalSize <= 0 {
		even := int(effBudget / int64(n))
		if even < minVal {
			even = minVal
		}
		if even > capVal {
			even = capVal
		}
		for i := range result {
			result[i] = even
		}
		return result
	}

	for i, sz := range sizes {
		var share float64
		if sz > 0 {
			share = float64(effBudget) * (float64(sz) / float64(totalSize))
		}
		t := int(math.Round(share))
		if t < minVal {
			t = minVal
		}
		if t > capVal {
			t = capVal
		}
		result[i] = t
	}

	// 四舍五入溢出扣回（下限优先于预算）
	var sum int64
	for _, v := range result {
		sum += int64(v)
	}
	for guard := 0; sum > effBudget && guard < 100000; guard++ {
		best := -1
		for i := range result {
			if result[i] > minVal && (best < 0 || result[i] > result[best]) {
				best = i
			}
		}
		if best < 0 {
			break
		}
		result[best]--
		sum--
	}

	// 水位填充：把被 perFileCap 封顶省下的余量按大小比例继续分给未封顶项
	for round := 0; round < 64; round++ {
		var used int64
		for _, v := range result {
			used += int64(v)
		}
		slack := effBudget - used
		if slack <= 0 {
			break
		}

		var activeSize int64
		for i, sz := range sizes {
			if sz > 0 && result[i] < capVal {
				activeSize += sz
			}
		}
		if activeSize <= 0 {
			break
		}

		progressed := false
		for i, sz := range sizes {
			if sz <= 0 || result[i] >= capVal {
				continue
			}
			add := slack * sz / activeSize
			if add <= 0 {
				continue
			}
			room := int64(capVal - result[i])
			if add > room {
				add = room
			}
			result[i] += int(add)
			progressed = true
		}
		if progressed {
			continue
		}

		// 剩余零头按文件从大到小逐个 +1
		for pass := 0; pass < n && slack > 0; pass++ {
			best := -1
			for i, sz := range sizes {
				if sz <= 0 || result[i] >= capVal {
					continue
				}
				if best < 0 || sz > sizes[best] {
					best = i
				}
			}
			if best < 0 {
				break
			}
			result[best]++
			slack--
		}
		break
	}

	return result
}
