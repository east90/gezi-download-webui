// GeZi-Web —— 多网盘高并发下载器
// Copyright (C) 2026  GeZi contributors
// SPDX-License-Identifier: AGPL-3.0-or-later

package main

import (
	"flag"
	"fmt"
	"os"
	"path/filepath"

	"gezi/core/logstore"
	"gezi/core/secret"
	"gezi/core/tlstransport"
)

const Version = "0.1.0-m1"

func main() {
	var (
		dataDir     string
		addr        string
		showVersion bool
	)

	flag.StringVar(&dataDir, "data-dir", "./runtime", "运行时数据目录（配置、密钥、日志与默认下载目录均收敛于此）")
	flag.StringVar(&addr, "addr", "127.0.0.1:18666", "WebUI 监听地址")
	flag.BoolVar(&showVersion, "version", false, "打印版本信息并退出")
	flag.Parse()

	if showVersion {
		fmt.Printf("gezi-web %s\n", Version)
		return
	}

	absDataDir, err := filepath.Abs(dataDir)
	if err != nil {
		fmt.Fprintf(os.Stderr, "无法解析数据目录 %q: %v\n", dataDir, err)
		os.Exit(1)
	}
	if err := os.MkdirAll(filepath.Join(absDataDir, "downloads"), 0o755); err != nil {
		fmt.Fprintf(os.Stderr, "无法初始化运行目录 %q: %v\n", absDataDir, err)
		os.Exit(1)
	}

	prot, err := secret.New(absDataDir)
	if err != nil {
		fmt.Fprintf(os.Stderr, "初始化加密模块失败: %v\n", err)
		os.Exit(1)
	}
	if err := prot.EnsureKey(); err != nil {
		fmt.Fprintf(os.Stderr, "初始化本地密钥失败: %v\n", err)
		os.Exit(1)
	}

	logs, err := logstore.New(absDataDir, logstore.DefaultCapacity)
	if err != nil {
		fmt.Fprintf(os.Stderr, "初始化日志模块失败: %v\n", err)
		os.Exit(1)
	}
	defer logs.Close()

	tr := tlstransport.New(tlstransport.Config{})
	defer tr.CloseIdleConnections()

	logs.Info(fmt.Sprintf("GeZi-Web %s 启动就绪 (data-dir=%s, addr=%s, tls-backend=%s)",
		Version, absDataDir, addr, tr.Backend()))
	fmt.Printf("GeZi-Web %s 就绪 | data-dir=%s | addr=%s | tls=%s\n",
		Version, absDataDir, addr, tr.Backend())
}
