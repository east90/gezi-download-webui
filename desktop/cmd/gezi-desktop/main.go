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
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"syscall"
	"time"
	_ "time/tzdata"

	"gezi-desktop/shell"
	"gezi/core/appstore"
	"gezi/engine"
	"gezi/platform"
	"gezi/server"
)

// Version 为 GeZi Desktop 当前构建版本（支持通过 -ldflags "-X main.Version=x.y.z" 覆盖）。
var Version = "2.4.4"

func init() {
	// macOS AppKit / Cocoa 强制要求 UI 主循环固定在进程主 OS 线程上运行。
	runtime.LockOSThread()
}

func main() {
	var (
		addr        string
		dataDir     string
		showVersion bool
	)

	flag.StringVar(&addr, "addr", envOrDefault("GEZI_ADDR", "127.0.0.1:8976"), "本地 WebUI 与桌面端共用监听地址（默认 127.0.0.1:8976）")
	flag.StringVar(&dataDir, "data-dir", envOrDefault("GEZI_DATA_DIR", defaultDesktopDataDir()), "运行时数据目录（默认优先读取 GEZI_DATA_DIR）")
	flag.BoolVar(&showVersion, "version", false, "打印版本信息并退出")
	flag.Parse()

	if showVersion {
		fmt.Printf("gezi-desktop %s\n", Version)
		return
	}

	ln, err := net.Listen("tcp", addr)
	if err != nil {
		// 单实例激活：若回环端口已被已运行的 GeZi.app 占用，则向其发送唤醒指令并直接退出
		if server.IsLoopbackListenAddr(addr) && tryActivateExistingInstance(addr) {
			fmt.Println("已唤醒正在运行的鸽子下载主窗口。")
			return
		}
		fmt.Fprintf(os.Stderr, "监听 %s 失败: %v\n", addr, err)
		os.Exit(1)
	}

	app, err := server.NewAppService(server.AppConfig{
		Version: Version,
		DataDir: dataDir,
	})
	if err != nil {
		_ = ln.Close()
		fmt.Fprintf(os.Stderr, "初始化 GeZi 服务失败: %v\n", err)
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

	baseURL := buildAccessURL(ln.Addr().String())
	mainURL := baseURL + "/?shell=desktop"
	miniURL := baseURL + "/?view=mini&shell=desktop"

	var shutdownOnce sync.Once
	shutdownAll := func() {
		shutdownOnce.Do(func() {
			// 先主动断开全部 SSE 事件流，使 httpSrv.Shutdown 毫秒级返回不卡超时
			app.BeginShutdown()

			httpCtx, httpCancel := context.WithTimeout(context.Background(), 2*time.Second)
			defer httpCancel()
			if err := httpSrv.Shutdown(httpCtx); err != nil {
				_ = httpSrv.Close()
			}

			appCtx, appCancel := context.WithTimeout(context.Background(), 8*time.Second)
			defer appCancel()
			app.Shutdown(appCtx)
		})
	}

	sh, err := shell.New(shell.Callbacks{
		MainURL: mainURL,
		MiniURL: miniURL,
		WebURL:  baseURL,
		GetSettings: func() shell.SettingsSnapshot {
			s := app.Settings().Get()
			return shell.SettingsSnapshot{
				OnCloseAction:      s.OnCloseAction,
				ClipboardAutoParse: s.ClipboardAutoParse,
				MiniLeft:           s.MiniLeft,
				MiniTop:            s.MiniTop,
				MiniPosSet:         s.MiniPosSet,
				Theme:              s.Theme,
			}
		},
		SaveCloseAction: func(action string) {
			_, _ = app.Settings().Update(func(s *appstore.Settings) {
				s.OnCloseAction = action
			})
		},
		SaveMiniPos: func(left, top float64) {
			_, _ = app.Settings().Update(func(s *appstore.Settings) {
				s.MiniLeft = left
				s.MiniTop = top
				s.MiniPosSet = true
			})
		},
		TaskSummary: func() shell.TaskSummary {
			var sum shell.TaskSummary
			for _, t := range app.Scheduler().List() {
				sum.Total++
				switch t.State {
				case engine.StateDownloading, engine.StateQueued:
					sum.Active++
				case engine.StatePaused:
					sum.Paused++
				}
			}
			return sum
		},
		PauseAll: func() {
			app.Scheduler().PauseAll()
		},
		ResumeAll: func() {
			app.Scheduler().ResumeAll()
		},
		OnClipboardText: func(text string) {
			ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
			defer cancel()
			app.ProcessClipboardText(ctx, text)
		},
		OpenInBrowser: func(u string) {
			_ = platform.OpenBrowser(u)
		},
		OnQuit: shutdownAll,
	})
	if err != nil {
		_ = ln.Close()
		shutdownAll()
		fmt.Fprintf(os.Stderr, "初始化原生桌面壳失败: %v\n", err)
		os.Exit(1)
	}

	app.SetActivateHandler(func() {
		sh.ShowMain()
	})
	app.SetNotifyHandler(func(title, body string) {
		sh.NotifyIfHidden(title, body)
	})

	go func() {
		if err := httpSrv.Serve(ln); err != nil && !errors.Is(err, http.ErrServerClosed) {
			app.Logs().Error("HTTP 服务异常退出: " + err.Error())
		}
	}()

	app.Logs().Info(fmt.Sprintf("GeZi Desktop v%s 已启动，WebUI 与原生壳共用地址：%s", Version, baseURL))

	sigCh := make(chan os.Signal, 2)
	signal.Notify(sigCh, syscall.SIGINT, syscall.SIGTERM)
	go func() {
		<-sigCh
		sh.Quit()
	}()

	// 阻塞运行原生桌面主事件循环，退出时确保资源与断点已安全刷盘
	sh.Run()
	shutdownAll()
}

func tryActivateExistingInstance(addr string) bool {
	allowForegroundActivate()
	targetURL := buildAccessURL(addr) + "/api/v1/desktop/activate"
	req, err := http.NewRequest(http.MethodPost, targetURL, nil)
	if err != nil {
		return false
	}
	req.Header.Set("X-GeZi-Client", "webui")
	client := &http.Client{Timeout: 2 * time.Second}
	resp, err := client.Do(req)
	if err != nil {
		return false
	}
	_ = resp.Body.Close()
	return resp.StatusCode == http.StatusOK
}

func defaultDesktopDataDir() string {
	if cfgDir, err := os.UserConfigDir(); err == nil && strings.TrimSpace(cfgDir) != "" {
		return filepath.Join(cfgDir, "GeZi")
	}
	return "./runtime"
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
