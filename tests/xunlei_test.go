package gezi_tests

import (
	"context"
	"crypto/md5"
	"crypto/sha1"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"gezi/core/redact"
	"gezi/provider"
	"gezi/provider/xunlei"
)

func makeFakeJWT(claims map[string]any) string {
	hdr := base64.RawURLEncoding.EncodeToString([]byte(`{"alg":"HS256","typ":"JWT"}`))
	b, _ := json.Marshal(claims)
	pay := base64.RawURLEncoding.EncodeToString(b)
	sig := base64.RawURLEncoding.EncodeToString([]byte("fake-signature-bytes"))
	return hdr + "." + pay + "." + sig
}

func TestXunleiProtocolSignsIdentifiersBaseBodyAndCredentialParsing(t *testing.T) {
	id := xunlei.NewIdentifier()
	if !xunlei.IsIdentifier(id) {
		t.Fatalf("NewIdentifier %q should satisfy IsIdentifier", id)
	}
	if xunlei.IsIdentifier(strings.ToUpper(id)) {
		t.Fatalf("IsIdentifier must reject uppercase hex")
	}
	if xunlei.IsIdentifier("abc123") || xunlei.IsIdentifier(strings.Repeat("z", 32)) {
		t.Fatalf("IsIdentifier must reject non-32-hex inputs")
	}

	// DeviceSign: 71 位 "div101." + id + md5(sha1_hex(id + pkg + salt))
	fixedID := "0123456789abcdef0123456789abcdef"
	ds, err := xunlei.DeviceSign(fixedID)
	if err != nil {
		t.Fatalf("DeviceSign: %v", err)
	}
	if len(ds) != 71 || !strings.HasPrefix(ds, "div101."+fixedID) {
		t.Fatalf("unexpected DeviceSign: len=%d val=%q", len(ds), ds)
	}
	s1 := sha1.Sum([]byte(fixedID + xunlei.AppPackageName + xunlei.DeviceSignSalt))
	m1 := md5.Sum([]byte(hex.EncodeToString(s1[:])))
	wantDS := "div101." + fixedID + hex.EncodeToString(m1[:])
	if ds != wantDS {
		t.Fatalf("DeviceSign mismatch: got %q, want %q", ds, wantDS)
	}
	if _, err := xunlei.DeviceSign(""); err == nil {
		t.Fatalf("DeviceSign must reject empty deviceID")
	}

	// CaptchaSign: 10 轮 MD5 + "1." 前缀
	cs, err := xunlei.CaptchaSign(fixedID, "1700000000000")
	if err != nil {
		t.Fatalf("CaptchaSign: %v", err)
	}
	if !strings.HasPrefix(cs, "1.") || len(cs) != 34 {
		t.Fatalf("unexpected CaptchaSign format: %q", cs)
	}
	cs2, _ := xunlei.CaptchaSign(fixedID, "1700000000000")
	if cs != cs2 {
		t.Fatalf("CaptchaSign must be deterministic")
	}

	// BaseBody: sequenceNo 随机不可预测
	b1 := xunlei.BaseBody(fixedID, xunlei.SMSSdkVersion, "ck-1")
	b2 := xunlei.BaseBody(fixedID, xunlei.SMSSdkVersion, "ck-1")
	if b1["devicesign"] != wantDS || b1["creditkey"] != "ck-1" || b1["peerID"] != xunlei.PeerIDFor(fixedID) {
		t.Fatalf("unexpected BaseBody fields: %#v", b1)
	}
	if b1["sequenceNo"] == "" || b1["sequenceNo"] == b2["sequenceNo"] {
		t.Fatalf("expected crypto-random distinct sequenceNo, got %q and %q", b1["sequenceNo"], b2["sequenceNo"])
	}

	// JWT 提取 aud / sub
	webJWT := makeFakeJWT(map[string]any{"aud": xunlei.WebClientID, "sub": "xl_user_42"})
	if got := xunlei.ExtractJWTClientID(webJWT); got != xunlei.WebClientID {
		t.Fatalf("ExtractJWTClientID got %q, want %q", got, xunlei.WebClientID)
	}
	if got := xunlei.ExtractJWTUserID(webJWT); got != "xl_user_42" {
		t.Fatalf("ExtractJWTUserID got %q, want xl_user_42", got)
	}

	// xlrec: 打包与拆解
	rec := xunlei.BuildRecord(webJWT, "rt_abc", "xl_user_42", fixedID, "cap_tok_99")
	if !xunlei.IsRecord(rec) {
		t.Fatalf("IsRecord should detect %q", rec)
	}
	parsedRec := xunlei.ParseCredentialInput(rec)
	if parsedRec.PanToken != webJWT || parsedRec.RefreshToken != "rt_abc" || parsedRec.UserID != "xl_user_42" || parsedRec.DeviceID != fixedID || parsedRec.CaptchaToken != "cap_tok_99" {
		t.Fatalf("xlrec round-trip mismatch: %+v", parsedRec)
	}

	// DevTools localStorage JSON 解析（嵌套 credentials_<clientId> 与 captcha_<clientId>）
	nestedCred, _ := json.Marshal(map[string]any{
		"access_token":  webJWT,
		"refresh_token": "rt_ls_123",
		"sub":           "xl_user_42",
	})
	nestedCap, _ := json.Marshal(map[string]any{"token": "cap_from_ls"})
	lsPayload, _ := json.Marshal(map[string]any{
		"credentials_" + xunlei.WebClientID: string(nestedCred),
		"captcha_" + xunlei.WebClientID:     string(nestedCap),
		"deviceid":                          fixedID,
	})
	parsedLS := xunlei.ParseCredentialInput(string(lsPayload))
	if parsedLS.PanToken != webJWT || parsedLS.RefreshToken != "rt_ls_123" || parsedLS.CaptchaToken != "cap_from_ls" || parsedLS.DeviceID != fixedID {
		t.Fatalf("localStorage JSON parse mismatch: %+v", parsedLS)
	}

	// 裸 Bearer JWT
	parsedBare := xunlei.ParseCredentialInput("Bearer " + webJWT)
	if parsedBare.PanToken != webJWT || parsedBare.UserID != "xl_user_42" {
		t.Fatalf("bare Bearer parse mismatch: %+v", parsedBare)
	}

	// 日志脱敏覆盖迅雷新增敏感字段
	rawLog := "captcha_token=cap_secret_999888&pass_code_token=pct_secret_112233&signin_token=sign_secret_778899&client_secret=cs_secret_abcdef X-Captcha-Token: cap_hdr_12345678"
	cleaned := redact.Redact(rawLog)
	for _, secret := range []string{"cap_secret_999888", "pct_secret_112233", "sign_secret_778899", "cs_secret_abcdef", "cap_hdr_12345678"} {
		if strings.Contains(cleaned, secret) {
			t.Fatalf("redact leaked secret %q in %q", secret, cleaned)
		}
	}
}

