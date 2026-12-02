// GeZi-Web —— 多网盘高并发下载器
// Copyright (C) 2026  GeZi contributors
// SPDX-License-Identifier: AGPL-3.0-or-later

// Package accountstore 实现按网盘物理目录隔离的多账号加密档案库（对照 AccountStore.cs）。
//
// 存储布局：
//
//	<dataDir>/accounts/<panKind>/<safeKey>.json   （权限严格 0600，原子写入）
//
// 核心安全与防串号铁律：
//   - 目录名 (<panKind>) 是归属唯一权威，读取时强制以目录名覆盖 PanKind，物理杜绝跨网盘串号。
//   - Cookie 落盘强制经 secret.Protector AES-256-GCM 加密（fail-closed，绝不落明文）。
//   - 读取时若密文不可解，保留该档案并显式标记 CredentialUnreadable=true，不静默吞掉。
//   - 同网盘内按稳定指纹（__pus/__uid/ctoken/device_id）去重；同名不同号自动加短后缀防覆写。
package accountstore

import (
	"encoding/json"
	"errors"
	"fmt"
	"hash/fnv"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"gezi/core/cookie"
	"gezi/core/secret"
	"gezi/provider"
)

var (
	// ErrInvalidPanKind 表示不支持的网盘类型。
	ErrInvalidPanKind = errors.New("accountstore: invalid pan kind")
	// ErrEmptyKey 表示账号标识为空。
	ErrEmptyKey = errors.New("accountstore: account key must not be empty")
	// ErrNotFound 表示目标账号档案不存在。
	ErrNotFound = errors.New("accountstore: account not found")
)

// Profile 描述一个本机保存的网盘账号档案。
type Profile struct {
	Key                  string              `json:"key"`
	Nick                 string              `json:"nick"`
	AvatarURL            string              `json:"avatar_url,omitempty"`
	Cookie               string              `json:"cookie"`                   // Quark/UC：磁盘为 enc:v1:... 密文，内存返回明文（100% 向后兼容）
	Credential           provider.Credential `json:"-"`                        // 内存态强类型凭据（夸克/UC 自动与 Cookie 同步；阿里/迅雷携带令牌与设备私钥）
	EncryptedCredential  string              `json:"credential_enc,omitempty"` // 磁盘态：JSON(Credential) 整体 AES-256-GCM 密文
	PanKind              provider.PanKind    `json:"pan_kind"`
	IsPrimary            bool                `json:"is_primary"`
	Remark               string              `json:"remark,omitempty"`
	LastUsedUTC          time.Time           `json:"last_used_utc"`
	CredentialUnreadable bool                `json:"-"` // 密文存在但解不开时标记为 true
}

// DisplayName 返回优先显示昵称、回退账号标识的名称。
func (p Profile) DisplayName() string {
	if strings.TrimSpace(p.Nick) != "" {
		return p.Nick
	}
	return p.Key
}

// Caption 返回面向 UI 的展示名：有备注用备注，否则用 DisplayName。
func (p Profile) Caption() string {
	if strings.TrimSpace(p.Remark) != "" {
		return p.Remark
	}
	return p.DisplayName()
}

// Store 并发安全的多网盘账号档案管理器。
type Store struct {
	mu          sync.Mutex
	accountsDir string
	protector   *secret.Protector
}

// New 创建绑定到 dataDir 的账号存储库，凭证加解密委托给 protector。
func New(dataDir string, protector *secret.Protector) (*Store, error) {
	dir := strings.TrimSpace(dataDir)
	if dir == "" {
		return nil, errors.New("accountstore: dataDir must not be empty")
	}
	if protector == nil {
		return nil, errors.New("accountstore: protector must not be nil")
	}
	absDir, err := filepath.Abs(dir)
	if err != nil {
		return nil, fmt.Errorf("accountstore: resolve dataDir: %w", err)
	}
	return &Store{
		accountsDir: filepath.Join(absDir, "accounts"),
		protector:   protector,
	}, nil
}

// AccountsDir 返回账号根目录路径。
func (s *Store) AccountsDir() string {
	return s.accountsDir
}

// KindDirPath 返回某家网盘的隔离目录路径：<dataDir>/accounts/<panKind>。
func (s *Store) KindDirPath(kind provider.PanKind) string {
	return filepath.Join(s.accountsDir, string(kind))
}

// SafeKey 将账号标识规整为安全文件名片段（去非法字符、去首尾点与空白、限长 40 rune）。
func SafeKey(key string) string {
	var b strings.Builder
	for _, r := range key {
		if r < 0x20 || r == 0x7F ||
			r == '/' || r == '\\' || r == ':' || r == '*' ||
			r == '?' || r == '"' || r == '<' || r == '>' || r == '|' {
			continue
		}
		b.WriteRune(r)
	}
	s := strings.Trim(strings.TrimSpace(b.String()), ". ")
	runes := []rune(s)
	if len(runes) > 40 {
		s = string(runes[:40])
		s = strings.Trim(strings.TrimSpace(s), ". ")
	}
	if s == "" {
		return "account"
	}
	return s
}

