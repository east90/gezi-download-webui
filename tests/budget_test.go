package gezi_tests

import (
	"testing"

	"gezi/core/budget"
	"gezi/provider"
)

func TestPanDefaultBudgetsAndSpeedTiers(t *testing.T) {
	if got := budget.DefaultPanBudget(provider.PanQuark); got != 512 {
		t.Fatalf("quark default budget = %d, want 512", got)
	}
	if got := budget.DefaultPanBudget(provider.PanUC); got != 256 {
		t.Fatalf("uc default budget = %d, want 256", got)
	}
	if got := budget.DefaultPanBudget(provider.PanAliyun); got != 64 {
		t.Fatalf("aliyun default budget = %d, want 64", got)
	}
	if got := budget.DefaultPanBudget(provider.PanXunlei); got != 16 {
		t.Fatalf("xunlei default budget = %d, want 16", got)
	}

	// 三档天花板
	if budget.TierCeiling(budget.TierStandard) != 512 ||
		budget.TierCeiling(budget.TierBoost) != 1024 ||
		budget.TierCeiling(budget.TierOverload) != 3000 {
		t.Fatalf("unexpected tier ceilings")
	}
	if budget.NormalizeTier(-5) != budget.TierStandard || budget.NormalizeTier(99) != budget.TierOverload {
		t.Fatalf("NormalizeTier out of bounds failed")
	}
	if got := budget.ClampThreads(2048, budget.TierStandard); got != 512 {
		t.Fatalf("ClampThreads = %d, want 512", got)
	}
	if got := budget.EffectivePanCap(provider.PanQuark, budget.TierOverload, 4096); got != 3000 {
		t.Fatalf("EffectivePanCap overload = %d, want 3000", got)
	}

	// 迅雷 16 预算双任务阻塞下限降到 8，避免死等
	if got := budget.BlockingMinimum(16, 2); got != 8 {
		t.Fatalf("BlockingMinimum(16, 2) = %d, want 8", got)
	}
	if got := budget.SoftCap(512, 4); got != 256 {
		t.Fatalf("SoftCap(512, 4) = %d, want 256", got)
	}
}

func TestDownloadSizingPureFunctions(t *testing.T) {
	if budget.TrustsExpectedHash(provider.PanQuark) {
		t.Fatalf("quark expected hash should not be trusted")
	}
	for _, k := range []provider.PanKind{provider.PanUC, provider.PanAliyun, provider.PanXunlei} {
		if !budget.TrustsExpectedHash(k) {
			t.Fatalf("%s expected hash should be trusted", k)
		}
	}

	if budget.MemoryBufferBytes(true) != 512*1024*1024 || budget.MemoryBufferBytes(false) != 256*1024*1024 {
		t.Fatalf("unexpected memory buffer sizes")
	}
	if budget.PlannedConcurrency(1, 3) != 1 || budget.PlannedConcurrency(5, 3) != 3 {
		t.Fatalf("unexpected PlannedConcurrency")
	}
	if got := budget.PanBucketBudget(512, 1, 4, 16); got != 128 {
		t.Fatalf("PanBucketBudget = %d, want 128", got)
	}
	if got := budget.AdaptiveSliceBytes(0, 256*1024); got != 0 {
		t.Fatalf("AdaptiveSliceBytes(0) = %d, want 0", got)
	}
	if got := budget.AdaptiveSliceBytes(200*1024, 256*1024); got != 1000*1024 {
		t.Fatalf("AdaptiveSliceBytes = %d, want %d", got, 1000*1024)
	}
	if got := budget.TailShrink(1024*1024, 8, 512*1024, 256*1024); got != 256*1024 {
		t.Fatalf("TailShrink = %d, want 256KB", got)
	}

	// 小文件不浪费连接：1MB 文件按 512KB 最小片只推荐 2 连接
	if got := budget.RecommendedThreadsForSize(1024*1024, provider.PanQuark, budget.TierStandard, 0); got != 2 {
		t.Fatalf("RecommendedThreadsForSize(1MB) = %d, want 2", got)
	}
}

func TestSplitChunksExactCoverage(t *testing.T) {
	sizes := []int64{
		1,
		511 * 1024,
		5 * 1024 * 1024,
		24 * 1024 * 1024,
		88 * 1024 * 1024,
		500 * 1024 * 1024,
		5*1024*1024*1024 + 12345,
		100 * 1024 * 1024 * 1024,
	}
	threadCounts := []int{1, 16, 64, 512, 3000}

	for _, total := range sizes {
		for _, th := range threadCounts {
			parts := budget.SplitChunks(total, th)
			if len(parts) == 0 {
				t.Fatalf("SplitChunks(%d, %d) returned empty", total, th)
			}
			if parts[0].Start != 0 {
				t.Fatalf("SplitChunks(%d, %d) first start = %d, want 0", total, th, parts[0].Start)
			}
			var covered int64
			for i, p := range parts {
				if p.End < p.Start {
					t.Fatalf("invalid range at %d: %+v", i, p)
				}
				if i > 0 && p.Start != parts[i-1].End+1 {
					t.Fatalf("gap/overlap at %d for total=%d threads=%d: prev=%+v cur=%+v",
						i, total, th, parts[i-1], p)
				}
				covered += p.Length()
			}
			if parts[len(parts)-1].End != total-1 || covered != total {
				t.Fatalf("coverage mismatch for total=%d threads=%d: lastEnd=%d covered=%d",
					total, th, parts[len(parts)-1].End, covered)
			}

			// >=8MB 应启用 1MB 头部变长分片
			if total >= 8*1024*1024 && parts[0].Length() != 1*1024*1024 {
				t.Fatalf("expected 1MB head chunk for total=%d threads=%d, got %d",
					total, th, parts[0].Length())
			}
		}
	}
}

func TestAllocateThreadsWaterfillAndBounds(t *testing.T) {
	// 单文件直接给满 perFileCap
	single := budget.AllocateThreads([]int64{100 << 20}, 256, 512, 4, 3)
	if len(single) != 1 || single[0] != 256 {
		t.Fatalf("single allocate = %v, want [256]", single)
	}

	// 水位填充经典案例：30.78GB + 160.09MB, cap=256, budget=512, conc=3
	// 大文件撞 cap=256 后，多余预算必须流向小文件而非浪费掉
	alloc := budget.AllocateThreads(
		[]int64{30780 << 20, 160 << 20},
		256, 512, 4, 3,
	)
	if alloc[0] != 256 || alloc[1] != 256 {
		t.Fatalf("waterfill allocate = %v, want [256 256]", alloc)
	}

	// 未知大小退回均分
	unknown := budget.AllocateThreads([]int64{0, 0, 0}, 512, 512, 4, 3)
	if unknown[0] != 170 || unknown[1] != 170 || unknown[2] != 170 {
		t.Fatalf("unknown size allocate = %v, want [170 170 170]", unknown)
	}
}
