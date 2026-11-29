package gezi_tests

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"gezi/engine"
	"gezi/provider"
)

func TestResumeStoreFormatUsabilityAndGapRecovery(t *testing.T) {
	dir := t.TempDir()
	resumeDir := filepath.Join(dir, "resume")
	dest := filepath.Join(dir, "downloads", "demo video.mp4")

	store := engine.NewFileResumeStore(resumeDir)
	rp := store.StatePath(dest)
	if !strings.HasPrefix(rp, resumeDir) || !strings.HasSuffix(rp, engine.ResumeExtension) {
		t.Fatalf("ResumePath = %q, expected under %q", rp, resumeDir)
	}

	state := &engine.ResumeState{
		Version:    engine.ResumeFormatVersion,
		TotalBytes: 3000,
		Validator:  `"etag with spaces & quotes"`,
		SourceKey:  engine.BuildSourceKey(3000, provider.PanQuark, "fid_xyz"),
		SavedAtUTC: time.Now().UTC(),
		Chunks: []engine.ResumeChunk{
			{Start: 0, End: 999, Position: 1000},
			{Start: 1000, End: 1999, Position: 450},
			{Start: 2000, End: 2999, Position: 0},
		},
	}
	if !state.IsUsable() || state.ReceivedBytes() != 1450 {
		t.Fatalf("state should be usable with 1450 received, got usable=%v recv=%d", state.IsUsable(), state.ReceivedBytes())
	}

	if err := store.Save(dest, state); err != nil {
		t.Fatalf("Save: %v", err)
	}
	info, err := os.Stat(rp)
	if err != nil || info.Mode().Perm() != 0o600 {
		t.Fatalf("resume file perm = %#o (err=%v), want 0600", info.Mode().Perm(), err)
	}

	loaded := store.Load(dest)
	if loaded == nil {
		t.Fatal("Load returned nil for valid state")
	}
	if loaded.TotalBytes != 3000 || loaded.Validator != state.Validator || loaded.SourceKey != state.SourceKey || loaded.ReceivedBytes() != 1450 {
		t.Fatalf("loaded state mismatch: %+v", loaded)
	}

	// 损坏检验：空洞、越界 Position、错总长一律返回 unusable
	badGap := &engine.ResumeState{
		Version:    1,
		TotalBytes: 3000,
		Chunks: []engine.ResumeChunk{
			{Start: 0, End: 999, Position: 1000},
			{Start: 1500, End: 2999, Position: 500},
		},
	}
	if badGap.IsUsable() {
		t.Fatal("state with gap must fail IsUsable")
	}
	if !badGap.CoversAll() {
		t.Fatal("state covering 0..2999 should satisfy CoversAll")
	}
	if inserted := badGap.FillGapsWithPendingChunks(); inserted != 1 || !badGap.IsUsable() {
		t.Fatalf("FillGapsWithPendingChunks failed: inserted=%d usable=%v", inserted, badGap.IsUsable())
	}

	badOverflow := &engine.ResumeState{
		Version:    1,
		TotalBytes: 1000,
		Chunks:     []engine.ResumeChunk{{Start: 0, End: 999, Position: 1001}},
	}
	if badOverflow.IsUsable() {
		t.Fatal("Position > Length must fail IsUsable")
	}
}