// StableCookieFingerprint 提取用于同账号去重的稳定指纹（跳过约 3 小时轮换的 __puus）。
// 优先级：__pus > __uid > ctoken > device_id > raw:<cred>。
func StableCookieFingerprint(cred string) string {
	if strings.TrimSpace(cred) == "" {
		return ""
	}
	var pus, uid, ctoken string
	for _, seg := range strings.Split(cred, ";") {
		k, v, ok := strings.Cut(strings.TrimSpace(seg), "=")
		if !ok {
			continue
		}
		k = strings.TrimSpace(k)
		v = strings.TrimSpace(v)
		switch k {
		case "__pus":
			pus = v
		case "__uid":
			uid = v
		case "ctoken":
			ctoken = v
		}
	}
	if pus != "" {
		return "pus:" + pus
	}
	if uid != "" {
		return "uid:" + uid
	}
	if ctoken != "" {
		return "ctk:" + ctoken
	}
	if dev := extractDeviceID(cred); dev != "" {
		return "dev:" + dev
	}
	return "raw:" + cred
}

// StableCredentialFingerprint 提取跨四家网盘的同账号稳定指纹（用于去重与防同名覆写）。
// 夸克/UC 走 Cookie 稳定字段（跳过短期轮换的 __puus）；阿里/迅雷优先用 user_id > device_id，
// 无稳定 ID 时回退 raw: 以便由轮换令牌合并逻辑处理。
func StableCredentialFingerprint(kind provider.PanKind, cred provider.Credential, rawCookie string) string {
	switch kind {
	case provider.PanQuark:
		ck := cred.QuarkCookie
		if ck == "" {
			ck = rawCookie
		}
		return StableCookieFingerprint(ck)
	case provider.PanUC:
		ck := cred.UCCookie
		if ck == "" {
			ck = rawCookie
		}
		return StableCookieFingerprint(ck)
	case provider.PanAliyun:
		if uid := strings.TrimSpace(cred.AliyunUserID); uid != "" {
			return "aliuid:" + uid
		}
		if dev := strings.TrimSpace(cred.AliyunDeviceID); dev != "" {
			return "alidev:" + dev
		}
		if rt := strings.TrimSpace(cred.AliyunRefreshToken); rt != "" {
			return "raw:alirt:" + rt
		}
		if at := strings.TrimSpace(cred.AliyunAccessToken); at != "" {
			return "raw:aliat:" + at
		}
		return StableCookieFingerprint(rawCookie)
	case provider.PanXunlei:
		if uid := strings.TrimSpace(cred.XunleiUserID); uid != "" {
			return "xluid:" + uid
		}
		if dev := strings.TrimSpace(cred.XunleiDeviceID); dev != "" {
			return "xldev:" + dev
		}
		if rt := strings.TrimSpace(cred.XunleiRefreshToken); rt != "" {
			return "raw:xlrt:" + rt
		}
		if pt := strings.TrimSpace(cred.XunleiPanToken); pt != "" {
			return "raw:xlpt:" + pt
		}
		return StableCookieFingerprint(rawCookie)
	default:
		return StableCookieFingerprint(rawCookie)
	}
}

