package gezi_tests

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"gezi/core/pathutil"
	"gezi/provider"
	"gezi/provider/uc"
)

func TestUCValidateCompletenessAndWebUAFallback(t *testing.T) {
	// 1) 本地完整性判据：必须同时包含非空的 __pus 与 __puus，挡掉中间态空值
	for _, bad := range []string{
		"",
		"__pus=ONLY_PUS",
		"__puus=ONLY_PUUS",
		"__pus=OK_PUS; __puus=",
		"__pus=; __puus=OK_PUUS",
	} {
		if uc.LooksLikeCompleteCookie(bad) {
			t.Fatalf("LooksLikeCompleteCookie(%q) = true, want false", bad)
		}
		c := uc.NewClient(uc.ClientOptions{Cookie: bad, MinInterval: -1})
		ok, _, err := c.Validate(context.Background())
		if ok || err == nil {
			t.Fatalf("Validate(%q) = (%v, %v), want failure", bad, ok, err)
		}
		_ = c.Close()
	}

	// 2) account/info 必须使用 Chrome WebUA，不得携带 UC 客户端 UA / Sec-Ch-Ua / x-csrf-token
	var (
		gotUA       atomic.Value
		gotSecCh    atomic.Value
		gotCsrf     atomic.Value
		accountMode atomic.Int32 // 0=正常返回昵称头像, 1=空 data:{}, 2=HTML 首页, 3=HTTP 500
	)
	mux := http.NewServeMux()
	mux.HandleFunc("/account/info", func(w http.ResponseWriter, r *http.Request) {
		gotUA.Store(r.Header.Get("User-Agent"))
		gotSecCh.Store(r.Header.Get("Sec-Ch-Ua"))
		gotCsrf.Store(r.Header.Get("x-csrf-token"))

		// 模拟真实 UC 后端：用客户端 UA 请求 account/info 稳定返回 AUTH_ERROR
		if strings.Contains(r.Header.Get("User-Agent"), "uc-cloud-drive") {
			_ = json.NewEncoder(w).Encode(map[string]any{"success": false, "code": "AUTH_ERROR"})
			return
		}
		switch accountMode.Load() {
		case 0:
			_ = json.NewEncoder(w).Encode(map[string]any{
				"success": true,
				"data": map[string]any{
					"nickname":  "UC测试用户",
					"avatarUri": "https://img.uc.cn/u.png",
					"id":        "uc_uid_9527",
				},
			})
		case 1:
			_ = json.NewEncoder(w).Encode(map[string]any{"success": true, "data": map[string]any{}})
		case 2:
			w.Header().Set("Content-Type", "text/html")
			_, _ = w.Write([]byte("<!DOCTYPE html><html><body>UC Drive</body></html>"))
		default:
			w.WriteHeader(http.StatusInternalServerError)
		}
	})

	srv, _, tr := newMemTLSServer(mux)
	defer func() {
		tr.CloseIdleConnections()
		srv.CloseClientConnections()
		srv.Close()
	}()

	validCookie := "__pus=UC_PUS_OK; __puus=UC_PUUS_OK; ctoken=CSRF_XYZ_99"
	client := uc.NewClient(uc.ClientOptions{
		Cookie:      validCookie,
		Transport:   tr,
		APIBase:     srv.URL,
		AccountURL:  srv.URL + "/account/info",
		ConfigURL:   srv.URL + "/1/clouddrive/config?pr=UCBrowser&fr=pc",
		MinInterval: -1,
	})
	defer client.Close()

	// 场景 A：正常拿到昵称与头像
	ok, nick, err := client.Validate(context.Background())
	if err != nil || !ok || nick != "UC测试用户" || client.AvatarURL() != "https://img.uc.cn/u.png" || client.AccountSig() != "uc_uid_9527" {
		t.Fatalf("Validate mode=0 failed: ok=%v nick=%q avatar=%q sig=%q err=%v", ok, nick, client.AvatarURL(), client.AccountSig(), err)
	}
	if ua, _ := gotUA.Load().(string); ua != uc.WebUA {
		t.Fatalf("account/info User-Agent = %q, want Chrome WebUA %q", ua, uc.WebUA)
	}
	if sec, _ := gotSecCh.Load().(string); sec != "" {
		t.Fatalf("account/info must NOT send Sec-Ch-Ua, got %q", sec)
	}
	if csrf, _ := gotCsrf.Load().(string); csrf != "" {
		t.Fatalf("account/info must NOT send x-csrf-token, got %q", csrf)
	}

	// 场景 B/C/D：data:{} 空对象、HTML 响应、500 错误均不得误杀有效 Cookie，一律回退 "UC网盘用户"
	for _, mode := range []int32{1, 2, 3} {
		accountMode.Store(mode)
		ok, nick, err := client.Validate(context.Background())
		if err != nil || !ok || nick != uc.DefaultNick {
			t.Fatalf("Validate mode=%d should fallback gracefully: ok=%v nick=%q err=%v", mode, ok, nick, err)
		}
	}
}

