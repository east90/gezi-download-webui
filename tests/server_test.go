package gezi_tests

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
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
	"gezi/provider/xunlei"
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

func TestServerLoopbackDNSRebindingGuard(t *testing.T) {
	// 1) IsLoopbackListenAddr 覆盖回环与非回环（NAS / 反代）监听地址
	cases := []struct {
		addr string
		want bool
	}{
		{"127.0.0.1:8976", true},
		{"localhost:8976", true},
		{"LOCALHOST:8976", true},
		{"[::1]:8976", true},
		{"127.0.0.2:8080", true},
		{"127.0.0.1", true},
		{"::1", true},
		{"0.0.0.0:8976", false},
		{":8976", false},
		{"[::]:8976", false},
		{"192.168.1.100:8976", false},
		{"nas.local:8976", false},
		{"", false},
	}
	for _, tc := range cases {
		if got := server.IsLoopbackListenAddr(tc.addr); got != tc.want {
			t.Errorf("IsLoopbackListenAddr(%q) = %v, want %v", tc.addr, got, tc.want)
		}
	}

	app, err := server.NewAppService(server.AppConfig{
		Version:           "2.0.0-test",
		DataDir:           t.TempDir(),
		DisableSleepGuard: true,
		DisableKeepAlive:  true,
		DisableMoov:       true,
	})
	if err != nil {
		t.Fatalf("NewAppService: %v", err)
	}
	defer app.Shutdown(context.Background())

	srv := server.NewHTTPServer(app)
	srv.SetLoopbackOnly(true)
	h := srv.Handler()

	// 2) DNS Rebinding 攻击模拟：恶意域名 Host（即便 Origin 匹配且携带 X-GeZi-Client）必须全部返回 403
	for _, host := range []string{"evil.com:8976", "evil.com", "localhost.evil.com:8976", "192.168.1.50:8976"} {
		for _, tc := range []struct {
			method string
			path   string
		}{
			{http.MethodGet, "/"},
			{http.MethodGet, "/api/v1/bootstrap"},
			{http.MethodGet, "/api/v1/events"},
			{http.MethodPost, "/api/v1/tasks/pause-all"},
		} {
			req := httptest.NewRequest(tc.method, "http://"+host+tc.path, nil)
			req.Host = host
			req.Header.Set("Origin", "http://"+host)
			req.Header.Set("X-GeZi-Client", "webui")
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, req)
			if rec.Code != http.StatusForbidden {
				t.Fatalf("loopback guard must reject %s %s with Host=%q, got %d", tc.method, tc.path, host, rec.Code)
			}
		}
	}

	// 3) 合法回环 Host（127.0.0.1 / localhost / [::1]）放行
	for _, host := range []string{"127.0.0.1:8976", "localhost:8976", "[::1]:8976", "localhost"} {
		req := httptest.NewRequest(http.MethodGet, "http://"+host+"/api/v1/bootstrap", nil)
		req.Host = host
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("loopback guard should allow Host=%q, got %d: %s", host, rec.Code, rec.Body.String())
		}
	}

	// 4) 关闭回环模式（如群晖 NAS 0.0.0.0:8976）后允许局域网 Host 访问
	srv.SetLoopbackOnly(false)
	lanReq := httptest.NewRequest(http.MethodGet, "http://nas.home.lan:8976/api/v1/bootstrap", nil)
	lanReq.Host = "nas.home.lan:8976"
	lanRec := httptest.NewRecorder()
	h.ServeHTTP(lanRec, lanReq)
	if lanRec.Code != http.StatusOK {
		t.Fatalf("non-loopback mode should allow LAN Host, got %d", lanRec.Code)
	}
}