// Save 保存或更新指定网盘下的账号档案（Cookie 加密落盘，原子写 0600）。
// 若同网盘目录下已存在同一稳定指纹的账号，沿用原 Key 覆盖；同名不同号自动追加短后缀防覆写。
func (s *Store) Save(kind provider.PanKind, key, nick, plainCookie string, avatarURL ...string) (*Profile, error) {
	if !kind.Valid() {
		return nil, ErrInvalidPanKind
	}
	key = strings.TrimSpace(key)
	if key == "" {
		return nil, ErrEmptyKey
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	kindDir := s.KindDirPath(kind)
	if err := os.MkdirAll(kindDir, 0o700); err != nil {
		return nil, fmt.Errorf("accountstore: create kind dir: %w", err)
	}

	fp := StableCookieFingerprint(plainCookie)
	if fp != "" {
		if existingKey := s.findKeyByFingerprintLocked(kind, fp); existingKey != "" {
			key = existingKey
		}
	}

	// 同名不同号防覆写（仅当指纹非 raw 或未命中复用时）
	targetPath := s.profilePath(kind, key)
	if fp != "" && !strings.HasPrefix(fp, "raw:") {
		if exist, err := s.readRawLocked(targetPath); err == nil && exist != nil {
			existDec := s.decryptProfile(kind, exist)
			if !existDec.CredentialUnreadable {
				existFp := StableCredentialFingerprint(kind, existDec.Credential, existDec.Cookie)
				if existFp != "" && existFp != fp {
					suffix := shortFingerprint(fp)
					cand := key + "-" + suffix
					for n := 2; ; n++ {
						candPath := s.profilePath(kind, cand)
						cRaw, err := s.readRawLocked(candPath)
						if err != nil {
							break
						}
						cDec := s.decryptProfile(kind, cRaw)
						if !cDec.CredentialUnreadable && StableCredentialFingerprint(kind, cDec.Credential, cDec.Cookie) == fp {
							break
						}
						cand = fmt.Sprintf("%s-%s-%d", key, suffix, n)
					}
					key = cand
					targetPath = s.profilePath(kind, key)
				}
			}
		}
	}

	// 阿里/迅雷在无稳定设备号（raw: 兜底）时按同名/主账号归并，防止 token 轮换裂变出多份档案
	if strings.HasPrefix(fp, "raw:") && (kind == provider.PanAliyun || kind == provider.PanXunlei) {
		if bestKey := s.findMergeKeyForRotatingTokenLocked(kind, nick); bestKey != "" {
			key = bestKey
			targetPath = s.profilePath(kind, key)
		}
	}

	// 加密凭证（fail-closed：失败立即中止，绝不落明文）
	encCookie, err := s.protector.Protect(plainCookie)
	if err != nil {
		return nil, fmt.Errorf("accountstore: protect cookie: %w", err)
	}

	p, err := s.readRawLocked(targetPath)
	if err != nil || p == nil {
		p = &Profile{Key: key}
	}
	p.Key = key
	if strings.TrimSpace(nick) != "" {
		p.Nick = strings.TrimSpace(nick)
	}
	if len(avatarURL) > 0 && strings.TrimSpace(avatarURL[0]) != "" {
		p.AvatarURL = strings.TrimSpace(avatarURL[0])
	}
	p.Cookie = encCookie
	p.PanKind = kind
	p.LastUsedUTC = time.Now().UTC()

	// 本家还没有主账号时自动补位
	if !p.IsPrimary && !s.hasPrimaryLocked(kind) {
		p.IsPrimary = true
	}

	if err := s.writeRawAtomicLocked(targetPath, p); err != nil {
		return nil, err
	}

	out := *p
	out.Cookie = plainCookie
	out.EncryptedCredential = ""
	out.Credential = syncCookieCredential(kind, provider.Credential{}, plainCookie)
	out.CredentialUnreadable = false
	return &out, nil
}

// SaveCredential 保存或更新任意网盘的多形态加密凭据（夸克/UC 自动沿用向后兼容的 Cookie 落盘格式；
// 阿里/迅雷将全部敏感令牌与设备私钥整体 AES-256-GCM 加密写入 credential_enc，权限 0600 原子落盘）。
func (s *Store) SaveCredential(kind provider.PanKind, key, nick string, cred provider.Credential, avatarURL ...string) (*Profile, error) {
	if !kind.Valid() {
		return nil, ErrInvalidPanKind
	}
	if kind == provider.PanQuark {
		return s.Save(kind, key, nick, cred.QuarkCookie, avatarURL...)
	}
	if kind == provider.PanUC {
		return s.Save(kind, key, nick, cred.UCCookie, avatarURL...)
	}
	key = strings.TrimSpace(key)
	if key == "" {
		return nil, ErrEmptyKey
	}

	scoped := scopeCredentialForKind(kind, cred)

	s.mu.Lock()
	defer s.mu.Unlock()

	kindDir := s.KindDirPath(kind)
	if err := os.MkdirAll(kindDir, 0o700); err != nil {
		return nil, fmt.Errorf("accountstore: create kind dir: %w", err)
	}

	fp := StableCredentialFingerprint(kind, scoped, "")
	if fp != "" && !strings.HasPrefix(fp, "raw:") {
		if existingKey := s.findKeyByFingerprintLocked(kind, fp); existingKey != "" {
			key = existingKey
		}
	}

	targetPath := s.profilePath(kind, key)
	if fp != "" && !strings.HasPrefix(fp, "raw:") {
		if exist, err := s.readRawLocked(targetPath); err == nil && exist != nil {
			existDec := s.decryptProfile(kind, exist)
			if !existDec.CredentialUnreadable {
				existFp := StableCredentialFingerprint(kind, existDec.Credential, existDec.Cookie)
				if existFp != "" && existFp != fp {
					suffix := shortFingerprint(fp)
					cand := key + "-" + suffix
					for n := 2; ; n++ {
						candPath := s.profilePath(kind, cand)
						cRaw, err := s.readRawLocked(candPath)
						if err != nil {
							break
						}
						cDec := s.decryptProfile(kind, cRaw)
						if !cDec.CredentialUnreadable && StableCredentialFingerprint(kind, cDec.Credential, cDec.Cookie) == fp {
							break
						}
						cand = fmt.Sprintf("%s-%s-%d", key, suffix, n)
					}
					key = cand
					targetPath = s.profilePath(kind, key)
				}
			}
		}
	}

	if strings.HasPrefix(fp, "raw:") {
		if bestKey := s.findMergeKeyForRotatingTokenLocked(kind, nick); bestKey != "" {
			key = bestKey
			targetPath = s.profilePath(kind, key)
		}
	}

	p, err := s.readRawLocked(targetPath)
	if err != nil || p == nil {
		p = &Profile{Key: key}
	} else {
		// 复用已持久化的设备身份字段（避免同账号重新登录时丢失 device_id / device_private_key）
		oldDec := s.decryptProfile(kind, p)
		if !oldDec.CredentialUnreadable {
			scoped = mergePreservedDeviceFields(kind, oldDec.Credential, scoped)
		}
	}

	encCred, err := s.encryptCredentialLocked(scoped)
	if err != nil {
		return nil, err
	}

	p.Key = key
	if strings.TrimSpace(nick) != "" {
		p.Nick = strings.TrimSpace(nick)
	}
	if len(avatarURL) > 0 && strings.TrimSpace(avatarURL[0]) != "" {
		p.AvatarURL = strings.TrimSpace(avatarURL[0])
	}
	p.Cookie = ""
	p.EncryptedCredential = encCred
	p.PanKind = kind
	p.LastUsedUTC = time.Now().UTC()

	if !p.IsPrimary && !s.hasPrimaryLocked(kind) {
		p.IsPrimary = true
	}

	if err := s.writeRawAtomicLocked(targetPath, p); err != nil {
		return nil, err
	}

	out := *p
	out.Cookie = ""
	out.EncryptedCredential = ""
	out.Credential = scoped
	out.CredentialUnreadable = false
	return &out, nil
}

// List 返回指定网盘下的所有账号（按最近使用倒序，目录名强制覆盖 PanKind）。
func (s *Store) List(kind provider.PanKind) ([]Profile, error) {
	if !kind.Valid() {
		return nil, ErrInvalidPanKind
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.listKindLocked(kind)
}

// ListAll 返回四家网盘的全部账号（按最近使用倒序）。
func (s *Store) ListAll() ([]Profile, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	var all []Profile
	for _, k := range provider.AllPanKinds() {
		items, err := s.listKindLocked(k)
		if err != nil {
			continue
		}
		all = append(all, items...)
	}
	sort.Slice(all, func(i, j int) bool {
		return all[i].LastUsedUTC.After(all[j].LastUsedUTC)
	})
	return all, nil
}

// Get 按 (kind, key) 读取单个解密后的账号档案。
func (s *Store) Get(kind provider.PanKind, key string) (*Profile, error) {
	if !kind.Valid() {
		return nil, ErrInvalidPanKind
	}
	if strings.TrimSpace(key) == "" {
		return nil, ErrEmptyKey
	}
	s.mu.Lock()
	defer s.mu.Unlock()

	raw, err := s.readRawLocked(s.profilePath(kind, key))
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, ErrNotFound
		}
		return nil, err
	}
	return s.decryptProfile(kind, raw), nil
}

