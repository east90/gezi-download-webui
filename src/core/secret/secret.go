// GeZi-Web —— 多网盘高并发下载器
// Copyright (C) 2026  GeZi contributors
// SPDX-License-Identifier: AGPL-3.0-or-later

// Package secret 提供本地敏感凭证（Cookie / Token）的 AES-256-GCM 加密与解密。
//
// 安全契约（对齐原版 SecretProtector）：
//   - 密文格式为 "enc:v1:" + base64(12B_nonce || ciphertext || 16B_gcm_tag)。
//   - 独立 32 字节随机密钥持久化于 <dataDir>/secret.key，权限严格收紧为 POSIX 0600。
//   - 加密失败必须 fail-closed 返回错误，绝不降级输出明文。
//   - ProtectField 幂等（已有 enc:v1: 前缀原样返回）。
//   - UnprotectField 对无前缀旧值按明文兼容返回；对损坏/篡改密文返回 ("", false)，绝不吐出乱码。
package secret

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
)

const (
	// Prefix 标识由本模块加密的密文版本前缀。
	Prefix = "enc:v1:"

	keyFileName = "secret.key"
	keyLen      = 32 // AES-256
)

var (
	// ErrInvalidKeyFile 表示已存在的密钥文件损坏或长度不足。
	ErrInvalidKeyFile = errors.New("secret: invalid key file length")
	// ErrMalformedCiphertext 表示密文格式损坏或认证标签校验失败。
	ErrMalformedCiphertext = errors.New("secret: malformed or tampered ciphertext")
)

// Protector 管理指定数据目录下的凭证加解密。并发安全。
type Protector struct {
	dataDir string
	keyPath string

	mu  sync.Mutex
	key []byte
}

// New 创建一个绑定到 dataDir 的加密保护器。
// 密钥将在首次加解密或显式调用 EnsureKey 时加载/生成，文件位于 <dataDir>/secret.key。
func New(dataDir string) (*Protector, error) {
	dir := strings.TrimSpace(dataDir)
	if dir == "" {
		return nil, errors.New("secret: dataDir must not be empty")
	}
	absDir, err := filepath.Abs(dir)
	if err != nil {
		return nil, fmt.Errorf("secret: resolve dataDir: %w", err)
	}
	return &Protector{
		dataDir: absDir,
		keyPath: filepath.Join(absDir, keyFileName),
	}, nil
}

// KeyPath 返回独立密钥文件的完整路径。
func (p *Protector) KeyPath() string {
	return p.keyPath
}

// IsProtected 判断字符串是否已带有本模块的加密前缀。
func IsProtected(value string) bool {
	return strings.HasPrefix(value, Prefix)
}

// EnsureKey 加载现有密钥或新建 32 字节随机密钥，并确保文件权限为 0600。
func (p *Protector) EnsureKey() error {
	_, err := p.loadOrCreateKey()
	return err
}

// Protect 加密明文。空串原样返回；已带前缀原样返回（幂等）。
// 任何错误（密钥不可用、目录不可写等）一律 fail-closed 返回错误，绝不回落明文。
func (p *Protector) Protect(plain string) (string, error) {
	if plain == "" {
		return "", nil
	}
	if IsProtected(plain) {
		return plain, nil
	}

	key, err := p.loadOrCreateKey()
	if err != nil {
		return "", fmt.Errorf("secret: protect failed (fail-closed): %w", err)
	}

	block, err := aes.NewCipher(key)
	if err != nil {
		return "", fmt.Errorf("secret: init aes: %w", err)
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return "", fmt.Errorf("secret: init gcm: %w", err)
	}

	nonce := make([]byte, gcm.NonceSize())
	if _, err := io.ReadFull(rand.Reader, nonce); err != nil {
		return "", fmt.Errorf("secret: generate nonce: %w", err)
	}

	sealed := gcm.Seal(nonce, nonce, []byte(plain), nil)
	return Prefix + base64.StdEncoding.EncodeToString(sealed), nil
}

// ProtectField 是字段级加密别名，语义与 Protect 一致（幂等、fail-closed）。
func (p *Protector) ProtectField(plain string) (string, error) {
	return p.Protect(plain)
}

// Unprotect 解密存储值。
//   - 空串返回 ("", true)。
//   - 无 enc:v1: 前缀视为历史明文，原样返回 (stored, true)。
//   - 密文损坏、被篡改、或密钥不匹配时，返回 ("", false)，绝不返回乱码。
func (p *Protector) Unprotect(stored string) (string, bool) {
	plain, err := p.UnprotectWithError(stored)
	if err != nil {
		return "", false
	}
	return plain, true
}

// UnprotectField 是字段级解密别名，语义与 Unprotect 一致。
func (p *Protector) UnprotectField(stored string) (string, bool) {
	return p.Unprotect(stored)
}

