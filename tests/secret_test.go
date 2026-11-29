package gezi_tests

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"gezi/core/secret"
)

func TestSecretProtectUnprotectRoundTrip(t *testing.T) {
	dir := t.TempDir()
	p, err := secret.New(dir)
	if err != nil {
		t.Fatalf("New failed: %v", err)
	}

	plain := "__pus=abc123; __puus=你好世界_token_XYZ987654321"
	enc, err := p.ProtectField(plain)
	if err != nil {
		t.Fatalf("ProtectField failed: %v", err)
	}
	if !secret.IsProtected(enc) {
		t.Fatalf("expected enc:v1: prefix, got %q", enc)
	}
	if strings.Contains(enc, "abc123") {
		t.Fatalf("ciphertext leaked plaintext: %q", enc)
	}

	// 密钥文件权限必须严格为 0600
	info, err := os.Stat(p.KeyPath())
	if err != nil {
		t.Fatalf("stat key file failed: %v", err)
	}
	if perm := info.Mode().Perm(); perm != 0o600 {
		t.Fatalf("key file perm = %04o, want 0600", perm)
	}

	// 幂等性：再次加密已有密文原样返回
	enc2, err := p.ProtectField(enc)
	if err != nil {
		t.Fatalf("idempotent ProtectField failed: %v", err)
	}
	if enc2 != enc {
		t.Fatalf("ProtectField is not idempotent: %q != %q", enc2, enc)
	}

	// 同一保护器解密
	got, ok := p.UnprotectField(enc)
	if !ok || got != plain {
		t.Fatalf("UnprotectField = (%q, %v), want (%q, true)", got, ok, plain)
	}

	// 模拟进程重启：新建实例从磁盘读取密钥解密
	p2, err := secret.New(dir)
	if err != nil {
		t.Fatalf("New(reload) failed: %v", err)
	}
	got2, ok2 := p2.UnprotectField(enc)
	if !ok2 || got2 != plain {
		t.Fatalf("reloaded UnprotectField = (%q, %v), want (%q, true)", got2, ok2, plain)
	}
}

func TestSecretLegacyPlaintextAndEmpty(t *testing.T) {
	p, err := secret.New(t.TempDir())
	if err != nil {
		t.Fatalf("New failed: %v", err)
	}

	if got, err := p.ProtectField(""); err != nil || got != "" {
		t.Fatalf("ProtectField empty = (%q, %v), want (\"\", nil)", got, err)
	}
	if got, ok := p.UnprotectField(""); !ok || got != "" {
		t.Fatalf("UnprotectField empty = (%q, %v), want (\"\", true)", got, ok)
	}

	legacy := "old_plain_cookie=12345"
	if got, ok := p.UnprotectField(legacy); !ok || got != legacy {
		t.Fatalf("UnprotectField legacy = (%q, %v), want (%q, true)", got, ok, legacy)
	}
}

func TestSecretTamperedAndWrongKey(t *testing.T) {
	dir1 := t.TempDir()
	p1, err := secret.New(dir1)
	if err != nil {
		t.Fatalf("New p1 failed: %v", err)
	}

	enc, err := p1.Protect("sensitive-token-value")
	if err != nil {
		t.Fatalf("Protect failed: %v", err)
	}

	// 篡改密文末尾字节
	tampered := enc[:len(enc)-2] + "AA"
	if tampered == enc {
		tampered = enc[:len(enc)-2] + "BB"
	}
	if got, ok := p1.Unprotect(tampered); ok || got != "" {
		t.Fatalf("tampered ciphertext should fail cleanly, got (%q, %v)", got, ok)
	}

	// 非法 base64 / 截断密文
	for _, bad := range []string{"enc:v1:!!!not-base64!!!", "enc:v1:YWJj"} {
		if got, ok := p1.Unprotect(bad); ok || got != "" {
			t.Fatalf("bad ciphertext %q should fail cleanly, got (%q, %v)", bad, got, ok)
		}
	}

	// 不同密钥解不开，返回 ("", false) 绝不返回乱码
	p2, err := secret.New(t.TempDir())
	if err != nil {
		t.Fatalf("New p2 failed: %v", err)
	}
	if err := p2.EnsureKey(); err != nil {
		t.Fatalf("EnsureKey p2 failed: %v", err)
	}
	if got, ok := p2.Unprotect(enc); ok || got != "" {
		t.Fatalf("wrong key should return (\"\", false), got (%q, %v)", got, ok)
	}
}

func TestSecretTightensExistingKeyPermAndFailClosed(t *testing.T) {
	dir := t.TempDir()
	keyPath := filepath.Join(dir, "secret.key")
	// 预设一个权限宽松（0644）的有效 32 字节密钥
	key := make([]byte, 32)
	for i := range key {
		key[i] = byte(i + 1)
	}
	if err := os.WriteFile(keyPath, key, 0o644); err != nil {
		t.Fatalf("write preset key: %v", err)
	}

	p, err := secret.New(dir)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	if _, err := p.Protect("hello"); err != nil {
		t.Fatalf("Protect with preset key: %v", err)
	}
	info, err := os.Stat(keyPath)
	if err != nil {
		t.Fatalf("stat key: %v", err)
	}
	if perm := info.Mode().Perm(); perm != 0o600 {
		t.Fatalf("existing key perm was not tightened: got %04o, want 0600", perm)
	}

	// 损坏密钥文件（长度不足）必须 fail-closed 返回错误
	badDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(badDir, "secret.key"), []byte("short"), 0o600); err != nil {
		t.Fatalf("write short key: %v", err)
	}
	pBad, err := secret.New(badDir)
	if err != nil {
		t.Fatalf("New badDir: %v", err)
	}
	got, err := pBad.Protect("must-not-leak")
	if err == nil || !errors.Is(err, secret.ErrInvalidKeyFile) {
		t.Fatalf("expected ErrInvalidKeyFile, got (%q, %v)", got, err)
	}
	if got != "" {
		t.Fatalf("fail-closed violation: returned %q on error", got)
	}
}

func TestSecretConcurrentSafety(t *testing.T) {
	p, err := secret.New(t.TempDir())
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	var wg sync.WaitGroup
	for i := 0; i < 32; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			msg := "token-concurrent-" + strings.Repeat("x", idx+8)
			enc, err := p.Protect(msg)
			if err != nil {
				t.Errorf("Protect err: %v", err)
				return
			}
			dec, ok := p.Unprotect(enc)
			if !ok || dec != msg {
				t.Errorf("Unprotect mismatch: got (%q, %v), want (%q, true)", dec, ok, msg)
			}
		}(i)
	}
	wg.Wait()
}
