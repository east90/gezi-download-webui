package gezi_tests

import (
	"fmt"
	"os"
	"strings"
	"sync"
	"testing"

	"gezi/core/logstore"
	"gezi/core/redact"
)

func TestRedactQueryHeadersJWTAndIdempotency(t *testing.T) {
	cases := []struct {
		name string
		in   string
		want string
	}{
		{
			name: "empty",
			in:   "",
			want: "",
		},
		{
			name: "query params >= 8 keep first 4",
			in:   "https://dl.quark.cn/file?Signature=ABCD12345678&sign=efgh98765432&st=1122334455&auth_key=9988776655&e=1799999999",
			want: "https://dl.quark.cn/file?Signature=ABCD***&sign=efgh***&st=1122***&auth_key=9988***&e=1799***",
		},
		{
			name: "short query values < 8 fully masked",
			in:   "https://dl.uc.cn/f?token=1234567&ckey=abcd&st=xyz12",
			want: "https://dl.uc.cn/f?token=***&ckey=***&st=***",
		},
		{
			name: "cookie params with semicolons",
			in:   "__puus=PUUS987654321;__pus=PUS123456789;refresh_token=RT9876543210;access_token=AT1234567890",
			want: "__puus=PUUS***;__pus=PUS1***;refresh_token=RT98***;access_token=AT12***",
		},
		{
			name: "headers redacted",
			in:   "Authorization: Bearer supersecretvalue123\nCookie: __puus=1234567890; a=1\nSet-Cookie: __pus=abcdef123456; Path=/",
			want: "Authorization=***\nCookie=***\nSet-Cookie=***",
		},
		{
			name: "standalone jwt redacted",
			in:   "token payload eyJhbGciOiJIUzI1NiIsInR5cCI6IkpXVCJ9.eyJzdWIiOiIxMjM0NTY3ODkwIn0.SflKxwRJSMeKKF2QT4fwpMeJf36POk6yJV_adQssw5c done",
			want: "token payload *** done",
		},
		{
			name: "no false positives on design signature signed or Chinese",
			in:   "design=1234567890 signature signed design方案已签收，token 状态正常，没有敏感参数。",
			want: "design=1234567890 signature signed design方案已签收，token 状态正常，没有敏感参数。",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := redact.Redact(tc.in)
			if got != tc.want {
				t.Fatalf("Redact(%q)\n got: %q\nwant: %q", tc.in, got, tc.want)
			}
			// 幂等性断言
			again := redact.Redact(got)
			if again != got {
				t.Fatalf("Redact not idempotent:\nfirst:  %q\nsecond: %q", got, again)
			}
		})
	}
}

func TestLogStoreRingBufferPersistenceAndRedaction(t *testing.T) {
	dir := t.TempDir()
	store, err := logstore.New(dir, 5)
	if err != nil {
		t.Fatalf("logstore.New: %v", err)
	}
	defer store.Close()

	var subscribed []logstore.Entry
	unsub := store.Subscribe(func(e logstore.Entry) {
		subscribed = append(subscribed, e)
	})

	// 写入 8 条（超过环形缓冲容量 5）
	for i := 1; i <= 8; i++ {
		store.Info(fmt.Sprintf("req #%d https://cdn.example/f?sign=secretvalue%04d", i, i))
	}
	unsub()
	store.Warn("Authorization: Bearer topsecrettoken9999")

	// 订阅器应只收到前 8 条
	if len(subscribed) != 8 {
		t.Fatalf("subscribed count = %d, want 8", len(subscribed))
	}

	// 环形缓冲保留最近 5 条（seq 5..9）
	recent := store.Recent(0)
	if len(recent) != 5 {
		t.Fatalf("recent len = %d, want 5", len(recent))
	}
	if recent[0].Seq != 5 || recent[4].Seq != 9 {
		t.Fatalf("recent seq range = [%d..%d], want [5..9]", recent[0].Seq, recent[4].Seq)
	}
	if strings.Contains(recent[4].Message, "topsecrettoken9999") {
		t.Fatalf("memory log leaked secret: %q", recent[4].Message)
	}

	// 关闭后检查落盘文件权限与脱敏内容
	if err := store.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	info, err := os.Stat(store.FilePath())
	if err != nil {
		t.Fatalf("stat log file: %v", err)
	}
	if perm := info.Mode().Perm(); perm != 0o600 {
		t.Fatalf("log file perm = %04o, want 0600", perm)
	}
	data, err := os.ReadFile(store.FilePath())
	if err != nil {
		t.Fatalf("read log file: %v", err)
	}
	content := string(data)
	if strings.Contains(content, "secretvalue") || strings.Contains(content, "topsecrettoken") {
		t.Fatalf("log file leaked secret:\n%s", content)
	}
	if !strings.Contains(content, "sign=secr***") {
		t.Fatalf("expected masked sign in log file:\n%s", content)
	}
}

func TestLogStoreConcurrentAppend(t *testing.T) {
	store, err := logstore.New(t.TempDir(), 50)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer store.Close()

	var wg sync.WaitGroup
	for g := 0; g < 16; g++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for j := 0; j < 20; j++ {
				store.Detail(fmt.Sprintf("worker=%d iter=%d token=abcd12345678", id, j))
			}
		}(g)
	}
	wg.Wait()

	recent := store.Recent(50)
	if len(recent) != 50 {
		t.Fatalf("recent len = %d, want 50", len(recent))
	}
	for i := 1; i < len(recent); i++ {
		if recent[i].Seq <= recent[i-1].Seq {
			t.Fatalf("non-monotonic seq at %d: %d <= %d", i, recent[i].Seq, recent[i-1].Seq)
		}
	}
}