// GetPrimary 返回指定网盘的当前主账号；若无显式标记则回退最近使用的账号。无账号时返回 (nil, ErrNotFound)。
func (s *Store) GetPrimary(kind provider.PanKind) (*Profile, error) {
	items, err := s.List(kind)
	if err != nil {
		return nil, err
	}
	if len(items) == 0 {
		return nil, ErrNotFound
	}
	for i := range items {
		if items[i].IsPrimary {
			p := items[i]
			return &p, nil
		}
	}
	p := items[0]
	return &p, nil
}

// SetPrimary 将指定账号设为本家唯一主账号（其余一律取消主标记，并更新 LastUsedUTC）。
func (s *Store) SetPrimary(kind provider.PanKind, key string) error {
	if !kind.Valid() {
		return ErrInvalidPanKind
	}
	if strings.TrimSpace(key) == "" {
		return ErrEmptyKey
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	files, err := s.listKindFilesLocked(kind)
	if err != nil {
		return err
	}
	found := false
	for _, f := range files {
		p, err := s.readRawLocked(f)
		if err != nil || p == nil {
			continue
		}
		want := strings.EqualFold(p.Key, key)
		if want {
			found = true
			p.LastUsedUTC = time.Now().UTC()
		}
		if p.IsPrimary != want || want {
			p.IsPrimary = want
			p.PanKind = kind
			if err := s.writeRawAtomicLocked(f, p); err != nil {
				return err
			}
		}
	}
	if !found {
		return ErrNotFound
	}
	return nil
}

// EnsurePrimary 确保某家网盘在有账号时必有且仅有 1 个主账号（无主账号时选最近使用的补位）。
func (s *Store) EnsurePrimary(kind provider.PanKind) error {
	if !kind.Valid() {
		return ErrInvalidPanKind
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.ensurePrimaryLocked(kind)
}

// EnsureAllPrimaries 启动时对四家网盘各执行一次主账号一致性修复。
func (s *Store) EnsureAllPrimaries() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	var firstErr error
	for _, k := range provider.AllPanKinds() {
		if err := s.ensurePrimaryLocked(k); err != nil && firstErr == nil {
			firstErr = err
		}
	}
	return firstErr
}

// SetRemark 修改账号备注名（传空串恢复显示昵称）。
func (s *Store) SetRemark(kind provider.PanKind, key, remark string) error {
	if !kind.Valid() {
		return ErrInvalidPanKind
	}
	if strings.TrimSpace(key) == "" {
		return ErrEmptyKey
	}
	s.mu.Lock()
	defer s.mu.Unlock()

	path := s.profilePath(kind, key)
	p, err := s.readRawLocked(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return ErrNotFound
		}
		return err
	}
	p.Remark = strings.TrimSpace(remark)
	p.PanKind = kind
	return s.writeRawAtomicLocked(path, p)
}

