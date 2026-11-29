package gezi_tests

import (
	"bufio"
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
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
	"gezi/provider/aliyun"
	"gezi/provider/quark"
	"gezi/provider/uc"
	"gezi/provider/xunlei"
	"gezi/server"
)

func serveRangeBytes(w http.ResponseWriter, r *http.Request, data []byte) {
	if r.Method == http.MethodHead {
		w.Header().Set("Content-Length", strconv.Itoa(len(data)))
		w.Header().Set("Accept-Ranges", "bytes")
		w.WriteHeader(http.StatusOK)
		return
	}
	rng := r.Header.Get("Range")
	if strings.HasPrefix(rng, "bytes=") {
		parts := strings.Split(strings.TrimPrefix(rng, "bytes="), "-")
		start, _ := strconv.Atoi(parts[0])
		end := len(data) - 1
		if len(parts) > 1 && parts[1] != "" {
			if e, err := strconv.Atoi(parts[1]); err == nil && e < len(data) {
				end = e
			}
		}
		if start < 0 || start > end || start >= len(data) {
			w.WriteHeader(http.StatusRequestedRangeNotSatisfiable)
			return
		}
		slice := data[start : end+1]
		w.Header().Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", start, end, len(data)))
		w.Header().Set("Content-Length", strconv.Itoa(len(slice)))
		w.WriteHeader(http.StatusPartialContent)
		_, _ = w.Write(slice)
		return
	}
	w.Header().Set("Content-Length", strconv.Itoa(len(data)))
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(data)
}

