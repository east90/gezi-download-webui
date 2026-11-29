package gezi_tests

import (
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"gezi/core/export"
	"gezi/core/link"
	"gezi/provider"
)

func TestLinkScoreAndBatchScoring(t *testing.T) {
	if s := link.Score(""); s >= 0 {
		t.Fatalf("empty url score = %d, want < 0", s)
	}
	if s := link.Score("https://a.cn/1"); s >= 0 {
		t.Fatalf("too-short url score = %d, want < 0", s)
	}

	// 高质量夸克直链：https(100) + auth_key(30) + expires(15) + signature(15) + .quark.cn(10) + cdn(5) = 175
	highURL := "https://dl-cdn.quark.cn/file/download/movie.mp4?auth_key=1800000000-abc-0-def&Expires=1800000000&Signature=xyz123456"
	if got := link.Score(highURL); got != 175 {
		t.Fatalf("highURL score = %d, want 175", got)
	}

	// 低质量 http 短跳转壳：http(0) - short(20) = -20
	lowURL := "http://jump.example.com/dl/1234567890"
	if got := link.Score(lowURL); got >= 0 {
		t.Fatalf("lowURL score = %d, want < 0", got)
	}

	// 错误页关键词直判负分
	errURL := "https://dl-cdn.quark.cn/access_denied/file?auth_key=1800000000-0-0-abc&Expires=1800000000"
	if got := link.Score(errURL); got >= 0 {
		t.Fatalf("denied url score = %d, want < 0", got)
	}

	// 仅 https + auth_key 且长度 >= 60 刚好达到 FastPathScore (130)
	fastURL := "https://dl.example.com/path/to/file/1234567890?auth_key=1800000000-0-0-abc"
	if got := link.Score(fastURL); got != link.FastPathScore {
		t.Fatalf("fastURL score = %d, want %d", got, link.FastPathScore)
	}

	// Batch helpers
	links := []provider.DownloadLink{
		{FID: "1", DownloadURL: highURL},
		{FID: "2", DownloadURL: lowURL},
	}
	if !link.IsUsable(links) {
		t.Fatal("IsUsable should be true")
	}
	if link.IsUsable([]provider.DownloadLink{{FID: "1", DownloadURL: "http://short"}}) {
		t.Fatal("IsUsable should be false for short url")
	}
	if got := link.TotalScore(links); got != 175 {
		t.Fatalf("TotalScore = %d, want 175 (negative ignored)", got)
	}
	if got := link.AvgScore(links); got != 87.5 {
		t.Fatalf("AvgScore = %v, want 87.5", got)
	}
	if got := link.AvgScore(nil); got != -1 {
		t.Fatalf("AvgScore(nil) = %v, want -1", got)
	}
}

