// GeZi-Web —— 多网盘高并发下载器
// Copyright (C) 2026  GeZi contributors
// SPDX-License-Identifier: AGPL-3.0-or-later

package engine

import (
	"math"
	"sort"
	"sync"
	"time"
)

// ---------------- 1. 慢连接重连节流器（SpeedReconnectGovernor） ----------------

const (
	// ReconnectWindow 默认滚动窗口 10 秒。
	ReconnectWindow = 10 * time.Second
	// MaxReconnectsPerWindow 窗口内最多允许 4 次“因慢重连”，防止集体掉速重连风暴。
	MaxReconnectsPerWindow = 4
)

// SpeedReconnectGovernor 限制“因慢而重连”的全局频率（对照 SpeedReconnectGovernor.cs）。
// 出错重连（超时/503/断流）不受此限制。
type SpeedReconnectGovernor struct {
	mu           sync.Mutex
	window       time.Duration
	maxPerWindow int
	windowStart  time.Time
	count        int
	nowFunc      func() time.Time
}

// NewSpeedReconnectGovernor 创建慢重连节流器。参数 <=0 时采用默认值（10s / 4 次）。
func NewSpeedReconnectGovernor(window time.Duration, maxPerWindow int) *SpeedReconnectGovernor {
	if window <= 0 {
		window = ReconnectWindow
	}
	if maxPerWindow <= 0 {
		maxPerWindow = MaxReconnectsPerWindow
	}
	return &SpeedReconnectGovernor{
		window:       window,
		maxPerWindow: maxPerWindow,
		nowFunc:      time.Now,
	}
}

// SetClock 注入自定义时钟（仅用于确定性单元测试）。
func (g *SpeedReconnectGovernor) SetClock(fn func() time.Time) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if fn == nil {
		g.nowFunc = time.Now
		return
	}
	g.nowFunc = fn
}

// TryAcquire 申请一次“因慢而重连”的许可。拿到返回 true，被节流返回 false。
func (g *SpeedReconnectGovernor) TryAcquire() bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	now := g.nowFunc()
	if g.windowStart.IsZero() || now.Sub(g.windowStart) >= g.window || now.Before(g.windowStart) {
		g.windowStart = now
		g.count = 1
		return g.count <= g.maxPerWindow
	}
	g.count++
	return g.count <= g.maxPerWindow
}

// Reset 重置窗口计数。
func (g *SpeedReconnectGovernor) Reset() {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.windowStart = time.Time{}
	g.count = 0
}

// ---------------- 2. Range 忽略降级闸门（RangeDowngradeGate） ----------------

const (
	// DefaultRangeDowngradeTolerance 60 秒窗口内最多容忍 3 次偶发 HTTP 200（仅单分片重试）。
	DefaultRangeDowngradeTolerance = 3
	// DefaultRangeDowngradeWindow 统计窗口（60 秒）。
	DefaultRangeDowngradeWindow = 60 * time.Second
)

// RangeDowngradeGate 区分“偶发 200”与“服务端真不支持 Range”（对照 RangeDowngradeGate.cs）。
// 每个下载任务独立持有，绝不跨任务共享。
type RangeDowngradeGate struct {
	mu        sync.Mutex
	tolerance int
	window    time.Duration
	count     int
	firstAt   time.Time
}

// NewRangeDowngradeGate 创建单任务 Range 降级闸门。
func NewRangeDowngradeGate(tolerance int, window time.Duration) *RangeDowngradeGate {
	if tolerance <= 0 {
		tolerance = DefaultRangeDowngradeTolerance
	}
	if window <= 0 {
		window = DefaultRangeDowngradeWindow
	}
	return &RangeDowngradeGate{
		tolerance: tolerance,
		window:    window,
	}
}

// Count 返回当前窗口内累计收到的 200 次数。
func (g *RangeDowngradeGate) Count() int {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.count
}

// Reset 清零计数。
func (g *RangeDowngradeGate) Reset() {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.count = 0
	g.firstAt = time.Time{}
}

