package gezi_tests

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"gezi/core/accountstore"
	"gezi/core/secret"
	"gezi/provider"
)

func newTestAccountStore(t *testing.T) (*accountstore.Store, string, *secret.Protector) {
	t.Helper()
	dir := t.TempDir()
	prot, err := secret.New(dir)
	if err != nil {
		t.Fatalf("secret.New: %v", err)
	}
	st, err := accountstore.New(dir, prot)
	if err != nil {
		t.Fatalf("accountstore.New: %v", err)
	}
	return st, dir, prot
}

func TestAccountStorePhysicalIsolationAndEncryption(t *testing.T) {
	st, dir, _ := newTestAccountStore(t)

	qCookie := "__pus=QUARK_PUS_AAA; __puus=QUARK_PUUS_111"
	uCookie := "__pus=UC_PUS_BBB; __puus=UC_PUUS_222"

	qp, err := st.Save(provider.PanQuark, "alice", "夸克Alice", qCookie, "https://img.example.com/a.png")
	if err != nil {
		t.Fatalf("Save quark: %v", err)
	}
	if !qp.IsPrimary || qp.PanKind != provider.PanQuark || qp.Cookie != qCookie {
		t.Fatalf("unexpected quark profile: %+v", qp)
	}

	up, err := st.Save(provider.PanUC, "alice", "UC_Alice", uCookie)
	if err != nil {
		t.Fatalf("Save uc: %v", err)
	}
	if !up.IsPrimary || up.PanKind != provider.PanUC {
		t.Fatalf("unexpected uc profile: %+v", up)
	}

	// 验证物理目录隔离与文件权限 0600 + 密文落盘
	qFile := filepath.Join(dir, "accounts", "quark", "alice.json")
	uFile := filepath.Join(dir, "accounts", "uc", "alice.json")
	for _, f := range []string{qFile, uFile} {
		info, err := os.Stat(f)
		if err != nil {
			t.Fatalf("stat %s: %v", f, err)
		}
		if perm := info.Mode().Perm(); perm != 0o600 {
			t.Fatalf("%s perm = %#o, want 0600", f, perm)
		}
	}

	rawBytes, err := os.ReadFile(qFile)
	if err != nil {
		t.Fatalf("read raw quark json: %v", err)
	}
	if strings.Contains(string(rawBytes), "QUARK_PUS_AAA") || strings.Contains(string(rawBytes), "QUARK_PUUS_111") {
		t.Fatalf("disk file must NOT contain plaintext cookie: %s", string(rawBytes))
	}
	if !strings.Contains(string(rawBytes), secret.Prefix) {
		t.Fatalf("disk file must contain encrypted prefix %q: %s", secret.Prefix, string(rawBytes))
	}

	// 恶意篡改 quark 目录下 JSON 中的 pan_kind 为 "uc"，验证目录名永远是归属唯一权威
	var tampered map[string]any
	if err := json.Unmarshal(rawBytes, &tampered); err != nil {
		t.Fatalf("unmarshal raw: %v", err)
	}
	tampered["pan_kind"] = "uc"
	tamperedBytes, _ := json.MarshalIndent(tampered, "", "  ")
	if err := os.WriteFile(qFile, tamperedBytes, 0o600); err != nil {
		t.Fatalf("write tampered: %v", err)
	}

	gotQ, err := st.Get(provider.PanQuark, "alice")
	if err != nil {
		t.Fatalf("Get quark after tamper: %v", err)
	}
	if gotQ.PanKind != provider.PanQuark {
		t.Fatalf("directory authority violated: got PanKind=%q, want quark", gotQ.PanKind)
	}

	ucList, err := st.List(provider.PanUC)
	if err != nil {
		t.Fatalf("List uc: %v", err)
	}
	if len(ucList) != 1 || ucList[0].Cookie != uCookie {
		t.Fatalf("UC list contaminated by quark account: %+v", ucList)
	}
}