func TestXunleiLoginSMSPasswordVerificationChallengeAndDualChannelRefresh(t *testing.T) {
	if !xunlei.IsMobile("13800138000") || !xunlei.IsMobile("+86 138-0013-8000") || !xunlei.IsMobile("8613800138000") {
		t.Fatalf("IsMobile should accept valid mainland mobile formats")
	}
	if xunlei.IsMobile("12345") || xunlei.IsMobile("23800138000") {
		t.Fatalf("IsMobile should reject invalid numbers")
	}

	appJWT := makeFakeJWT(map[string]any{"aud": xunlei.AppClientID, "sub": "u_sms_1"})
	webJWT := makeFakeJWT(map[string]any{"aud": xunlei.WebClientID, "sub": "u_web_1"})

	var (
		mu              sync.Mutex
		sawAppRefresh   bool
		sawWebRefresh   bool
		sawCaptchaToken string
	)

	srv, _, tr := newMemTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case xunlei.SendSMSPath:
			var body map[string]any
			_ = json.NewDecoder(r.Body).Decode(&body)
			if body["mobile"] == "13900001007" {
				_ = json.NewEncoder(w).Encode(map[string]any{
					"errorCode":        "1007",
					"error":            "review_panel",
					"errorDescription": "需要安全滑块验证",
				})
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"errorCode": "0",
				"creditkey": "ck_sms_ok",
				"token":     "smstok_ok",
			})

		case xunlei.SMSLoginPath:
			var body map[string]any
			_ = json.NewDecoder(r.Body).Decode(&body)
			if body["smsCode"] != "654321" || body["creditkey"] != "ck_sms_ok" {
				_ = json.NewEncoder(w).Encode(map[string]any{"errorCode": "400", "errorDescription": "验证码错误"})
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"errorCode": "0",
				"sessionID": "sess_sms_001",
				"userID":    "u_sms_1",
				"nickName":  "迅雷短信用户",
			})

		case xunlei.PasswordPath:
			var body map[string]any
			_ = json.NewDecoder(r.Body).Decode(&body)
			if body["userName"] == "risk_user" {
				_ = json.NewEncoder(w).Encode(map[string]any{
					"errorCode":        "1007",
					"verifyType":       "geetest",
					"errorDescription": "异地登录需要验证",
				})
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"errorCode": "0",
				"sessionID": "sess_pwd_001",
				"userID":    "u_pwd_1",
				"nickName":  "迅雷密码用户",
			})

		case xunlei.CaptchaInitPath:
			_ = json.NewEncoder(w).Encode(map[string]any{
				"captcha_token": "cap_login_tok_888",
			})

		case xunlei.SigninTokenPath:
			mu.Lock()
			sawCaptchaToken = r.Header.Get("X-Captcha-Token")
			mu.Unlock()
			var body map[string]any
			_ = json.NewDecoder(r.Body).Decode(&body)
			if body["client_id"] != xunlei.AppClientID || body["client_secret"] != xunlei.AppClientSecret {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"access_token":  appJWT,
				"refresh_token": "rt_app_fresh_1",
			})

		case xunlei.AuthTokenPath:
			ct := r.Header.Get("Content-Type")
			if strings.Contains(ct, "application/x-www-form-urlencoded") {
				_ = r.ParseForm()
				if r.FormValue("refresh_token") == "rt_bad_leak_test" {
					w.WriteHeader(http.StatusUnauthorized)
					_ = json.NewEncoder(w).Encode(map[string]any{
						"error":             "invalid_grant",
						"error_description": "refresh token expired",
						"raw_leaked_secret": "SHOULD_NEVER_APPEAR_IN_ERR",
					})
					return
				}
				if r.FormValue("client_id") != xunlei.AppClientID || r.FormValue("client_secret") != xunlei.AppClientSecret {
					w.WriteHeader(http.StatusBadRequest)
					return
				}
				if r.Header.Get("Sec-Ch-Ua") != "" {
					t.Errorf("RefreshApp must NOT send Sec-Ch-Ua header")
				}
				mu.Lock()
				sawAppRefresh = true
				mu.Unlock()
				_ = json.NewEncoder(w).Encode(map[string]any{
					"access_token":  appJWT,
					"refresh_token": "rt_app_rotated",
				})
				return
			}

			// Web JSON 刷新通道：严格无 client_secret，必须带桌面 Sec-Ch-Ua
			var body map[string]any
			_ = json.NewDecoder(r.Body).Decode(&body)
			if _, hasSecret := body["client_secret"]; hasSecret {
				t.Errorf("RefreshWeb must NOT include client_secret")
			}
			if body["client_id"] != xunlei.WebClientID {
				t.Errorf("RefreshWeb client_id got %v, want %s", body["client_id"], xunlei.WebClientID)
			}
			if r.Header.Get("Sec-Ch-Ua") == "" {
				t.Errorf("RefreshWeb must send desktop Sec-Ch-Ua header")
			}
			mu.Lock()
			sawWebRefresh = true
			mu.Unlock()
			_ = json.NewEncoder(w).Encode(map[string]any{
				"access_token":  webJWT,
				"refresh_token": "rt_web_rotated",
			})

		default:
			http.NotFound(w, r)
		}
	}))
	defer func() {
		tr.CloseIdleConnections()
		srv.Close()
	}()

	svc := xunlei.NewLoginService(xunlei.LoginConfig{
		AuthBase:  srv.URL,
		Transport: tr,
	})

	// 1) 短信风控挑战 -> VerificationRequiredError
	_, err := svc.SendSMS(context.Background(), "13900001007")
	var verErr *xunlei.VerificationRequiredError
	if !errors.As(err, &verErr) {
		t.Fatalf("expected VerificationRequiredError for 1007 challenge, got %v", err)
	}

	// 2) 短信两步登录成功
	smsSess, err := svc.SendSMS(context.Background(), "+86 13800138000")
	if err != nil {
		t.Fatalf("SendSMS failed: %v", err)
	}
	smsRes, err := svc.VerifySMS(context.Background(), smsSess, "654321")
	if err != nil || !smsRes.OK() {
		t.Fatalf("VerifySMS failed: res=%+v err=%v", smsRes, err)
	}
	if smsRes.NickName != "迅雷短信用户" || smsRes.RefreshToken != "rt_app_fresh_1" {
		t.Fatalf("unexpected SMS login result: %+v", smsRes)
	}
	mu.Lock()
	gotCap := sawCaptchaToken
	mu.Unlock()
	if gotCap != "cap_login_tok_888" {
		t.Fatalf("signin/token expected X-Captcha-Token cap_login_tok_888, got %q", gotCap)
	}

	// 3) 密码登录风控 + 成功
	if _, err := svc.LoginWithPassword(context.Background(), "risk_user", "pw"); !errors.As(err, &verErr) {
		t.Fatalf("expected VerificationRequiredError on password challenge, got %v", err)
	}
	pwdRes, err := svc.LoginWithPassword(context.Background(), "normal_user", "pw123")
	if err != nil || !pwdRes.OK() || pwdRes.NickName != "迅雷密码用户" {
		t.Fatalf("LoginWithPassword failed: res=%+v err=%v", pwdRes, err)
	}

	// 4) 双通道刷新（App + Web）与错误不泄露原始 body 校验
	rApp, err := svc.RefreshApp(context.Background(), "rt_app_old", svc.DeviceID())
	if err != nil || rApp.RefreshToken != "rt_app_rotated" {
		t.Fatalf("RefreshApp failed: %+v err=%v", rApp, err)
	}
	rWeb, err := svc.RefreshWeb(context.Background(), "rt_web_old", svc.DeviceID(), xunlei.WebClientID)
	if err != nil || rWeb.RefreshToken != "rt_web_rotated" {
		t.Fatalf("RefreshWeb failed: %+v err=%v", rWeb, err)
	}
	_, err = svc.RefreshApp(context.Background(), "rt_bad_leak_test", svc.DeviceID())
	if err == nil {
		t.Fatalf("expected error on bad refresh token")
	}
	if strings.Contains(err.Error(), "SHOULD_NEVER_APPEAR_IN_ERR") {
		t.Fatalf("refresh error leaked raw response body: %v", err)
	}

	mu.Lock()
	if !sawAppRefresh || !sawWebRefresh {
		t.Fatalf("expected both App and Web refresh channels to be exercised")
	}
	mu.Unlock()
}

