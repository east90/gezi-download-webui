// GeZi-Web —— 多网盘高并发下载器
// Copyright (C) 2026  GeZi contributors
// SPDX-License-Identifier: AGPL-3.0-or-later

// Package link 提供直链质量启发式评分、URL 内嵌过期时间戳解析与线程安全短时直链缓存
// （对照 LinkQuality.cs / LinkLifetime.cs / LinkCache.cs）。
package link

import (
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"gezi/provider"
)

const (
	// FastPathScore 入口 1 快速路径质量门槛：https(100) + 至少一种签名参数(30)。
	FastPathScore = 130

	// ServerSeconds 服务端直链默认有效期（秒）。夸克 / UC 实测约 300 秒（5 分钟）。
	ServerSeconds = 300

	// UsableRatio 自愈估算时一次刷新实际可用比例（留 25% 余量，避免贴着边界才刷新）。
	UsableRatio = 0.75

	// CacheSeconds 本地缓存可用时长（秒），必须严格小于 ServerSeconds。
	CacheSeconds = 240

	// DefaultLeadDuration 判定“临近过期”的默认提前量（75 秒 = 300 * (1 - 0.75)）。
	DefaultLeadDuration = 75 * time.Second
)

// Score 对单条直链 URL 进行纯本地启发式质量打分。返回负值表示不可用。
func Score(rawURL string) int {
	if len(rawURL) <= 20 {
		return -1
	}
	lower := strings.ToLower(rawURL)
	score := 0

	// 1) 必须是 https：http 直链在多数网络下容易被劫持或降速
	if strings.HasPrefix(lower, "https://") {
		score += 100
	}

	// 2) 签名参数完整度
	if strings.Contains(lower, "auth_key=") {
		score += 30
	}
	if strings.Contains(lower, "expires=") {
		score += 15
	}
	if strings.Contains(lower, "signature=") {
		score += 15
	}

	// 3) 域名倾向：直连 CDN 域名通常比跳转壳少一跳
	if strings.Contains(lower, ".quark.cn") {
		score += 10
	}
	if strings.Contains(lower, ".uc.cn") {
		score += 6
	}
	if strings.Contains(lower, "cdn") {
		score += 5
	}

	// 4) 明显占位/错误页直接判负
	if strings.Contains(lower, "error") ||
		strings.Contains(lower, "denied") ||
		strings.Contains(lower, "forbidden") {
		score -= 200
	}

	// 5) 极短 URL 多半是跳转壳而非真实直链
	if len(rawURL) < 60 {
		score -= 20
	}

	return score
}

// IsUsable 判断一批直链结果是否至少有一条非空且长度合理的 URL。
func IsUsable(links []provider.DownloadLink) bool {
	for _, l := range links {
		if len(l.DownloadURL) > 20 {
			return true
		}
	}
	return false
}

// TotalScore 计算一组直链的总质量分（负分项按 0 计）。
func TotalScore(links []provider.DownloadLink) int64 {
	var sum int64
	for _, l := range links {
		if s := Score(l.DownloadURL); s > 0 {
			sum += int64(s)
		}
	}
	return sum
}

// AvgScore 计算一组直链的平均质量分，空列表返回 -1。
func AvgScore(links []provider.DownloadLink) float64 {
	if len(links) == 0 {
		return -1
	}
	return float64(TotalScore(links)) / float64(len(links))
}

// ParseExpiry 从直链 URL 的查询参数中解析过期时间戳（支持 Expires / e / exp / auth_key）。
// 解析成功返回 (expiryUTC, true)，否则返回 (zero, false)。
func ParseExpiry(rawURL string) (time.Time, bool) {
	u, err := url.Parse(strings.TrimSpace(rawURL))
	if err != nil || u.RawQuery == "" {
		return time.Time{}, false
	}
	q := u.Query()

	// 查找指定键（不区分大小写）
	getCI := func(want string) string {
		if v := q.Get(want); v != "" {
			return v
		}
		for k, vals := range q {
			if strings.EqualFold(k, want) && len(vals) > 0 && vals[0] != "" {
				return vals[0]
			}
		}
		return ""
	}

	// 1) 直接 Unix 秒级时间戳参数（阿里 OSS: Expires；夸克/UC: e / exp / x-oss-expires）
	for _, key := range []string{"Expires", "e", "exp", "expire"} {
		if ts, ok := parseUnixTimestamp(getCI(key)); ok {
			return ts, true
		}
	}

	// 2) auth_key=<unix_ts>-<rand>-<uid>-<md5>（阿里云 CDN / 夸克 / 迅雷常见签名格式）
	if ak := getCI("auth_key"); ak != "" {
		first, _, _ := strings.Cut(ak, "-")
		if ts, ok := parseUnixTimestamp(first); ok {
			return ts, true
		}
	}

	return time.Time{}, false
}