// Observe 记录一次“带 Range 请求却收到 HTTP 200”。
// 返回 true 表示已超过容忍上限（> tolerance），应当安全降级为单流从 0 下载；
// 返回 false 表示仍在偶发容忍范围内，仅对当前分片重试而不销毁已完成进度。
func (g *RangeDowngradeGate) Observe(now time.Time) bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.count == 0 || now.Sub(g.firstAt) > g.window || now.Before(g.firstAt) {
		g.count = 1
		g.firstAt = now
	} else {
		g.count++
	}
	return g.count > g.tolerance
}

// ---------------- 3. 慢连接看门狗纯计算（SlowWatchdog） ----------------

const (
	// DeathFloorBps 死亡底线：无论同伴多慢，低于 4 KB/s 视为坏连接/半断流。
	DeathFloorBps int64 = 4 * 1024
	// MinMedianSamples 计算同伴中位数的最低样本数。
	MinMedianSamples = 2
	// ReconnectCostMs 重连握手成本估计（毫秒）。
	ReconnectCostMs int64 = 1000
	// EndgameReconnectCostMs 收尾期重连成本门槛（5 秒，避免尾部几 KB 反复重连）。
	EndgameReconnectCostMs int64 = 5000
)

// MedianSpeed 计算一组连接速度的中位数（负数按 0 计）。
func MedianSpeed(values []float64) float64 {
	if len(values) == 0 {
		return 0
	}
	sorted := make([]float64, len(values))
	for i, v := range values {
		if v > 0 {
			sorted[i] = v
		}
	}
	sort.Float64s(sorted)
	n := len(sorted)
	if n%2 == 1 {
		return sorted[n/2]
	}
	return (sorted[n/2-1] + sorted[n/2]) / 2.0
}

// DynamicFloorFromMedian 由在飞连接速度中位数乘以比例（默认 0.5）算出动态判慢线。
func DynamicFloorFromMedian(medianBps, ratio float64) int64 {
	if medianBps <= 0 || ratio <= 0 {
		return 0
	}
	return int64(medianBps * ratio)
}

// EffectiveSlowFloor 计算本轮生效的判慢线（有动态线时绝不被绝对下限拉高，且恒 >= deathFloor）。
func EffectiveSlowFloor(dynamicFloor, absoluteFloor, deathFloor int64) int64 {
	death := deathFloor
	if death <= 0 {
		death = DeathFloorBps
	}
	chosen := absoluteFloor
	if dynamicFloor > 0 {
		chosen = dynamicFloor
	}
	if chosen > death {
		return chosen
	}
	return death
}

// ShouldReconnectSlow 判断一条慢连接是否值得断开重连（对照 SlowWatchdog.ShouldReconnect）。
// 窗口内 0 字节（bps <= 0）且仍有剩余时立刻返回 true（彻底挂死不能傻等超时）。
func ShouldReconnectSlow(bps float64, remainingBytes, costMs int64) bool {
	if remainingBytes <= 0 {
		return false
	}
	cost := costMs
	if cost <= 0 {
		cost = ReconnectCostMs
	}
	if bps <= 0 {
		return true
	}
	remainMs := float64(remainingBytes) * 1000.0 / bps
	return remainMs > float64(cost)
}

// ---------------- 4. 连接数爬山控制器（ConnectionClimber） ----------------

const (
	ClimberAdjustIntervalMs  int64 = 30_000
	ClimberStepUpPercent     int64 = 25
	ClimberRevertDropPercent int64 = 15
	ClimberStallResetMs      int64 = 20_000
	ClimberMinTarget         int   = 16
	ClimberCeilingForgetMs   int64 = 300_000 // 5 分钟后忘掉旧拐点重新试探
)