func TestAccountStoreUnreadableCredential(t *testing.T) {
	st, dir, _ := newTestAccountStore(t)

	if _, err := st.Save(provider.PanQuark, "bob", "Bob", "__pus=BOB_SECRET; __puus=BOB_PUUS"); err != nil {
		t.Fatalf("Save: %v", err)
	}

	// 换成另一把密钥打开同一账号目录
	otherKeyDir := t.TempDir()
	otherProt, err := secret.New(otherKeyDir)
	if err != nil {
		t.Fatalf("secret.New other: %v", err)
	}
	if err := otherProt.EnsureKey(); err != nil {
		t.Fatalf("EnsureKey other: %v", err)
	}
	st2, err := accountstore.New(dir, otherProt)
	if err != nil {
		t.Fatalf("accountstore.New st2: %v", err)
	}

	list, err := st2.List(provider.PanQuark)
	if err != nil {
		t.Fatalf("List with mismatched key: %v", err)
	}
	if len(list) != 1 {
		t.Fatalf("expected unreadable profile preserved, got len=%d", len(list))
	}
	if !list[0].CredentialUnreadable || list[0].Cookie != "" {
		t.Fatalf("expected CredentialUnreadable=true & empty Cookie, got %+v", list[0])
	}
	if _, err := st2.ExportCookie(provider.PanQuark, "bob"); err == nil {
		t.Fatal("ExportCookie must fail on unreadable credential")
	}
}

func TestAccountStoreDedupAndCollisionSuffix(t *testing.T) {
	st, _, _ := newTestAccountStore(t)

	// 1) 同 __pus、不同 __puus（续期轮换后重新保存）：必须归并到原 Key，不产生重复文件
	p1, err := st.Save(provider.PanQuark, "uid_1001", "小明", "__pus=SAME_PUS_001; __puus=OLD_PUUS")
	if err != nil {
		t.Fatalf("Save p1: %v", err)
	}
	p2, err := st.Save(provider.PanQuark, "different_key", "小明(改名)", "__pus=SAME_PUS_001; __puus=NEW_PUUS")
	if err != nil {
		t.Fatalf("Save p2: %v", err)
	}
	if p2.Key != p1.Key {
		t.Fatalf("expected same __pus to reuse key %q, got %q", p1.Key, p2.Key)
	}
	list, _ := st.List(provider.PanQuark)
	if len(list) != 1 || list[0].Nick != "小明(改名)" || !strings.Contains(list[0].Cookie, "NEW_PUUS") {
		t.Fatalf("dedup merge failed: %+v", list)
	}

	// 2) 同 Key 名称、不同 __pus 指纹：必须自动追加短后缀防覆写
	p3, err := st.Save(provider.PanQuark, "uid_1001", "同名他人", "__pus=ANOTHER_PUS_999; __puus=OTHER_PUUS")
	if err != nil {
		t.Fatalf("Save p3: %v", err)
	}
	if p3.Key == p1.Key || !strings.HasPrefix(p3.Key, "uid_1001-") {
		t.Fatalf("expected collision suffix on key, got %q", p3.Key)
	}
	list, _ = st.List(provider.PanQuark)
	if len(list) != 2 {
		t.Fatalf("expected 2 distinct profiles, got %d", len(list))
	}
}

