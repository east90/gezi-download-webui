package gezi_tests

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"gezi/core/pathutil"
	"gezi/provider"
	"gezi/provider/quark"
)

func TestQuarkSingleflightRefreshPuusAndTransparentRetry(t *testing.T) {
	var configCalls atomic.Int32
	var configHadPuus atomic.Bool
	var configHadPus atomic.Bool
	var sortCalls atomic.Int32

	mux := http.NewServeMux()
	mux.HandleFunc("/1/clouddrive/config", func(w http.ResponseWriter, r *http.Request) {
		configCalls.Add(1)
		ck := r.Header.Get("Cookie")
		if strings.Contains(ck, "__puus=") {
			configHadPuus.Store(true)
		}
		if strings.Contains(ck, "__pus=VALID_PUS") {
			configHadPus.Store(true)
		}
		// 模拟网络延迟，让并发 401 协程全部撞入 singleflight 闸门
		time.Sleep(25 * time.Millisecond)
		http.SetCookie(w, &http.Cookie{Name: "__puus", Value: "FRESH_PUUS_2026", Path: "/"})
		_ = json.NewEncoder(w).Encode(map[string]any{"status": 200, "code": 0, "data": map[string]any{}})
	})

	mux.HandleFunc("/account/info", func(w http.ResponseWriter, r *http.Request) {
		if strings.Contains(r.Header.Get("Cookie"), "__puus=FRESH_PUUS_2026") {
			_ = json.NewEncoder(w).Encode(map[string]any{
				"success": true,
				"data":    map[string]any{"nickname": "测试夸克", "id": "u1"},
			})
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"success": true, "data": map[string]any{}})
	})

	mux.HandleFunc("/1/clouddrive/file/sort", func(w http.ResponseWriter, r *http.Request) {
		sortCalls.Add(1)
		ck := r.Header.Get("Cookie")
		if !strings.Contains(ck, "__puus=FRESH_PUUS_2026") {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"status": 200,
			"code":   0,
			"data": map[string]any{
				"list": []map[string]any{
					{"fid": "f_root_1", "file_name": "hello.txt", "size": 123, "dir": false},
				},
			},
			"metadata": map[string]any{"_total": 1},
		})
	})

	srv, _, tr := newMemTLSServer(mux)
	defer srv.Close()

	var (
		cbMu         sync.Mutex
		cookieEvents []string
	)
	client := quark.NewClient(quark.ClientOptions{
		Kind:           provider.PanQuark,
		Cookie:         "__pus=VALID_PUS; __puus=EXPIRED_PUUS",
		Transport:      tr,
		APIBase:        srv.URL,
		AccountURL:     srv.URL + "/account/info",
		ConfigURL:      srv.URL + "/1/clouddrive/config?pr=ucpro&fr=pc",
		MinInterval:    -1, // 关闭节流以测试纯并发风暴
		AuthRetryDelay: 10 * time.Millisecond,
		OnCookieChanged: func(newCookie string) {
			cbMu.Lock()
			cookieEvents = append(cookieEvents, newCookie)
			cbMu.Unlock()
		},
	})
	defer client.Close()

	// 8 路并发同时触发 401 -> singleflight 仅发 1 次 /config -> 全部无感重试成功
	const workers = 8
	var wg sync.WaitGroup
	errs := make(chan error, workers)
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			items, err := client.ListDir(context.Background(), "0", 1)
			if err != nil {
				errs <- err
				return
			}
			if len(items) != 1 || items[0].FID != "f_root_1" {
				errs <- fmt.Errorf("unexpected items: %+v", items)
			}
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatalf("concurrent ListDir failed: %v", err)
	}

	if got := configCalls.Load(); got != 1 {
		t.Fatalf("/1/clouddrive/config called %d times, want exactly 1 (singleflight)", got)
	}
	if configHadPuus.Load() {
		t.Fatal("RefreshPuus MUST strip __puus before calling /1/clouddrive/config")
	}
	if !configHadPus.Load() {
		t.Fatal("RefreshPuus MUST send __pus to /1/clouddrive/config")
	}
	if !strings.Contains(client.CookieString(), "__puus=FRESH_PUUS_2026") {
		t.Fatalf("session cookie not updated: %q", client.CookieString())
	}
	cbMu.Lock()
	if len(cookieEvents) == 0 || !strings.Contains(cookieEvents[len(cookieEvents)-1], "FRESH_PUUS_2026") {
		t.Fatalf("OnCookieChanged not fired with fresh __puus: %v", cookieEvents)
	}
	cbMu.Unlock()
}

