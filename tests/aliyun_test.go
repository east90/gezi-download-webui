package gezi_tests

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"math/big"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"gezi/core/accountstore"
	"gezi/core/export"
	"gezi/core/secret"
	"gezi/core/tlstransport"
	"gezi/provider"
	"gezi/provider/aliyun"
)

func TestAliyunSecp256k1DeterministicSignVerifyAndKeyRecovery(t *testing.T) {
	if err := aliyun.SelfCheck(); err != nil {
		t.Fatalf("aliyun.SelfCheck failed: %v", err)
	}

	nHalf, _ := new(big.Int).SetString("FFFFFFFFFFFFFFFFFFFFFFFFFFFFFFFEBAAEDCE6AF48A03BBFD25E8CD0364141", 16)
	nHalf.Rsh(nHalf, 1)

	// 测试 10 组随机私钥：验证公钥推导、RFC 6979 确定性、low-s 规范化、ECDSA 验签以及 recovery_id 数学反推公钥 100% 一致
	for i := 0; i < 10; i++ {
		priv, err := aliyun.NewPrivateKeyHex()
		if err != nil {
			t.Fatalf("NewPrivateKeyHex[%d]: %v", i, err)
		}
		if len(priv) != 64 {
			t.Fatalf("priv len = %d, want 64", len(priv))
		}
		pubHex, err := aliyun.DerivePublicKeyHex(priv)
		if err != nil {
			t.Fatalf("DerivePublicKeyHex[%d]: %v", i, err)
		}
		if len(pubHex) != 130 || !strings.HasPrefix(pubHex, "04") {
			t.Fatalf("unexpected uncompressed pubKey: %q", pubHex)
		}

		devID := fmt.Sprintf("dev%029d", i)
		uid := fmt.Sprintf("user_%06d", i)

		sig1, err := aliyun.Sign(priv, devID, uid, 0)
		if err != nil {
			t.Fatalf("Sign[%d]: %v", i, err)
		}
		sig2, err := aliyun.Sign(priv, devID, uid, 0)
		if err != nil {
			t.Fatalf("Sign repeat[%d]: %v", i, err)
		}
		// RFC 6979 确定性：同输入必得完全相同签名
		if sig1.Signature != sig2.Signature || sig1.PublicKey != pubHex {
			t.Fatalf("RFC 6979 non-deterministic or pub mismatch: sig1=%+v sig2=%+v pub=%q", sig1, sig2, pubHex)
		}
		if len(sig1.Signature) != 130 {
			t.Fatalf("compact signature len = %d, want 130", len(sig1.Signature))
		}

		// 严格检查 low-s (s <= N/2)
		sInt, ok := new(big.Int).SetString(sig1.Signature[64:128], 16)
		if !ok || sInt.Cmp(nHalf) > 0 {
			t.Fatalf("signature s is not low-s: %s", sig1.Signature[64:128])
		}

		digest := aliyun.Digest(devID, uid, 0)
		if !aliyun.Verify(pubHex, digest[:], sig1.Signature) {
			t.Fatalf("Verify[%d] returned false", i)
		}
		// 篡改摘要后验签必须失败
		badDigest := digest
		badDigest[0] ^= 0xFF
		if aliyun.Verify(pubHex, badDigest[:], sig1.Signature) {
			t.Fatalf("Verify[%d] accepted tampered digest", i)
		}

		// 核心防坑校验：从 (r, s, recovery_id) 与 digest 数学反推公钥，必须与原公钥 100% 相等
		recovered, err := aliyun.RecoverPublicKey(sig1.Signature, digest[:])
		if err != nil {
			t.Fatalf("RecoverPublicKey[%d]: %v", i, err)
		}
		if recovered != pubHex {
			t.Fatalf("RecoverPublicKey[%d] mismatch:\n got: %s\nwant: %s", i, recovered, pubHex)
		}
	}
}