func TestLinkParseExpiryAndNearExpiry(t *testing.T) {
	base := time.Date(2026, 11, 29, 12, 0, 0, 0, time.UTC)
	tsSec := base.Add(300 * time.Second).Unix()
	tsMilli := base.Add(180 * time.Second).UnixMilli()

	cases := []struct {
		name    string
		rawURL  string
		wantOK  bool
		wantExp time.Time
	}{
		{
			name:    "OSS Expires",
			rawURL:  fmt.Sprintf("https://cdn.quark.cn/a?Expires=%d&Signature=abc", tsSec),
			wantOK:  true,
			wantExp: time.Unix(tsSec, 0).UTC(),
		},
		{
			name:    "lowercase e param",
			rawURL:  fmt.Sprintf("https://cdn.quark.cn/a?e=%d", tsSec),
			wantOK:  true,
			wantExp: time.Unix(tsSec, 0).UTC(),
		},
		{
			name:    "auth_key prefix timestamp",
			rawURL:  fmt.Sprintf("https://cdn.quark.cn/a?auth_key=%d-rand-0-deadbeef", tsSec),
			wantOK:  true,
			wantExp: time.Unix(tsSec, 0).UTC(),
		},
		{
			name:    "millisecond exp",
			rawURL:  fmt.Sprintf("https://cdn.quark.cn/a?exp=%d", tsMilli),
			wantOK:  true,
			wantExp: time.UnixMilli(tsMilli).UTC(),
		},
		{
			name:   "no expiry param",
			rawURL: "https://cdn.quark.cn/a?foo=bar",
			wantOK: false,
		},
		{
			name:   "invalid non-numeric",
			rawURL: "https://cdn.quark.cn/a?Expires=notanumber",
			wantOK: false,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			exp, ok := link.ParseExpiry(tc.rawURL)
			if ok != tc.wantOK {
				t.Fatalf("ParseExpiry(%q) ok=%v, want %v", tc.rawURL, ok, tc.wantOK)
			}
			if ok && !exp.Equal(tc.wantExp) {
				t.Fatalf("ParseExpiry(%q) = %v, want %v", tc.rawURL, exp, tc.wantExp)
			}
		})
	}

	urlWithExp := fmt.Sprintf("https://cdn.quark.cn/f?auth_key=%d-0-0-abc", base.Add(300*time.Second).Unix())
	if rem, ok := link.RemainingTTL(urlWithExp, base); !ok || rem != 300*time.Second {
		t.Fatalf("RemainingTTL = (%v, %v), want (300s, true)", rem, ok)
	}
	if link.IsNearExpiry(urlWithExp, base, 75*time.Second) {
		t.Fatal("300s remaining should not be near expiry (lead 75s)")
	}
	if !link.IsNearExpiry(urlWithExp, base.Add(230*time.Second), 75*time.Second) {
		t.Fatal("70s remaining should be near expiry (lead 75s)")
	}
	if link.IsNearExpiry("https://cdn.quark.cn/no-ts", base, 75*time.Second) {
		t.Fatal("URL without timestamp should return false from IsNearExpiry")
	}
}

func TestLinkCacheTTLNearExpiryAndConcurrency(t *testing.T) {
	now := time.Date(2026, 11, 29, 12, 0, 0, 0, time.UTC)
	var mu sync.Mutex
	clock := func() time.Time {
		mu.Lock()
		defer mu.Unlock()
		return now
	}
	advance := func(d time.Duration) {
		mu.Lock()
		now = now.Add(d)
		mu.Unlock()
	}

	cache := link.NewCache(240 * time.Second)
	cache.SetClock(clock)

	// 1) 无时间戳链接依赖本地 240s TTL
	cache.Put("fid1", "https://cdn.quark.cn/plain/file1")
	if u, ok := cache.Get("fid1"); !ok || u != "https://cdn.quark.cn/plain/file1" {
		t.Fatalf("cache hit failed: (%q, %v)", u, ok)
	}

	// 2) 带内嵌时间戳的链接：本地刚缓存，但 URL 仅剩 60s（<= DefaultLeadDuration 75s）必须立刻淘汰
	soonExp := now.Add(60 * time.Second).Unix()
	cache.Put("fid_soon", fmt.Sprintf("https://cdn.quark.cn/f?Expires=%d", soonExp))
	if _, ok := cache.Get("fid_soon"); ok {
		t.Fatal("URL with 60s remaining should be evicted by IsNearExpiry")
	}

	// 3) 充足时间戳（+400s）在 241s 后被本地 TTL 淘汰
	farExp := now.Add(400 * time.Second).Unix()
	cache.PutLink(provider.DownloadLink{
		FID:         "fid_far",
		DownloadURL: fmt.Sprintf("https://cdn.quark.cn/f?Expires=%d", farExp),
		Name:        "demo.mkv",
		MD5:         "abc123",
	})
	advance(100 * time.Second)
	if got, ok := cache.GetLink("fid_far"); !ok || got.MD5 != "abc123" {
		t.Fatalf("expected hit at +100s, got (%+v, %v)", got, ok)
	}
	advance(141 * time.Second) // total +241s > 240s TTL
	if _, ok := cache.Get("fid_far"); ok {
		t.Fatal("expected local TTL eviction at +241s")
	}

	// 4) Invalidate & Clear
	cache.Put("fid_a", "https://cdn.quark.cn/a")
	cache.Put("fid_b", "https://cdn.quark.cn/b")
	cache.Invalidate("fid_a")
	if _, ok := cache.Get("fid_a"); ok {
		t.Fatal("fid_a should be invalidated")
	}
	if _, ok := cache.Get("fid_b"); !ok {
		t.Fatal("fid_b should still exist")
	}
	cache.Clear()
	if _, ok := cache.Get("fid_b"); ok {
		t.Fatal("fid_b should be cleared")
	}

	// 5) 并发竞态测试
	var wg sync.WaitGroup
	for i := 0; i < 16; i++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			key := fmt.Sprintf("k%d", id%4)
			for j := 0; j < 50; j++ {
				cache.Put(key, "https://cdn.quark.cn/concurrent/file")
				_, _ = cache.Get(key)
				if j%10 == 0 {
					cache.Invalidate(key)
				}
			}
		}(i)
	}
	wg.Wait()
}