// UpdateCookieByKey 在后台静默续期（如 __puus 刷新）后加密回写新 Cookie。
func (s *Store) UpdateCookieByKey(kind provider.PanKind, key, newPlainCookie string) error {
	if !kind.Valid() {
		return ErrInvalidPanKind
	}
	if strings.TrimSpace(key) == "" {
		return ErrEmptyKey
	}
	s.mu.Lock()
	defer s.mu.Unlock()

	path := s.profilePath(kind, key)
	p, err := s.readRawLocked(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return ErrNotFound
		}
		return err
	}
	enc, err := s.protector.Protect(newPlainCookie)
	if err != nil {
		return fmt.Errorf("accountstore: protect updated cookie: %w", err)
	}
	p.Cookie = enc
	p.PanKind = kind
	p.LastUsedUTC = time.Now().UTC()
	return s.writeRawAtomicLocked(path, p)
}

// UpdateCredentialByKey 在运行期令牌轮换（如阿里单次有效 refresh_token 轮换或首次生成设备密钥对）时，
// 在持锁状态下安全执行 读取 -> 合并更新 -> AES-256-GCM 加密 -> 0600 原子写盘，杜绝并发覆盖。
func (s *Store) UpdateCredentialByKey(
	kind provider.PanKind,
	key string,
	updater func(*provider.Credential),
) (*Profile, error) {
	if !kind.Valid() {
		return nil, ErrInvalidPanKind
	}
	if strings.TrimSpace(key) == "" {
		return nil, ErrEmptyKey
	}
	if updater == nil {
		return nil, errors.New("accountstore: updater must not be nil")
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	path := s.profilePath(kind, key)
	raw, err := s.readRawLocked(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, ErrNotFound
		}
		return nil, err
	}
	dec := s.decryptProfile(kind, raw)
	if dec.CredentialUnreadable {
		return nil, errors.New("accountstore: credential unreadable (cannot update)")
	}

	cred := dec.Credential
	updater(&cred)
	cred = scopeCredentialForKind(kind, cred)

	switch kind {
	case provider.PanQuark:
		enc, err := s.protector.Protect(cred.QuarkCookie)
		if err != nil {
			return nil, fmt.Errorf("accountstore: protect updated quark cookie: %w", err)
		}
		raw.Cookie = enc
		raw.EncryptedCredential = ""
	case provider.PanUC:
		enc, err := s.protector.Protect(cred.UCCookie)
		if err != nil {
			return nil, fmt.Errorf("accountstore: protect updated uc cookie: %w", err)
		}
		raw.Cookie = enc
		raw.EncryptedCredential = ""
	default:
		enc, err := s.encryptCredentialLocked(cred)
		if err != nil {
			return nil, err
		}
		raw.Cookie = ""
		raw.EncryptedCredential = enc
	}

	raw.PanKind = kind
	raw.LastUsedUTC = time.Now().UTC()
	if err := s.writeRawAtomicLocked(path, raw); err != nil {
		return nil, err
	}

	out := *raw
	out.EncryptedCredential = ""
	out.Credential = cred
	out.CredentialUnreadable = false
	switch kind {
	case provider.PanQuark:
		out.Cookie = cred.QuarkCookie
	case provider.PanUC:
		out.Cookie = cred.UCCookie
	default:
		out.Cookie = ""
	}
	return &out, nil
}