func TestAliyunCredentialParserAllFormats(t *testing.T) {
	// 1) 裸 refresh_token
	p1 := aliyun.ParseCredentialInput("a1b2c3d4e5f60718293a4b5c6d7e8f90")
	if p1.RefreshToken != "a1b2c3d4e5f60718293a4b5c6d7e8f90" || p1.IsShortLivedOnly {
		t.Fatalf("bare refresh_token parse failed: %+v", p1)
	}

	// 2) 裸短期 JWT access_token
	jwt := "eyJhbGciOiJSUzI1NiIsInR5cCI6IkpXVCJ9.eyJzdWIiOiJ1MTIzNDU2Nzg5In0.sig123456"
	p2 := aliyun.ParseCredentialInput("Bearer " + jwt)
	if p2.AccessToken != jwt || !p2.IsShortLivedOnly || p2.RefreshToken != "" {
		t.Fatalf("bare JWT access_token parse failed: %+v", p2)
	}

	// 3) 浏览器 localStorage.getItem("token") 整段 JSON（带外层控制台引号）
	lsJSON := `{"refresh_token":"RT_LS_123","access_token":"AT_LS_456","user_id":"uid_ls","nick_name":"阿里铁粉","avatar":"https://cdn.aliyundrive.net/a.jpg","default_drive_id":"drv_ls"}`
	quoted, _ := json.Marshal(lsJSON)
	p3 := aliyun.ParseCredentialInput(string(quoted))
	if p3.RefreshToken != "RT_LS_123" || p3.AccessToken != "AT_LS_456" || p3.UserID != "uid_ls" ||
		p3.NickName != "阿里铁粉" || p3.Avatar != "https://cdn.aliyundrive.net/a.jpg" ||
		p3.DefaultDriveID != "drv_ls" || p3.IsShortLivedOnly {
		t.Fatalf("localStorage JSON parse failed: %+v", p3)
	}

	// 4) 显式前缀 at: / rt:
	p4 := aliyun.ParseCredentialInput("at:SHORT_WEB_AT")
	if p4.AccessToken != "SHORT_WEB_AT" || !p4.IsShortLivedOnly {
		t.Fatalf("at: prefix parse failed: %+v", p4)
	}
	p5 := aliyun.ParseCredentialInput("rt:EXPLICIT_RT")
	if p5.RefreshToken != "EXPLICIT_RT" || p5.IsShortLivedOnly {
		t.Fatalf("rt: prefix parse failed: %+v", p5)
	}
}