func parseUnixTimestamp(s string) (time.Time, bool) {
	s = strings.TrimSpace(s)
	if s == "" {
		return time.Time{}, false
	}
	v, err := strconv.ParseInt(s, 10, 64)
	if err != nil {
		return time.Time{}, false
	}
	// 支持秒级（>= 2001-09-09）与毫秒级（>= 1e12）
	if v >= 1_000_000_000_000 {
		return time.UnixMilli(v).UTC(), true
	}
	if v >= 1_000_000_000 {
		return time.Unix(v, 0).UTC(), true
	}
	return time.Time{}, false
}

// RemainingTTL 返回直链距离过期还剩多少时间（若 URL 中包含可识别的过期时间戳）。
func RemainingTTL(rawURL string, now time.Time) (time.Duration, bool) {
	exp, ok := ParseExpiry(rawURL)
	if !ok {
		return 0, false
	}
	return exp.Sub(now), true
}

// IsNearExpiry 判断直链是否已过期或剩余有效期小于 lead（默认 DefaultLeadDuration）。
// 若 URL 中不包含时间戳则返回 false，交由本地缓存 TTL 判定。
func IsNearExpiry(rawURL string, now time.Time, lead time.Duration) bool {
	if lead <= 0 {
		lead = DefaultLeadDuration
	}
	rem, ok := RemainingTTL(rawURL, now)
	if !ok {
		return false
	}
	return rem <= lead
}

// Cache 提供并发安全的内存直链短时缓存（按 fid 索引，防止反复触发网盘取链频率风控）。
type Cache struct {
	mu      sync.RWMutex
	ttl     time.Duration
	lead    time.Duration
	nowFunc func() time.Time
	entries map[string]cacheEntry
}

type cacheEntry struct {
	link  provider.DownloadLink
	stamp time.Time
}

// NewCache 创建直链缓存。ttl <= 0 时默认使用 CacheSeconds（240s）。
func NewCache(ttl time.Duration) *Cache {
	if ttl <= 0 {
		ttl = time.Duration(CacheSeconds) * time.Second
	}
	return &Cache{
		ttl:     ttl,
		lead:    DefaultLeadDuration,
		nowFunc: time.Now,
		entries: make(map[string]cacheEntry),
	}
}

// SetClock 注入自定义时钟（仅用于确定性单元测试）。
func (c *Cache) SetClock(fn func() time.Time) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if fn == nil {
		c.nowFunc = time.Now
		return
	}
	c.nowFunc = fn
}

// Put 写入单条直链 URL。
func (c *Cache) Put(fid, rawURL string) {
	c.PutLink(provider.DownloadLink{FID: fid, DownloadURL: rawURL})
}

// PutLink 写入带元数据与哈希的完整直链结果。
func (c *Cache) PutLink(l provider.DownloadLink) {
	if l.FID == "" || l.DownloadURL == "" {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.entries[l.FID] = cacheEntry{
		link:  l,
		stamp: c.nowFunc().UTC(),
	}
}

// Get 命中且未过期时返回直链 URL，否则返回 ("", false)。
func (c *Cache) Get(fid string) (string, bool) {
	l, ok := c.GetLink(fid)
	if !ok {
		return "", false
	}
	return l.DownloadURL, true
}

// GetLink 命中且未过期（同时检查本地 TTL 与 URL 内嵌时间戳）时返回直链副本。
func (c *Cache) GetLink(fid string) (provider.DownloadLink, bool) {
	if fid == "" {
		return provider.DownloadLink{}, false
	}
	c.mu.Lock()
	defer c.mu.Unlock()

	e, ok := c.entries[fid]
	if !ok {
		return provider.DownloadLink{}, false
	}
	now := c.nowFunc().UTC()
	if now.Sub(e.stamp) > c.ttl || IsNearExpiry(e.link.DownloadURL, now, c.lead) {
		delete(c.entries, fid)
		return provider.DownloadLink{}, false
	}
	return e.link, true
}

// Invalidate 移除单条缓存（下载器判定 401/403/412 时调用）。
func (c *Cache) Invalidate(fid string) {
	if fid == "" {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	delete(c.entries, fid)
}

// Clear 清空全部缓存（切换账号或重新解析分享时调用）。
func (c *Cache) Clear() {
	c.mu.Lock()
	defer c.mu.Unlock()
	clear(c.entries)
}