func TestGovernorsClimberWatchdogAndBandwidth(t *testing.T) {
	// 1) SpeedReconnectGovernor: 10s 窗口内最多 4 次，第 5 次拒绝，跨窗后恢复
	now := time.Date(2026, 11, 29, 12, 0, 0, 0, time.UTC)
	gov := engine.NewSpeedReconnectGovernor(10*time.Second, 4)
	gov.SetClock(func() time.Time { return now })
	for i := 0; i < 4; i++ {
		if !gov.TryAcquire() {
			t.Fatalf("permit #%d should succeed", i+1)
		}
	}
	if gov.TryAcquire() {
		t.Fatal("5th permit within 10s window must be rejected")
	}
	now = now.Add(11 * time.Second)
	if !gov.TryAcquire() {
		t.Fatal("permit after window rollover should succeed")
	}

	// 2) RangeDowngradeGate: 60s 内 3 次容忍，第 4 次触发降级；跨 60s 重置不误杀
	gate := engine.NewRangeDowngradeGate(3, 60*time.Second)
	t0 := now
	if gate.Observe(t0) || gate.Observe(t0.Add(5*time.Second)) || gate.Observe(t0.Add(10*time.Second)) {
		t.Fatal("first 3 sporadic 200s must be tolerated")
	}
	if !gate.Observe(t0.Add(15 * time.Second)) {
		t.Fatal("4th 200 within 60s must trigger downgrade")
	}
	// 跨越 60s 窗口后重新计数
	if gate.Observe(t0.Add(80 * time.Second)) {
		t.Fatal("200 after 60s window expiry must reset count and not downgrade")
	}

	// 3) SlowWatchdog: 中位数判慢线不被绝对下限拉高，0 速死连接必重连
	med := engine.MedianSpeed([]float64{13_000, 14_000, 13_500, 100_000})
	if med != 13_750 {
		t.Fatalf("MedianSpeed = %v, want 13750", med)
	}
	dyn := engine.DynamicFloorFromMedian(med, 0.5)
	eff := engine.EffectiveSlowFloor(dyn, 16*1024, engine.DeathFloorBps)
	if eff != dyn {
		t.Fatalf("EffectiveSlowFloor = %d, want dynamic %d (must not be inflated by 16KB absolute floor)", eff, dyn)
	}
	if !engine.ShouldReconnectSlow(0, 64*1024, engine.ReconnectCostMs) {
		t.Fatal("0 B/s stalled connection with remaining bytes must reconnect")
	}
	if engine.ShouldReconnectSlow(100*1024, 10*1024, engine.ReconnectCostMs) {
		t.Fatal("fast tail finishing in 100ms should not reconnect")
	}

	// 4) ConnectionClimber: 30s +25%、跌 >15% 回退记拐点、5 分钟忘拐点、20s 零速减半
	cl := engine.NewConnectionClimber(64)
	if got := cl.Evaluate(0, 1000, 256, 64); got != 64 {
		t.Fatalf("init evaluate = %d, want 64", got)
	}
	// 10s 未到 30s 间隔不调整
	if got := cl.Evaluate(10_000, 1200, 256, 64); got != 0 {
		t.Fatalf("before 30s should return 0, got %d", got)
	}
	// 30s 提速 +25%: 64 -> 80
	if got := cl.Evaluate(30_000, 1200, 256, 64); got != 80 {
		t.Fatalf("step up at 30s = %d, want 80", got)
	}
	// 60s 暴跌 >15% (1200 -> 900): 回退 64 并记住 Ceiling=64
	if got := cl.Evaluate(60_000, 900, 256, 80); got != 64 || cl.Ceiling() != 64 {
		t.Fatalf("revert at 60s = (%d, ceiling=%d), want (64, 64)", got, cl.Ceiling())
	}
	// 5 分钟后忘掉拐点，可再次爬坡
	if got := cl.Evaluate(360_000, 1000, 256, 64); got != 80 {
		t.Fatalf("after 5m ceiling forget should climb to 80, got %d", got)
	}
	// 连续 20s 零速停滞立刻减半 (80 -> 40)
	_ = cl.Evaluate(370_000, 0, 256, 80)
	if got := cl.Evaluate(390_000, 0, 256, 80); got != 40 {
		t.Fatalf("20s stall should halve target to 40, got %d", got)
	}

	// 5) Bandwidth: 1s 瞬时 + 5s 平滑窗口
	bwNow := t0
	bw := engine.NewBandwidth()
	bw.SetClock(func() time.Time { return bwNow })
	bw.Add(1000)
	bwNow = bwNow.Add(time.Second)
	bw.Add(0)
	inst1, disp1 := bw.Sample()
	if inst1 != 1000 || disp1 != 1000 {
		t.Fatalf("sample 1 = (%v, %v), want (1000, 1000)", inst1, disp1)
	}
	bw.Add(3000)
	bwNow = bwNow.Add(time.Second)
	inst2, disp2 := bw.Sample()
	if inst2 != 3000 || disp2 != 2000 {
		t.Fatalf("sample 2 = (%v, %v), want (3000, 2000)", inst2, disp2)
	}
}

func TestChunkPlannerPriorityWindowAndLanes(t *testing.T) {
	// 16MB 文件，16 线程：包含 1MB 头部变长分片
	p := engine.NewChunkPlannerFromSplit(16*1024*1024, 16, 1024*1024)
	// 设置边下边播优先级窗口在 10MB 处
	p.SetPriorityWindow(10*1024*1024, 2*1024*1024)

	c, start, end, ok := p.Acquire()
	if !ok {
		t.Fatal("Acquire failed")
	}
	if end < 10*1024*1024 || start > 12*1024*1024 {
		t.Fatalf("priority window chunk expected near 10MB, got [%d, %d]", start, end)
	}
	off, allowed := p.BeginWrite(c, int(c.Length()))
	if off != start || int64(allowed) != c.Length() {
		t.Fatalf("BeginWrite = (%d, %d)", off, allowed)
	}
	done, rem := p.CommitWrite(c, allowed, 500_000)
	if !done || rem != 0 {
		t.Fatalf("CommitWrite = (%v, %d), want (true, 0)", done, rem)
	}
	p.FinishOrRequeue(c)

	lanes := p.LaneProgress(64)
	if len(lanes) != 64 {
		t.Fatalf("lanes len = %d, want 64", len(lanes))
	}
	nonZero := 0
	for _, v := range lanes {
		if v > 0 {
			nonZero++
		}
	}
	if nonZero == 0 {
		t.Fatal("expected non-zero lane buckets after completing a chunk")
	}
}