func TestAliyunSingleflightTokenRotationAndAccountStorePersistence(t *testing.T) {
	dir := t.TempDir()
	prot, err := secret.New(dir)
	if err != nil {
		t.Fatalf("secret.New: %v", err)
	}
	store, err := accountstore.New(dir, prot)
	if err != nil {
		t.Fatalf("accountstore.New: %v", err)
	}
	if _, err := store.SaveCredential(provider.PanAliyun, "ali_acc_1", "阿里主号", provider.Credential{
		AliyunRefreshToken: "OLD_RT_SINGLE_USE",
	}); err != nil {
		t.Fatalf("SaveCredential: %v", err)
	}

	var (
		openCalls     atomic.Int32
		legacyCalls   atomic.Int32
		openClientID  atomic.Value
		failOpenFirst atomic.Bool
	)
	mux := http.NewServeMux()
	mux.HandleFunc("/oauth/access_token", func(w http.ResponseWriter, r *http.Request) {
		openCalls.Add(1)
		var body map[string]string
		_ = json.NewDecoder(r.Body).Decode(&body)
		openClientID.Store(body["client_id"])
		if failOpenFirst.Load() {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		time.Sleep(25 * time.Millisecond)
		if body["refresh_token"] != "OLD_RT_SINGLE_USE" {
			w.WriteHeader(http.StatusBadRequest)
			_ = json.NewEncoder(w).Encode(map[string]any{"code": "InvalidParameter.RefreshToken", "message": "invalid_grant"})
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"access_token":     "FRESH_AT_1001",
			"refresh_token":    "ROTATED_RT_2002",
			"default_drive_id": "bak_drv_1",
			"user_id":          "ali_uid_100",
			"expires_in":       7200,
		})
	})
	mux.HandleFunc("/v2/account/token", func(w http.ResponseWriter, r *http.Request) {
		legacyCalls.Add(1)
		var body map[string]string
		_ = json.NewDecoder(r.Body).Decode(&body)
		_ = json.NewEncoder(w).Encode(map[string]any{
			"access_token":  "LEGACY_AT_3003",
			"refresh_token": "LEGACY_RT_4004",
			"expires_in":    7200,
		})
	})
	mux.HandleFunc("/users/v1/users/device/create_session", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{"result": true, "success": true})
	})

	srv, _, tr := newMemTLSServer(mux)
	defer func() {
		tr.CloseIdleConnections()
		srv.CloseClientConnections()
		srv.Close()
	}()

	client := aliyun.NewClient(aliyun.ClientOptions{
		RefreshToken:     "OLD_RT_SINGLE_USE",
		Transport:        tr,
		APIBase:          srv.URL,
		AuthBase:         srv.URL,
		OpenAuthBase:     srv.URL,
		UserBase:         srv.URL,
		MaxAttempts:      1,
		RetryBackoffBase: time.Millisecond,
		OnCredentialChanged: func(cred provider.Credential) {
			_, _ = store.UpdateCredentialByKey(provider.PanAliyun, "ali_acc_1", func(dst *provider.Credential) {
				*dst = cred
			})
		},
	})
	defer client.Close()

	// 8 路并发同时触发 EnsureAccessToken -> 单飞仅调用 1 次 /oauth/access_token
	const workers = 8
	var wg sync.WaitGroup
	errs := make(chan error, workers)
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if err := client.EnsureAccessToken(context.Background()); err != nil {
				errs <- err
			}
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatalf("concurrent EnsureAccessToken failed: %v", err)
	}

	if got := openCalls.Load(); got != 1 {
		t.Fatalf("/oauth/access_token called %d times, want exactly 1", got)
	}
	if cid, _ := openClientID.Load().(string); cid != aliyun.WebClientID {
		t.Fatalf("client_id = %q, want %q", cid, aliyun.WebClientID)
	}
	if client.RefreshToken() != "ROTATED_RT_2002" || client.AccessToken() != "FRESH_AT_1001" {
		t.Fatalf("token state not rotated: rt=%q at=%q", client.RefreshToken(), client.AccessToken())
	}

	// 建立设备会话 -> 首次生成的 device_id 与 device_private_key 必须实时加密持久化到 AccountStore
	if err := client.EnsureDeviceSession(context.Background()); err != nil {
		t.Fatalf("EnsureDeviceSession: %v", err)
	}
	if len(client.DeviceID()) != 32 || len(client.DevicePrivateKey()) != 64 {
		t.Fatalf("unexpected generated device pair: id=%q privLen=%d", client.DeviceID(), len(client.DevicePrivateKey()))
	}

	persisted, err := store.Get(provider.PanAliyun, "ali_acc_1")
	if err != nil {
		t.Fatalf("store.Get: %v", err)
	}
	if persisted.Credential.AliyunRefreshToken != "ROTATED_RT_2002" ||
		persisted.Credential.AliyunDeviceID != client.DeviceID() ||
		persisted.Credential.AliyunDevicePrivKey != client.DevicePrivateKey() ||
		persisted.Credential.AliyunUserID != "ali_uid_100" {
		t.Fatalf("persisted credential mismatch: %+v", persisted.Credential)
	}

	// 磁盘密文审计：新 refresh_token 与 device_private_key 均不可明文出现
	diskBytes, _ := os.ReadFile(filepath.Join(store.KindDirPath(provider.PanAliyun), "ali_acc_1.json"))
	if strings.Contains(string(diskBytes), "ROTATED_RT_2002") || strings.Contains(string(diskBytes), client.DevicePrivateKey()) {
		t.Fatalf("account file leaked rotated secrets in plaintext!")
	}

	// 验证新版 OAuth 端点失败时自动回退旧版 /v2/account/token
	failOpenFirst.Store(true)
	clientFallback := aliyun.NewClient(aliyun.ClientOptions{
		RefreshToken:     "FALLBACK_RT",
		Transport:        tr,
		APIBase:          srv.URL,
		AuthBase:         srv.URL,
		OpenAuthBase:     srv.URL,
		UserBase:         srv.URL,
		MaxAttempts:      1,
		RetryBackoffBase: time.Millisecond,
	})
	if err := clientFallback.EnsureAccessToken(context.Background()); err != nil {
		t.Fatalf("legacy OAuth fallback failed: %v", err)
	}
	if legacyCalls.Load() != 1 || clientFallback.AccessToken() != "LEGACY_AT_3003" || clientFallback.RefreshToken() != "LEGACY_RT_4004" {
		t.Fatalf("legacy fallback state unexpected: calls=%d at=%q rt=%q", legacyCalls.Load(), clientFallback.AccessToken(), clientFallback.RefreshToken())
	}
}