// ConnectionClimber 带迟滞的连接数爬山控制器（对照 ConnectionClimber.cs）。
// 30s 爬坡 +25%、总速跌 >15% 回退并记忆拐点 5 分钟、20s 零速停滞立刻减半重开。
type ConnectionClimber struct {
	mu           sync.Mutex
	lastAdjustMs int64
	lastTotalBps int64
	lastTarget   int
	target       int
	ceiling      int
	ceilingSetMs int64
	stallSinceMs int64
}

// NewConnectionClimber 创建爬山控制器。
func NewConnectionClimber(startTarget int) *ConnectionClimber {
	c := &ConnectionClimber{}
	c.Reset(startTarget)
	return c
}

// Reset 重置状态与拐点记忆。
func (c *ConnectionClimber) Reset(startTarget int) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.lastAdjustMs = -1
	c.lastTotalBps = 0
	if startTarget > 0 {
		c.lastTarget = startTarget
		c.target = startTarget
	} else {
		c.lastTarget = 0
		c.target = 0
	}
	c.ceiling = math.MaxInt
	c.ceilingSetMs = -1
	c.stallSinceMs = -1
}

// Target 返回当前建议的目标并发数。
func (c *ConnectionClimber) Target() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.target
}

// Ceiling 返回已记忆的拐点上限（math.MaxInt 表示尚未探明）。
func (c *ConnectionClimber) Ceiling() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.ceiling
}

// Evaluate 喂入一次速度观测，返回新的目标并发数（<=0 表示本轮不调整）。
func (c *ConnectionClimber) Evaluate(nowMs, totalBps int64, hardCeiling, inFlight int) int {
	c.mu.Lock()
	defer c.mu.Unlock()

	if hardCeiling < ClimberMinTarget {
		hardCeiling = ClimberMinTarget
	}

	if c.stallSinceMs < 0 {
		if c.ceiling != math.MaxInt && c.ceilingSetMs >= 0 && nowMs-c.ceilingSetMs >= ClimberCeilingForgetMs {
			c.ceiling = math.MaxInt
			c.ceilingSetMs = -1
		}
	}

	// 首次观测：确立初值
	if c.lastAdjustMs < 0 {
		if c.target <= 0 || c.target > hardCeiling {
			c.target = hardCeiling
		}
		c.lastAdjustMs = nowMs
		c.lastTotalBps = totalBps
		return c.target
	}

	// 20 秒连续零速停滞：不受 30 秒节流限制，立刻减半重开
	if totalBps <= 0 {
		if c.stallSinceMs < 0 {
			c.stallSinceMs = nowMs
		} else if nowMs-c.stallSinceMs >= ClimberStallResetMs && inFlight > 0 {
			c.stallSinceMs = nowMs
			c.lastAdjustMs = nowMs
			c.lastTotalBps = 0
			half := c.target / 2
			if half < ClimberMinTarget {
				half = ClimberMinTarget
			}
			if half > hardCeiling {
				half = hardCeiling
			}
			c.target = half
			return c.target
		}
		return 0
	}
	c.stallSinceMs = -1

	// 30 秒节流
	if nowMs-c.lastAdjustMs < ClimberAdjustIntervalMs {
		return 0
	}

	prevBps := c.lastTotalBps
	c.lastAdjustMs = nowMs
	c.lastTotalBps = totalBps
	if prevBps <= 0 {
		return 0
	}

	// 跌幅超过 15%：回退并记忆拐点 5 分钟
	if totalBps*100 < prevBps*(100-ClimberRevertDropPercent) {
		if c.lastTarget > 0 && c.lastTarget < c.ceiling {
			c.ceiling = c.lastTarget
			c.ceilingSetMs = nowMs
		}
		back := c.lastTarget
		if back <= 0 {
			back = c.target
		}
		if back < ClimberMinTarget {
			back = ClimberMinTarget
		}
		if back > c.ceiling {
			back = c.ceiling
		}
		if back > hardCeiling {
			back = hardCeiling
		}
		c.target = back
		return c.target
	}

	// 在飞连接数未涨起来说明瓶颈不在连接数
	if inFlight > 0 && inFlight < ClimberMinTarget {
		return 0
	}

	next := int(int64(c.target) * (100 + ClimberStepUpPercent) / 100)
	if next > hardCeiling {
		next = hardCeiling
	}
	if next > c.ceiling {
		next = c.ceiling
	}
	if next <= c.target {
		return 0
	}
	c.lastTarget = c.target
	c.target = next
	return c.target
}