// ExportCredential 导出指定账号解密后的强类型凭据结构。
func (s *Store) ExportCredential(kind provider.PanKind, key string) (provider.Credential, error) {
	p, err := s.Get(kind, key)
	if err != nil {
		return provider.Credential{}, err
	}
	if p.CredentialUnreadable {
		return provider.Credential{}, errors.New("accountstore: credential unreadable (key mismatch or corrupted)")
	}
	return p.Credential, nil
}

// Remove 删除指定账号档案。若被删的是主账号，立即在本家其余账号中自动补选主账号。
func (s *Store) Remove(kind provider.PanKind, key string) error {
	if !kind.Valid() {
		return ErrInvalidPanKind
	}
	if strings.TrimSpace(key) == "" {
		return ErrEmptyKey
	}
	s.mu.Lock()
	defer s.mu.Unlock()

	path := s.profilePath(kind, key)
	old, err := s.readRawLocked(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return ErrNotFound
		}
		return err
	}
	wasPrimary := old.IsPrimary
	if err := os.Remove(path); err != nil {
		return fmt.Errorf("accountstore: remove profile: %w", err)
	}
	if wasPrimary {
		if err := s.ensurePrimaryLocked(kind); err != nil {
			return err
		}
	}
	return nil
}

// ExportCookie 导出指定账号解密后的明文 Cookie 串。
func (s *Store) ExportCookie(kind provider.PanKind, key string) (string, error) {
	p, err := s.Get(kind, key)
	if err != nil {
		return "", err
	}
	if p.CredentialUnreadable {
		return "", errors.New("accountstore: credential unreadable (key mismatch or corrupted)")
	}
	return p.Cookie, nil
}

// ImportCookie 解析任意格式（原始 Cookie / Cookie-Editor JSON）的输入并保存为加密档案。
func (s *Store) ImportCookie(kind provider.PanKind, key, nick, rawInput string) (*Profile, error) {
	parsed := cookie.Parse(rawInput)
	if parsed == "" {
		return nil, errors.New("accountstore: failed to parse cookie input")
	}
	return s.Save(kind, key, nick, parsed)
}

// ---- 内部实现（调用方须持有 s.mu） ----

func (s *Store) profilePath(kind provider.PanKind, key string) string {
	return filepath.Join(s.KindDirPath(kind), SafeKey(key)+".json")
}

func (s *Store) listKindFilesLocked(kind provider.PanKind) ([]string, error) {
	dir := s.KindDirPath(kind)
	entries, err := os.ReadDir(dir)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}
		return nil, err
	}
	var files []string
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".json") {
			continue
		}
		files = append(files, filepath.Join(dir, e.Name()))
	}
	return files, nil
}

func (s *Store) listKindLocked(kind provider.PanKind) ([]Profile, error) {
	files, err := s.listKindFilesLocked(kind)
	if err != nil {
		return nil, err
	}
	rawList := make([]Profile, 0, len(files))
	for _, f := range files {
		raw, err := s.readRawLocked(f)
		if err != nil || raw == nil {
			continue
		}
		dec := s.decryptProfile(kind, raw)
		if dec.Cookie == "" && !dec.Credential.HasAny() && dec.Key == "" && !dec.CredentialUnreadable {
			continue
		}
		rawList = append(rawList, *dec)
	}

	sort.Slice(rawList, func(i, j int) bool {
		return rawList[i].LastUsedUTC.After(rawList[j].LastUsedUTC)
	})

	// 按 (Key) 与稳定指纹去重，保留最近使用的那份
	dedup := make([]Profile, 0, len(rawList))
	seenKey := make(map[string]struct{}, len(rawList))
	seenFp := make(map[string]struct{}, len(rawList))
	for _, p := range rawList {
		lk := strings.ToLower(p.Key)
		if _, dup := seenKey[lk]; dup {
			continue
		}
		seenKey[lk] = struct{}{}

		if !p.CredentialUnreadable && (p.Cookie != "" || p.Credential.HasAny()) {
			fp := StableCredentialFingerprint(kind, p.Credential, p.Cookie)
			if fp != "" {
				if _, dup := seenFp[fp]; dup {
					continue
				}
				seenFp[fp] = struct{}{}
			}
		}
		dedup = append(dedup, p)
	}
	return dedup, nil
}