func TestUCCSRFInjectionAndSingleflightRefreshPuus(t *testing.T) {
	var (
		configCalls   atomic.Int32
		configHadPuus atomic.Bool
		configHadPus  atomic.Bool
		configPr      atomic.Value
		sortHadCsrf   atomic.Bool
		sortHadSecCh  atomic.Bool
		sortHadUA     atomic.Bool
	)

	mux := http.NewServeMux()
	mux.HandleFunc("/1/clouddrive/config", func(w http.ResponseWriter, r *http.Request) {
		configCalls.Add(1)
		configPr.Store(r.URL.Query().Get("pr"))
		ck := r.Header.Get("Cookie")
		if strings.Contains(ck, "__puus=") {
			configHadPuus.Store(true)
		}
		if strings.Contains(ck, "__pus=UC_VALID_PUS") {
			configHadPus.Store(true)
		}
		time.Sleep(25 * time.Millisecond)
		http.SetCookie(w, &http.Cookie{Name: "__puus", Value: "UC_FRESH_PUUS_2026", Path: "/"})
		_ = json.NewEncoder(w).Encode(map[string]any{"code": 0, "data": map[string]any{}})
	})

	mux.HandleFunc("/1/clouddrive/file/sort", func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("x-csrf-token") == "UC_CTOKEN_777" {
			sortHadCsrf.Store(true)
		}
		if strings.Contains(r.Header.Get("Sec-Ch-Ua"), `Chromium";v="100"`) {
			sortHadSecCh.Store(true)
		}
		if strings.Contains(r.Header.Get("User-Agent"), "uc-cloud-drive/2.5.20") &&
			strings.Contains(r.Header.Get("User-Agent"), "Channel/ucpan_other_ch") {
			sortHadUA.Store(true)
		}
		if !strings.Contains(r.Header.Get("Cookie"), "__puus=UC_FRESH_PUUS_2026") {
			// 同时验证 UC 鉴权失败下发空值 Set-Cookie 时不会被错误吞入
			http.SetCookie(w, &http.Cookie{Name: "__pus", Value: "", Path: "/"})
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"code": 0,
			"data": map[string]any{
				"list": []map[string]any{
					{"fid": "uc_f1", "file_name": "movie.mkv", "size": 4294967296, "dir": false},
				},
			},
			"metadata": map[string]any{"_total": 1},
		})
	})

	srv, _, tr := newMemTLSServer(mux)
	defer func() {
		tr.CloseIdleConnections()
		srv.CloseClientConnections()
		srv.Close()
	}()

	var (
		cbMu         sync.Mutex
		cookieEvents []string
	)
	client := uc.NewClient(uc.ClientOptions{
		Cookie:         "__pus=UC_VALID_PUS; __puus=UC_OLD_PUUS; ctoken=UC_CTOKEN_777",
		Transport:      tr,
		APIBase:        srv.URL,
		AccountURL:     srv.URL + "/account/info",
		ConfigURL:      srv.URL + "/1/clouddrive/config?pr=UCBrowser&fr=pc",
		MinInterval:    -1,
		AuthRetryDelay: 10 * time.Millisecond,
		OnCookieChanged: func(newCookie string) {
			cbMu.Lock()
			cookieEvents = append(cookieEvents, newCookie)
			cbMu.Unlock()
		},
	})
	defer client.Close()

	// 8 路并发同时遇 401 -> 单飞仅发 1 次 UC /config -> 全员重试成功
	const workers = 8
	var wg sync.WaitGroup
	errs := make(chan error, workers)
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			items, err := client.ListOwnDir(context.Background(), "0")
			if err != nil {
				errs <- err
				return
			}
			if len(items) != 1 || items[0].FID != "uc_f1" {
				errs <- fmt.Errorf("unexpected UC own items: %+v", items)
			}
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatalf("concurrent UC ListOwnDir failed: %v", err)
	}

	if got := configCalls.Load(); got != 1 {
		t.Fatalf("UC /config called %d times, want exactly 1", got)
	}
	if configHadPuus.Load() || !configHadPus.Load() {
		t.Fatalf("RefreshPuus cookie flags: hadPuus=%v hadPus=%v", configHadPuus.Load(), configHadPus.Load())
	}
	if pr, _ := configPr.Load().(string); pr != "UCBrowser" {
		t.Fatalf("UC /config pr=%q, want UCBrowser", pr)
	}
	if !sortHadCsrf.Load() || !sortHadSecCh.Load() || !sortHadUA.Load() {
		t.Fatalf("UC headers missing: csrf=%v secCh=%v ua=%v", sortHadCsrf.Load(), sortHadSecCh.Load(), sortHadUA.Load())
	}
	if !strings.Contains(client.CookieString(), "__puus=UC_FRESH_PUUS_2026") ||
		!strings.Contains(client.CookieString(), "__pus=UC_VALID_PUS") {
		t.Fatalf("unexpected updated UC cookie: %q", client.CookieString())
	}
	cbMu.Lock()
	if len(cookieEvents) == 0 || !strings.Contains(cookieEvents[len(cookieEvents)-1], "UC_FRESH_PUUS_2026") {
		t.Fatalf("OnCookieChanged not fired: %v", cookieEvents)
	}
	cbMu.Unlock()
}