func TestXunleiClientShareRestore10xBoostAltDeviceListOwnAndCleanup(t *testing.T) {
	devPrimary := "11111111111111111111111111111111"
	devAlt := "22222222222222222222222222222222"
	webJWT := makeFakeJWT(map[string]any{"aud": xunlei.WebClientID, "sub": "xl_uid_99"})

	var (
		mu             sync.Mutex
		sawTrashedFilt bool
		sawBoostParams bool
		deletedIDs     []string
		taskPolls      atomic.Int32
		credUpdates    []provider.Credential
	)

	srv, _, tr := newMemTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")

		// Auth 路由
		if r.URL.Path == "/auth"+xunlei.CaptchaInitPath {
			_ = json.NewEncoder(w).Encode(map[string]any{"captcha_token": "cap_refreshed_alt"})
			return
		}

		// Pan API 路由：严禁发送任何 Sec-Ch-Ua* 头
		p := strings.TrimPrefix(r.URL.Path, "/api")
		for _, banned := range []string{"Sec-Ch-Ua", "Sec-Ch-Ua-Mobile", "Sec-Ch-Ua-Platform"} {
			if r.Header.Get(banned) != "" {
				t.Errorf("api-pan request %s must NOT send %s", p, banned)
			}
		}

		switch {
		case p == xunlei.AboutPath:
			// 模拟主设备号在 captcha 校验时失败，触发 alt_device_id 切换且 URL query device_id 同步切换
			if r.Header.Get("x-device-id") == devPrimary {
				w.WriteHeader(http.StatusBadRequest)
				_ = json.NewEncoder(w).Encode(map[string]any{
					"error":             "captcha_invalid",
					"error_description": "captcha invalid for device",
				})
				return
			}
			if r.URL.Query().Get("device_id") != devAlt {
				t.Errorf("alt_device_id fallback must sync query device_id=%s, got %s", devAlt, r.URL.Query().Get("device_id"))
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"user": map[string]any{
					"name":   "迅雷会员",
					"avatar": "https://img.example/xl.png",
					"id":     "xl_uid_99",
				},
				"quota": map[string]any{
					"limit": "1099511627776",
					"usage": "536870912",
				},
			})

		case p == xunlei.FilesPath && r.Method == http.MethodGet:
			if r.URL.Query().Get("filters") == xunlei.NotTrashedFilter {
				mu.Lock()
				sawTrashedFilt = true
				mu.Unlock()
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"files": []map[string]any{
					{"id": "gezi_folder_id", "name": "GeZi", "kind": "drive#folder", "size": "0"},
					{"id": "own_file_1", "name": "demo.mkv", "kind": "drive#file", "size": "2048", "hash": "abc123"},
				},
			})

		case p == xunlei.ShareRootPath:
			sid := r.URL.Query().Get("share_id")
			pwd := r.URL.Query().Get("pass_code")
			if sid == "bad_share" {
				_ = json.NewEncoder(w).Encode(map[string]any{"error": "share_not_found", "error_description": "分享已失效"})
				return
			}
			if pwd == "wrong" {
				_ = json.NewEncoder(w).Encode(map[string]any{"share_status": "PASS_CODE_ERROR"})
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"share_status":    "OK",
				"pass_code_token": "pct_cached_777",
				"files": []map[string]any{
					{"id": "dir_1", "name": "合集目录", "kind": "drive#folder", "size": "0"},
				},
			})

		case p == xunlei.ShareDetailPath:
			if r.URL.Query().Get("pass_code_token") != "pct_cached_777" {
				t.Errorf("ShareDetail missing cached pass_code_token, got %q", r.URL.Query().Get("pass_code_token"))
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"files": []map[string]any{
					{"id": "sf_video_1", "name": "4K电影.mp4", "kind": "drive#file", "size": "4096", "hash": "md5_val"},
				},
			})

		case p == xunlei.ShareRestorePath:
			var body map[string]any
			_ = json.NewDecoder(r.Body).Decode(&body)
			if body["parent_id"] != "gezi_folder_id" {
				t.Errorf("ShareRestore expected parent_id=gezi_folder_id, got %v", body["parent_id"])
			}
			if body["pass_code_token"] != "pct_cached_777" {
				t.Errorf("ShareRestore expected pass_code_token=pct_cached_777, got %v", body["pass_code_token"])
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"task_id": "restore_task_1",
			})

		case p == xunlei.TasksPath+"/restore_task_1":
			n := taskPolls.Add(1)
			if n == 1 {
				_ = json.NewEncoder(w).Encode(map[string]any{"phase": "PHASE_TYPE_RUNNING"})
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"phase": "PHASE_TYPE_COMPLETE",
				"params": map[string]any{
					"trace_file_ids": `{"sf_video_1":"stored_xl_file_99"}`,
				},
			})

		case p == xunlei.FilesPath+"/stored_xl_file_99":
			if r.URL.Query().Get("_magic") == "2021" && r.URL.Query().Get("usage") == "PLAY" && r.URL.Query().Get("thumbnail_size") == "SIZE_LARGE" {
				mu.Lock()
				sawBoostParams = true
				mu.Unlock()
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id":               "stored_xl_file_99",
				"name":             "4K电影.mp4",
				"size":             "4096",
				"hash":             "md5_val",
				"web_content_link": "https://cdn-boost.example/4K.mp4?fast=1",
			})

		case p == xunlei.BatchDeletePath:
			var body struct {
				IDs []string `json:"ids"`
			}
			_ = json.NewDecoder(r.Body).Decode(&body)
			mu.Lock()
			deletedIDs = append(deletedIDs, body.IDs...)
			mu.Unlock()
			_ = json.NewEncoder(w).Encode(map[string]any{"task_id": "del_ok"})

		default:
			http.NotFound(w, r)
		}
	}))
	defer func() {
		tr.CloseIdleConnections()
		srv.Close()
	}()

	cl := xunlei.NewClient(xunlei.ClientOptions{
		PanToken:            webJWT,
		DeviceID:            devPrimary,
		AltDeviceID:         devAlt,
		Transport:           tr,
		APIBase:             srv.URL + "/api",
		AuthBase:            srv.URL + "/auth",
		RestorePollInterval: 5 * time.Millisecond,
		OnCredentialChanged: func(cred provider.Credential) {
			mu.Lock()
			credUpdates = append(credUpdates, cred)
			mu.Unlock()
		},
	})

	// 1) Validate 触发 alt_device_id 自动切换并回写新 device_id
	ok, nick, err := cl.Validate(context.Background())
	if !ok || err != nil || nick != "迅雷会员" {
		t.Fatalf("Validate failed: ok=%v nick=%q err=%v", ok, nick, err)
	}
	if cl.DeviceID() != devAlt {
		t.Fatalf("expected DeviceID to switch to alt %s, got %s", devAlt, cl.DeviceID())
	}

	// 2) GetSpace & ListOwnDir (强制 filters={"trashed":{"eq":false}})
	sp, err := cl.GetSpace(context.Background())
	if err != nil || sp.Total != 1099511627776 || sp.Used != 536870912 {
		t.Fatalf("GetSpace mismatch: %+v err=%v", sp, err)
	}
	ownItems, err := cl.ListOwnDir(context.Background(), "")
	if err != nil || len(ownItems) != 2 {
		t.Fatalf("ListOwnDir mismatch: %+v err=%v", ownItems, err)
	}
	mu.Lock()
	if !sawTrashedFilt {
		t.Fatalf("ListOwnDir MUST pass filters=%s", xunlei.NotTrashedFilter)
	}
	if len(credUpdates) == 0 {
		t.Fatalf("expected OnCredentialChanged to fire on alt_device_id switch / captcha refresh")
	}
	mu.Unlock()

	// 3) 3-state ProbeShare
	ref := provider.ShareRef{Kind: provider.PanXunlei, ShareID: "xl_share_1", Passcode: "abcd"}
	if pr, _ := cl.ProbeShare(context.Background(), ref); pr.Status != provider.ShareProbeAlive {
		t.Fatalf("expected Alive, got %+v", pr)
	}
	if pr, _ := cl.ProbeShare(context.Background(), provider.ShareRef{Kind: provider.PanXunlei, ShareID: "xl_share_1", Passcode: "wrong"}); pr.Status != provider.ShareProbeInvalid {
		t.Fatalf("expected Invalid on PASS_CODE_ERROR, got %+v", pr)
	}
	if pr, _ := cl.ProbeShare(context.Background(), provider.ShareRef{Kind: provider.PanXunlei, ShareID: "bad_share"}); pr.Status != provider.ShareProbeInvalid {
		t.Fatalf("expected Invalid on share_not_found, got %+v", pr)
	}

	// 4) ListShare 根目录 -> ExpandShareTree 子目录（携带 pass_code_token）
	rootEntries, err := cl.ListShare(context.Background(), ref, "")
	if err != nil || len(rootEntries) != 1 || !rootEntries[0].IsDir {
		t.Fatalf("ListShare root unexpected: %+v err=%v", rootEntries, err)
	}
	expanded, err := cl.ExpandShareTree(context.Background(), ref, rootEntries)
	if err != nil || len(expanded) != 1 || expanded[0].RelPath != "合集目录/4K电影.mp4" {
		t.Fatalf("ExpandShareTree unexpected: %+v err=%v", expanded, err)
	}

	// 5) SaveAndGetLinks（复用 GeZi -> restore -> 异步 task 轮询 -> 10x 提速取链 -> StoredID）+ CleanupStored
	links, err := cl.SaveAndGetLinks(context.Background(), ref, []provider.FileEntry{expanded[0].Entry})
	if err != nil || len(links) != 1 {
		t.Fatalf("SaveAndGetLinks failed: %+v err=%v", links, err)
	}
	if links[0].DownloadURL != "https://cdn-boost.example/4K.mp4?fast=1" || links[0].StoredID != "stored_xl_file_99" {
		t.Fatalf("unexpected download link: %+v", links[0])
	}
	mu.Lock()
	if !sawBoostParams {
		t.Fatalf("expected 10x boost params (_magic=2021&usage=PLAY&thumbnail_size=SIZE_LARGE)")
	}
	mu.Unlock()

	if err := cl.CleanupStored(context.Background(), []string{links[0].StoredID}); err != nil {
		t.Fatalf("CleanupStored failed: %v", err)
	}
	mu.Lock()
	if len(deletedIDs) != 1 || deletedIDs[0] != "stored_xl_file_99" {
		t.Fatalf("expected batchDelete [stored_xl_file_99], got %v", deletedIDs)
	}
	mu.Unlock()
}

