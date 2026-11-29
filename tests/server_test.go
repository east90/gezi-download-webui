package gezi_tests

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"gezi/core/appstore"
	"gezi/core/tlstransport"
	"gezi/engine"
	"gezi/provider"
	"gezi/provider/qr"
	"gezi/provider/quark"
	"gezi/server"
)

func doAPIReq(t *testing.T, h http.Handler, method, target string, body any, withCSRF bool) *httptest.ResponseRecorder {
	t.Helper()
	var buf bytes.Buffer
	if body != nil {
		if err := json.NewEncoder(&buf).Encode(body); err != nil {
			t.Fatalf("encode req: %v", err)
		}
	}
	req := httptest.NewRequest(method, "http://127.0.0.1:8976"+target, &buf)
	req.Host = "127.0.0.1:8976"
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if withCSRF {
		req.Header.Set("X-GeZi-Client", "webui")
		req.Header.Set("Origin", "http://127.0.0.1:8976")
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

func TestServerStaticWebUICSRFAndSettings(t *testing.T) {
	dataDir := t.TempDir()
	app, err := server.NewAppService(server.AppConfig{
		Version:           "1.0.0-test",
		DataDir:           dataDir,
		DisableSleepGuard: true,
		DisableKeepAlive:  true,
		DisableMoov:       true,
	})
	if err != nil {
		t.Fatalf("NewAppService: %v", err)
	}
	defer app.Shutdown(context.Background())

	srv := server.NewHTTPServer(app)
	h := srv.Handler()

	// 1) 内嵌静态 WebUI 校验（离线零外部 CDN）
	rec := doAPIReq(t, h, http.MethodGet, "/", nil, false)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "鸽子下载") {
		t.Fatalf("GET / unexpected: code=%d len=%d", rec.Code, rec.Body.Len())
	}
	for _, banned := range []string{"unpkg.com", "jsdelivr.net", "fonts.googleapis.com", "cdnjs.cloudflare.com"} {
		if strings.Contains(rec.Body.String(), banned) {
			t.Fatalf("index.html must not reference external CDN %q", banned)
		}
	}

	logoRec := doAPIReq(t, h, http.MethodGet, "/assets/logo.png", nil, false)
	if logoRec.Code != http.StatusOK || !bytes.HasPrefix(logoRec.Body.Bytes(), []byte{0x89, 'P', 'N', 'G'}) {
		t.Fatalf("GET /assets/logo.png invalid: code=%d len=%d", logoRec.Code, logoRec.Body.Len())
	}
	cssRec := doAPIReq(t, h, http.MethodGet, "/assets/style.css", nil, false)
	if cssRec.Code != http.StatusOK || !strings.Contains(cssRec.Body.String(), ".lane-strip") {
		t.Fatalf("GET /assets/style.css invalid: code=%d", cssRec.Code)
	}
	jsRec := doAPIReq(t, h, http.MethodGet, "/assets/app.js", nil, false)
	if jsRec.Code != http.StatusOK || !strings.Contains(jsRec.Body.String(), "X-GeZi-Client") {
		t.Fatalf("GET /assets/app.js invalid: code=%d", jsRec.Code)
	}

	// 2) CSRF 跨站防护校验
	noHeader := doAPIReq(t, h, http.MethodPost, "/api/v1/tasks/pause-all", nil, false)
	if noHeader.Code != http.StatusForbidden {
		t.Fatalf("POST without CSRF header got %d, want 403", noHeader.Code)
	}
	evilReq := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:8976/api/v1/tasks/pause-all", nil)
	evilReq.Host = "127.0.0.1:8976"
	evilReq.Header.Set("Origin", "https://evil.example.com")
	evilReq.Header.Set("X-GeZi-Client", "webui")
	evilRec := httptest.NewRecorder()
	h.ServeHTTP(evilRec, evilReq)
	if evilRec.Code != http.StatusForbidden {
		t.Fatalf("cross-origin POST got %d, want 403", evilRec.Code)
	}
	okPost := doAPIReq(t, h, http.MethodPost, "/api/v1/tasks/pause-all", nil, true)
	if okPost.Code != http.StatusOK {
		t.Fatalf("valid same-origin POST got %d, want 200", okPost.Code)
	}

	// 3) Bootstrap 与设置接口（含不可写目录拦截）
	bootRec := doAPIReq(t, h, http.MethodGet, "/api/v1/bootstrap", nil, false)
	if bootRec.Code != http.StatusOK {
		t.Fatalf("bootstrap got %d: %s", bootRec.Code, bootRec.Body.String())
	}
	var boot map[string]any
	if err := json.Unmarshal(bootRec.Body.Bytes(), &boot); err != nil {
		t.Fatalf("decode bootstrap: %v", err)
	}
	if boot["version"] != "1.0.0-test" {
		t.Fatalf("bootstrap version = %v", boot["version"])
	}

	// 把一个普通文件路径当 OutDir 传入 -> PreflightWritable 必须拦截返回 400
	fileAsDir := filepath.Join(dataDir, "not-a-dir")
	_ = os.WriteFile(fileAsDir, []byte("x"), 0o600)
	badSet := appstore.DefaultSettings(dataDir)
	badSet.OutDir = fileAsDir
	badRec := doAPIReq(t, h, http.MethodPut, "/api/v1/settings", badSet, true)
	if badRec.Code != http.StatusBadRequest {
		t.Fatalf("unwritable OutDir should return 400, got %d: %s", badRec.Code, badRec.Body.String())
	}

	goodOut := filepath.Join(dataDir, "custom-dl")
	goodSet := appstore.DefaultSettings(dataDir)
	goodSet.OutDir = goodOut
	goodSet.SpeedTier = 1
	goodSet.ThreadsQuark = 768
	goodSet.ConcurrentTasks = 4
	goodRec := doAPIReq(t, h, http.MethodPut, "/api/v1/settings", goodSet, true)
	if goodRec.Code != http.StatusOK {
		t.Fatalf("valid settings PUT got %d: %s", goodRec.Code, goodRec.Body.String())
	}
	if got := app.Settings().Get(); got.OutDir != goodOut || got.SpeedTier != 1 || got.ThreadsQuark != 768 {
		t.Fatalf("settings not persisted: %+v", got)
	}
}

func TestServerEndToEndQRShareDownloadSSEExportAndCleanup(t *testing.T) {
	smallData, smallHash := makeDeterministicData(512 * 1024)       // 512 KB -> auto 免转存
	bigData, bigHash := makeDeterministicData(1536 * 1024)          // 1.5 MB（模拟 >10MB 在 share 里报错或走 save）
	var (
		qrStep        atomic.Int32
		deletedFIDs   []string
		purgedRecords []string
		mu            sync.Mutex
	)

	// 构造一体化的 Mock 夸克 + CDN 内存 HTTPS 服务器
	mockMux := http.NewServeMux()
	// QR 取码与轮询
	mockMux.HandleFunc("/cas/ajax/getTokenForQrcodeLogin", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{
			"status": qr.StatusOK,
			"data":   map[string]any{"members": map[string]any{"token": "QR_TOK_E2E"}},
		})
	})
	mockMux.HandleFunc("/cas/ajax/getServiceTicketByQrcodeToken", func(w http.ResponseWriter, r *http.Request) {
		switch qrStep.Add(1) {
		case 1:
			_ = json.NewEncoder(w).Encode(map[string]any{"status": qr.StatusWaitingScan, "message": "waiting"})
		case 2:
			_ = json.NewEncoder(w).Encode(map[string]any{"status": 50004008, "message": "scanned"})
		default:
			_ = json.NewEncoder(w).Encode(map[string]any{
				"status": qr.StatusOK,
				"data":   map[string]any{"members": map[string]any{"service_ticket": "ST_E2E_OK"}},
			})
		}
	})
	// AccountBridge + Validate
	mockMux.HandleFunc("/account/info", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("st") == "ST_E2E_OK" {
			http.SetCookie(w, &http.Cookie{Name: "__pus", Value: "E2E_PUS_MAIN", Path: "/"})
			http.Redirect(w, r, "/account/info-ok", http.StatusFound)
			return
		}
		ck := r.Header.Get("Cookie")
		if strings.Contains(ck, "E2E_PUS_SECOND") {
			_ = json.NewEncoder(w).Encode(map[string]any{
				"success": true,
				"data":    map[string]any{"nickname": "副号Beta", "id": "uid_beta"},
			})
			return
		}
		if strings.Contains(ck, "E2E_PUS_MAIN") {
			_ = json.NewEncoder(w).Encode(map[string]any{
				"success": true,
				"data":    map[string]any{"nickname": "主号Alpha", "id": "uid_alpha", "avatarUri": "https://img.quark.cn/a.png"},
			})
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"success": true, "data": map[string]any{}})
	})
	mockMux.HandleFunc("/account/info-ok", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{
			"success": true,
			"data":    map[string]any{"nickname": "主号Alpha", "id": "uid_alpha", "avatarUri": "https://img.quark.cn/a.png"},
		})
	})
	mockMux.HandleFunc("/enrich", func(w http.ResponseWriter, r *http.Request) {
		http.SetCookie(w, &http.Cookie{Name: "__puus", Value: "E2E_PUUS_SECRET_9999", Path: "/"})
		w.WriteHeader(http.StatusOK)
	})
	mockMux.HandleFunc("/1/clouddrive/member", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{
			"status": 200, "code": 0,
			"data": map[string]any{"total_capacity": 6_000_000_000_000, "use_capacity": 1_200_000_000_000},
		})
	})
	// 分享解析、目录展开
	mockMux.HandleFunc("/1/clouddrive/share/sharepage/token", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{
			"status": 200, "code": 0,
			"data": map[string]any{"stoken": "STOKEN_E2E"},
		})
	})
	mockMux.HandleFunc("/1/clouddrive/share/sharepage/detail", func(w http.ResponseWriter, r *http.Request) {
		pdir := r.URL.Query().Get("pdir_fid")
		if pdir == "dir_movies" {
			_ = json.NewEncoder(w).Encode(map[string]any{
				"status": 200, "code": 0,
				"data": map[string]any{
					"list": []map[string]any{
						{"fid": "fid_big", "file_name": "episode01.bin", "size": int64(len(bigData)), "dir": false, "share_fid_token": "tok_big"},
					},
				},
				"metadata": map[string]any{"_total": 1},
			})
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"status": 200, "code": 0,
			"data": map[string]any{
				"list": []map[string]any{
					{"fid": "dir_movies", "file_name": "Season1", "size": 0, "dir": true, "share_fid_token": "tok_dir"},
					{"fid": "fid_small", "file_name": "note.bin", "size": int64(len(smallData)), "dir": false, "share_fid_token": "tok_small"},
				},
			},
			"metadata": map[string]any{"_total": 2},
		})
	})
	mockMux.HandleFunc("/1/clouddrive/file/sort", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{
			"status": 200, "code": 0,
			"data": map[string]any{
				"list": []map[string]any{
					{"fid": "own_fid_1", "file_name": "my_doc.bin", "size": int64(len(smallData)), "dir": false},
				},
			},
			"metadata": map[string]any{"_total": 1},
		})
	})
	// 转存 + 异步任务轮询 + 取链 + 删除/清回收站
	mockMux.HandleFunc("/1/clouddrive/file/info/path_list", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{
			"status": 200, "code": 0,
			"data": []map[string]any{{"file_path": "/GeZi", "fid": "fid_gezi_dir"}},
		})
	})
	mockMux.HandleFunc("/1/clouddrive/share/sharepage/save", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{
			"status": 200, "code": 0,
			"data": map[string]any{"task_id": "SAVE_TASK_E2E"},
		})
	})
	mockMux.HandleFunc("/1/clouddrive/task", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{
			"status": 200, "code": 0,
			"data": map[string]any{
				"status":  quark.TaskStatusSuccess,
				"save_as": map[string]any{"save_as_top_fids": []string{"saved_fid_e2e"}},
			},
		})
	})

	var mockSrvURL string
	mockMux.HandleFunc("/1/clouddrive/file/download", func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			FIDs  []string `json:"fids"`
			PwdID string   `json:"pwd_id"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		fid := ""
		if len(body.FIDs) > 0 {
			fid = body.FIDs[0]
		}
		// 模拟 fid_big 免转存被服务端拒绝，触发 auto 模式自动走转存 /GeZi (SaveAndGetLinks)
		if fid == "fid_big" && body.PwdID != "" {
			_ = json.NewEncoder(w).Encode(map[string]any{
				"status": 400, "code": 41020, "message": "file too large for transfer-free",
			})
			return
		}
		var (
			name string
			size int64
			path string
		)
		switch fid {
		case "saved_fid_e2e":
			name = "episode01.bin"
			size = int64(len(bigData))
			path = "/cdn/big"
		default:
			name = "note.bin"
			size = int64(len(smallData))
			path = "/cdn/small"
		}
		dlURL := fmt.Sprintf("%s%s?auth_key=1899999999-0-0-abc&Expires=1899999999&Signature=sig123456", mockSrvURL, path)
		_ = json.NewEncoder(w).Encode(map[string]any{
			"status": 200, "code": 0,
			"data": []map[string]any{
				{"fid": fid, "file_name": name, "size": size, "download_url": dlURL},
			},
		})
	})
	mockMux.HandleFunc("/1/clouddrive/file/delete", func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			FileList []string `json:"filelist"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		mu.Lock()
		deletedFIDs = append(deletedFIDs, body.FileList...)
		mu.Unlock()
		_ = json.NewEncoder(w).Encode(map[string]any{"status": 200, "code": 0})
	})
	mockMux.HandleFunc("/1/clouddrive/file/recycle/list", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{
			"status": 200, "code": 0,
			"data": map[string]any{
				"list": []map[string]any{{"fid": "saved_fid_e2e", "record_id": "rec_e2e_1"}},
			},
		})
	})
	mockMux.HandleFunc("/1/clouddrive/file/recycle/remove", func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			RecordList []string `json:"record_list"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		mu.Lock()
		purgedRecords = append(purgedRecords, body.RecordList...)
		mu.Unlock()
		_ = json.NewEncoder(w).Encode(map[string]any{"status": 200, "code": 0})
	})
	// CDN 数据面
	serveCDN := func(data []byte, etag string) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			s, e, ok := parseRangeHeader(r.Header.Get("Range"), int64(len(data)))
			if !ok {
				w.Header().Set("Content-Length", strconv.Itoa(len(data)))
				w.WriteHeader(http.StatusOK)
				_, _ = w.Write(data)
				return
			}
			writeRangeSlice(w, r, data, s, e, etag, 0, nil)
		}
	}
	mockMux.HandleFunc("/cdn/small", serveCDN(smallData, `"etag-small"`))
	mockMux.HandleFunc("/cdn/big", serveCDN(bigData, `"etag-big"`))

	mockSrv, _, mockTr := newMemTLSServer(mockMux)
	mockSrvURL = mockSrv.URL
	defer func() {
		mockTr.CloseIdleConnections()
		mockSrv.Close()
	}()

	dataDir := t.TempDir()
	app, err := server.NewAppService(server.AppConfig{
		Version:   "1.0.0-e2e",
		DataDir:   dataDir,
		Transport: mockTr,
		QuarkOpts: quark.ClientOptions{
			APIBase:         mockSrv.URL,
			AccountURL:      mockSrv.URL + "/account/info",
			ConfigURL:       mockSrv.URL + "/1/clouddrive/config",
			MinInterval:     -1,
			TaskPollBackoff: []time.Duration{0, 5 * time.Millisecond},
		},
		QRConfig: qr.LoginConfig{
			UOPBaseURL: mockSrv.URL,
			Bridge: qr.NewAccountBridge(qr.BridgeConfig{
				Transport:  mockTr,
				PanBaseURL: mockSrv.URL,
				EnrichURLs: []string{mockSrv.URL + "/enrich"},
			}),
		},
		DisableSleepGuard: true,
		DisableKeepAlive:  true,
		DisableMoov:       true,
	})
	if err != nil {
		t.Fatalf("NewAppService: %v", err)
	}
	defer app.Shutdown(context.Background())

	httpSrv := server.NewHTTPServer(app)
	h := httpSrv.Handler()

	// ── 1. 扫码登录全流程 ──
	startRec := doAPIReq(t, h, http.MethodPost, "/api/v1/accounts/qr/start", map[string]any{}, true)
	if startRec.Code != http.StatusOK {
		t.Fatalf("qr/start failed: %d %s", startRec.Code, startRec.Body.String())
	}
	var qrStartResp struct {
		SessionID string `json:"session_id"`
		QRSVG     string `json:"qr_svg"`
	}
	_ = json.Unmarshal(startRec.Body.Bytes(), &qrStartResp)
	if qrStartResp.SessionID == "" || !strings.Contains(qrStartResp.QRSVG, "<svg") {
		t.Fatalf("unexpected qr/start response: %+v", qrStartResp)
	}

	// 轮询 3 次：waiting_scan -> scanned_wait_confirm -> got_ticket (logged_in=true)
	p1 := doAPIReq(t, h, http.MethodGet, "/api/v1/accounts/qr/poll?session_id="+qrStartResp.SessionID, nil, false)
	if !strings.Contains(p1.Body.String(), "waiting_scan") {
		t.Fatalf("poll 1 unexpected: %s", p1.Body.String())
	}
	p2 := doAPIReq(t, h, http.MethodGet, "/api/v1/accounts/qr/poll?session_id="+qrStartResp.SessionID, nil, false)
	if !strings.Contains(p2.Body.String(), "scanned_wait_confirm") {
		t.Fatalf("poll 2 unexpected: %s", p2.Body.String())
	}
	p3 := doAPIReq(t, h, http.MethodGet, "/api/v1/accounts/qr/poll?session_id="+qrStartResp.SessionID, nil, false)
	if p3.Code != http.StatusOK || !strings.Contains(p3.Body.String(), `"logged_in":true`) || !strings.Contains(p3.Body.String(), "主号Alpha") {
		t.Fatalf("poll 3 login failed: %d %s", p3.Code, p3.Body.String())
	}

	// 校验 GET /api/v1/accounts 绝不泄露明文 Cookie
	accListRec := doAPIReq(t, h, http.MethodGet, "/api/v1/accounts?kind=quark", nil, false)
	if strings.Contains(accListRec.Body.String(), "E2E_PUUS_SECRET_9999") || strings.Contains(accListRec.Body.String(), "E2E_PUS_MAIN") {
		t.Fatalf("GET /api/v1/accounts leaked plaintext cookie: %s", accListRec.Body.String())
	}

	// ── 2. 手动导入第 2 个账号、切换主账号、改备注、导出与删除 ──
	impRec := doAPIReq(t, h, http.MethodPost, "/api/v1/accounts/cookie", map[string]any{
		"kind":   "quark",
		"cookie": "__pus=E2E_PUS_SECOND; __puus=SECOND_PUUS",
		"remark": "备用账号",
	}, true)
	if impRec.Code != http.StatusOK {
		t.Fatalf("import cookie failed: %d %s", impRec.Code, impRec.Body.String())
	}
	if rec := doAPIReq(t, h, http.MethodPost, "/api/v1/accounts/switch", map[string]any{"kind": "quark", "key": "uid_alpha"}, true); rec.Code != http.StatusOK {
		t.Fatalf("switch account failed: %d %s", rec.Code, rec.Body.String())
	}
	if rec := doAPIReq(t, h, http.MethodPatch, "/api/v1/accounts/remark", map[string]any{"kind": "quark", "key": "uid_alpha", "remark": "主力夸克"}, true); rec.Code != http.StatusOK {
		t.Fatalf("remark failed: %d", rec.Code)
	}
	expCookieRec := doAPIReq(t, h, http.MethodPost, "/api/v1/accounts/export", map[string]any{"kind": "quark", "key": "uid_alpha"}, true)
	if !strings.Contains(expCookieRec.Body.String(), "E2E_PUUS_SECRET_9999") {
		t.Fatalf("export cookie unexpected: %s", expCookieRec.Body.String())
	}
	if rec := doAPIReq(t, h, http.MethodDelete, "/api/v1/accounts?kind=quark&key=uid_beta", nil, true); rec.Code != http.StatusOK {
		t.Fatalf("delete beta failed: %d", rec.Code)
	}

	// ── 3. 启动内存 SSE 连接，监听实时 task / log 事件 ──
	apiSrv, _, apiTr := newMemTLSServer(h)
	defer func() {
		apiTr.CloseIdleConnections()
		apiSrv.Close()
	}()

	sseCtx, sseCancel := context.WithCancel(context.Background())
	defer sseCancel()
	sseResp, err := apiTr.OpenChunk(sseCtx, tlstransport.ChunkRequest{
		URL:     apiSrv.URL + "/api/v1/events",
		End:     -1,
		Timeout: 5 * time.Second,
	})
	if err != nil {
		t.Fatalf("open SSE stream: %v", err)
	}
	defer sseResp.Body.Close()

	completedBySSE := make(map[string]engine.TaskRecord)
	var sseMu sync.Mutex
	var sawReady, sawLog atomic.Bool
	go func() {
		sc := bufio.NewScanner(sseResp.Body)
		sc.Buffer(make([]byte, 0, 64*1024), 512*1024)
		var curEvent string
		for sc.Scan() {
			line := sc.Text()
			if strings.HasPrefix(line, "event: ") {
				curEvent = strings.TrimPrefix(line, "event: ")
			} else if strings.HasPrefix(line, "data: ") {
				raw := strings.TrimPrefix(line, "data: ")
				switch curEvent {
				case "ready":
					sawReady.Store(true)
				case "log":
					sawLog.Store(true)
				case "task":
					var ev engine.TaskEvent
					if json.Unmarshal([]byte(raw), &ev) == nil && ev.Task.State == engine.StateCompleted {
						sseMu.Lock()
						completedBySSE[ev.Task.ID] = ev.Task
						sseMu.Unlock()
					}
				}
			}
		}
	}()

	// ── 4. 分享解析 -> 文件夹递归展开入队下载（1 免转存 + 1 转存自动清理） ──
	parseRec := doAPIReq(t, h, http.MethodPost, "/api/v1/share/parse", map[string]any{
		"text": "我用夸克网盘给你分享了资料 https://pan.quark.cn/s/sh8899 提取码：abcd",
	}, true)
	if parseRec.Code != http.StatusOK {
		t.Fatalf("share/parse failed: %d %s", parseRec.Code, parseRec.Body.String())
	}
	var parseResp struct {
		Ref    provider.ShareRef    `json:"ref"`
		Stoken string               `json:"stoken"`
		Items  []provider.FileEntry `json:"items"`
	}
	_ = json.Unmarshal(parseRec.Body.Bytes(), &parseResp)
	if parseResp.Ref.ShareID != "sh8899" || parseResp.Ref.Passcode != "abcd" || len(parseResp.Items) != 2 {
		t.Fatalf("unexpected share/parse resp: %+v", parseResp)
	}

	dlRec := doAPIReq(t, h, http.MethodPost, "/api/v1/share/download", map[string]any{
		"ref":     parseResp.Ref,
		"stoken":  parseResp.Stoken,
		"entries": parseResp.Items, // 同时选中文件夹 Season1 与小文件 note.bin
		"mode":    "auto",
	}, true)
	if dlRec.Code != http.StatusOK {
		t.Fatalf("share/download failed: %d %s", dlRec.Code, dlRec.Body.String())
	}
	var dlResp struct {
		Count int                 `json:"count"`
		Tasks []engine.TaskRecord `json:"tasks"`
	}
	_ = json.Unmarshal(dlRec.Body.Bytes(), &dlResp)
	if dlResp.Count != 2 || len(dlResp.Tasks) != 2 {
		t.Fatalf("expected 2 enqueued tasks, got %+v", dlResp)
	}

	// 等待 SSE 实时收到两条任务的 completed 事件
	waitUntil(t, 6*time.Second, func() bool {
		sseMu.Lock()
		defer sseMu.Unlock()
		return len(completedBySSE) == 2 && sawReady.Load() && sawLog.Load()
	})
	sseCancel()

	// 校验落盘子目录结构与双文件 SHA-256 逐字节一致
	for _, tk := range dlResp.Tasks {
		switch tk.Name {
		case "note.bin":
			if got := sha256OfFile(t, tk.Dest); got != smallHash {
				t.Fatalf("note.bin SHA256 mismatch: got %s want %s", got, smallHash)
			}
		case "episode01.bin":
			if !strings.Contains(tk.Dest, filepath.Join("Season1", "episode01.bin")) {
				t.Fatalf("expected recursive folder RelDir preserved in Dest, got %q", tk.Dest)
			}
			if got := sha256OfFile(t, tk.Dest); got != bigHash {
				t.Fatalf("episode01.bin SHA256 mismatch: got %s want %s", got, bigHash)
			}
		}
	}

	// 等待后台 CleanupStored 自动清理 /GeZi 转存副本与回收站
	waitUntil(t, 3*time.Second, func() bool {
		mu.Lock()
		defer mu.Unlock()
		return len(deletedFIDs) == 1 && deletedFIDs[0] == "saved_fid_e2e" && len(purgedRecords) == 1 && purgedRecords[0] == "rec_e2e_1"
	})

	// ── 5. 直链导出（含脱敏）、收藏探测、历史与日志 API ──
	expShareRec := doAPIReq(t, h, http.MethodPost, "/api/v1/share/export", map[string]any{
		"ref":           parseResp.Ref,
		"stoken":        parseResp.Stoken,
		"entries":       parseResp.Items,
		"format":        "curl",
		"redact_cookie": true,
	}, true)
	if expShareRec.Code != http.StatusOK || !strings.Contains(expShareRec.Body.String(), "curl -L -C -") {
		t.Fatalf("share/export failed: %d %s", expShareRec.Code, expShareRec.Body.String())
	}
	if strings.Contains(expShareRec.Body.String(), "E2E_PUUS_SECRET_9999") {
		t.Fatalf("share/export with redact_cookie=true leaked plaintext cookie: %s", expShareRec.Body.String())
	}

	driveListRec := doAPIReq(t, h, http.MethodGet, "/api/v1/drive/list?kind=quark&parent_id=0", nil, false)
	if driveListRec.Code != http.StatusOK || !strings.Contains(driveListRec.Body.String(), "my_doc.bin") {
		t.Fatalf("drive/list failed: %d %s", driveListRec.Code, driveListRec.Body.String())
	}
	driveExpRec := doAPIReq(t, h, http.MethodPost, "/api/v1/drive/export", map[string]any{
		"kind":    "quark",
		"entries": []provider.FileEntry{{FID: "own_fid_1", Name: "my_doc.bin", Size: int64(len(smallData))}},
		"format":  "aria2c",
	}, true)
	if driveExpRec.Code != http.StatusOK || !strings.Contains(driveExpRec.Body.String(), "aria2c") {
		t.Fatalf("drive/export failed: %d %s", driveExpRec.Code, driveExpRec.Body.String())
	}

	// Favorites Add -> Probe -> Rename -> Delete
	favEntry := appstore.FavoriteEntry{PanKind: provider.PanQuark, ShareID: "sh8899", Passcode: "abcd", Name: "测试收藏"}
	if rec := doAPIReq(t, h, http.MethodPost, "/api/v1/favorites", favEntry, true); rec.Code != http.StatusOK {
		t.Fatalf("favorites add failed: %d", rec.Code)
	}
	probeFavRec := doAPIReq(t, h, http.MethodPost, "/api/v1/favorites/probe", nil, true)
	if probeFavRec.Code != http.StatusOK || !strings.Contains(probeFavRec.Body.String(), `"quark|sh8899":1`) {
		t.Fatalf("favorites/probe unexpected: %d %s", probeFavRec.Code, probeFavRec.Body.String())
	}
	if rec := doAPIReq(t, h, http.MethodPatch, "/api/v1/favorites", map[string]any{"entry": favEntry, "new_name": "已改名收藏"}, true); rec.Code != http.StatusOK {
		t.Fatalf("favorites rename failed: %d", rec.Code)
	}
	favEntry.Name = "已改名收藏"
	if rec := doAPIReq(t, h, http.MethodDelete, "/api/v1/favorites", map[string]any{"entry": favEntry}, true); rec.Code != http.StatusOK {
		t.Fatalf("favorites delete failed: %d", rec.Code)
	}

	// History + Logs
	histRec := doAPIReq(t, h, http.MethodGet, "/api/v1/history", nil, false)
	if histRec.Code != http.StatusOK || !strings.Contains(histRec.Body.String(), "sh8899") || !strings.Contains(histRec.Body.String(), "episode01.bin") {
		t.Fatalf("history unexpected: %d %s", histRec.Code, histRec.Body.String())
	}
	if rec := doAPIReq(t, h, http.MethodPatch, "/api/v1/history", map[string]any{"pan_kind": "quark", "pwd_id": "sh8899", "pinned": true}, true); rec.Code != http.StatusOK {
		t.Fatalf("history pin failed: %d", rec.Code)
	}
	logsRec := doAPIReq(t, h, http.MethodGet, "/api/v1/logs", nil, false)
	if logsRec.Code != http.StatusOK || strings.Contains(logsRec.Body.String(), "E2E_PUUS_SECRET_9999") {
		t.Fatalf("logs invalid or leaked secret: %d", logsRec.Code)
	}
	if rec := doAPIReq(t, h, http.MethodDelete, "/api/v1/logs", nil, true); rec.Code != http.StatusOK {
		t.Fatalf("logs clear failed: %d", rec.Code)
	}
}