func TestUCShareV2PostPaginationTreeProbeAndTransferFreeThreeEntries(t *testing.T) {
	var (
		dlAttempts atomic.Int32
		detailPost atomic.Int32
		deletedMu  sync.Mutex
		deletedIDs []string
	)

	mux := http.NewServeMux()
	mux.HandleFunc("/1/clouddrive/share/sharepage/token", func(w http.ResponseWriter, r *http.Request) {
		var body map[string]string
		_ = json.NewDecoder(r.Body).Decode(&body)
		switch body["pwd_id"] {
		case "uc_alive":
			_ = json.NewEncoder(w).Encode(map[string]any{"code": 0, "data": map[string]any{"stoken": "UC_STOKEN_OK"}})
		case "uc_bad_pwd":
			_ = json.NewEncoder(w).Encode(map[string]any{"code": 41008, "message": "提取码错误"})
		default:
			_ = json.NewEncoder(w).Encode(map[string]any{"code": 41006, "message": "分享不存在"})
		}
	})

	// 严苛验证：UC 分享目录必须走 POST /1/clouddrive/share/sharepage/v2/detail（GET 必须返回 405）
	mux.HandleFunc("/1/clouddrive/share/sharepage/v2/detail", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		detailPost.Add(1)
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		pdir := r.URL.Query().Get("pdir_fid")
		page := r.URL.Query().Get("_page")
		if body["pwd_id"] != "uc_alive" || r.URL.Query().Get("pr") != "UCBrowser" {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		if pdir == "0" && page == "1" {
			list := make([]map[string]any, 0, 50)
			list = append(list, map[string]any{
				"fid": "uc_sub_dir", "file_name": "../4K电影", "size": 0, "file_type": 0, "share_fid_token": "tok_dir",
			})
			for i := 1; i < 50; i++ {
				list = append(list, map[string]any{
					"fid": fmt.Sprintf("uc_p1_%d", i), "file_name": fmt.Sprintf("f_%02d.txt", i),
					"size": 100, "dir": false, "share_fid_token": fmt.Sprintf("tok_%d", i),
				})
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"code":     0,
				"data":     map[string]any{"list": list},
				"metadata": map[string]any{"_total": 51},
			})
			return
		}
		if pdir == "0" && page == "2" {
			_ = json.NewEncoder(w).Encode(map[string]any{
				"code": 0,
				"data": map[string]any{
					"list": []map[string]any{
						{"fid": "uc_big_4gb", "file_name": "big_movie.mkv", "size": 4294967296, "dir": false, "share_fid_token": "tok_big"},
					},
				},
				"metadata": map[string]any{"_total": 51},
			})
			return
		}
		if pdir == "uc_sub_dir" {
			_ = json.NewEncoder(w).Encode(map[string]any{
				"code": 0,
				"data": map[string]any{
					"list": []map[string]any{
						{"fid": "uc_leaf_1", "file_name": "ep01.mp4", "size": 2147483648, "dir": false, "share_fid_token": "tok_leaf"},
					},
				},
				"metadata": map[string]any{"_total": 1},
			})
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"code": 0, "data": map[string]any{"list": []any{}}, "metadata": map[string]any{"_total": 0}})
	})

	// 免转存三入口择优（入口 1 返回低分链接，入口 2 返回高分 OSS 直链，验证择优机制 + 大文件直下）
	mux.HandleFunc("/1/clouddrive/file/download", func(w http.ResponseWriter, r *http.Request) {
		n := dlAttempts.Add(1)
		q := r.URL.Query()
		if q.Get("pr") != "UCBrowser" || q.Get("sys") != "win32" || q.Get("ve") != "1.8.8" {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		urlStr := "https://cdn-slow.uc.cn/low?dl=1"
		if q.Get("entry") == "" && q.Get("fr") == "pc" {
			// 第二入口返回高分高速直链（带 Signature + Expires + fast 节点）
			urlStr = "https://dl-pc.uc.cn/file/big_movie.mkv?Expires=1999999999&Signature=highscore12345&uc_cdn=fast"
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"code": 0,
			"data": []map[string]any{
				{
					"fid":          "uc_big_4gb",
					"file_name":    "big_movie.mkv",
					"size":         4294967296,
					"download_url": urlStr,
					"md5":          "d41d8cd98f00b204e9800998ecf8427e",
					"_attempt":     n,
				},
			},
		})
	})

	mux.HandleFunc("/1/clouddrive/member", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{
			"code": 0,
			"data": map[string]any{"total_capacity": 1000000000000, "use_capacity": 250000000000},
		})
	})

	mux.HandleFunc("/1/clouddrive/file/delete", func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			FileList []string `json:"filelist"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		deletedMu.Lock()
		deletedIDs = append(deletedIDs, body.FileList...)
		deletedMu.Unlock()
		_ = json.NewEncoder(w).Encode(map[string]any{"code": 0, "data": map[string]any{}})
	})
	mux.HandleFunc("/1/clouddrive/file/recycle/list", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{"code": 0, "data": map[string]any{"list": []any{}}})
	})

	srv, _, tr := newMemTLSServer(mux)
	defer func() {
		tr.CloseIdleConnections()
		srv.CloseClientConnections()
		srv.Close()
	}()

	// 通过 Registry 注册与实例化 UC Provider
	reg := provider.NewRegistry()
	uc.RegisterInto(reg, uc.ClientOptions{
		Transport:   tr,
		APIBase:     srv.URL,
		AccountURL:  srv.URL + "/account/info",
		ConfigURL:   srv.URL + "/1/clouddrive/config?pr=UCBrowser&fr=pc",
		MinInterval: -1,
		MaxAttempts: 1,
		BackoffBase: time.Millisecond,
	})
	if !reg.Has(provider.PanUC) {
		t.Fatal("PanUC should be registered in Registry")
	}
	prov, err := reg.Create(provider.PanUC, provider.Credential{
		UCCookie: "__pus=P1; __puus=PU1; ctoken=CT1",
	})
	if err != nil {
		t.Fatalf("reg.Create(PanUC): %v", err)
	}
	defer prov.Close()

	ucClient, ok := prov.(*uc.Client)
	if !ok {
		t.Fatalf("expected *uc.Client, got %T", prov)
	}

	// 1) 三态 ProbeShare
	alive, _ := prov.ProbeShare(context.Background(), provider.ShareRef{Kind: provider.PanUC, ShareID: "uc_alive"})
	if alive.Status != provider.ShareProbeAlive {
		t.Fatalf("alive probe = %+v", alive)
	}
	badPwd, _ := prov.ProbeShare(context.Background(), provider.ShareRef{Kind: provider.PanUC, ShareID: "uc_bad_pwd"})
	if badPwd.Status != provider.ShareProbeInvalid || !strings.Contains(badPwd.Reason, "提取码") {
		t.Fatalf("badPwd probe = %+v", badPwd)
	}

	// 2) POST v2/detail 自动翻页（2 页合计 51 项）+ 递归展开防路径穿越
	ref := provider.ShareRef{Kind: provider.PanUC, ShareID: "uc_alive"}
	items, err := prov.ListShare(context.Background(), ref, "0")
	if err != nil {
		t.Fatalf("ListShare: %v", err)
	}
	if len(items) != 51 || detailPost.Load() < 2 {
		t.Fatalf("expected 51 items across 2 POST pages, got len=%d posts=%d", len(items), detailPost.Load())
	}
	if !items[0].IsDir {
		t.Fatalf("items[0] with file_type=0 should be directory: %+v", items[0])
	}

	stoken, _ := ucClient.GetStoken(context.Background(), "uc_alive", "")
	expanded, err := ucClient.ExpandShareTree(context.Background(), "uc_alive", stoken, []provider.FileEntry{items[0]})
	if err != nil || len(expanded) != 1 || expanded[0].Entry.FID != "uc_leaf_1" {
		t.Fatalf("ExpandShareTree = (%+v, %v)", expanded, err)
	}
	for _, seg := range strings.Split(expanded[0].RelPath, "/") {
		if seg == ".." || seg == "." {
			t.Fatalf("unsafe path segment %q in relPath: %q", seg, expanded[0].RelPath)
		}
	}
	if _, err := pathutil.SafeJoin(t.TempDir(), expanded[0].RelPath); err != nil {
		t.Fatalf("SafeJoin rejected %q: %v", expanded[0].RelPath, err)
	}

	// 3) 4GB 大文件免转存三入口择优
	bigFile := items[50]
	links, err := prov.GetShareDownloadLinks(context.Background(), ref, []provider.FileEntry{bigFile})
	if err != nil || len(links) != 1 {
		t.Fatalf("GetShareDownloadLinks = (%+v, %v)", links, err)
	}
	if !strings.Contains(links[0].DownloadURL, "dl-pc.uc.cn") || !strings.Contains(links[0].DownloadURL, "Signature=") {
		t.Fatalf("expected highest-scored link from entry 2, got %q", links[0].DownloadURL)
	}
	if dlAttempts.Load() < 2 {
		t.Fatalf("expected multi-entry scoring attempts, got %d", dlAttempts.Load())
	}

	// 4) 容量与清理
	space, err := prov.GetSpace(context.Background())
	if err != nil || space.Total != 1000000000000 || space.Used != 250000000000 {
		t.Fatalf("GetSpace = (%+v, %v)", space, err)
	}
	if err := prov.CleanupStored(context.Background(), []string{"tmp_uc_1"}); err != nil {
		t.Fatalf("CleanupStored: %v", err)
	}
	deletedMu.Lock()
	if len(deletedIDs) != 1 || deletedIDs[0] != "tmp_uc_1" {
		t.Fatalf("expected tmp_uc_1 deleted, got %v", deletedIDs)
	}
	deletedMu.Unlock()

	// 5) 断网场景 ProbeShare 必须返回 Unknown 而非 Invalid
	tr.CloseIdleConnections()
	srv.CloseClientConnections()
	srv.Close()
	netDown, _ := prov.ProbeShare(context.Background(), provider.ShareRef{Kind: provider.PanUC, ShareID: "uc_alive"})
	if netDown.Status != provider.ShareProbeUnknown {
		t.Fatalf("network error probe should be Unknown, got %+v", netDown)
	}
}