func TestAliyunValidateDriveMigrateDeviceSessionOwnDirAndSpace(t *testing.T) {
	var (
		migrateCalled    atomic.Bool
		sessionVerified  atomic.Bool
		ownListSawDevice atomic.Bool
		ownListSawRoot   atomic.Bool
		ownListDriveID   atomic.Value
		trashedIDs       []string
		trashMu          sync.Mutex
	)

	mux := http.NewServeMux()
	mux.HandleFunc("/oauth/access_token", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{
			"access_token": "AT_OWN_OK", "refresh_token": "RT_OWN_OK", "expires_in": 7200,
		})
	})
	mux.HandleFunc("/v2/user/get", func(w http.ResponseWriter, r *http.Request) {
		// 刻意不返回 resource_drive_id，触发 /v2/user/driveMigrate 补取
		_ = json.NewEncoder(w).Encode(map[string]any{
			"user_id":          "uid_ali_777",
			"nick_name":        "阿里资源盘用户",
			"avatar":           "https://cdn.aliyundrive.net/u777.png",
			"default_drive_id": "backup_drv_777",
		})
	})
	mux.HandleFunc("/v2/user/driveMigrate", func(w http.ResponseWriter, r *http.Request) {
		migrateCalled.Store(true)
		_ = json.NewEncoder(w).Encode(map[string]any{
			"backup_drive_id":   "backup_drv_777",
			"resource_drive_id": "resource_drv_777",
		})
	})
	mux.HandleFunc("/users/v1/users/device/create_session", func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			DeviceName string `json:"deviceName"`
			ModelName  string `json:"modelName"`
			PubKey     string `json:"pubKey"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		devID := r.Header.Get("X-Device-Id")
		sig := r.Header.Get("X-Signature")
		canary := r.Header.Get("X-Canary")

		digest := aliyun.Digest(devID, "uid_ali_777", 0)
		recovered, recErr := aliyun.RecoverPublicKey(sig, digest[:])
		if canary == aliyun.Canary &&
			aliyun.Verify(body.PubKey, digest[:], sig) &&
			recErr == nil && recovered == body.PubKey {
			sessionVerified.Store(true)
			_ = json.NewEncoder(w).Encode(map[string]any{"result": true})
			return
		}
		w.WriteHeader(http.StatusForbidden)
		_ = json.NewEncoder(w).Encode(map[string]any{"code": "DeviceSessionSignatureInvalid", "message": "bad sig"})
	})
	mux.HandleFunc("/adrive/v3/file/list", func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-Device-Id") != "" && r.Header.Get("X-Signature") != "" && r.Header.Get("X-Canary") == aliyun.Canary {
			ownListSawDevice.Store(true)
		}
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		ownListDriveID.Store(body["drive_id"])
		if body["parent_file_id"] == "root" {
			ownListSawRoot.Store(true)
		}
		marker, _ := body["marker"].(string)
		if marker == "" {
			_ = json.NewEncoder(w).Encode(map[string]any{
				"items": []map[string]any{
					{"file_id": "f_own_1", "name": "doc.pdf", "type": "file", "size": 1024, "content_hash": "SHA1_HEX_1"},
				},
				"next_marker": "page2_cursor",
			})
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"items": []map[string]any{
				{"file_id": "f_own_2", "name": "video.mp4", "type": "file", "size": 2048, "content_hash": "SHA1_HEX_2"},
			},
			"next_marker": "",
		})
	})
	mux.HandleFunc("/v2/databox/get_personal_info", func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-Signature") == "" {
			w.WriteHeader(http.StatusForbidden)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"personal_space_info": map[string]any{
				"used_size":  123456789,
				"total_size": 9876543210,
			},
		})
	})
	mux.HandleFunc("/v2/file/get_download_url", func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		_ = json.NewEncoder(w).Encode(map[string]any{
			"url": "https://cn-beijing-data.aliyundrive.net/dl?x-oss-additional-headers=referer&fid=" + fmt.Sprint(body["file_id"]),
		})
	})
	mux.HandleFunc("/v2/recyclebin/trash", func(w http.ResponseWriter, r *http.Request) {
		var body map[string]string
		_ = json.NewDecoder(r.Body).Decode(&body)
		trashMu.Lock()
		trashedIDs = append(trashedIDs, body["file_id"])
		trashMu.Unlock()
		w.WriteHeader(http.StatusNoContent)
	})

	srv, _, tr := newMemTLSServer(mux)
	defer func() {
		tr.CloseIdleConnections()
		srv.CloseClientConnections()
		srv.Close()
	}()

	client := aliyun.NewClient(aliyun.ClientOptions{
		RefreshToken: "RT_OWN_OK",
		Transport:    tr,
		APIBase:      srv.URL,
		AuthBase:     srv.URL,
		OpenAuthBase: srv.URL,
		UserBase:     srv.URL,
	})
	defer client.Close()

	ok, nick, err := client.Validate(context.Background())
	if err != nil || !ok || nick != "阿里资源盘用户" {
		t.Fatalf("Validate failed: ok=%v nick=%q err=%v", ok, nick, err)
	}
	if !migrateCalled.Load() || client.OwnDriveID() != "resource_drv_777" || client.DriveID() != "backup_drv_777" {
		t.Fatalf("driveMigrate not applied: called=%v own=%q backup=%q", migrateCalled.Load(), client.OwnDriveID(), client.DriveID())
	}
	if !sessionVerified.Load() {
		t.Fatal("create_session server-side secp256k1 signature verification did not pass")
	}

	// "0" 自动归一为 "root"，且按 next_marker 翻完 2 页，使用资源盘 resource_drv_777
	items, err := client.ListOwnDir(context.Background(), "0")
	if err != nil || len(items) != 2 {
		t.Fatalf("ListOwnDir = (%+v, %v), want 2 items", items, err)
	}
	if !ownListSawDevice.Load() || !ownListSawRoot.Load() || ownListDriveID.Load() != "resource_drv_777" {
		t.Fatalf("ownList checks failed: dev=%v root=%v drv=%v", ownListSawDevice.Load(), ownListSawRoot.Load(), ownListDriveID.Load())
	}
	if items[0].SHA1 != "SHA1_HEX_1" || items[0].MD5 != "" {
		t.Fatalf("content_hash must map to SHA1 and NOT MD5: %+v", items[0])
	}

	space, err := client.GetSpace(context.Background())
	if err != nil || space.Used != 123456789 || space.Total != 9876543210 {
		t.Fatalf("GetSpace = (%+v, %v)", space, err)
	}

	links, err := client.GetOwnDownloadLinks(context.Background(), items[:1])
	if err != nil || len(links) != 1 || !strings.Contains(links[0].DownloadURL, "f_own_1") {
		t.Fatalf("GetOwnDownloadLinks = (%+v, %v)", links, err)
	}

	// DeleteFiles 永不删除 "root"
	if err := client.DeleteFiles(context.Background(), []string{"root", "f_own_1"}); err != nil {
		t.Fatalf("DeleteFiles: %v", err)
	}
	trashMu.Lock()
	if len(trashedIDs) != 1 || trashedIDs[0] != "f_own_1" {
		t.Fatalf("unexpected trashedIDs: %v", trashedIDs)
	}
	trashMu.Unlock()
}

func TestAliyunSharePagination410FallbackBatchAsyncOSSRefererAndCleanup(t *testing.T) {
	var (
		freeCalled   atomic.Bool
		batchCalled  atomic.Bool
		asyncPolls   atomic.Int32
		createdDirs  []string
		trashedIDs   []string
		mu           sync.Mutex
		subFolderFID string
	)

	var srvURL string
	mux := http.NewServeMux()
	mux.HandleFunc("/oauth/access_token", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{
			"access_token": "AT_SHARE_OK", "refresh_token": "RT_SHARE_OK", "expires_in": 7200,
		})
	})
	mux.HandleFunc("/v2/user/get", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{
			"user_id":           "uid_share_1",
			"nick_name":         "分享测试号",
			"default_drive_id":  "bak_1",
			"resource_drive_id": "res_1",
		})
	})
	mux.HandleFunc("/users/v1/users/device/create_session", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{"result": true})
	})
	mux.HandleFunc("/v2/share_link/get_share_token", func(w http.ResponseWriter, r *http.Request) {
		var body map[string]string
		_ = json.NewDecoder(r.Body).Decode(&body)
		switch body["share_id"] {
		case "ali_share_ok":
			_ = json.NewEncoder(w).Encode(map[string]any{"share_token": "SHARE_TOK_123"})
		case "ali_share_badpwd":
			w.WriteHeader(http.StatusForbidden)
			_ = json.NewEncoder(w).Encode(map[string]any{"code": "ShareLinkTokenInvalid", "message": "share password error"})
		default:
			w.WriteHeader(http.StatusNotFound)
			_ = json.NewEncoder(w).Encode(map[string]any{"code": "NotFound.ShareLink", "message": "分享不存在"})
		}
	})
	mux.HandleFunc("/adrive/v2/file/list_by_share", func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("x-share-token") != "SHARE_TOK_123" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		parent, _ := body["parent_file_id"].(string)
		marker, _ := body["marker"].(string)
		if parent == "root" && marker == "" {
			_ = json.NewEncoder(w).Encode(map[string]any{
				"items": []map[string]any{
					{"file_id": "sh_dir_1", "name": "合集", "type": "folder", "size": 0},
				},
				"next_marker": "cursor_2",
			})
			return
		}
		if parent == "root" && marker == "cursor_2" {
			_ = json.NewEncoder(w).Encode(map[string]any{
				"items": []map[string]any{
					{"file_id": "sh_file_1", "name": "demo.mp4", "type": "file", "size": 524288, "content_hash": "AABBCCDD112233"},
				},
				"next_marker": "",
			})
			return
		}
		if parent == "sh_dir_1" {
			_ = json.NewEncoder(w).Encode(map[string]any{
				"items": []map[string]any{
					{"file_id": "sh_leaf_1", "name": "nested.mkv", "type": "file", "size": 1024, "content_hash": "EEFF0011"},
				},
				"next_marker": "",
			})
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"items": []any{}, "next_marker": ""})
	})

	// 免转存接口故意返回 HTTP 410 -> 验证自动降级到转存 /GeZi + /adrive/v4/batch
	mux.HandleFunc("/v2/file/get_share_link_download_url", func(w http.ResponseWriter, r *http.Request) {
		freeCalled.Store(true)
		w.WriteHeader(http.StatusGone)
	})

	// 根目录找 GeZi（首次不存在 -> 走 createWithFolders 建 GeZi，再建任务子目录）
	mux.HandleFunc("/adrive/v3/file/list", func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		mu.Lock()
		sub := subFolderFID
		mu.Unlock()
		if body["parent_file_id"] == sub && sub != "" {
			_ = json.NewEncoder(w).Encode(map[string]any{
				"items": []map[string]any{
					{"file_id": "copied_fid_99", "name": "demo.mp4", "type": "file", "size": 524288, "content_hash": "AABBCCDD112233"},
				},
				"next_marker": "",
			})
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"items": []any{}, "next_marker": ""})
	})
	mux.HandleFunc("/adrive/v2/file/createWithFolders", func(w http.ResponseWriter, r *http.Request) {
		var body map[string]string
		_ = json.NewDecoder(r.Body).Decode(&body)
		mu.Lock()
		createdDirs = append(createdDirs, body["parent_file_id"]+"/"+body["name"])
		fid := "fid_gezi_root"
		if body["parent_file_id"] == "fid_gezi_root" {
			fid = "fid_tmp_sub_01"
			subFolderFID = fid
		}
		mu.Unlock()
		_ = json.NewEncoder(w).Encode(map[string]any{"file_id": fid})
	})
	mux.HandleFunc("/adrive/v4/batch", func(w http.ResponseWriter, r *http.Request) {
		batchCalled.Store(true)
		var req struct {
			Resource string `json:"resource"`
			Requests []struct {
				ID   string         `json:"id"`
				URL  string         `json:"url"`
				Body map[string]any `json:"body"`
			} `json:"requests"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		if req.Resource != "file" || len(req.Requests) != 1 || req.Requests[0].URL != "/file/copy" {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"responses": []map[string]any{
				{
					"id":     "0",
					"status": 202,
					"body": map[string]any{
						"file_id":       "copied_fid_99",
						"async_task_id": "async_copy_77",
					},
				},
			},
		})
	})
	mux.HandleFunc("/v2/async_task/get", func(w http.ResponseWriter, r *http.Request) {
		if asyncPolls.Add(1) == 1 {
			_ = json.NewEncoder(w).Encode(map[string]any{"state": "Running"})
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"state": "Succeed"})
	})
	mux.HandleFunc("/v2/file/get_download_url", func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		if body["file_id"] != "copied_fid_99" || int(body["expire_sec"].(float64)) != aliyun.DownloadURLExpireSec {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"url": srvURL + "/oss/demo.mp4?x-oss-additional-headers=referer",
		})
	})
	// 模拟真实阿里 OSS：严格校验 Referer == "https://www.alipan.com/"，误传 aliyundrive.com 直接 403
	mux.HandleFunc("/oss/demo.mp4", func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Referer") != "https://www.alipan.com/" {
			w.WriteHeader(http.StatusForbidden)
			_, _ = w.Write([]byte("SignatureDoesNotMatch: bad referer"))
			return
		}
		w.WriteHeader(http.StatusPartialContent)
		_, _ = w.Write([]byte("OSS_OK_PAYLOAD"))
	})
	mux.HandleFunc("/v2/recyclebin/trash", func(w http.ResponseWriter, r *http.Request) {
		var body map[string]string
		_ = json.NewDecoder(r.Body).Decode(&body)
		mu.Lock()
		trashedIDs = append(trashedIDs, body["file_id"])
		mu.Unlock()
		w.WriteHeader(http.StatusNoContent)
	})

	srv, _, tr := newMemTLSServer(mux)
	srvURL = srv.URL
	defer func() {
		tr.CloseIdleConnections()
		srv.CloseClientConnections()
		srv.Close()
	}()

	// 通过 Registry 注册并实例化 PanAliyun
	reg := provider.NewRegistry()
	aliyun.RegisterInto(reg, aliyun.ClientOptions{
		Transport:         tr,
		APIBase:           srv.URL,
		AuthBase:          srv.URL,
		OpenAuthBase:      srv.URL,
		UserBase:          srv.URL,
		AsyncPollInterval: 5 * time.Millisecond,
		SavePollInterval:  5 * time.Millisecond,
		RetryBackoffBase:  5 * time.Millisecond,
	})
	if !reg.Has(provider.PanAliyun) {
		t.Fatal("PanAliyun should be registered in Registry")
	}
	prov, err := reg.Create(provider.PanAliyun, provider.Credential{
		AliyunRefreshToken: "RT_SHARE_OK",
	})
	if err != nil {
		t.Fatalf("reg.Create(PanAliyun): %v", err)
	}
	defer prov.Close()
	aliClient := prov.(*aliyun.Client)

	// 1) 三态 ProbeShare
	alive, _ := prov.ProbeShare(context.Background(), provider.ShareRef{Kind: provider.PanAliyun, ShareID: "ali_share_ok"})
	if alive.Status != provider.ShareProbeAlive {
		t.Fatalf("alive probe = %+v", alive)
	}
	badPwd, _ := prov.ProbeShare(context.Background(), provider.ShareRef{Kind: provider.PanAliyun, ShareID: "ali_share_badpwd"})
	if badPwd.Status != provider.ShareProbeInvalid || !strings.Contains(badPwd.Reason, "提取码") {
		t.Fatalf("badPwd probe = %+v", badPwd)
	}

	// 2) 分享翻页 + ExpandShareTree
	ref := provider.ShareRef{Kind: provider.PanAliyun, ShareID: "ali_share_ok"}
	items, err := prov.ListShare(context.Background(), ref, "0")
	if err != nil || len(items) != 2 {
		t.Fatalf("ListShare = (%+v, %v), want 2 items across next_marker pages", items, err)
	}
	if items[1].SHA1 != "AABBCCDD112233" || items[1].MD5 != "" {
		t.Fatalf("share entry hash mapping wrong: %+v", items[1])
	}
	expanded, err := aliClient.ExpandShareTree(context.Background(), ref, items[:1])
	if err != nil || len(expanded) != 1 || expanded[0].RelPath != "合集/nested.mkv" {
		t.Fatalf("ExpandShareTree = (%+v, %v)", expanded, err)
	}

	// 3) 免转存返回 410 -> 自动降级 /GeZi 转存 + batch copy + async_task 轮询 + 取 OSS 直链
	links, err := prov.GetShareDownloadLinks(context.Background(), ref, items[1:2])
	if err != nil || len(links) != 1 {
		t.Fatalf("GetShareDownloadLinks 410 fallback failed: links=%+v err=%v", links, err)
	}
	if !freeCalled.Load() || !batchCalled.Load() || asyncPolls.Load() < 2 {
		t.Fatalf("fallback flow incomplete: free=%v batch=%v asyncPolls=%d", freeCalled.Load(), batchCalled.Load(), asyncPolls.Load())
	}
	if links[0].StoredID != "fid_tmp_sub_01" {
		t.Fatalf("expected StoredID=fid_tmp_sub_01, got %q", links[0].StoredID)
	}
	if links[0].SHA1 != "AABBCCDD112233" || links[0].MD5 != "" {
		t.Fatalf("download link hash mapping wrong: %+v", links[0])
	}

	// 4) 🚨 OSS 下载头铁律校验：ProfileFor(PanAliyun) 与 LinkExporter 必须使用 https://www.alipan.com/
	prof := provider.ProfileFor(provider.PanAliyun)
	if prof.Referer != "https://www.alipan.com/" {
		t.Fatalf("ProfileFor(PanAliyun).Referer = %q, want https://www.alipan.com/", prof.Referer)
	}
	curlCmd := export.Build([]export.Item{{URL: links[0].DownloadURL, OutputPath: "demo.mp4"}}, export.Options{Kind: provider.PanAliyun}, export.FormatCurl)
	if !strings.Contains(curlCmd, "https://www.alipan.com/") || strings.Contains(curlCmd, "aliyundrive.com/") {
		t.Fatalf("exported curl command used wrong Referer: %s", curlCmd)
	}
	// 用 ProfileFor(PanAliyun) 实际请求模拟 OSS，验证 206 通过
	ossResp, err := tr.Do(context.Background(), tlstransport.Request{
		Method: http.MethodGet,
		URL:    links[0].DownloadURL,
		Headers: map[string]string{
			"User-Agent": prof.DownloadUserAgent,
			"Referer":    prof.Referer,
		},
	})
	if err != nil || ossResp.StatusCode != http.StatusPartialContent || string(ossResp.Body) != "OSS_OK_PAYLOAD" {
		t.Fatalf("OSS fetch with alipan.com Referer failed: resp=%+v err=%v", ossResp, err)
	}

	// 5) 终态 CleanupStored 将临时子目录移入回收站（不动 GeZi 根目录）
	if err := prov.CleanupStored(context.Background(), []string{links[0].StoredID}); err != nil {
		t.Fatalf("CleanupStored: %v", err)
	}
	mu.Lock()
	if len(trashedIDs) != 1 || trashedIDs[0] != "fid_tmp_sub_01" {
		t.Fatalf("expected only temp subfolder trashed, got %v", trashedIDs)
	}
	if len(createdDirs) != 2 || createdDirs[0] != "root/GeZi" || !strings.HasPrefix(createdDirs[1], "fid_gezi_root/t_") {
		t.Fatalf("unexpected created transit dirs: %v", createdDirs)
	}
	mu.Unlock()
}