func (s *Store) decryptProfile(kind provider.PanKind, raw *Profile) *Profile {
	out := *raw
	out.PanKind = kind // 目录名即归属唯一权威
	out.EncryptedCredential = ""
	out.Credential = provider.Credential{}
	out.CredentialUnreadable = false

	// 1) 解密新版多形态加密凭据（credential_enc）
	if strings.TrimSpace(raw.EncryptedCredential) != "" {
		plainJSON, ok := s.protector.Unprotect(raw.EncryptedCredential)
		if !ok || strings.TrimSpace(plainJSON) == "" {
			out.Cookie = ""
			out.CredentialUnreadable = true
			return &out
		}
		var cred provider.Credential
		if err := json.Unmarshal([]byte(plainJSON), &cred); err != nil {
			out.Cookie = ""
			out.CredentialUnreadable = true
			return &out
		}
		out.Credential = scopeCredentialForKind(kind, cred)
	}

	// 2) 解密向后兼容的 Cookie 密文（夸克/UC 原有格式）
	hadBlob := strings.TrimSpace(raw.Cookie) != ""
	if hadBlob {
		plain, ok := s.protector.Unprotect(raw.Cookie)
		if !ok || plain == "" {
			out.Cookie = ""
			out.CredentialUnreadable = true
			return &out
		}
		out.Cookie = plain
		out.Credential = syncCookieCredential(kind, out.Credential, plain)
	} else {
		out.Cookie = ""
		if kind == provider.PanQuark && out.Credential.QuarkCookie != "" {
			out.Cookie = out.Credential.QuarkCookie
		} else if kind == provider.PanUC && out.Credential.UCCookie != "" {
			out.Cookie = out.Credential.UCCookie
		}
	}
	return &out
}

func (s *Store) findKeyByFingerprintLocked(kind provider.PanKind, wantFp string) string {
	files, err := s.listKindFilesLocked(kind)
	if err != nil {
		return ""
	}
	for _, f := range files {
		raw, err := s.readRawLocked(f)
		if err != nil || raw == nil || raw.Key == "" {
			continue
		}
		dec := s.decryptProfile(kind, raw)
		if dec.CredentialUnreadable {
			continue
		}
		if StableCredentialFingerprint(kind, dec.Credential, dec.Cookie) == wantFp {
			return raw.Key
		}
	}
	return ""
}

func (s *Store) encryptCredentialLocked(cred provider.Credential) (string, error) {
	raw, err := json.Marshal(cred)
	if err != nil {
		return "", fmt.Errorf("accountstore: marshal credential: %w", err)
	}
	enc, err := s.protector.Protect(string(raw))
	if err != nil {
		return "", fmt.Errorf("accountstore: protect credential: %w", err)
	}
	return enc, nil
}

func scopeCredentialForKind(kind provider.PanKind, cred provider.Credential) provider.Credential {
	switch kind {
	case provider.PanQuark:
		return provider.Credential{QuarkCookie: cred.QuarkCookie}
	case provider.PanUC:
		return provider.Credential{UCCookie: cred.UCCookie}
	case provider.PanAliyun:
		return provider.Credential{
			AliyunRefreshToken:  strings.TrimSpace(cred.AliyunRefreshToken),
			AliyunAccessToken:   strings.TrimSpace(cred.AliyunAccessToken),
			AliyunDeviceID:      strings.TrimSpace(cred.AliyunDeviceID),
			AliyunDevicePrivKey: strings.TrimSpace(cred.AliyunDevicePrivKey),
			AliyunUserID:        strings.TrimSpace(cred.AliyunUserID),
		}
	case provider.PanXunlei:
		return provider.Credential{
			XunleiPanToken:     strings.TrimSpace(cred.XunleiPanToken),
			XunleiRefreshToken: strings.TrimSpace(cred.XunleiRefreshToken),
			XunleiCaptchaToken: strings.TrimSpace(cred.XunleiCaptchaToken),
			XunleiDeviceID:     strings.TrimSpace(cred.XunleiDeviceID),
			XunleiAltDeviceID:  strings.TrimSpace(cred.XunleiAltDeviceID),
			XunleiUserID:       strings.TrimSpace(cred.XunleiUserID),
		}
	default:
		return cred
	}
}

func syncCookieCredential(kind provider.PanKind, cred provider.Credential, plainCookie string) provider.Credential {
	switch kind {
	case provider.PanQuark:
		cred.QuarkCookie = plainCookie
	case provider.PanUC:
		cred.UCCookie = plainCookie
	}
	return cred
}

func mergePreservedDeviceFields(kind provider.PanKind, prev, next provider.Credential) provider.Credential {
	switch kind {
	case provider.PanAliyun:
		if next.AliyunDeviceID == "" {
			next.AliyunDeviceID = prev.AliyunDeviceID
		}
		if next.AliyunDevicePrivKey == "" {
			next.AliyunDevicePrivKey = prev.AliyunDevicePrivKey
		}
		if next.AliyunUserID == "" {
			next.AliyunUserID = prev.AliyunUserID
		}
	case provider.PanXunlei:
		if next.XunleiDeviceID == "" {
			next.XunleiDeviceID = prev.XunleiDeviceID
		}
		if next.XunleiAltDeviceID == "" {
			next.XunleiAltDeviceID = prev.XunleiAltDeviceID
		}
		if next.XunleiUserID == "" {
			next.XunleiUserID = prev.XunleiUserID
		}
	}
	return next
}