// UnprotectWithError 与 Unprotect 类似，但在失败时返回具体错误供诊断。
func (p *Protector) UnprotectWithError(stored string) (string, error) {
	if stored == "" {
		return "", nil
	}
	if !IsProtected(stored) {
		return stored, nil
	}

	payload, err := base64.StdEncoding.DecodeString(strings.TrimPrefix(stored, Prefix))
	if err != nil {
		return "", fmt.Errorf("%w: base64 decode: %v", ErrMalformedCiphertext, err)
	}

	key, err := p.loadExistingKey()
	if err != nil {
		return "", fmt.Errorf("secret: load key for unprotect: %w", err)
	}

	block, err := aes.NewCipher(key)
	if err != nil {
		return "", fmt.Errorf("secret: init aes: %w", err)
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return "", fmt.Errorf("secret: init gcm: %w", err)
	}

	minLen := gcm.NonceSize() + gcm.Overhead()
	if len(payload) < minLen {
		return "", fmt.Errorf("%w: truncated payload", ErrMalformedCiphertext)
	}

	nonce := payload[:gcm.NonceSize()]
	ciphertext := payload[gcm.NonceSize():]
	plain, err := gcm.Open(nil, nonce, ciphertext, nil)
	if err != nil {
		return "", fmt.Errorf("%w: gcm auth failed: %v", ErrMalformedCiphertext, err)
	}
	return string(plain), nil
}

func (p *Protector) loadExistingKey() ([]byte, error) {
	p.mu.Lock()
	defer p.mu.Unlock()

	if len(p.key) == keyLen {
		return p.key, nil
	}
	raw, err := os.ReadFile(p.keyPath)
	if err != nil {
		return nil, err
	}
	if len(raw) < keyLen {
		return nil, fmt.Errorf("%w: got %d bytes, want %d", ErrInvalidKeyFile, len(raw), keyLen)
	}
	_ = tightenPermissions(p.keyPath)
	k := make([]byte, keyLen)
	copy(k, raw[:keyLen])
	p.key = k
	return p.key, nil
}

func (p *Protector) loadOrCreateKey() ([]byte, error) {
	p.mu.Lock()
	defer p.mu.Unlock()

	if len(p.key) == keyLen {
		return p.key, nil
	}

	// 1. 尝试读取已有密钥文件
	raw, err := os.ReadFile(p.keyPath)
	if err == nil {
		if len(raw) < keyLen {
			return nil, fmt.Errorf("%w: got %d bytes, want %d", ErrInvalidKeyFile, len(raw), keyLen)
		}
		if err := tightenPermissions(p.keyPath); err != nil {
			return nil, fmt.Errorf("secret: chmod existing key: %w", err)
		}
		k := make([]byte, keyLen)
		copy(k, raw[:keyLen])
		p.key = k
		return p.key, nil
	}
	if !errors.Is(err, os.ErrNotExist) {
		return nil, fmt.Errorf("secret: read key file: %w", err)
	}

	// 2. 不存在则原子创建新密钥（0600）
	if err := os.MkdirAll(p.dataDir, 0o700); err != nil {
		return nil, fmt.Errorf("secret: create dataDir: %w", err)
	}

	fresh := make([]byte, keyLen)
	if _, err := io.ReadFull(rand.Reader, fresh); err != nil {
		return nil, fmt.Errorf("secret: generate random key: %w", err)
	}

	if err := writeKeyAtomic(p.keyPath, fresh); err != nil {
		return nil, err
	}
	p.key = fresh
	return p.key, nil
}

func writeKeyAtomic(path string, key []byte) error {
	dir := filepath.Dir(path)
	tmp, err := os.CreateTemp(dir, ".secret.key.*.tmp")
	if err != nil {
		return fmt.Errorf("secret: create temp key file: %w", err)
	}
	tmpName := tmp.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpName)
		}
	}()

	if err := tmp.Chmod(0o600); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("secret: chmod temp key file: %w", err)
	}
	if _, err := tmp.Write(key); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("secret: write temp key file: %w", err)
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("secret: sync temp key file: %w", err)
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("secret: close temp key file: %w", err)
	}

	if err := os.Rename(tmpName, path); err != nil {
		return fmt.Errorf("secret: rename temp key file: %w", err)
	}
	cleanup = false

	if err := tightenPermissions(path); err != nil {
		return fmt.Errorf("secret: chmod key file: %w", err)
	}
	return nil
}

func tightenPermissions(path string) error {
	info, err := os.Stat(path)
	if err != nil {
		return err
	}
	if info.Mode().Perm() != 0o600 {
		return os.Chmod(path, 0o600)
	}
	return nil
}