func TestFourPanServerEndToEndAccountsShareDriveDownloadSSEExportCleanupAndSettings(t *testing.T) {
	dataDir := t.TempDir()

	payloadQuark := bytes.Repeat([]byte("QUARK-FAST-STREAM-"), 12*1024)
	payloadUC := bytes.Repeat([]byte("UC-TRANSFER-FREE-"), 12*1024)
	payloadAli := bytes.Repeat([]byte("ALIYUN-OSS-REFERER-"), 12*1024)
	payloadAliBackup := bytes.Repeat([]byte("ALIYUN-BACKUP-DRIVE-"), 8*1024)
	payloadXL := bytes.Repeat([]byte("XUNLEI-10X-BOOST-"), 12*1024)
	xlAppJWT := makeFakeJWT(map[string]any{"aud": xunlei.AppClientID, "sub": "xl_uid_e2e"})

	var (
		mu             sync.Mutex
		aliTrashIDs    []string
		xlDeletedIDs   []string
		cdnCheckedAli  atomic.Bool
		cdnCheckedXL   atomic.Bool
		cdnCheckedUC   atomic.Bool
		cdnCheckedQrk  atomic.Bool
		aliQRPollCount atomic.Int32
		upstreamURL    string
	)

	// 统一内存 TLS 上游（通过路径前缀 /cdn /quark /uc /ali /xl 路由，无需本地 TCP 端口）
	upstreamHandler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		// ---- CDN 数据面（严格校验各网盘下载请求头铁律） ----
		case strings.HasPrefix(r.URL.Path, "/cdn/"):
			switch r.URL.Path {
			case "/cdn/quark.bin":
				if !strings.Contains(r.Header.Get("Cookie"), "__puus=q_puus_1") {
					t.Errorf("quark CDN missing __puus cookie, got %q", r.Header.Get("Cookie"))
				}
				cdnCheckedQrk.Store(true)
				serveRangeBytes(w, r, payloadQuark)
			case "/cdn/uc.bin":
				ck := r.Header.Get("Cookie")
				if !strings.Contains(ck, "__pus=uc_pus_1") || !strings.Contains(ck, "__puus=uc_puus_1") {
					t.Errorf("uc CDN missing __pus/__puus cookie, got %q", ck)
				}
				cdnCheckedUC.Store(true)
				serveRangeBytes(w, r, payloadUC)
			case "/cdn/aliyun.bin":
				if r.Header.Get("Referer") != "https://www.alipan.com/" {
					t.Errorf("aliyun OSS CDN MUST send Referer https://www.alipan.com/, got %q", r.Header.Get("Referer"))
				}
				if r.Header.Get("Cookie") != "" {
					t.Errorf("aliyun OSS CDN must NOT send Cookie, got %q", r.Header.Get("Cookie"))
				}
				cdnCheckedAli.Store(true)
				serveRangeBytes(w, r, payloadAli)
			case "/cdn/aliyun-backup.bin":
				if r.Header.Get("Referer") != "https://www.alipan.com/" {
					t.Errorf("aliyun backup CDN missing alipan.com Referer")
				}
				serveRangeBytes(w, r, payloadAliBackup)
			case "/cdn/xunlei.bin":
				for _, h := range []string{"Sec-Ch-Ua", "Sec-Ch-Ua-Mobile", "Sec-Ch-Ua-Platform"} {
					if r.Header.Get(h) != "" {
						t.Errorf("xunlei CDN must NOT send %s", h)
					}
				}
				if r.Header.Get("Cookie") != "" {
					t.Errorf("xunlei CDN must NOT send Cookie")
				}
				cdnCheckedXL.Store(true)
				serveRangeBytes(w, r, payloadXL)
			default:
				http.NotFound(w, r)
			}

		// ---- 夸克上游 ----
		case strings.HasPrefix(r.URL.Path, "/quark"):
			w.Header().Set("Content-Type", "application/json")
			p := strings.TrimPrefix(r.URL.Path, "/quark")
			switch p {
			case "/account/info":
				_ = json.NewEncoder(w).Encode(map[string]any{
					"data": map[string]any{"nickname": "夸克主力", "id": "q_uid_1"},
				})
			case "/1/clouddrive/member":
				_ = json.NewEncoder(w).Encode(map[string]any{
					"status": 200, "code": 0,
					"data": map[string]any{"total_capacity": 1000000, "use_capacity": 200000},
				})
			case "/1/clouddrive/share/sharepage/token":
				_ = json.NewEncoder(w).Encode(map[string]any{
					"status": 200, "code": 0,
					"data": map[string]any{"stoken": "q_stoken_1"},
				})
			case "/1/clouddrive/share/sharepage/detail":
				_ = json.NewEncoder(w).Encode(map[string]any{
					"status": 200, "code": 0,
					"data": map[string]any{
						"list": []map[string]any{
							{"fid": "qf_1", "file_name": "quark_small.bin", "size": len(payloadQuark), "file": true, "share_fid_token": "qtok_1"},
						},
					},
				})
			case "/1/clouddrive/file/download":
				_ = json.NewEncoder(w).Encode(map[string]any{
					"status": 200, "code": 0,
					"data": []map[string]any{
						{"fid": "qf_1", "download_url": upstreamURL + "/cdn/quark.bin", "size": len(payloadQuark)},
					},
				})
			case "/1/clouddrive/file/sort":
				_ = json.NewEncoder(w).Encode(map[string]any{
					"status": 200, "code": 0,
					"data": map[string]any{
						"list": []map[string]any{
							{"fid": "q_own_1", "file_name": "quark_own.txt", "size": 128, "file": true},
						},
					},
				})
			default:
				_ = json.NewEncoder(w).Encode(map[string]any{"status": 200, "code": 0, "data": map[string]any{}})
			}

		// ---- UC 上游 ----
		case strings.HasPrefix(r.URL.Path, "/uc"):
			w.Header().Set("Content-Type", "application/json")
			p := strings.TrimPrefix(r.URL.Path, "/uc")
			switch p {
			case "/account/info":
				_ = json.NewEncoder(w).Encode(map[string]any{
					"data": map[string]any{"nickname": "UC极速号", "id": "uc_uid_1"},
				})
			case "/1/clouddrive/member":
				_ = json.NewEncoder(w).Encode(map[string]any{
					"status": 200, "code": 0,
					"data": map[string]any{"total_capacity": 2000000, "use_capacity": 400000},
				})
			case "/1/clouddrive/share/sharepage/token":
				_ = json.NewEncoder(w).Encode(map[string]any{
					"status": 200, "code": 0,
					"data": map[string]any{"stoken": "uc_stoken_1"},
				})
			case "/1/clouddrive/share/sharepage/v2/detail":
				if r.Method != http.MethodPost {
					w.WriteHeader(http.StatusMethodNotAllowed)
					return
				}
				_ = json.NewEncoder(w).Encode(map[string]any{
					"status": 200, "code": 0,
					"data": map[string]any{
						"list": []map[string]any{
							{"fid": "ucf_1", "file_name": "uc_free.bin", "size": len(payloadUC), "file": true, "share_fid_token": "uctok_1"},
						},
					},
				})
			case "/1/clouddrive/file/download":
				_ = json.NewEncoder(w).Encode(map[string]any{
					"status": 200, "code": 0,
					"data": []map[string]any{
						{"fid": "ucf_1", "download_url": upstreamURL + "/cdn/uc.bin", "size": len(payloadUC)},
					},
				})
			case "/1/clouddrive/file/sort":
				_ = json.NewEncoder(w).Encode(map[string]any{
					"status": 200, "code": 0,
					"data": map[string]any{
						"list": []map[string]any{
							{"fid": "uc_own_1", "file_name": "uc_own.mkv", "size": 512, "file": true},
						},
					},
				})
			default:
				_ = json.NewEncoder(w).Encode(map[string]any{"status": 200, "code": 0, "data": map[string]any{}})
			}

		// ---- 阿里云盘上游 ----
		case strings.HasPrefix(r.URL.Path, "/ali"):
			w.Header().Set("Content-Type", "application/json")
			p := strings.TrimPrefix(r.URL.Path, "/ali")
			switch p {
			case aliyun.QRGeneratePath:
				_ = json.NewEncoder(w).Encode(map[string]any{
					"content": map[string]any{
						"data": map[string]any{
							"codeContent": "https://www.alipan.com/qr/login-test",
							"t":           "ali_t_1",
							"ck":          "ali_ck_1",
						},
					},
				})
			case aliyun.QRQueryPath:
				n := aliQRPollCount.Add(1)
				if n == 1 {
					_ = json.NewEncoder(w).Encode(map[string]any{
						"content": map[string]any{"data": map[string]any{"qrCodeStatus": "SCANED"}},
					})
					return
				}
				bizJSON, _ := json.Marshal(map[string]any{
					"pds_login_result": map[string]any{
						"refreshToken": "ali_rt_qr_1",
						"accessToken":  "ali_at_qr_1",
						"userId":       "ali_uid_1",
						"nickName":     "阿里扫码侠",
					},
				})
				_ = json.NewEncoder(w).Encode(map[string]any{
					"content": map[string]any{
						"data": map[string]any{
							"qrCodeStatus": "CONFIRMED",
							"bizExt":       base64.StdEncoding.EncodeToString(bizJSON),
						},
					},
				})
			case aliyun.OpenOAuthTokenPath, aliyun.LegacyOAuthTokenPath:
				_ = json.NewEncoder(w).Encode(map[string]any{
					"access_token":  "ali_at_fresh_1",
					"refresh_token": "ali_rt_rotated_1",
					"expires_in":    7200,
					"user_id":       "ali_uid_1",
				})
			case aliyun.UserGetPath:
				_ = json.NewEncoder(w).Encode(map[string]any{
					"user_id":           "ali_uid_1",
					"nick_name":         "阿里扫码侠",
					"default_drive_id":  "ali_backup_drive",
					"resource_drive_id": "ali_resource_drive",
				})
			case aliyun.DeviceSessionPath:
				_ = json.NewEncoder(w).Encode(map[string]any{"result": true})
			case aliyun.SpaceInfoPath:
				_ = json.NewEncoder(w).Encode(map[string]any{
					"personal_space_info": map[string]any{"used_size": 300000, "total_size": 3000000},
				})
			case aliyun.ShareTokenPath:
				_ = json.NewEncoder(w).Encode(map[string]any{"share_token": "ali_stoken_1"})
			case aliyun.ShareFileListPath:
				_ = json.NewEncoder(w).Encode(map[string]any{
					"items": []map[string]any{
						{"file_id": "af_1", "name": "aliyun_movie.bin", "size": len(payloadAli), "type": "file"},
					},
				})
			case aliyun.ShareDownloadURLPath:
				// 模拟免转存 410，触发自动降级转存 /GeZi/t_xxx 并终态清理
				w.WriteHeader(http.StatusGone)
				_ = json.NewEncoder(w).Encode(map[string]any{"code": "Gone", "message": "share download disabled"})
			case aliyun.FileCreateWithFoldersPath:
				var body map[string]any
				_ = json.NewDecoder(r.Body).Decode(&body)
				if body["name"] == "GeZi" {
					_ = json.NewEncoder(w).Encode(map[string]any{"file_id": "ali_gezi_root"})
				} else {
					_ = json.NewEncoder(w).Encode(map[string]any{"file_id": "ali_tmp_sub_1"})
				}
			case aliyun.BatchPath:
				_ = json.NewEncoder(w).Encode(map[string]any{
					"responses": []map[string]any{
						{"id": "0", "status": 201, "body": map[string]any{"file_id": "ali_copied_file_1"}},
					},
				})
			case aliyun.OwnFileListPath:
				var body map[string]any
				_ = json.NewDecoder(r.Body).Decode(&body)
				switch {
				case body["parent_file_id"] == "ali_tmp_sub_1":
					_ = json.NewEncoder(w).Encode(map[string]any{
						"items": []map[string]any{
							{"file_id": "ali_copied_file_1", "name": "aliyun_movie.bin", "size": len(payloadAli), "type": "file"},
						},
					})
				case body["drive_id"] == "ali_backup_drive":
					_ = json.NewEncoder(w).Encode(map[string]any{
						"items": []map[string]any{
							{"file_id": "ali_bak_file_1", "name": "backup_photo.bin", "size": len(payloadAliBackup), "type": "file"},
						},
					})
				default:
					_ = json.NewEncoder(w).Encode(map[string]any{
						"items": []map[string]any{
							{"file_id": "ali_gezi_root", "name": "GeZi", "type": "folder"},
							{"file_id": "ali_res_file_1", "name": "resource_doc.pdf", "size": 1024, "type": "file"},
						},
					})
				}
			case aliyun.OwnDownloadURLPath:
				var body map[string]any
				_ = json.NewDecoder(r.Body).Decode(&body)
				if body["drive_id"] == "ali_backup_drive" {
					_ = json.NewEncoder(w).Encode(map[string]any{"url": upstreamURL + "/cdn/aliyun-backup.bin"})
					return
				}
				_ = json.NewEncoder(w).Encode(map[string]any{"url": upstreamURL + "/cdn/aliyun.bin"})
			case aliyun.RecyclebinTrashPath:
				var body map[string]any
				_ = json.NewDecoder(r.Body).Decode(&body)
				mu.Lock()
				aliTrashIDs = append(aliTrashIDs, fmt.Sprint(body["file_id"]))
				mu.Unlock()
				w.WriteHeader(http.StatusNoContent)
			default:
				http.NotFound(w, r)
			}

		// ---- 迅雷上游 ----
		case strings.HasPrefix(r.URL.Path, "/xl"):
			w.Header().Set("Content-Type", "application/json")
			p := strings.TrimPrefix(r.URL.Path, "/xl")
			switch p {
			case xunlei.SendSMSPath:
				var body map[string]any
				_ = json.NewDecoder(r.Body).Decode(&body)
				if body["mobile"] == "13900001007" {
					_ = json.NewEncoder(w).Encode(map[string]any{"errorCode": "1007", "error": "review_panel"})
					return
				}
				_ = json.NewEncoder(w).Encode(map[string]any{"errorCode": "0", "creditkey": "ck_e2e", "token": "st_e2e"})
			case xunlei.SMSLoginPath:
				_ = json.NewEncoder(w).Encode(map[string]any{"errorCode": "0", "sessionID": "xl_sess_1", "userID": "xl_uid_e2e", "nickName": "迅雷极速号"})
			case xunlei.PasswordPath:
				_ = json.NewEncoder(w).Encode(map[string]any{"errorCode": "0", "sessionID": "xl_sess_2", "userID": "xl_uid_pwd", "nickName": "迅雷密码号"})
			case xunlei.CaptchaInitPath:
				_ = json.NewEncoder(w).Encode(map[string]any{"captcha_token": "xl_cap_e2e"})
			case xunlei.SigninTokenPath:
				_ = json.NewEncoder(w).Encode(map[string]any{"access_token": xlAppJWT, "refresh_token": "xl_rt_e2e"})
			case xunlei.AboutPath:
				_ = json.NewEncoder(w).Encode(map[string]any{
					"user":  map[string]any{"name": "迅雷极速号", "id": "xl_uid_e2e"},
					"quota": map[string]any{"limit": "4000000", "usage": "500000"},
				})
			case xunlei.FilesPath:
				if r.Method == http.MethodGet {
					_ = json.NewEncoder(w).Encode(map[string]any{
						"files": []map[string]any{
							{"id": "xl_gezi_dir", "name": "GeZi", "kind": "drive#folder"},
							{"id": "xl_own_1", "name": "xunlei_own.iso", "kind": "drive#file", "size": "2048"},
						},
					})
					return
				}
				_ = json.NewEncoder(w).Encode(map[string]any{"file": map[string]any{"id": "xl_gezi_dir"}})
			case xunlei.ShareRootPath:
				_ = json.NewEncoder(w).Encode(map[string]any{
					"share_status":    "OK",
					"pass_code_token": "xl_pct_1",
					"files": []map[string]any{
						{"id": "xlf_1", "name": "xunlei_boost.bin", "kind": "drive#file", "size": strconv.Itoa(len(payloadXL))},
					},
				})
			case xunlei.ShareRestorePath:
				_ = json.NewEncoder(w).Encode(map[string]any{
					"params": map[string]any{"trace_file_ids": `{"xlf_1":"xl_stored_1"}`},
				})
			case xunlei.FilesPath + "/xl_stored_1":
				_ = json.NewEncoder(w).Encode(map[string]any{
					"id":               "xl_stored_1",
					"name":             "xunlei_boost.bin",
					"size":             strconv.Itoa(len(payloadXL)),
					"web_content_link": upstreamURL + "/cdn/xunlei.bin",
				})
			case xunlei.BatchDeletePath:
				var body struct {
					IDs []string `json:"ids"`
				}
				_ = json.NewDecoder(r.Body).Decode(&body)
				mu.Lock()
				xlDeletedIDs = append(xlDeletedIDs, body.IDs...)
				mu.Unlock()
				_ = json.NewEncoder(w).Encode(map[string]any{"task_id": "del_xl"})
			default:
				http.NotFound(w, r)
			}

		default:
			http.NotFound(w, r)
		}
	})

	upstreamSrv, _, tr := newMemTLSServer(upstreamHandler)
	upstreamURL = upstreamSrv.URL
	defer func() {
		tr.CloseIdleConnections()
		upstreamSrv.Close()
	}()

	app, err := server.NewAppService(server.AppConfig{
		Version:   "2.0.0-test",
		DataDir:   dataDir,
		Transport: tr,
		QuarkOpts: quark.ClientOptions{
			APIBase:     upstreamURL + "/quark",
			AccountURL:  upstreamURL + "/quark/account/info",
			MinInterval: time.Millisecond,
		},
		UCOpts: uc.ClientOptions{
			APIBase:     upstreamURL + "/uc",
			AccountURL:  upstreamURL + "/uc/account/info",
			MinInterval: time.Millisecond,
		},
		AliyunOpts: aliyun.ClientOptions{
			APIBase:           upstreamURL + "/ali",
			AuthBase:          upstreamURL + "/ali",
			OpenAuthBase:      upstreamURL + "/ali",
			UserBase:          upstreamURL + "/ali",
			AsyncPollInterval: 5 * time.Millisecond,
			SavePollInterval:  5 * time.Millisecond,
		},
		AliyunQRConfig: aliyun.QRLoginConfig{PassportBase: upstreamURL + "/ali"},
		XunleiOpts: xunlei.ClientOptions{
			APIBase:             upstreamURL + "/xl",
			AuthBase:            upstreamURL + "/xl",
			RestorePollInterval: 5 * time.Millisecond,
		},
		XunleiLoginConfig: xunlei.LoginConfig{AuthBase: upstreamURL + "/xl"},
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

	// ---------------- A. 四网盘登录（Quark Cookie / UC Cookie / Aliyun QR / Xunlei SMS + WindControl） ----------------

	qImp := doAPIReq(t, h, http.MethodPost, "/api/v1/accounts/cookie", map[string]any{
		"kind": "quark", "cookie": "__pus=q_pus_1; __puus=q_puus_1",
	}, true)
	if qImp.Code != http.StatusOK {
		t.Fatalf("quark cookie import failed: %d %s", qImp.Code, qImp.Body.String())
	}

	ucImp := doAPIReq(t, h, http.MethodPost, "/api/v1/accounts/cookie", map[string]any{
		"kind": "uc", "cookie": "__pus=uc_pus_1; __puus=uc_puus_1; ctoken=uc_csrf_1",
	}, true)
	if ucImp.Code != http.StatusOK {
		t.Fatalf("uc cookie import failed: %d %s", ucImp.Code, ucImp.Body.String())
	}

	// Aliyun 官方网页扫码登录（Start -> Poll SCANED -> Poll CONFIRMED）
	aliQRStart := doAPIReq(t, h, http.MethodPost, "/api/v1/accounts/qr/start", map[string]any{"kind": "aliyun"}, true)
	if aliQRStart.Code != http.StatusOK {
		t.Fatalf("aliyun qr start failed: %d %s", aliQRStart.Code, aliQRStart.Body.String())
	}
	var qrStartObj map[string]any
	_ = json.Unmarshal(aliQRStart.Body.Bytes(), &qrStartObj)
	aliSID := fmt.Sprint(qrStartObj["session_id"])
	if !strings.Contains(fmt.Sprint(qrStartObj["qr_svg"]), "<svg") {
		t.Fatalf("aliyun qr start missing inline svg")
	}
	p1 := doAPIReq(t, h, http.MethodGet, "/api/v1/accounts/qr/poll?session_id="+aliSID, nil, false)
	if p1.Code != http.StatusOK || !strings.Contains(p1.Body.String(), "scanned_wait_confirm") {
		t.Fatalf("aliyun qr poll #1 unexpected: %d %s", p1.Code, p1.Body.String())
	}
	p2 := doAPIReq(t, h, http.MethodGet, "/api/v1/accounts/qr/poll?session_id="+aliSID, nil, false)
	if p2.Code != http.StatusOK || !strings.Contains(p2.Body.String(), `"logged_in":true`) {
		t.Fatalf("aliyun qr poll #2 unexpected: %d %s", p2.Code, p2.Body.String())
	}

	// Xunlei 短信风控挑战 -> 403 verification_required: true
	xlRisk := doAPIReq(t, h, http.MethodPost, "/api/v1/accounts/xunlei/sms/send", map[string]any{"mobile": "13900001007"}, true)
	if xlRisk.Code != http.StatusForbidden || !strings.Contains(xlRisk.Body.String(), `"verification_required":true`) {
		t.Fatalf("expected 403 verification_required on 1007, got %d %s", xlRisk.Code, xlRisk.Body.String())
	}

	// Xunlei 短信两步登录成功
	xlSend := doAPIReq(t, h, http.MethodPost, "/api/v1/accounts/xunlei/sms/send", map[string]any{"mobile": "13800138000"}, true)
	if xlSend.Code != http.StatusOK {
		t.Fatalf("xunlei sms send failed: %d %s", xlSend.Code, xlSend.Body.String())
	}
	var xlSendObj map[string]any
	_ = json.Unmarshal(xlSend.Body.Bytes(), &xlSendObj)
	xlVerify := doAPIReq(t, h, http.MethodPost, "/api/v1/accounts/xunlei/sms/verify", map[string]any{
		"session_id": xlSendObj["session_id"],
		"code":       "654321",
	}, true)
	if xlVerify.Code != http.StatusOK {
		t.Fatalf("xunlei sms verify failed: %d %s", xlVerify.Code, xlVerify.Body.String())
	}

	// 校验 Bootstrap 聚合四网盘账号状态 + 物理隔离目录 + 0600 权限
	bootRec := doAPIReq(t, h, http.MethodGet, "/api/v1/bootstrap", nil, false)
	if bootRec.Code != http.StatusOK {
		t.Fatalf("bootstrap failed: %d", bootRec.Code)
	}
	var boot map[string]any
	_ = json.Unmarshal(bootRec.Body.Bytes(), &boot)
	byPan, _ := boot["accounts_by_pan"].(map[string]any)
	for _, k := range []string{"quark", "uc", "aliyun", "xunlei"} {
		entry, _ := byPan[k].(map[string]any)
		if entry == nil || entry["primary"] == nil {
			t.Fatalf("bootstrap accounts_by_pan[%s] missing primary account", k)
		}
		dir := filepath.Join(dataDir, "accounts", k)
		files, err := os.ReadDir(dir)
		if err != nil || len(files) == 0 {
			t.Fatalf("expected encrypted account file in %s", dir)
		}
		info, _ := files[0].Info()
		if info.Mode().Perm() != 0o600 {
			t.Fatalf("account file %s perm = %o, want 0600", files[0].Name(), info.Mode().Perm())
		}
	}

	// 验证迅雷凭据导出为 xlrec: 格式
	xlExp := doAPIReq(t, h, http.MethodPost, "/api/v1/accounts/export", map[string]any{
		"kind": "xunlei", "key": "xl_uid_e2e",
	}, true)
	if xlExp.Code != http.StatusOK || !strings.Contains(xlExp.Body.String(), "xlrec:") {
		t.Fatalf("xunlei export unexpected: %d %s", xlExp.Code, xlExp.Body.String())
	}

	// ---------------- B. 内存 TLS SSE 事件流，完成四网盘分享解析 -> 真实分片下载 -> 终态清理 ----------------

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
		Timeout: 10 * time.Second,
	})
	if err != nil {
		t.Fatalf("open SSE stream: %v", err)
	}
	defer sseResp.Body.Close()

	completedIDs := make(chan string, 16)
	go func() {
		sc := bufio.NewScanner(sseResp.Body)
		sc.Buffer(make([]byte, 0, 64*1024), 512*1024)
		for sc.Scan() {
			line := sc.Text()
			if strings.HasPrefix(line, "data: ") {
				var ev engine.TaskEvent
				if json.Unmarshal([]byte(strings.TrimPrefix(line, "data: ")), &ev) == nil {
					if ev.Task.State == engine.StateCompleted && ev.Task.ID != "" {
						completedIDs <- ev.Task.ID
					}
				}
			}
		}
	}()

	type shareCase struct {
		name     string
		url      string
		mode     string
		wantData []byte
	}
	shareCases := []shareCase{
		{"quark", "https://pan.quark.cn/s/qshare123456", "auto", payloadQuark},
		{"uc", "https://drive.uc.cn/s/ucshare123456", "transfer_free", payloadUC},
		{"aliyun", "https://www.alipan.com/s/alishare123", "auto", payloadAli},
		{"xunlei", "https://pan.xunlei.com/s/xlshare123456", "auto", payloadXL},
	}

	taskExpected := make(map[string]struct {
		dest string
		data []byte
	})

	for _, sc := range shareCases {
		parseRec := doAPIReq(t, h, http.MethodPost, "/api/v1/share/parse", map[string]any{"text": sc.url}, true)
		if parseRec.Code != http.StatusOK {
			t.Fatalf("[%s] share parse failed: %d %s", sc.name, parseRec.Code, parseRec.Body.String())
		}
		var parsed struct {
			Ref    provider.ShareRef    `json:"ref"`
			Stoken string               `json:"stoken"`
			Items  []provider.FileEntry `json:"items"`
		}
		if err := json.Unmarshal(parseRec.Body.Bytes(), &parsed); err != nil || len(parsed.Items) != 1 {
			t.Fatalf("[%s] unexpected parsed share: %+v err=%v", sc.name, parsed, err)
		}

		// 迅雷额外验证：transfer_free 必须被友好拒绝 (HTTP 400)
		if sc.name == "xunlei" {
			rej := doAPIReq(t, h, http.MethodPost, "/api/v1/share/download", map[string]any{
				"ref": parsed.Ref, "entries": parsed.Items, "mode": "transfer_free",
			}, true)
			if rej.Code != http.StatusBadRequest {
				t.Fatalf("xunlei transfer_free must return 400, got %d", rej.Code)
			}
		}

		dlRec := doAPIReq(t, h, http.MethodPost, "/api/v1/share/download", map[string]any{
			"ref": parsed.Ref, "stoken": parsed.Stoken, "entries": parsed.Items, "mode": sc.mode,
		}, true)
		if dlRec.Code != http.StatusOK {
			t.Fatalf("[%s] share download enqueue failed: %d %s", sc.name, dlRec.Code, dlRec.Body.String())
		}
		var dlRes struct {
			Tasks []engine.TaskRecord `json:"tasks"`
		}
		_ = json.Unmarshal(dlRec.Body.Bytes(), &dlRes)
		if len(dlRes.Tasks) != 1 {
			t.Fatalf("[%s] expected 1 task, got %d", sc.name, len(dlRes.Tasks))
		}
		taskExpected[dlRes.Tasks[0].ID] = struct {
			dest string
			data []byte
		}{dest: dlRes.Tasks[0].Dest, data: sc.wantData}
	}

	doneSet := make(map[string]bool)
	deadline := time.After(15 * time.Second)
	for len(doneSet) < len(taskExpected) {
		select {
		case tid := <-completedIDs:
			if _, ok := taskExpected[tid]; ok {
				doneSet[tid] = true
			}
		case <-deadline:
			t.Fatalf("timed out waiting for all 4 pan tasks to complete (done=%d/%d)", len(doneSet), len(taskExpected))
		}
	}

	for tid, exp := range taskExpected {
		got, err := os.ReadFile(exp.dest)
		if err != nil {
			t.Fatalf("read downloaded file for task %s: %v", tid, err)
		}
		if !bytes.Equal(got, exp.data) {
			t.Fatalf("downloaded bytes mismatch for task %s (got %d, want %d)", tid, len(got), len(exp.data))
		}
	}
	if !cdnCheckedQrk.Load() || !cdnCheckedUC.Load() || !cdnCheckedAli.Load() || !cdnCheckedXL.Load() {
		t.Fatalf("not all 4 pan CDNs were hit: q=%v uc=%v ali=%v xl=%v",
			cdnCheckedQrk.Load(), cdnCheckedUC.Load(), cdnCheckedAli.Load(), cdnCheckedXL.Load())
	}

	cleanDeadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(cleanDeadline) {
		mu.Lock()
		okClean := len(aliTrashIDs) > 0 && len(xlDeletedIDs) > 0
		mu.Unlock()
		if okClean {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	mu.Lock()
	if len(aliTrashIDs) == 0 || aliTrashIDs[0] != "ali_tmp_sub_1" {
		t.Fatalf("expected aliyun terminal cleanup of ali_tmp_sub_1, got %v", aliTrashIDs)
	}
	if len(xlDeletedIDs) == 0 || xlDeletedIDs[0] != "xl_stored_1" {
		t.Fatalf("expected xunlei terminal cleanup of xl_stored_1, got %v", xlDeletedIDs)
	}
	mu.Unlock()

	// ---------------- C. 四网盘「我的网盘」+ 阿里云盘资源库/备份盘切换 + 导出直链 ----------------

	for _, kind := range []string{"quark", "uc", "aliyun", "xunlei"} {
		rec := doAPIReq(t, h, http.MethodGet, "/api/v1/drive/list?kind="+kind+"&parent_id=0", nil, false)
		if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"ok":true`) {
			t.Fatalf("drive list for %s failed: %d %s", kind, rec.Code, rec.Body.String())
		}
	}
	aliResList := doAPIReq(t, h, http.MethodGet, "/api/v1/drive/list?kind=aliyun&drive_type=resource&parent_id=0", nil, false)
	if !strings.Contains(aliResList.Body.String(), "resource_doc.pdf") {
		t.Fatalf("aliyun resource drive list unexpected: %s", aliResList.Body.String())
	}
	aliBakList := doAPIReq(t, h, http.MethodGet, "/api/v1/drive/list?kind=aliyun&drive_type=backup&parent_id=0", nil, false)
	if !strings.Contains(aliBakList.Body.String(), "backup_photo.bin") {
		t.Fatalf("aliyun backup drive list unexpected: %s", aliBakList.Body.String())
	}

	aliExp := doAPIReq(t, h, http.MethodPost, "/api/v1/drive/export", map[string]any{
		"kind":       "aliyun",
		"drive_type": "backup",
		"entries":    []provider.FileEntry{{FID: "ali_bak_file_1", Name: "backup_photo.bin", Size: int64(len(payloadAliBackup))}},
		"format":     "aria2c",
	}, true)
	if aliExp.Code != http.StatusOK || !strings.Contains(aliExp.Body.String(), "Referer: https://www.alipan.com/") || strings.Contains(aliExp.Body.String(), "Cookie:") {
		t.Fatalf("aliyun aria2c export unexpected: %d %s", aliExp.Code, aliExp.Body.String())
	}

	// ---------------- D. 四网盘收藏有效性探测 + 四网盘并发设置持久化 ----------------

	for _, fav := range []appstore.FavoriteEntry{
		{PanKind: provider.PanQuark, ShareID: "qshare123456", Name: "Q"},
		{PanKind: provider.PanUC, ShareID: "ucshare123456", Name: "U"},
		{PanKind: provider.PanAliyun, ShareID: "alishare123", Name: "A"},
		{PanKind: provider.PanXunlei, ShareID: "xlshare123456", Name: "X"},
	} {
		r := doAPIReq(t, h, http.MethodPost, "/api/v1/favorites", fav, true)
		if r.Code != http.StatusOK {
			t.Fatalf("add favorite %s failed: %d", fav.PanKind, r.Code)
		}
	}
	probeRec := doAPIReq(t, h, http.MethodPost, "/api/v1/favorites/probe", nil, true)
	if probeRec.Code != http.StatusOK {
		t.Fatalf("favorites probe failed: %d %s", probeRec.Code, probeRec.Body.String())
	}
	var probeRes struct {
		Results map[string]int `json:"results"`
	}
	_ = json.Unmarshal(probeRec.Body.Bytes(), &probeRes)
	if len(probeRes.Results) != 4 {
		t.Fatalf("expected 4 pan probe results, got %v", probeRes.Results)
	}
	for k, v := range probeRes.Results {
		if v != 1 {
			t.Fatalf("expected alive (1) for %s, got %d", k, v)
		}
	}

	setPut := doAPIReq(t, h, http.MethodPut, "/api/v1/settings", map[string]any{
		"out_dir":          filepath.Join(dataDir, "downloads"),
		"concurrent_tasks": 4,
		"speed_tier":       1,
		"threads":          256,
		"threads_quark":    512,
		"threads_uc":       256,
		"threads_aliyun":   64,
		"threads_xunlei":   16,
		"auto_clean":       true,
	}, true)
	if setPut.Code != http.StatusOK {
		t.Fatalf("PUT settings failed: %d %s", setPut.Code, setPut.Body.String())
	}
	setGet := doAPIReq(t, h, http.MethodGet, "/api/v1/settings", nil, false)
	var setObj struct {
		Settings appstore.Settings `json:"settings"`
	}
	_ = json.Unmarshal(setGet.Body.Bytes(), &setObj)
	if setObj.Settings.ThreadsQuark != 512 || setObj.Settings.ThreadsUC != 256 || setObj.Settings.ThreadsAliyun != 64 || setObj.Settings.ThreadsXunlei != 16 {
		t.Fatalf("4-pan thread settings did not persist: %+v", setObj.Settings)
	}
}