func TestXunleiPassTokenCacheCapAndErrorBodyRedaction(t *testing.T) {
	webJWT := makeFakeJWT(map[string]any{"aud": xunlei.WebClientID, "sub": "xl_cap_uid"})
	leakedJWT := makeFakeJWT(map[string]any{"aud": xunlei.WebClientID, "sub": "MUST_NOT_LEAK_JWT"})

	srv, _, tr := newMemTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case xunlei.AboutPath:
			// 返回非 JSON 网关错误页，携带敏感令牌验证脱敏兜底
			w.Header().Set("Content-Type", "text/plain")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte("Gateway error access_token=super_secret_token_99999 Authorization: Bearer " + leakedJWT))
		case xunlei.FilesPath:
			w.Header().Set("Content-Type", "text/plain")
			w.WriteHeader(http.StatusBadGateway)
			_, _ = w.Write([]byte("Upstream failed captcha_token=cap_secret_888888&refresh_token=rt_secret_777777"))
		case xunlei.ShareRootPath:
			sid := r.URL.Query().Get("share_id")
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"share_status":    "OK",
				"pass_code_token": "pct_" + sid,
				"files":           []map[string]any{},
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer func() {
		tr.CloseIdleConnections()
		srv.Close()
	}()

	cl := xunlei.NewClient(xunlei.ClientOptions{
		PanToken:  webJWT,
		DeviceID:  xunlei.NewIdentifier(),
		Transport: tr,
		APIBase:   srv.URL,
		AuthBase:  srv.URL,
	})

	// 1) 非 JSON 异常响应体必须经过 redact.Redact 脱敏，绝不泄露明文令牌或 JWT
	_, _, err := cl.Validate(context.Background())
	if err == nil {
		t.Fatalf("expected error on non-JSON response")
	}
	for _, secret := range []string{"super_secret_token_99999", leakedJWT} {
		if strings.Contains(err.Error(), secret) {
			t.Fatalf("unparseable response error leaked secret %q: %v", secret, err)
		}
	}

	// 2) 非结构化 502 响应体在 safeOrTruncate 兜底时也必须脱敏
	_, err = cl.ListOwnDir(context.Background(), "")
	if err == nil {
		t.Fatalf("expected error on 502 response")
	}
	for _, secret := range []string{"cap_secret_888888", "rt_secret_777777"} {
		if strings.Contains(err.Error(), secret) {
			t.Fatalf("502 error message leaked secret %q: %v", secret, err)
		}
	}

	// 3) 连续解析 270 个不同 share_id（超出 256 上限），验证缓存收敛且不发生竞态或异常
	for i := 0; i < 270; i++ {
		sid := fmt.Sprintf("share_%03d", i)
		if _, err := cl.ListShare(context.Background(), provider.ShareRef{Kind: provider.PanXunlei, ShareID: sid}, ""); err != nil {
			t.Fatalf("ListShare %s failed: %v", sid, err)
		}
	}
}