func TestAccountStorePrimaryRemarkUpdateRemoveAndImportExport(t *testing.T) {
	st, dir, _ := newTestAccountStore(t)

	p1, err := st.Save(provider.PanQuark, "acc1", "一号", "__pus=P1; __puus=U1")
	if err != nil {
		t.Fatalf("Save acc1: %v", err)
	}
	time.Sleep(5 * time.Millisecond)
	p2, err := st.Save(provider.PanQuark, "acc2", "二号", "__pus=P2; __puus=U2")
	if err != nil {
		t.Fatalf("Save acc2: %v", err)
	}
	if !p1.IsPrimary || p2.IsPrimary {
		t.Fatalf("expected acc1 primary, acc2 non-primary: p1=%v p2=%v", p1.IsPrimary, p2.IsPrimary)
	}

	// SetPrimary 切换到 acc2
	if err := st.SetPrimary(provider.PanQuark, "acc2"); err != nil {
		t.Fatalf("SetPrimary: %v", err)
	}
	prim, err := st.GetPrimary(provider.PanQuark)
	if err != nil || prim.Key != "acc2" || !prim.IsPrimary {
		t.Fatalf("GetPrimary after switch: (%+v, %v)", prim, err)
	}

	// SetRemark & Caption/DisplayName
	if err := st.SetRemark(provider.PanQuark, "acc2", "主力高速盘"); err != nil {
		t.Fatalf("SetRemark: %v", err)
	}
	got2, _ := st.Get(provider.PanQuark, "acc2")
	if got2.Caption() != "主力高速盘" || got2.DisplayName() != "二号" {
		t.Fatalf("unexpected Caption/DisplayName: %q / %q", got2.Caption(), got2.DisplayName())
	}

	// UpdateCookieByKey（后台续期回写）
	if err := st.UpdateCookieByKey(provider.PanQuark, "acc2", "__pus=P2; __puus=U2_REFRESHED"); err != nil {
		t.Fatalf("UpdateCookieByKey: %v", err)
	}
	exported, err := st.ExportCookie(provider.PanQuark, "acc2")
	if err != nil || exported != "__pus=P2; __puus=U2_REFRESHED" {
		t.Fatalf("ExportCookie = (%q, %v)", exported, err)
	}

	// Remove 主账号 acc2 -> acc1 自动补位为主账号
	if err := st.Remove(provider.PanQuark, "acc2"); err != nil {
		t.Fatalf("Remove acc2: %v", err)
	}
	prim, err = st.GetPrimary(provider.PanQuark)
	if err != nil || prim.Key != "acc1" || !prim.IsPrimary {
		t.Fatalf("expected acc1 promoted to primary after acc2 removed, got (%+v, %v)", prim, err)
	}

	// ImportCookie 支持 Cookie-Editor JSON 格式
	jsonCookie := `[{"name":"__pus","value":"JSON_PUS"},{"name":"__puus","value":"JSON_PUUS"}]`
	imp, err := st.ImportCookie(provider.PanQuark, "acc3", "三号", jsonCookie)
	if err != nil {
		t.Fatalf("ImportCookie JSON: %v", err)
	}
	if !strings.Contains(imp.Cookie, "__pus=JSON_PUS") || !strings.Contains(imp.Cookie, "__puus=JSON_PUUS") {
		t.Fatalf("unexpected imported cookie: %q", imp.Cookie)
	}

	// 人为制造两个主账号后调用 EnsureAllPrimaries 修复为唯一主账号
	for _, k := range []string{"acc1", "acc3"} {
		pPath := filepath.Join(dir, "accounts", "quark", k+".json")
		raw, _ := os.ReadFile(pPath)
		var m map[string]any
		_ = json.Unmarshal(raw, &m)
		m["is_primary"] = true
		out, _ := json.MarshalIndent(m, "", "  ")
		_ = os.WriteFile(pPath, out, 0o600)
	}
	if err := st.EnsureAllPrimaries(); err != nil {
		t.Fatalf("EnsureAllPrimaries: %v", err)
	}
	all, err := st.ListAll()
	if err != nil {
		t.Fatalf("ListAll: %v", err)
	}
	primaryCount := 0
	for _, a := range all {
		if a.IsPrimary {
			primaryCount++
		}
	}
	if primaryCount != 1 {
		t.Fatalf("EnsureAllPrimaries left %d primaries, want 1", primaryCount)
	}
}

