// GeZi-Web —— 多网盘高并发下载器
// Copyright (C) 2026  GeZi contributors
// SPDX-License-Identifier: AGPL-3.0-or-later

// Package appstore 管理应用配置（config.json）、下载与分享历史（history.json）、
// 以及用户收藏（favorites.json）的 0600 原子持久化与损坏文件隔离留档。
package appstore

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"time"
)

// writeAtomicJSON 以 0600 权限原子写入 JSON 文件（写临时文件 -> Sync -> Rename）。
func writeAtomicJSON(path string, v any) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return fmt.Errorf("appstore: mkdir %s: %w", dir, err)
	}
	data, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return fmt.Errorf("appstore: marshal json: %w", err)
	}

	tmp, err := os.CreateTemp(dir, ".appstore.*.tmp")
	if err != nil {
		return fmt.Errorf("appstore: create temp: %w", err)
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
		return fmt.Errorf("appstore: atomic rename: %w", err)
	}
	cleanup = false
	_ = os.Chmod(path, 0o600)
	return nil
}

// quarantineBroken 将损坏无法反序列化的文件改名留档（绝不静默覆盖原件）。
func quarantineBroken(path string) string {
	if _, err := os.Stat(path); err != nil {
		return ""
	}
	stamp := time.Now().Format("20060102150405")
	target := path + ".broken-" + stamp
	for n := 1; ; n++ {
		if _, err := os.Stat(target); os.IsNotExist(err) {
			break
		}
		target = fmt.Sprintf("%s.broken-%s-%d", path, stamp, n)
	}
	if err := os.Rename(path, target); err != nil {
		return ""
	}
	return target
}