func TestServerSystemRevealPathConfinement(t *testing.T) {
	dataDir := t.TempDir()
	app, err := server.NewAppService(server.AppConfig{
		Version:           "2.0.0-test",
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

	outDir := app.Settings().Get().OutDir

	// 1) 绝对敏感系统路径（/etc/passwd）必须被 403 拒绝
	for _, bad := range []string{
		"/etc/passwd",
		"/etc",
		filepath.Join(outDir, "..", "secret.key"),
		outDir + "-evil/leak.txt",
		"",
	} {
		rec := doAPIReq(t, h, http.MethodPost, "/api/v1/system/reveal", map[string]any{"path": bad}, true)
		if rec.Code != http.StatusForbidden {
			t.Fatalf("system/reveal must reject %q with 403, got %d: %s", bad, rec.Code, rec.Body.String())
		}
	}

	// 2) 下载目录内的符号链接指向外部文件（/etc/passwd）也必须被 403 拒绝
	symEscape := filepath.Join(outDir, "escape-link")
	if err := os.Symlink("/etc/passwd", symEscape); err == nil {
		rec := doAPIReq(t, h, http.MethodPost, "/api/v1/system/reveal", map[string]any{"path": symEscape}, true)
		if rec.Code != http.StatusForbidden {
			t.Fatalf("system/reveal must reject symlink escape %q with 403, got %d: %s", symEscape, rec.Code, rec.Body.String())
		}
	}

	// 3) 下载目录内的合规子路径（使用不存在的文件名以避免测试弹窗，断言穿过权限检查到达 platform 返回 400 而非 403）
	inOutDir := filepath.Join(outDir, "nonexistent-probe-file.bin")
	rec := doAPIReq(t, h, http.MethodPost, "/api/v1/system/reveal", map[string]any{"path": inOutDir}, true)
	if rec.Code == http.StatusForbidden {
		t.Fatalf("valid path inside OutDir %q should not be rejected with 403: %s", inOutDir, rec.Body.String())
	}
}

func TestServerQRAndSMSConcurrencyReentryAndSessionCap(t *testing.T) {
	var (
		qrTokenSeq      atomic.Int32
		qrExchangeCalls atomic.Int32
		smsVerifyCalls  atomic.Int32
	)
	xlJWT := makeFakeJWT(map[string]any{"aud": xunlei.AppClientID, "sub": "xl_conc_uid"})

	mux := http.NewServeMux()
	mux.HandleFunc("/cas/ajax/getTokenForQrcodeLogin", func(w http.ResponseWriter, r *http.Request) {
		n := qrTokenSeq.Add(1)
		_ = json.NewEncoder(w).Encode(map[string]any{
			"status": qr.StatusOK,
			"data":   map[string]any{"members": map[string]any{"token": fmt.Sprintf("QR_TOK_%d", n)}},
		})
	})
	mux.HandleFunc("/cas/ajax/getServiceTicketByQrcodeToken", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("token") != "QR_TOK_1" {
			_ = json.NewEncoder(w).Encode(map[string]any{"status": qr.StatusWaitingScan, "message": "waiting"})
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"status": qr.StatusOK,
			"data":   map[string]any{"members": map[string]any{"service_ticket": "ST_CONC_OK"}},
		})
	})
	mux.HandleFunc("/account/info", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("st") == "ST_CONC_OK" {
			qrExchangeCalls.Add(1)
			time.Sleep(40 * time.Millisecond)
			http.SetCookie(w, &http.Cookie{Name: "__pus", Value: "CONC_PUS_1", Path: "/"})
			http.Redirect(w, r, "/account/info-done", http.StatusFound)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"success": true,
			"data":    map[string]any{"nickname": "并发扫码测试号", "id": "uid_conc_qr"},
		})
	})
	mux.HandleFunc("/account/info-done", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{
			"success": true,
			"data":    map[string]any{"nickname": "并发扫码测试号", "id": "uid_conc_qr"},
		})
	})
	mux.HandleFunc("/enrich", func(w http.ResponseWriter, r *http.Request) {
		http.SetCookie(w, &http.Cookie{Name: "__puus", Value: "CONC_PUUS_1", Path: "/"})
		w.WriteHeader(http.StatusOK)
	})
	mux.HandleFunc("/1/clouddrive/member", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{"status": 200, "code": 0, "data": map[string]any{"total_capacity": 1000, "use_capacity": 100}})
	})

	// 迅雷短信并发重入模拟
	mux.HandleFunc(xunlei.SendSMSPath, func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{"errorCode": "0", "creditkey": "ck_conc", "token": "tk_conc"})
	})
	mux.HandleFunc(xunlei.SMSLoginPath, func(w http.ResponseWriter, r *http.Request) {
		smsVerifyCalls.Add(1)
		time.Sleep(50 * time.Millisecond)
		_ = json.NewEncoder(w).Encode(map[string]any{"errorCode": "0", "sessionID": "xl_conc_sess", "userID": "xl_conc_uid", "nickName": "迅雷并发号"})
	})
	mux.HandleFunc(xunlei.CaptchaInitPath, func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{"captcha_token": "cap_conc"})
	})
	mux.HandleFunc(xunlei.SigninTokenPath, func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{"access_token": xlJWT, "refresh_token": "rt_conc"})
	})
	mux.HandleFunc(xunlei.AboutPath, func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{"user": map[string]any{"name": "迅雷并发号", "id": "xl_conc_uid"}})
	})

	mockSrv, _, tr := newMemTLSServer(mux)
	defer func() {
		tr.CloseIdleConnections()
		mockSrv.Close()
	}()

	app, err := server.NewAppService(server.AppConfig{
		Version:   "2.0.0-test",
		DataDir:   t.TempDir(),
		Transport: tr,
		QRConfig: qr.LoginConfig{
			UOPBaseURL: mockSrv.URL,
			Bridge: qr.NewAccountBridge(qr.BridgeConfig{
				Transport:  tr,
				PanBaseURL: mockSrv.URL,
				EnrichURLs: []string{mockSrv.URL + "/enrich"},
			}),
		},
		QuarkOpts: quark.ClientOptions{
			APIBase:     mockSrv.URL,
			AccountURL:  mockSrv.URL + "/account/info",
			MinInterval: time.Millisecond,
		},
		XunleiOpts:        xunlei.ClientOptions{APIBase: mockSrv.URL, AuthBase: mockSrv.URL},
		XunleiLoginConfig: xunlei.LoginConfig{AuthBase: mockSrv.URL},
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

	// 1) QR 并发重入：8 个并发轮询只允许触发 1 次 ExchangeTicket
	startRec := doAPIReq(t, h, http.MethodPost, "/api/v1/accounts/qr/start", map[string]any{"kind": "quark"}, true)
	if startRec.Code != http.StatusOK {
		t.Fatalf("qr start failed: %d", startRec.Code)
	}
	var startObj map[string]any
	_ = json.Unmarshal(startRec.Body.Bytes(), &startObj)
	qrSID := fmt.Sprint(startObj["session_id"])

	var wg sync.WaitGroup
	var okLoggedIn atomic.Int32
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			rec := doAPIReq(t, h, http.MethodGet, "/api/v1/accounts/qr/poll?session_id="+qrSID, nil, false)
			if rec.Code != http.StatusOK {
				t.Errorf("concurrent qr poll unexpected status %d: %s", rec.Code, rec.Body.String())
				return
			}
			if strings.Contains(rec.Body.String(), `"logged_in":true`) {
				okLoggedIn.Add(1)
			}
		}()
	}
	wg.Wait()

	if calls := qrExchangeCalls.Load(); calls != 1 {
		t.Fatalf("QR ExchangeTicket called %d times under 8 concurrent polls, want strictly 1", calls)
	}
	if okLoggedIn.Load() < 1 {
		t.Fatalf("expected at least 1 concurrent poll to observe logged_in:true")
	}

	// 兑换完成后再次轮询应幂等返回 logged_in:true，且不再次触发 ExchangeTicket
	againRec := doAPIReq(t, h, http.MethodGet, "/api/v1/accounts/qr/poll?session_id="+qrSID, nil, false)
	if againRec.Code != http.StatusOK || !strings.Contains(againRec.Body.String(), `"logged_in":true`) {
		t.Fatalf("idempotent re-poll after exchange unexpected: %d %s", againRec.Code, againRec.Body.String())
	}
	if calls := qrExchangeCalls.Load(); calls != 1 {
		t.Fatalf("idempotent re-poll must not call ExchangeTicket again, calls=%d", calls)
	}

	// 2) 迅雷短信验证码并发重入：仅 1 次成功，另 1 次应被 409 Conflict 挡下
	smsSendRec := doAPIReq(t, h, http.MethodPost, "/api/v1/accounts/xunlei/sms/send", map[string]any{"mobile": "13800138000"}, true)
	if smsSendRec.Code != http.StatusOK {
		t.Fatalf("sms send failed: %d", smsSendRec.Code)
	}
	var smsObj map[string]any
	_ = json.Unmarshal(smsSendRec.Body.Bytes(), &smsObj)
	smsSID := fmt.Sprint(smsObj["session_id"])

	var smsWG sync.WaitGroup
	codes := make([]int, 2)
	for i := 0; i < 2; i++ {
		i := i
		smsWG.Add(1)
		go func() {
			defer smsWG.Done()
			rec := doAPIReq(t, h, http.MethodPost, "/api/v1/accounts/xunlei/sms/verify", map[string]any{
				"session_id": smsSID,
				"code":       "123456",
			}, true)
			codes[i] = rec.Code
		}()
	}
	smsWG.Wait()

	if calls := smsVerifyCalls.Load(); calls != 1 {
		t.Fatalf("SMSLoginPath called %d times under concurrent verify, want strictly 1", calls)
	}
	got200 := (codes[0] == http.StatusOK && codes[1] == http.StatusConflict) ||
		(codes[1] == http.StatusOK && codes[0] == http.StatusConflict) ||
		(codes[0] == http.StatusOK && codes[1] == http.StatusBadRequest) ||
		(codes[1] == http.StatusOK && codes[0] == http.StatusBadRequest)
	if !got200 {
		t.Fatalf("expected one 200 and one 409/400 on concurrent SMS verify, got %v", codes)
	}

	// 3) 会话容量上限淘汰校验（>64 个会话时最老会话应被淘汰，最新会话仍存活）
	var firstSID, lastSID string
	for i := 0; i < 70; i++ {
		r := doAPIReq(t, h, http.MethodPost, "/api/v1/accounts/qr/start", map[string]any{"kind": "quark"}, true)
		if r.Code != http.StatusOK {
			t.Fatalf("qr start #%d failed: %d", i, r.Code)
		}
		var o map[string]any
		_ = json.Unmarshal(r.Body.Bytes(), &o)
		sid := fmt.Sprint(o["session_id"])
		if i == 0 {
			firstSID = sid
		}
		lastSID = sid
	}
	oldPoll := doAPIReq(t, h, http.MethodGet, "/api/v1/accounts/qr/poll?session_id="+firstSID, nil, false)
	if !strings.Contains(oldPoll.Body.String(), string(qr.StageExpired)) {
		t.Fatalf("oldest QR session %s should have been evicted beyond cap 64, got %s", firstSID, oldPoll.Body.String())
	}
	newPoll := doAPIReq(t, h, http.MethodGet, "/api/v1/accounts/qr/poll?session_id="+lastSID, nil, false)
	if strings.Contains(newPoll.Body.String(), string(qr.StageExpired)) {
		t.Fatalf("newest QR session %s should still be alive, got %s", lastSID, newPoll.Body.String())
	}
}