// ---------------- 5. 双速率带宽计量器（Bandwidth：1s 瞬时 + 5s 平滑） ----------------

// Bandwidth 提供 1 秒瞬时速度与 5 秒滑动窗口平滑速度（DisplaySpeed，供 WebUI 稳定展示）。
type Bandwidth struct {
	mu           sync.Mutex
	nowFunc      func() time.Time
	lastCheck    time.Time
	bucketBytes  int64
	totalBytes   int64
	startedAt    time.Time
	instantSpeed float64
	window       [5]float64
	windowCount  int
	windowIdx    int
	displaySpeed float64
}

// NewBandwidth 创建带宽计量器。
func NewBandwidth() *Bandwidth {
	now := time.Now()
	return &Bandwidth{
		nowFunc:   time.Now,
		lastCheck: now,
		startedAt: now,
	}
}

// SetClock 注入自定义时钟（测试用）。
func (b *Bandwidth) SetClock(fn func() time.Time) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if fn == nil {
		b.nowFunc = time.Now
	} else {
		b.nowFunc = fn
	}
	now := b.nowFunc()
	b.lastCheck = now
	b.startedAt = now
}

// Add 记入新收到的字节数，并在跨越 1 秒检查点时更新瞬时速率与 5 秒平滑速率。
func (b *Bandwidth) Add(n int64) {
	if n <= 0 {
		return
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	b.bucketBytes += n
	b.totalBytes += n
	b.rollLocked(b.nowFunc())
}

// Sample 强制在当前时刻刷新一次速率读数（即使这段时间收到了 0 字节，速度也会自然衰减为 0）。
func (b *Bandwidth) Sample() (instant, display float64) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.rollLocked(b.nowFunc())
	if b.instantSpeed == 0 && b.bucketBytes > 0 {
		elapsed := b.nowFunc().Sub(b.lastCheck).Seconds()
		if elapsed > 0.05 {
			cur := float64(b.bucketBytes) / elapsed
			return cur, cur
		}
	}
	return b.instantSpeed, b.displaySpeed
}

// AverageSpeed 返回自启动以来的整体平均速度（字节/秒）。
func (b *Bandwidth) AverageSpeed() float64 {
	b.mu.Lock()
	defer b.mu.Unlock()
	elapsed := b.nowFunc().Sub(b.startedAt).Seconds()
	if elapsed <= 0.01 {
		return 0
	}
	return float64(b.totalBytes) / elapsed
}

// Reset 清零全部统计。
func (b *Bandwidth) Reset() {
	b.mu.Lock()
	defer b.mu.Unlock()
	now := b.nowFunc()
	b.lastCheck = now
	b.startedAt = now
	b.bucketBytes = 0
	b.totalBytes = 0
	b.instantSpeed = 0
	b.window = [5]float64{}
	b.windowCount = 0
	b.windowIdx = 0
	b.displaySpeed = 0
}

func (b *Bandwidth) rollLocked(now time.Time) {
	elapsed := now.Sub(b.lastCheck)
	if elapsed < time.Second {
		return
	}
	secs := elapsed.Seconds()
	if secs <= 0 {
		return
	}
	spd := float64(b.bucketBytes) / secs
	b.instantSpeed = spd
	b.bucketBytes = 0
	b.lastCheck = now

	b.window[b.windowIdx] = spd
	b.windowIdx = (b.windowIdx + 1) % len(b.window)
	if b.windowCount < len(b.window) {
		b.windowCount++
	}
	var sum float64
	for i := 0; i < b.windowCount; i++ {
		sum += b.window[i]
	}
	b.displaySpeed = sum / float64(b.windowCount)
}