func TestQuarkQuickValidateEmptyAccountData(t *testing.T) {
	// 复现 pan.quark.cn 未登录时返回 HTTP 200 + data:{}，且 file/sort 返回 401
	mux := http.NewServeMux()
	mux.HandleFunc("/account/info", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{"success": true, "data": map[string]any{}, "code": "OK"})
	})
	mux.HandleFunc("/1/clouddrive/file/sort", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusUnauthorized)
	})

	srv, _, tr := newMemTLSServer(mux)
	defer srv.Close()

	client := quark.NewClient(quark.ClientOptions{
		Cookie:      "__puus=DEAD",
		Transport:   tr,
		APIBase:     srv.URL,
		AccountURL:  srv.URL + "/account/info",
		MinInterval: -1,
	})
	defer client.Close()

	if client.QuickValidate(context.Background()) {
		t.Fatal("QuickValidate must return false when account/info data is empty and file/sort returns 401")
	}
}

func TestQuarkProbeShareThreeStatesAndExpandTree(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("/1/clouddrive/share/sharepage/token", func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		switch body["pwd_id"] {
		case "alive123":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"status": 200, "code": 0,
				"data": map[string]any{"stoken": "STOKEN_ALIVE"},
			})
		case "badpass":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"status": 400, "code": 41008, "message": "提取码错误",
			})
		default:
			_ = json.NewEncoder(w).Encode(map[string]any{
				"status": 404, "code": 41004, "message": "分享链接已失效",
			})
		}
	})

	mux.HandleFunc("/1/clouddrive/share/sharepage/detail", func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		pdir := q.Get("pdir_fid")
		page := q.Get("_page")
		switch pdir {
		case "0":
			// 2 页翻页测试：第 1 页 50 条，第 2 页 2 条（_total=52）
			var list []map[string]any
			if page == "1" {
				for i := 0; i < 50; i++ {
					list = append(list, map[string]any{
						"fid":             fmt.Sprintf("f_%02d", i),
						"file_name":       fmt.Sprintf("file_%02d.bin", i),
						"size":            1024,
						"dir":             false,
						"share_fid_token": fmt.Sprintf("tok_%02d", i),
					})
				}
			} else {
				list = append(list,
					map[string]any{"fid": "dir_sub", "file_name": "Season:1", "size": 0, "dir": true, "share_fid_token": "tok_dir"},
					map[string]any{"fid": "f_51", "file_name": "extra.txt", "size": 50, "dir": false, "share_fid_token": "tok_51"},
				)
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"status": 200, "code": 0,
				"data":     map[string]any{"list": list},
				"metadata": map[string]any{"_total": 52},
			})
		case "dir_sub":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"status": 200, "code": 0,
				"data": map[string]any{
					"list": []map[string]any{
						{"fid": "f_in_sub", "file_name": "../bad:ep01.mp4", "size": 9999, "dir": false, "share_fid_token": "tok_ep"},
					},
				},
				"metadata": map[string]any{"_total": 1},
			})
		}
	})

	srv, ln, tr := newMemTLSServer(mux)
	client := quark.NewClient(quark.ClientOptions{
		Cookie:      "__pus=P; __puus=U",
		Transport:   tr,
		APIBase:     srv.URL,
		MinInterval: -1,
	})
	defer client.Close()

	ctx := context.Background()

	// 1) Alive
	if res := client.ProbeShare(ctx, provider.ShareRef{ShareID: "alive123"}); res.Status != provider.ShareProbeAlive {
		t.Fatalf("alive probe = %+v", res)
	}
	// 2) Invalid (提取码错误)
	if res := client.ProbeShare(ctx, provider.ShareRef{ShareID: "badpass", Passcode: "0000"}); res.Status != provider.ShareProbeInvalid || res.Reason != "提取码不对" {
		t.Fatalf("badpass probe = %+v", res)
	}
	// 3) 分页 52 条 + 递归展开目录与路径清洗
	all, err := client.ShareDetail(ctx, "alive123", "STOKEN_ALIVE", "0")
	if err != nil || len(all) != 52 {
		t.Fatalf("ShareDetail paginated = (len=%d, err=%v), want 52", len(all), err)
	}
	expanded, err := client.ExpandShareTree(ctx, "alive123", "STOKEN_ALIVE", all[50:])
	if err != nil || len(expanded) != 2 {
		t.Fatalf("ExpandShareTree = (len=%d, err=%v), want 2", len(expanded), err)
	}
	if expanded[0].Entry.FID != "f_in_sub" || !strings.Contains(expanded[0].RelPath, "/") {
		t.Fatalf("unexpected expanded entry: %+v", expanded[0])
	}
	for _, seg := range strings.Split(expanded[0].RelPath, "/") {
		if seg == "" || seg == "." || seg == ".." {
			t.Fatalf("unsafe path segment %q in RelPath %q", seg, expanded[0].RelPath)
		}
	}
	if _, err := pathutil.SafeJoin(t.TempDir(), expanded[0].RelPath); err != nil {
		t.Fatalf("SafeJoin rejected sanitized RelPath %q: %v", expanded[0].RelPath, err)
	}

	// 4) Unknown（关闭服务端模拟网络中断，绝不能误判为 Invalid）
	tr.CloseIdleConnections()
	srv.CloseClientConnections()
	_ = ln.Close()
	srv.Close()
	clientNoRetry := quark.NewClient(quark.ClientOptions{
		Cookie:      "__pus=P; __puus=U",
		Transport:   tr,
		APIBase:     srv.URL,
		MinInterval: -1,
		MaxAttempts: 1,
	})
	defer clientNoRetry.Close()
	if res := clientNoRetry.ProbeShare(ctx, provider.ShareRef{ShareID: "alive123"}); res.Status != provider.ShareProbeUnknown {
		t.Fatalf("network error probe = %+v, want Unknown", res)
	}
}