func TestAccountStoreMultiFormEncryptedCredentialsAndRotation(t *testing.T) {
	dir := t.TempDir()
	prot, err := secret.New(dir)
	if err != nil {
		t.Fatalf("secret.New: %v", err)
	}
	st, err := accountstore.New(dir, prot)
	if err != nil {
		t.Fatalf("accountstore.New: %v", err)
	}

	// 1) 向后兼容：夸克仍以 Cookie 落盘且同步内存 Credential.QuarkCookie
	qp, err := st.Save(provider.PanQuark, "q1", "夸克老号", "__pus=QP1; __puus=QPU1")
	if err != nil {
		t.Fatalf("save quark: %v", err)
	}
	if qp.Credential.QuarkCookie != qp.Cookie {
		t.Fatalf("quark Credential.QuarkCookie not synced: %+v", qp)
	}

	// 2) 阿里云盘多形态凭据：refresh_token + access_token + device_id + device_private_key + user_id 全部加密落盘
	aliCred := provider.Credential{
		AliyunRefreshToken:  "ALI_RT_INITIAL_1111",
		AliyunAccessToken:   "ALI_AT_INITIAL_2222",
		AliyunDeviceID:      "00112233445566778899aabbccddeeff",
		AliyunDevicePrivKey: "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
		AliyunUserID:        "ali_uid_888",
	}
	ap, err := st.SaveCredential(provider.PanAliyun, "ali_main", "阿里主号", aliCred, "https://cdn.aliyundrive.net/av.png")
	if err != nil {
		t.Fatalf("SaveCredential aliyun: %v", err)
	}
	if !ap.IsPrimary || ap.Credential.AliyunDevicePrivKey != aliCred.AliyunDevicePrivKey {
		t.Fatalf("unexpected saved aliyun profile: %+v", ap)
	}

	// 磁盘 0600 + 零明文校验（refresh_token / access_token / device_private_key 均不可明文落盘）
	aliFile := filepath.Join(st.KindDirPath(provider.PanAliyun), "ali_main.json")
	info, err := os.Stat(aliFile)
	if err != nil || info.Mode().Perm() != 0o600 {
		t.Fatalf("aliyun profile stat/perm = (%v, %#o), want 0600", err, info.Mode().Perm())
	}
	rawDisk, _ := os.ReadFile(aliFile)
	rawStr := string(rawDisk)
	for _, secretVal := range []string{aliCred.AliyunRefreshToken, aliCred.AliyunAccessToken, aliCred.AliyunDevicePrivKey} {
		if strings.Contains(rawStr, secretVal) {
			t.Fatalf("disk profile leaked plaintext secret %q: %s", secretVal, rawStr)
		}
	}
	if !strings.Contains(rawStr, `"credential_enc": "enc:v1:`) {
		t.Fatalf("expected credential_enc enc:v1 prefix on disk: %s", rawStr)
	}

	// 3) 运行期令牌轮换原子回写：仅更新 refresh_token / access_token，原 device_private_key 与 user_id 完整保留
	updated, err := st.UpdateCredentialByKey(provider.PanAliyun, "ali_main", func(c *provider.Credential) {
		c.AliyunRefreshToken = "ALI_RT_ROTATED_9999"
		c.AliyunAccessToken = "ALI_AT_ROTATED_8888"
	})
	if err != nil {
		t.Fatalf("UpdateCredentialByKey: %v", err)
	}
	if updated.Credential.AliyunRefreshToken != "ALI_RT_ROTATED_9999" ||
		updated.Credential.AliyunDevicePrivKey != aliCred.AliyunDevicePrivKey ||
		updated.Credential.AliyunUserID != "ali_uid_888" {
		t.Fatalf("rotated credential lost fields: %+v", updated.Credential)
	}

	// 同 user_id 再次 SaveCredential 未传 device_private_key 时，应去重复用并保留原设备密钥对
	relogged, err := st.SaveCredential(provider.PanAliyun, "ali_other_name", "阿里主号新昵称", provider.Credential{
		AliyunRefreshToken: "ALI_RT_RELOGIN_7777",
		AliyunUserID:       "ali_uid_888",
	})
	if err != nil {
		t.Fatalf("relogin SaveCredential: %v", err)
	}
	if relogged.Key != "ali_main" || relogged.Credential.AliyunDevicePrivKey != aliCred.AliyunDevicePrivKey {
		t.Fatalf("relogin should deduplicate by user_id and preserve device key: %+v", relogged)
	}

	// 4) 迅雷多形态凭据全字段加密落盘与回读
	xlCred := provider.Credential{
		XunleiPanToken:     "XL_PAN_TOK_1234",
		XunleiRefreshToken: "XL_REF_TOK_5678",
		XunleiDeviceID:     "xl_dev_primary",
		XunleiAltDeviceID:  "xl_dev_alt",
		XunleiCaptchaToken: "xl_cap_tok",
		XunleiUserID:       "xl_uid_42",
	}
	if _, err := st.SaveCredential(provider.PanXunlei, "xl1", "迅雷一号", xlCred); err != nil {
		t.Fatalf("SaveCredential xunlei: %v", err)
	}
	gotXL, err := st.ExportCredential(provider.PanXunlei, "xl1")
	if err != nil || gotXL != xlCred {
		t.Fatalf("ExportCredential xunlei = (%+v, %v), want %+v", gotXL, err, xlCred)
	}

	// 5) 换密钥读取 credential_enc -> fail-closed 标记 CredentialUnreadable=true
	otherProt, err := secret.New(t.TempDir())
	if err != nil {
		t.Fatalf("otherProt: %v", err)
	}
	stWrongKey, _ := accountstore.New(dir, otherProt)
	aliList, err := stWrongKey.List(provider.PanAliyun)
	if err != nil || len(aliList) != 1 || !aliList[0].CredentialUnreadable || aliList[0].Credential.HasAny() {
		t.Fatalf("expected unreadable aliyun profile with wrong key: %+v, err=%v", aliList, err)
	}
}