func TestExportBuildAllFormats(t *testing.T) {
	if got := export.Build(nil, export.Options{}, export.FormatPlain); got != "" {
		t.Fatalf("empty items should return empty string, got %q", got)
	}

	items := []export.Item{
		{
			URL:        "https://dl.quark.cn/file1?auth_key=123&k=$v",
			OutputPath: `Season 1\EP01 "Pilot".mkv`,
		},
		{
			URL:        "https://dl.quark.cn/file2",
			OutputPath: "readme.txt",
		},
	}
	opts := export.Options{
		Kind:   provider.PanQuark,
		Cookie: "__pus=SECRET_PUS_VALUE; __puus=SECRET_PUUS_VALUE",
	}

	// 1) plain
	plain := export.Build(items, opts, export.FormatPlain)
	wantPlain := "https://dl.quark.cn/file1?auth_key=123&k=$v\nhttps://dl.quark.cn/file2"
	if plain != wantPlain {
		t.Fatalf("plain mismatch:\ngot:\n%s\nwant:\n%s", plain, wantPlain)
	}

	// 2) labeled
	labeled := export.Build(items, opts, export.FormatLabeled)
	if !strings.Contains(labeled, "Season 1/EP01 \"Pilot\".mkv\thttps://dl.quark.cn/file1?auth_key=123&k=$v") {
		t.Fatalf("labeled missing normalized path/tab:\n%s", labeled)
	}

	// 3) curl（默认不脱敏、自动补 Quark Profile UA & Referer、包含 mkdir -p 和 Shell 转义）
	curlCmd := export.Build(items, opts, export.FormatCurl)
	prof := provider.ProfileFor(provider.PanQuark)
	for _, want := range []string{
		`mkdir -p "Season 1" && curl -L -C -`,
		`"https://dl.quark.cn/file1?auth_key=123&k=\$v"`,
		`-o "Season 1/EP01 \"Pilot\".mkv"`,
		`-A "` + prof.DownloadUserAgent + `"`,
		`-b "__pus=SECRET_PUS_VALUE; __puus=SECRET_PUUS_VALUE"`,
		`-e "` + prof.Referer + `"`,
	} {
		if !strings.Contains(curlCmd, want) {
			t.Fatalf("curl output missing %q:\n%s", want, curlCmd)
		}
	}

	// 4) aria2c + RedactCookie=true（确认脱敏后不含明文 __puus / __pus）
	redactedOpts := opts
	redactedOpts.RedactCookie = true
	redactedOpts.Concurrency = 8
	aria := export.Build(items, redactedOpts, export.FormatAria2)
	if !strings.Contains(aria, "aria2c -c -x 8 -s 8") {
		t.Fatalf("aria2c missing concurrency flags:\n%s", aria)
	}
	if strings.Contains(aria, "SECRET_PUS_VALUE") || strings.Contains(aria, "SECRET_PUUS_VALUE") {
		t.Fatalf("aria2c with RedactCookie=true leaked plaintext cookie:\n%s", aria)
	}

	// 5) aria2c 无 Cookie 时不输出空 Cookie header
	noCookieAria := export.Build(items[:1], export.Options{Kind: provider.PanQuark}, export.FormatAria2)
	if strings.Contains(noCookieAria, "Cookie:") {
		t.Fatalf("aria2c with empty cookie should not emit Cookie header:\n%s", noCookieAria)
	}

	// 6) motrix
	motrix := export.Build(items, opts, export.FormatMotrix)
	if !strings.Contains(motrix, `EP01 "Pilot".mkv`) ||
		!strings.Contains(motrix, "──────────────────────────────") ||
		!strings.Contains(motrix, prof.Referer) {
		t.Fatalf("motrix format unexpected:\n%s", motrix)
	}
}