func TestQuarkDownloadMultiEntryQualityAndFastPath(t *testing.T) {
	var hitCount atomic.Int32
	var mode atomic.Int32 // 0 = fast path on entry 1; 1 = low score on entry 1, high score on entry 2

	mux := http.NewServeMux()
	mux.HandleFunc("/1/clouddrive/file/download", func(w http.ResponseWriter, r *http.Request) {
		n := hitCount.Add(1)
		q := r.URL.Query()
		dlURL := ""
		if mode.Load() == 0 {
			// 高质量直链 (>= 130) 触发快速路径
			dlURL = "https://dl-cdn.quark.cn/path/movie.mp4?auth_key=1800000000-0-0-abc&Expires=1800000000&Signature=sig"
		} else {
			if q.Get("entry") == "ft" {
				dlURL = "https://dl-cdn.quark.cn/best/movie.mp4?auth_key=1800000000-0-0-best&Expires=1800000000&Signature=best"
			} else if q.Get("fr") == "android" {
				dlURL = "https://dl.example.com/android/movie.mp4?Expires=1800000000&pad=1234567890123456"
			} else {
				dlURL = "http://weak.example.com/jump/123456"
			}
		}
		_ = n
		_ = json.NewEncoder(w).Encode(map[string]any{
			"status": 200,
			"code":   0,
			"data": []map[string]any{
				{"fid": "f1", "file_name": "movie.mp4", "size": 4096, "download_url": dlURL, "md5": "deadbeef"},
			},
		})
	})

	srv, _, tr := newMemTLSServer(mux)
	defer srv.Close()

	client := quark.NewClient(quark.ClientOptions{
		Cookie:      "__pus=P; __puus=U",
		Transport:   tr,
		APIBase:     srv.URL,
		MinInterval: -1,
	})
	defer client.Close()

	// 1) 快速路径：入口 1 达标 (>=130) 仅发 1 次请求
	mode.Store(0)
	hitCount.Store(0)
	links, err := client.GetDownload(context.Background(), []string{"f1"})
	if err != nil || len(links) != 1 {
		t.Fatalf("GetDownload fast path: (%+v, %v)", links, err)
	}
	if hitCount.Load() != 1 {
		t.Fatalf("fast path made %d requests, want 1", hitCount.Load())
	}

	// 2) 多入口择优：入口 1 低分，继续尝试 entry=ft 与 fr=android，选出最高分 entry=ft
	mode.Store(1)
	hitCount.Store(0)
	links, err = client.GetDownload(context.Background(), []string{"f1"})
	if err != nil || len(links) != 1 {
		t.Fatalf("GetDownload multi-entry: (%+v, %v)", links, err)
	}
	if hitCount.Load() != 3 {
		t.Fatalf("multi-entry made %d requests, want 3", hitCount.Load())
	}
	if !strings.Contains(links[0].DownloadURL, "/best/movie.mp4") {
		t.Fatalf("expected best URL from entry=ft, got %q", links[0].DownloadURL)
	}
}