func TestStage1SettingsThemePersistenceAndWebUIParity(t *testing.T) {
	dataDir := t.TempDir()
	newApp := func() *server.AppService {
		t.Helper()
		app, err := server.NewAppService(server.AppConfig{
			Version:           "2.4.4",
			DataDir:           dataDir,
			DisableSleepGuard: true,
			DisableKeepAlive:  true,
			DisableMoov:       true,
		})
		if err != nil {
			t.Fatalf("NewAppService: %v", err)
		}
		return app
	}

	app := newApp()
	h := server.NewHTTPServer(app).Handler()

	// 1) Settings.Theme 默认值、有效值持久化与非法值归一化校验
	if got := app.Settings().Get().Theme; got != appstore.ThemeSystem {
		t.Fatalf("default theme = %q, want %q", got, appstore.ThemeSystem)
	}
	for _, want := range []string{appstore.ThemeDark, appstore.ThemeLight, appstore.ThemeSystem} {
		s := app.Settings().Get()
		s.Theme = want
		rec := doAPIReq(t, h, http.MethodPut, "/api/v1/settings", s, true)
		if rec.Code != http.StatusOK {
			t.Fatalf("PUT theme=%s got %d: %s", want, rec.Code, rec.Body.String())
		}
		if got := app.Settings().Get().Theme; got != want {
			t.Fatalf("after PUT theme=%s got %q", want, got)
		}
	}
	// 写入非法主题值应自动归一化为 system
	badTheme := app.Settings().Get()
	badTheme.Theme = "neon-invalid"
	rec := doAPIReq(t, h, http.MethodPut, "/api/v1/settings", badTheme, true)
	if rec.Code != http.StatusOK {
		t.Fatalf("PUT invalid theme got %d", rec.Code)
	}
	if got := app.Settings().Get().Theme; got != appstore.ThemeSystem {
		t.Fatalf("invalid theme normalized to %q, want %q", got, appstore.ThemeSystem)
	}
	// 保存 dark 后重启实例验证落盘持久化
	darkSet := app.Settings().Get()
	darkSet.Theme = appstore.ThemeDark
	if rec := doAPIReq(t, h, http.MethodPut, "/api/v1/settings", darkSet, true); rec.Code != http.StatusOK {
		t.Fatalf("PUT dark theme failed: %d", rec.Code)
	}
	app.Shutdown(context.Background())

	app2 := newApp()
	defer app2.Shutdown(context.Background())
	if got := app2.Settings().Get().Theme; got != appstore.ThemeDark {
		t.Fatalf("reloaded theme = %q, want %q", got, appstore.ThemeDark)
	}

	// 2) WebUI 1:1 视觉令牌、纯 SVG 精灵、5 导航页、迷你窗、桌面标题栏与灵动岛校验
	h2 := server.NewHTTPServer(app2).Handler()
	htmlBody := doAPIReq(t, h2, http.MethodGet, "/", nil, false).Body.String()
	cssBody := doAPIReq(t, h2, http.MethodGet, "/assets/style.css", nil, false).Body.String()
	jsBody := doAPIReq(t, h2, http.MethodGet, "/assets/app.js", nil, false).Body.String()

	for _, needle := range []string{
		"desktop-titlebar",
		"mini-shell",
		"mini-speed",
		"mini-done",
		"mini-rem",
		"打开主窗口",
		"id=\"island\"",
		"view-download",
		"view-tasks",
		"view-settings",
		"view-accounts",
		"view-about",
		"icon-download",
		"icon-activity",
		"icon-settings",
		"icon-user",
		"icon-help",
		"icon-refresh",
		"https://github.com/east90/gezi-download-webui",
		"https://github.com/huaotem-bot/GeZi-downloader",
	} {
		if !strings.Contains(htmlBody, needle) {
			t.Fatalf("index.html missing expected Stage 1 marker %q", needle)
		}
	}

	for _, needle := range []string{
		"#EBEEF5",
		"#1A1D23",
		"#4F6BED",
		"#5B74F0",
		"#1F2430",
		"#E8EAF0",
		"::view-transition-new(root)",
		".lane-strip",
		".mini-shell",
		".island-host",
		".pan-group",
		".batch-group",
	} {
		if !strings.Contains(cssBody, needle) {
			t.Fatalf("style.css missing expected WPF token/class %q", needle)
		}
	}

	for _, needle := range []string{
		"startViewTransition",
		"__GEZI_DESKTOP__",
		"enqueueBatch",
		"已加入下载队列",
		"renderMiniDashboard",
		"group_id",
		"group_name",
	} {
		if !strings.Contains(jsBody, needle) {
			t.Fatalf("app.js missing expected Stage 1 interaction marker %q", needle)
		}
	}

	for _, banned := range []string{"unpkg.com", "jsdelivr.net", "fonts.googleapis.com", "cdnjs.cloudflare.com"} {
		if strings.Contains(htmlBody, banned) || strings.Contains(cssBody, banned) || strings.Contains(jsBody, banned) {
			t.Fatalf("WebUI assets must not reference external CDN %q", banned)
		}
	}
}