func TestAliyunQRLoginFlowAndGBKBizExtTolerance(t *testing.T) {
	// 构造原始 GBK 字节流 bizExt：
	// 其中 0xB9 0x5C 在 GBK 中表示汉字（尾字节为 0x5C 反斜杠！紧挨结束引号会令裸 json.Unmarshal 崩溃）。
	gbkRaw := append([]byte(`{"pds_login_result":{"nickName":"User`), 0xB9, 0x5C)
	gbkRaw = append(gbkRaw, []byte(`","userId":"qr_uid_gbk","defaultDriveId":"drv_gbk","refreshToken":"QR_RT_GBK_999","accessToken":"QR_AT_GBK_888","avatar":"https://cdn.aliyundrive.net/qr.png"}}`)...)
	gbkB64 := base64.StdEncoding.EncodeToString(gbkRaw)

	// 也验证标准 UTF-8 中文昵称完整保留
	utf8Raw := []byte(`{"pds_login_result":{"nickName":"阿里云盘老司机","userId":"qr_uid_utf8","refreshToken":"QR_RT_UTF8","accessToken":"QR_AT_UTF8"}}`)
	utf8Info, err := aliyun.ParseBizExt(base64.StdEncoding.EncodeToString(utf8Raw))
	if err != nil || utf8Info.NickName != "阿里云盘老司机" || utf8Info.RefreshToken != "QR_RT_UTF8" {
		t.Fatalf("UTF-8 ParseBizExt failed: (%+v, %v)", utf8Info, err)
	}

	var pollStep atomic.Int32
	mux := http.NewServeMux()
	mux.HandleFunc("/newlogin/qrcode/generate.do", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("appName") != "aliyun_drive" || r.URL.Query().Get("fromSite") != "52" {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"content": map[string]any{
				"success": true,
				"data": map[string]any{
					"t":           1700000123456,
					"ck":          "ALI_QR_CK_XYZ",
					"codeContent": "https://www.aliyundrive.com/o/oauth/authorize?qr=demo123",
				},
			},
		})
	})
	mux.HandleFunc("/newlogin/qrcode/query.do", func(w http.ResponseWriter, r *http.Request) {
		switch pollStep.Add(1) {
		case 1:
			_ = json.NewEncoder(w).Encode(map[string]any{"content": map[string]any{"data": map[string]any{"qrCodeStatus": "NEW"}}})
		case 2:
			_ = json.NewEncoder(w).Encode(map[string]any{"content": map[string]any{"data": map[string]any{"qrCodeStatus": "SCANED"}}})
		case 3:
			_ = json.NewEncoder(w).Encode(map[string]any{"content": map[string]any{"data": map[string]any{"qrCodeStatus": "EXPIRED"}}})
		default:
			_ = json.NewEncoder(w).Encode(map[string]any{
				"content": map[string]any{
					"data": map[string]any{
						"qrCodeStatus": "CONFIRMED",
						"bizExt":       gbkB64,
					},
				},
			})
		}
	})

	srv, _, tr := newMemTLSServer(mux)
	defer func() {
		tr.CloseIdleConnections()
		srv.CloseClientConnections()
		srv.Close()
	}()

	svc := aliyun.NewQRLoginService(aliyun.QRLoginConfig{
		Transport:    tr,
		PassportBase: srv.URL,
	})

	sess, err := svc.Start(context.Background())
	if err != nil {
		t.Fatalf("QR Start: %v", err)
	}
	if sess.T != "1700000123456" || sess.CK != "ALI_QR_CK_XYZ" || !strings.HasPrefix(sess.QRSVG, "<svg") {
		t.Fatalf("unexpected QRSession: %+v", sess)
	}

	r1, err := svc.Poll(context.Background(), sess.T, sess.CK)
	if err != nil || r1.Stage != aliyun.QRStageWaiting {
		t.Fatalf("poll 1 = (%+v, %v)", r1, err)
	}
	r2, err := svc.Poll(context.Background(), sess.T, sess.CK)
	if err != nil || r2.Stage != aliyun.QRStageScanned {
		t.Fatalf("poll 2 = (%+v, %v)", r2, err)
	}
	r3, err := svc.Poll(context.Background(), sess.T, sess.CK)
	if err != nil || r3.Stage != aliyun.QRStageExpired {
		t.Fatalf("poll 3 = (%+v, %v)", r3, err)
	}
	r4, err := svc.Poll(context.Background(), sess.T, sess.CK)
	if err != nil || r4.Stage != aliyun.QRStageConfirmed {
		t.Fatalf("poll 4 (GBK bizExt) = (%+v, %v)", r4, err)
	}
	if r4.RefreshToken != "QR_RT_GBK_999" || r4.AccessToken != "QR_AT_GBK_888" ||
		r4.UserID != "qr_uid_gbk" || r4.DefaultDriveID != "drv_gbk" || !strings.HasPrefix(r4.NickName, "User") {
		t.Fatalf("GBK bizExt extracted fields wrong: %+v", r4)
	}
}