func TestQuarkSaveAndGetLinksCleanupAndCapacity32003FastFail(t *testing.T) {
	var (
		taskPollCount  atomic.Int32
		simulate32003  atomic.Bool
		mkdirCalled    atomic.Bool
		deletedFIDs    []string
		purgedRecs     []string
		mu             sync.Mutex
	)

	mux := http.NewServeMux()
	mux.HandleFunc("/1/clouddrive/share/sharepage/token", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{
			"status": 200, "code": 0,
			"data": map[string]any{"stoken": "ST_SAVE"},
		})
	})
	mux.HandleFunc("/1/clouddrive/file/info/path_list", func(w http.ResponseWriter, r *http.Request) {
		// 模拟 /GeZi 尚不存在，触发 Mkdir
		_ = json.NewEncoder(w).Encode(map[string]any{"status": 200, "code": 0, "data": []any{}})
	})
	mux.HandleFunc("/1/clouddrive/file", func(w http.ResponseWriter, r *http.Request) {
		mkdirCalled.Store(true)
		_ = json.NewEncoder(w).Encode(map[string]any{
			"status": 200, "code": 0,
			"data": map[string]any{"fid": "gezi_dir_fid"},
		})
	})
	mux.HandleFunc("/1/clouddrive/share/sharepage/save", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{
			"status": 200, "code": 0,
			"data": map[string]any{"task_id": "TASK_001"},
		})
	})
	mux.HandleFunc("/1/clouddrive/task", func(w http.ResponseWriter, r *http.Request) {
		n := taskPollCount.Add(1)
		if simulate32003.Load() {
			_ = json.NewEncoder(w).Encode(map[string]any{
				"status": 200, "code": 0,
				"data": map[string]any{"status": 0, "failed_code": quark.CodeCapacityInsufficient, "message": "space limit"},
			})
			return
		}
		if n < 3 {
			_ = json.NewEncoder(w).Encode(map[string]any{
				"status": 200, "code": 0,
				"data": map[string]any{"status": 0},
			})
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"status": 200, "code": 0,
			"data": map[string]any{
				"status":  quark.TaskStatusSuccess,
				"save_as": map[string]any{"save_as_top_fids": []string{"saved_fid_99"}},
			},
		})
	})
	mux.HandleFunc("/1/clouddrive/file/download", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{
			"status": 200, "code": 0,
			"data": []map[string]any{
				{
					"fid":          "saved_fid_99",
					"file_name":    "big.iso",
					"size":         50 * 1024 * 1024,
					"download_url": "https://dl-cdn.quark.cn/big.iso?auth_key=1800000000-0-0-abc&Expires=1800000000&Signature=sig",
				},
			},
		})
	})
	mux.HandleFunc("/1/clouddrive/file/delete", func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			FileList []string `json:"filelist"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		mu.Lock()
		deletedFIDs = append(deletedFIDs, body.FileList...)
		mu.Unlock()
		_ = json.NewEncoder(w).Encode(map[string]any{"status": 200, "code": 0})
	})
	mux.HandleFunc("/1/clouddrive/file/recycle/list", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{
			"status": 200, "code": 0,
			"data": map[string]any{
				"list": []map[string]any{
					{"fid": "saved_fid_99", "record_id": "rec_99"},
				},
			},
		})
	})
	mux.HandleFunc("/1/clouddrive/file/recycle/remove", func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			RecordList []string `json:"record_list"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		mu.Lock()
		purgedRecs = append(purgedRecs, body.RecordList...)
		mu.Unlock()
		_ = json.NewEncoder(w).Encode(map[string]any{"status": 200, "code": 0})
	})
	mux.HandleFunc("/1/clouddrive/member", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{
			"status": 200, "code": 0,
			"data": map[string]any{"total_capacity": 1000000, "use_capacity": 250000},
		})
	})

	srv, _, tr := newMemTLSServer(mux)
	defer srv.Close()

	// 通过 Registry + ProviderAdapter 端到端构造
	reg := provider.NewRegistry()
	quark.RegisterInto(reg, quark.ClientOptions{
		Transport:       tr,
		APIBase:         srv.URL,
		AccountURL:      srv.URL + "/account/info",
		MinInterval:     -1,
		TaskPollBackoff: []time.Duration{0, 5 * time.Millisecond, 5 * time.Millisecond},
	})
	if !reg.Has(provider.PanQuark) || reg.Has(provider.PanUC) {
		t.Fatalf("unexpected registered kinds: %v", reg.RegisteredKinds())
	}

	p, err := reg.Create(provider.PanQuark, provider.Credential{QuarkCookie: "__pus=P; __puus=U"})
	if err != nil {
		t.Fatalf("Registry.Create: %v", err)
	}
	defer p.Close()

	adapter, ok := p.(*quark.ProviderAdapter)
	if !ok {
		t.Fatalf("expected *quark.ProviderAdapter, got %T", p)
	}

	ctx := context.Background()

	// 验证 Space + Capabilities + Hint
	sp, err := p.GetSpace(ctx)
	if err != nil || sp.Total != 1000000 || sp.Used != 250000 {
		t.Fatalf("GetSpace = (%+v, %v)", sp, err)
	}
	if !p.Capabilities().TransferFree || provider.CredentialHint(provider.PanQuark) == "" {
		t.Fatal("unexpected Quark capabilities or hint")
	}

	// 验证免转存取链（GetShareDownloadLinks）
	freeLinks, err := p.GetShareDownloadLinks(ctx, provider.ShareRef{Kind: provider.PanQuark, ShareID: "sh123"}, []provider.FileEntry{
		{FID: "small_1", Name: "small.txt", Size: 1024, Token: "tok_small"},
	})
	if err != nil || len(freeLinks) != 1 || freeLinks[0].StoredID != "" {
		t.Fatalf("GetShareDownloadLinks = (%+v, %v), want 1 link with empty StoredID", freeLinks, err)
	}

	// 1) 正常转存后取链 -> 记录 StoredID -> 终态 CleanupStored（删除 + 清回收站）
	ref := provider.ShareRef{Kind: provider.PanQuark, ShareID: "sh123"}
	entries := []provider.FileEntry{{FID: "orig_fid_1", Name: "big.iso", Size: 50 * 1024 * 1024, Token: "tok_1"}}
	saved, err := adapter.Inner().SaveAndGetLinks(ctx, ref, entries)
	if err != nil {
		t.Fatalf("SaveAndGetLinks: %v", err)
	}
	if !mkdirCalled.Load() {
		t.Fatal("expected EnsureDir to call Mkdir for /GeZi")
	}
	if len(saved.Links) != 1 || saved.Links[0].StoredID != "saved_fid_99" || len(saved.TopStoredFIDs) != 1 {
		t.Fatalf("unexpected saved result: %+v", saved)
	}
	if taskPollCount.Load() != 3 {
		t.Fatalf("taskPollCount = %d, want 3", taskPollCount.Load())
	}

	if err := p.CleanupStored(ctx, saved.TopStoredFIDs); err != nil {
		t.Fatalf("CleanupStored: %v", err)
	}
	mu.Lock()
	if len(deletedFIDs) != 1 || deletedFIDs[0] != "saved_fid_99" {
		t.Fatalf("deletedFIDs = %v, want [saved_fid_99]", deletedFIDs)
	}
	if len(purgedRecs) != 1 || purgedRecs[0] != "rec_99" {
		t.Fatalf("purgedRecs = %v, want [rec_99]", purgedRecs)
	}
	mu.Unlock()

	// 2) failed_code == 32003 容量不足立即快速失败（只轮询 1 次，绝不傻等超时）
	simulate32003.Store(true)
	taskPollCount.Store(0)
	_, err = adapter.Inner().SaveAndGetLinks(ctx, ref, entries)
	if err == nil {
		t.Fatal("expected 32003 capacity error")
	}
	var apiErr *quark.APIError
	if !errors.As(err, &apiErr) || !apiErr.IsCapacity || apiErr.Code != quark.CodeCapacityInsufficient {
		t.Fatalf("expected APIError{IsCapacity:true, Code:32003}, got %#v", err)
	}
	if taskPollCount.Load() != 1 {
		t.Fatalf("32003 should fail immediately on poll #1, got %d polls", taskPollCount.Load())
	}
}

func TestQuarkKeepAliveNotifiesLoginExpired(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("/1/clouddrive/file/sort", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusUnauthorized)
	})
	mux.HandleFunc("/account/info", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{"success": true, "data": map[string]any{}})
	})

	srv, _, tr := newMemTLSServer(mux)
	defer srv.Close()

	expiredCh := make(chan struct{}, 1)
	client := quark.NewClient(quark.ClientOptions{
		Cookie:         "__puus=DEAD_NO_PUS",
		Transport:      tr,
		APIBase:        srv.URL,
		AccountURL:     srv.URL + "/account/info",
		MinInterval:    -1,
		AuthRetryDelay: 5 * time.Millisecond,
		OnLoginExpired: func() {
			select {
			case expiredCh <- struct{}{}:
			default:
			}
		},
	})
	defer client.Close()

	client.StartKeepAlive(15 * time.Millisecond)

	select {
	case <-expiredCh:
		// success: 连续失败 2 次后触发 OnLoginExpired
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for OnLoginExpired callback")
	}
}