func TestStage1TaskBatchGroupingAndPersistence(t *testing.T) {
	fileData, _ := makeDeterministicData(64 * 1024)
	mockMux := http.NewServeMux()
	var mockSrvURL string

	mockMux.HandleFunc("/account/info", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{
			"success": true,
			"data":    map[string]any{"nickname": "GroupTester", "id": "uid_grp"},
		})
	})
	mockMux.HandleFunc("/1/clouddrive/file/download", func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			FIDs []string `json:"fids"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		fid := "f1"
		if len(body.FIDs) > 0 {
			fid = body.FIDs[0]
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"status": 200, "code": 0,
			"data": []map[string]any{{
				"fid":          fid,
				"file_name":    fid + ".bin",
				"size":         int64(len(fileData)),
				"download_url": mockSrvURL + "/cdn/file?fid=" + fid,
			}},
		})
	})
	mockMux.HandleFunc("/cdn/file", func(w http.ResponseWriter, r *http.Request) {
		s, e, ok := parseRangeHeader(r.Header.Get("Range"), int64(len(fileData)))
		if !ok {
			w.Header().Set("Content-Length", strconv.Itoa(len(fileData)))
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write(fileData)
			return
		}
		writeRangeSlice(w, r, fileData, s, e, `"etag-grp"`, 0, nil)
	})

	mockSrv, _, mockTr := newMemTLSServer(mockMux)
	mockSrvURL = mockSrv.URL
	defer func() {
		mockTr.CloseIdleConnections()
		mockSrv.Close()
	}()

	dataDir := t.TempDir()
	newApp := func() *server.AppService {
		t.Helper()
		app, err := server.NewAppService(server.AppConfig{
			Version:   "2.4.4",
			DataDir:   dataDir,
			Transport: mockTr,
			QuarkOpts: quark.ClientOptions{
				APIBase:     mockSrv.URL,
				AccountURL:  mockSrv.URL + "/account/info",
				ConfigURL:   mockSrv.URL + "/1/clouddrive/config",
				MinInterval: -1,
			},
			DisableSleepGuard: true,
			DisableKeepAlive:  true,
			DisableMoov:       true,
		})
		if err != nil {
			t.Fatalf("NewAppService: %v", err)
		}
		return app
	}

	app := newApp()
	h := server.NewHTTPServer(app).Handler()

	// 先导入测试账号
	ckRec := doAPIReq(t, h, http.MethodPost, "/api/v1/accounts/cookie", map[string]any{
		"kind":   "quark",
		"cookie": "__pus=GRP_PUS; __puus=GRP_PUUS",
	}, true)
	if ckRec.Code != http.StatusOK {
		t.Fatalf("import cookie failed: %d %s", ckRec.Code, ckRec.Body.String())
	}

	// 1) 提交分享多文件批次：同批次两文件应共享相同 GroupID 与 GroupName
	shareReq1 := map[string]any{
		"ref":    provider.ShareRef{Kind: provider.PanQuark, ShareID: "sh_grp_1"},
		"stoken": "st_ok",
		"mode":   "transfer_free",
		"entries": []provider.FileEntry{
			{FID: "f_a", Name: "alpha.bin", Size: int64(len(fileData)), Token: "t_a"},
			{FID: "f_b", Name: "beta.bin", Size: int64(len(fileData)), Token: "t_b"},
		},
	}
	r1 := doAPIReq(t, h, http.MethodPost, "/api/v1/share/download", shareReq1, true)
	if r1.Code != http.StatusOK {
		t.Fatalf("share download #1 got %d: %s", r1.Code, r1.Body.String())
	}
	var resp1 struct {
		GroupID   string              `json:"group_id"`
		GroupName string              `json:"group_name"`
		Tasks     []engine.TaskRecord `json:"tasks"`
	}
	if err := json.Unmarshal(r1.Body.Bytes(), &resp1); err != nil {
		t.Fatalf("decode resp1: %v", err)
	}
	if resp1.GroupID == "" || resp1.GroupName == "" || len(resp1.Tasks) != 2 {
		t.Fatalf("unexpected batch #1 resp: %+v", resp1)
	}
	if resp1.Tasks[0].GroupID != resp1.GroupID || resp1.Tasks[1].GroupID != resp1.GroupID {
		t.Fatalf("batch #1 tasks do not share GroupID: %+v", resp1.Tasks)
	}
	if resp1.Tasks[0].GroupName != resp1.GroupName || resp1.Tasks[1].GroupName != resp1.GroupName {
		t.Fatalf("batch #1 tasks do not share GroupName: %+v", resp1.Tasks)
	}

	// 2) 重复提交同名批次：应分配不同 GroupID 并自动追加 " (2)" 后缀
	r2 := doAPIReq(t, h, http.MethodPost, "/api/v1/share/download", shareReq1, true)
	if r2.Code != http.StatusOK {
		t.Fatalf("share download #2 got %d: %s", r2.Code, r2.Body.String())
	}
	var resp2 struct {
		GroupID   string              `json:"group_id"`
		GroupName string              `json:"group_name"`
		Tasks     []engine.TaskRecord `json:"tasks"`
	}
	_ = json.Unmarshal(r2.Body.Bytes(), &resp2)
	if resp2.GroupID == "" || resp2.GroupID == resp1.GroupID {
		t.Fatalf("duplicate batch should get distinct GroupID: %q vs %q", resp2.GroupID, resp1.GroupID)
	}
	wantDupName := resp1.GroupName + " (2)"
	if resp2.GroupName != wantDupName {
		t.Fatalf("duplicate batch GroupName = %q, want %q", resp2.GroupName, wantDupName)
	}

	// 3) 我的网盘单文件下载批次
	r3 := doAPIReq(t, h, http.MethodPost, "/api/v1/drive/download", map[string]any{
		"kind": "quark",
		"entries": []provider.FileEntry{
			{FID: "own_1", Name: "report.bin", Size: int64(len(fileData))},
		},
	}, true)
	if r3.Code != http.StatusOK {
		t.Fatalf("drive download got %d: %s", r3.Code, r3.Body.String())
	}
	var resp3 struct {
		GroupID   string              `json:"group_id"`
		GroupName string              `json:"group_name"`
		Tasks     []engine.TaskRecord `json:"tasks"`
	}
	_ = json.Unmarshal(r3.Body.Bytes(), &resp3)
	if resp3.GroupID == "" || resp3.GroupName != "report.bin" || len(resp3.Tasks) != 1 || resp3.Tasks[0].GroupID != resp3.GroupID {
		t.Fatalf("unexpected drive batch resp: %+v", resp3)
	}

	// 等待任务落盘完成再重启校验 tasks.json 持久化
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		allDone := true
		for _, tk := range app.Scheduler().List() {
			if tk.State != engine.StateCompleted {
				allDone = false
				break
			}
		}
		if allDone {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	app.Shutdown(context.Background())

	app2 := newApp()
	defer app2.Shutdown(context.Background())
	reloaded := app2.Scheduler().List()
	if len(reloaded) != 5 {
		t.Fatalf("reloaded tasks count = %d, want 5", len(reloaded))
	}
	byID := make(map[string]engine.TaskRecord, len(reloaded))
	for _, tk := range reloaded {
		byID[tk.ID] = tk
	}
	if byID[resp1.Tasks[0].ID].GroupID != resp1.GroupID || byID[resp2.Tasks[0].ID].GroupName != wantDupName || byID[resp3.Tasks[0].ID].GroupName != "report.bin" {
		t.Fatalf("GroupID/GroupName did not persist across restart: %+v", reloaded)
	}
}

func TestDesktopSettingsActivateAndClipboardAutoParse(t *testing.T) {
	mockMux := http.NewServeMux()
	mockMux.HandleFunc("/account/info", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{
			"success": true,
			"data":    map[string]any{"nickname": "ClipTester", "id": "uid_clip"},
		})
	})
	mockMux.HandleFunc("/1/clouddrive/share/sharepage/token", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{
			"status": 200, "code": 0,
			"data": map[string]any{"stoken": "ST_CLIP_OK"},
		})
	})
	mockMux.HandleFunc("/1/clouddrive/share/sharepage/detail", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{
			"status": 200, "code": 0,
			"data": map[string]any{
				"list": []map[string]any{
					{"fid": "c_1", "file_name": "movie.mp4", "size": 1024, "dir": false, "share_fid_token": "tok_1"},
					{"fid": "c_2", "file_name": "subs.srt", "size": 256, "dir": false, "share_fid_token": "tok_2"},
				},
			},
			"metadata": map[string]any{"_total": 2},
		})
	})

	mockSrv, _, mockTr := newMemTLSServer(mockMux)
	defer func() {
		mockTr.CloseIdleConnections()
		mockSrv.Close()
	}()

	dataDir := t.TempDir()
	// 1) 模拟旧版本不含 clipboard_auto_parse / on_close_action 的 config.json，验证平滑升级默认值
	legacyCfg := `{"out_dir":"","concurrent_tasks":4,"theme":"dark"}`
	if err := os.WriteFile(filepath.Join(dataDir, "config.json"), []byte(legacyCfg), 0o600); err != nil {
		t.Fatalf("write legacy config: %v", err)
	}

	newApp := func() *server.AppService {
		t.Helper()
		app, err := server.NewAppService(server.AppConfig{
			Version:   "2.4.4",
			DataDir:   dataDir,
			Transport: mockTr,
			QuarkOpts: quark.ClientOptions{
				APIBase:     mockSrv.URL,
				AccountURL:  mockSrv.URL + "/account/info",
				ConfigURL:   mockSrv.URL + "/1/clouddrive/config",
				MinInterval: -1,
			},
			DisableSleepGuard: true,
			DisableKeepAlive:  true,
			DisableMoov:       true,
		})
		if err != nil {
			t.Fatalf("NewAppService: %v", err)
		}
		return app
	}

	app := newApp()
	gotDef := app.Settings().Get()
	if !gotDef.ClipboardAutoParse || gotDef.OnCloseAction != appstore.OnCloseAsk || gotDef.MiniPosSet {
		t.Fatalf("legacy upgrade defaults unexpected: %+v", gotDef)
	}

	// 保存迷你窗坐标 + 关闭行为 + 显式关闭剪贴板自动解析，并验证部分字段 PUT 不抹掉迷你窗坐标
	if _, err := app.Settings().Update(func(s *appstore.Settings) {
		s.MiniLeft = 1080
		s.MiniTop = 42
		s.MiniPosSet = true
		s.OnCloseAction = appstore.OnCloseMinimizeToTray
	}); err != nil {
		t.Fatalf("Update mini pos: %v", err)
	}

	h := server.NewHTTPServer(app).Handler()
	putRec := doAPIReq(t, h, http.MethodPut, "/api/v1/settings", map[string]any{
		"theme": "light",
	}, true)
	if putRec.Code != http.StatusOK {
		t.Fatalf("partial PUT settings got %d: %s", putRec.Code, putRec.Body.String())
	}
	afterPut := app.Settings().Get()
	if !afterPut.MiniPosSet || afterPut.MiniLeft != 1080 || afterPut.MiniTop != 42 || afterPut.OnCloseAction != appstore.OnCloseMinimizeToTray || !afterPut.ClipboardAutoParse {
		t.Fatalf("partial PUT clobbered desktop settings: %+v", afterPut)
	}

	// 非法 on_close_action 归一化为 ask；显式 false 持久化跨重启不丢失
	if rec := doAPIReq(t, h, http.MethodPut, "/api/v1/settings", map[string]any{
		"clipboard_auto_parse": false,
		"on_close_action":      "invalid_mode",
	}, true); rec.Code != http.StatusOK {
		t.Fatalf("PUT disable clipboard failed: %d", rec.Code)
	}
	app.Shutdown(context.Background())

	app = newApp()
	defer app.Shutdown(context.Background())
	reloaded := app.Settings().Get()
	if reloaded.ClipboardAutoParse || reloaded.OnCloseAction != appstore.OnCloseAsk || !reloaded.MiniPosSet || reloaded.MiniLeft != 1080 {
		t.Fatalf("reloaded desktop settings unexpected: %+v", reloaded)
	}

	// 2) 单实例激活回调与 CSRF 保护校验
	var activated atomic.Int32
	app.SetActivateHandler(func() {
		activated.Add(1)
	})
	h = server.NewHTTPServer(app).Handler()

	if rec := doAPIReq(t, h, http.MethodPost, "/api/v1/desktop/activate", nil, false); rec.Code != http.StatusForbidden {
		t.Fatalf("activate without CSRF header got %d, want 403", rec.Code)
	}
	actRec := doAPIReq(t, h, http.MethodPost, "/api/v1/desktop/activate", nil, true)
	if actRec.Code != http.StatusOK || activated.Load() != 1 || !strings.Contains(actRec.Body.String(), `"activated":true`) {
		t.Fatalf("activate failed: code=%d count=%d body=%s", actRec.Code, activated.Load(), actRec.Body.String())
	}

	// 3) 剪贴板静默解析：关闭时忽略、开启后解析并去重、SSE 推送与桌面通知联动
	if rec := doAPIReq(t, h, http.MethodPost, "/api/v1/accounts/cookie", map[string]any{
		"kind":   "quark",
		"cookie": "__pus=CLIP_PUS; __puus=CLIP_PUUS",
	}, true); rec.Code != http.StatusOK {
		t.Fatalf("import quark cookie failed: %d", rec.Code)
	}

	var (
		notifiedMu sync.Mutex
		notified   []string
	)
	app.SetNotifyHandler(func(title, body string) {
		notifiedMu.Lock()
		notified = append(notified, title+"|"+body)
		notifiedMu.Unlock()
	})

	shareText := "分享给你夸克资源 https://pan.quark.cn/s/clip123456ab 提取码：8899"
	// 当前 ClipboardAutoParse == false，应直接忽略
	if _, ok := app.ProcessClipboardText(context.Background(), shareText); ok {
		t.Fatal("clipboard parse should be ignored when ClipboardAutoParse is false")
	}

	// 重新开启 ClipboardAutoParse
	if rec := doAPIReq(t, h, http.MethodPut, "/api/v1/settings", map[string]any{
		"clipboard_auto_parse": true,
	}, true); rec.Code != http.StatusOK {
		t.Fatalf("re-enable clipboard_auto_parse failed: %d", rec.Code)
	}

	// 超长文本（>20000 字节）与无关文本应直接忽略
	if _, ok := app.ProcessClipboardText(context.Background(), strings.Repeat("a", 20001)+shareText); ok {
		t.Fatal("oversized clipboard text > 20000 bytes must be ignored")
	}
	if _, ok := app.ProcessClipboardText(context.Background(), "just normal clipboard text"); ok {
		t.Fatal("non-share clipboard text must be ignored")
	}

	// 启动 SSE 订阅，验证 clipboard_share 事件实时广播
	sseCtx, sseCancel := context.WithCancel(context.Background())
	defer sseCancel()
	sseReq := httptest.NewRequest(http.MethodGet, "http://127.0.0.1:8976/api/v1/events", nil).WithContext(sseCtx)
	sseReq.Host = "127.0.0.1:8976"
	ssePW := newPipeResponseWriter()
	defer ssePW.pr.Close()
	sseDone := make(chan struct{})
	go func() {
		defer close(sseDone)
		defer ssePW.pw.Close()
		h.ServeHTTP(ssePW, sseReq)
	}()

	// 等待 ready 事件确保已订阅
	sseReader := bufio.NewReader(ssePW.pr)
	readyLine, err := sseReader.ReadString('\n')
	if err != nil || !strings.Contains(readyLine, "event: ready") {
		t.Fatalf("expected SSE ready event, got %q err=%v", readyLine, err)
	}
	_, _ = sseReader.ReadString('\n')
	_, _ = sseReader.ReadString('\n')

	// 首次命中：应预解析、缓存、广播 SSE 与触发后台轻通知
	clipRec := doAPIReq(t, h, http.MethodPost, "/api/v1/desktop/clipboard", map[string]any{"text": shareText}, true)
	if clipRec.Code != http.StatusOK || !strings.Contains(clipRec.Body.String(), `"triggered":true`) || !strings.Contains(clipRec.Body.String(), "movie.mp4") {
		t.Fatalf("clipboard parse unexpected: %d %s", clipRec.Code, clipRec.Body.String())
	}

	// 校验 SSE 收到 clipboard_share 事件
	sawClipSSE := false
	for i := 0; i < 16; i++ {
		line, rerr := sseReader.ReadString('\n')
		if rerr != nil {
			break
		}
		if strings.Contains(line, "event: clipboard_share") {
			sawClipSSE = true
			break
		}
	}
	sseCancel()
	_ = ssePW.pr.Close()
	<-sseDone
	if !sawClipSSE {
		t.Fatal("expected SSE stream to emit clipboard_share event")
	}

	// 同 kind:share_id 二次复制应去重（triggered == false）
	if _, ok := app.ProcessClipboardText(context.Background(), shareText); ok {
		t.Fatal("duplicate clipboard share should be deduplicated")
	}

	// GET /api/v1/desktop/clipboard/latest 应返回缓存目录
	latestRec := doAPIReq(t, h, http.MethodGet, "/api/v1/desktop/clipboard/latest", nil, false)
	if latestRec.Code != http.StatusOK || !strings.Contains(latestRec.Body.String(), "movie.mp4") {
		t.Fatalf("clipboard latest unexpected: %d %s", latestRec.Code, latestRec.Body.String())
	}

	// 校验后台轻通知文案
	notifiedMu.Lock()
	gotNotified := append([]string(nil), notified...)
	notifiedMu.Unlock()
	if len(gotNotified) != 1 || !strings.Contains(gotNotified[0], "已解析 夸克网盘 分享 · 共 2 项") {
		t.Fatalf("unexpected desktop notifications: %v", gotNotified)
	}

	// 关闭再重新开启剪贴板自动解析 -> 去重记忆应被清空，同链接可再次触发
	_ = doAPIReq(t, h, http.MethodPut, "/api/v1/settings", map[string]any{"clipboard_auto_parse": false}, true)
	_ = doAPIReq(t, h, http.MethodPut, "/api/v1/settings", map[string]any{"clipboard_auto_parse": true}, true)
	if res, ok := app.ProcessClipboardText(context.Background(), shareText); !ok || res == nil || len(res.Items) != 2 {
		t.Fatalf("expected re-trigger after toggle reset, ok=%v res=%+v", ok, res)
	}

	// 4) 校验 WebUI 包含桌面窗口设置卡片与剪贴板联动标记
	htmlBody := doAPIReq(t, h, http.MethodGet, "/", nil, false).Body.String()
	jsBody := doAPIReq(t, h, http.MethodGet, "/assets/app.js", nil, false).Body.String()
	for _, needle := range []string{"card-window-settings", "set-clipboard-auto", "close-action-picker"} {
		if !strings.Contains(htmlBody, needle) {
			t.Fatalf("index.html missing desktop settings element %q", needle)
		}
	}
	for _, needle := range []string{"clipboard_share", "drag-main", "drag-mini", "__geziOnShowMain"} {
		if !strings.Contains(jsBody, needle) {
			t.Fatalf("app.js missing desktop integration marker %q", needle)
		}
	}
}

type pipeResponseWriter struct {
	hdr http.Header
	pr  *io.PipeReader
	pw  *io.PipeWriter
}

func newPipeResponseWriter() *pipeResponseWriter {
	pr, pw := io.Pipe()
	return &pipeResponseWriter{hdr: make(http.Header), pr: pr, pw: pw}
}

func (p *pipeResponseWriter) Header() http.Header         { return p.hdr }
func (p *pipeResponseWriter) WriteHeader(int)             {}
func (p *pipeResponseWriter) Write(b []byte) (int, error) { return p.pw.Write(b) }
func (p *pipeResponseWriter) Flush()                      {}

type memPipeListener struct {
	ch     chan net.Conn
	closed chan struct{}
	once   sync.Once
}

func newMemPipeListener() *memPipeListener {
	return &memPipeListener{
		ch:     make(chan net.Conn, 8),
		closed: make(chan struct{}),
	}
}

func (l *memPipeListener) DialContext(ctx context.Context, _, _ string) (net.Conn, error) {
	c1, c2 := net.Pipe()
	select {
	case l.ch <- c2:
		return c1, nil
	case <-l.closed:
		_ = c1.Close()
		_ = c2.Close()
		return nil, net.ErrClosed
	case <-ctx.Done():
		_ = c1.Close()
		_ = c2.Close()
		return nil, ctx.Err()
	}
}

func (l *memPipeListener) Accept() (net.Conn, error) {
	select {
	case c := <-l.ch:
		return c, nil
	case <-l.closed:
		return nil, net.ErrClosed
	}
}

func (l *memPipeListener) Close() error {
	l.once.Do(func() { close(l.closed) })
	return nil
}

func (l *memPipeListener) Addr() net.Addr {
	return &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 8976}
}

func TestServerShutdownWithActiveSSEStreamIsInstant(t *testing.T) {
	dataDir := t.TempDir()
	app, err := server.NewAppService(server.AppConfig{
		Version:           "2.4.4",
		DataDir:           dataDir,
		DisableSleepGuard: true,
		DisableKeepAlive:  true,
		DisableMoov:       true,
	})
	if err != nil {
		t.Fatalf("NewAppService: %v", err)
	}

	srv := server.NewHTTPServer(app)
	srv.SetLoopbackOnly(true)

	ln := newMemPipeListener()
	httpSrv := &http.Server{Handler: srv.Handler()}
	serveDone := make(chan struct{})
	go func() {
		defer close(serveDone)
		_ = httpSrv.Serve(ln)
	}()

	tr := &http.Transport{DialContext: ln.DialContext}
	defer tr.CloseIdleConnections()
	client := &http.Client{Transport: tr}

	// 模拟桌面端 mainWebView 与 miniWebView 同时持有两条活跃 SSE 长连接（持续读取等待事件）
	resps := make([]*http.Response, 2)
	var drainWG sync.WaitGroup
	for i := range resps {
		resp, err := client.Get("http://127.0.0.1:8976/api/v1/events")
		if err != nil {
			t.Fatalf("open SSE stream #%d: %v", i, err)
		}
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("SSE stream #%d status = %d", i, resp.StatusCode)
		}
		rd := bufio.NewReader(resp.Body)
		line, err := rd.ReadString('\n')
		if err != nil || !strings.Contains(line, "event: ready") {
			t.Fatalf("SSE stream #%d expected ready event, got %q err=%v", i, line, err)
		}
		resps[i] = resp
		drainWG.Add(1)
		go func(r *bufio.Reader, body io.ReadCloser) {
			defer drainWG.Done()
			_, _ = io.Copy(io.Discard, r)
			_ = body.Close()
		}(rd, resp.Body)
	}

	// 先调 BeginShutdown 主动结束所有在途 SSE，再调 httpSrv.Shutdown 应在 < 200ms 内完成
	start := time.Now()
	app.BeginShutdown()
	app.BeginShutdown() // 验证幂等不 panic

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if err := httpSrv.Shutdown(ctx); err != nil {
		t.Fatalf("httpSrv.Shutdown failed: %v", err)
	}
	drainWG.Wait()
	elapsed := time.Since(start)
	if elapsed >= 200*time.Millisecond {
		t.Fatalf("httpSrv.Shutdown with active SSE streams took %v, want < 200ms", elapsed)
	}

	app.Shutdown(ctx)
	<-serveDone
}