func (s *Store) findMergeKeyForRotatingTokenLocked(kind provider.PanKind, nick string) string {
	files, err := s.listKindFilesLocked(kind)
	if err != nil {
		return ""
	}
	var bestKey string
	bestPrimary := false
	for _, f := range files {
		o, err := s.readRawLocked(f)
		if err != nil || o == nil || o.Key == "" {
			continue
		}
		if nick != "" && o.Nick != "" && o.Nick != nick {
			continue
		}
		if bestKey == "" || (o.IsPrimary && !bestPrimary) {
			bestKey = o.Key
			bestPrimary = o.IsPrimary
		}
	}
	return bestKey
}

func (s *Store) hasPrimaryLocked(kind provider.PanKind) bool {
	files, err := s.listKindFilesLocked(kind)
	if err != nil {
		return false
	}
	for _, f := range files {
		o, err := s.readRawLocked(f)
		if err == nil && o != nil && o.IsPrimary {
			return true
		}
	}
	return false
}

func (s *Store) ensurePrimaryLocked(kind provider.PanKind) error {
	files, err := s.listKindFilesLocked(kind)
	if err != nil || len(files) == 0 {
		return err
	}

	type fileProfile struct {
		path string
		prof *Profile
	}
	var loaded []fileProfile
	var primaries []int
	for _, f := range files {
		p, err := s.readRawLocked(f)
		if err != nil || p == nil {
			continue
		}
		idx := len(loaded)
		loaded = append(loaded, fileProfile{path: f, prof: p})
		if p.IsPrimary {
			primaries = append(primaries, idx)
		}
	}
	if len(loaded) == 0 {
		return nil
	}
	if len(primaries) == 1 {
		return nil
	}

	// 按最近使用时间挑出唯一主账号（若多个标了主账号则只在其中选最近使用的，避免被非主账号抢位）
	candidates := primaries
	if len(candidates) == 0 {
		candidates = make([]int, len(loaded))
		for i := range loaded {
			candidates[i] = i
		}
	}
	winner := candidates[0]
	for _, idx := range candidates[1:] {
		if loaded[idx].prof.LastUsedUTC.After(loaded[winner].prof.LastUsedUTC) {
			winner = idx
		}
	}
	for i, item := range loaded {
		want := i == winner
		if item.prof.IsPrimary != want {
			item.prof.IsPrimary = want
			item.prof.PanKind = kind
			if err := s.writeRawAtomicLocked(item.path, item.prof); err != nil {
				return err
			}
		}
	}
	return nil
}

func (s *Store) readRawLocked(path string) (*Profile, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var p Profile
	if err := json.Unmarshal(data, &p); err != nil {
		return nil, fmt.Errorf("accountstore: decode %s: %w", filepath.Base(path), err)
	}
	return &p, nil
}

func (s *Store) writeRawAtomicLocked(path string, p *Profile) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return fmt.Errorf("accountstore: mkdir %s: %w", dir, err)
	}
	data, err := json.MarshalIndent(p, "", "  ")
	if err != nil {
		return fmt.Errorf("accountstore: encode profile: %w", err)
	}

	tmp, err := os.CreateTemp(dir, ".acc.*.tmp")
	if err != nil {
		return fmt.Errorf("accountstore: create temp file: %w", err)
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
		return err
	}
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}

	if err := os.Rename(tmpName, path); err != nil {
		return fmt.Errorf("accountstore: atomic rename: %w", err)
	}
	cleanup = false
	_ = os.Chmod(path, 0o600)
	return nil
}

func extractDeviceID(cred string) string {
	if strings.HasPrefix(cred, "xlrec:") {
		var m map[string]any
		if err := json.Unmarshal([]byte(strings.TrimPrefix(cred, "xlrec:")), &m); err == nil {
			if v, ok := m["device_id"].(string); ok && strings.TrimSpace(v) != "" {
				return strings.TrimSpace(v)
			}
		}
	}
	for _, seg := range strings.Split(cred, ";") {
		k, v, ok := strings.Cut(strings.TrimSpace(seg), "=")
		if !ok {
			continue
		}
		k = strings.TrimSpace(k)
		v = strings.TrimSpace(v)
		if v == "" {
			continue
		}
		if strings.EqualFold(k, "device_id") ||
			strings.EqualFold(k, "deviceId") ||
			strings.EqualFold(k, "aliyun_device_id") {
			return v
		}
	}
	return ""
}

func shortFingerprint(fp string) string {
	h := fnv.New32a()
	_, _ = h.Write([]byte(fp))
	return fmt.Sprintf("%08x", h.Sum32())
}
