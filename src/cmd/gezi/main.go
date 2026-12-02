// GeZi-Web —— 多网盘高并发下载器
// Copyright (C) 2026  GeZi contributors
// SPDX-License-Identifier: AGPL-3.0-or-later

package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"net"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"
	_ "time/tzdata"

	"gezi/platform"
	"gezi/server"
)

// Version 为 GeZi-Web 当前构建版本（支持通过 -ldflags "-X main.Version=x.y.z" 覆盖）。
var Version = "2.4.4"

func main() {
	var (
		addr        string
		dataDir     string
		openBrowser bool
		showVersion bool
	)

	flag.StringVar(&addr, "addr", envOrDefault("GEZI_ADDR", "127.0.0.1:8976"), "WebUI 监听地址（默认优先读取 GEZI_ADDR，否则 127.0.0.1:8976）")
	flag.StringVar(&dataDir, "data-dir", envOrDefault("GEZI_DATA_DIR", "./runtime"), "运行时数据目录（默认优先读取 GEZI_DATA_DIR，否则 ./runtime）")
	flag.BoolVar(&openBrowser, "open", false, "启动后自动在系统默认浏览器中打开 WebUI")
	flag.BoolVar(&showVersion, "version", false, "打印版本信息并退出")
	flag.Parse()

	if showVersion {
		fmt.Printf("gezi-web %s\n", Version)
		return
	}

	app, err := server.NewAppService(server.AppConfig{
		Version: Version,
		DataDir: dataDir,
	})
	if err != nil {
		fmt.Fprintf(os.Stderr, "初始化 GeZi-Web 失败: %v\n", err)
		os.Exit(1)
	}

	srv := server.NewHTTPServer(app)
	if server.IsLoopbackListenAddr(addr) {
		srv.SetLoopbackOnly(true)
	}
	httpSrv := &http.Server{
		Addr:              addr,
		Handler:           srv.Handler(),
		ReadHeaderTimeout: 15 * time.Second,
	}

	ln, err := net.Listen("tcp", addr)
	if err != nil {
		fmt.Fprintf(os.Stderr, "监听 %s 失败: %v\n", addr, err)
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		app.Shutdown(ctx)
		cancel()
		os.Exit(1)
	}

	accessURL := buildAccessURL(ln.Addr().String())
	app.Logs().Info(fmt.Sprintf("WebUI 已就绪，监听地址：%s", accessURL))
	fmt.Printf("GeZi-Web v%s 已启动\n", Version)
	fmt.Printf("  WebUI 地址: %s\n", accessURL)
	fmt.Printf("  数据目录  : %s\n", app.DataDir())
	fmt.Printf("  按 Ctrl+C 优雅停止并保存断点进度\n")

	if openBrowser {
		go func() {
			time.Sleep(250 * time.Millisecond)
			if err := platform.OpenBrowser(accessURL); err != nil {
				app.Logs().Warn("自动打开浏览器失败: " + err.Error())
			}
		}()
	}

	errCh := make(chan error, 1)
	go func() {
		if err := httpSrv.Serve(ln); err != nil && !errors.Is(err, http.ErrServerClosed) {
			errCh <- err
		}
		close(errCh)
	}()

	sigCh := make(chan os.Signal, 2)
	signal.Notify(sigCh, syscall.SIGINT, syscall.SIGTERM)

	select {
	case sig := <-sigCh:
		fmt.Printf("\n收到退出信号 (%s)，正在保存断点进度并优雅停机…\n", sig)
	case serveErr := <-errCh:
		if serveErr != nil {
			fmt.Fprintf(os.Stderr, "HTTP 服务异常退出: %v\n", serveErr)
		}
	}

	// 先主动关闭 SSE 长连接，避免 httpSrv.Shutdown 死等在途事件流直到超时
	app.BeginShutdown()

	httpCtx, httpCancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer httpCancel()
	if err := httpSrv.Shutdown(httpCtx); err != nil {
		_ = httpSrv.Close()
	}

	shutdownCtx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
	defer cancel()
	app.Shutdown(shutdownCtx)
	fmt.Println("GeZi-Web 已安全退出。")
}

func envOrDefault(key, fallback string) string {
	if v := strings.TrimSpace(os.Getenv(key)); v != "" {
		return v
	}
	return fallback
}

func buildAccessURL(listenAddr string) string {
	host, port, err := net.SplitHostPort(listenAddr)
	if err != nil {
		return "http://" + listenAddr
	}
	if host == "" || host == "0.0.0.0" || host == "::" {
		host = "127.0.0.1"
	}
	if strings.Contains(host, ":") {
		return fmt.Sprintf("http://[%s]:%s", host, port)
	}
	return fmt.Sprintf("http://%s:%s", host, port)
}
