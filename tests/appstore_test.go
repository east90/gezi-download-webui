package gezi_tests

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"gezi/core/appstore"
	"gezi/core/secret"
	"gezi/provider"
)

func TestSettingsStoreDefaultsPersistenceAndQuarantine(t *testing.T) {
	dir := t.TempDir()
	st, err := appstore.NewSettingsStore(dir)
	if err != nil {
		t.Fatalf("NewSettingsStore: %v", err)
	}

	def := st.Get()
	if def.ConcurrentTasks != 3 || def.Threads != 256 || !def.AutoClean || def.StrictVerify || def.Theme != appstore.ThemeSystem {
		t.Fatalf("unexpected defaults: %+v", def)
	}
	if def.OutDir != filepath.Join(dir, "downloads") {
		t.Fatalf("default OutDir = %q", def.OutDir)
	}

	// ThreadsFor 按网盘安全上限与档位夹取
	if got := def.ThreadsFor(provider.PanXunlei); got != 16 {
		t.Fatalf("xunlei threads = %d, want 16", got)
	}
	if got := def.ThreadsFor(provider.PanAliyun); got != 64 {
		t.Fatalf("aliyun threads = %d, want 64", got)
	}
	if got := def.ThreadsFor(provider.PanQuark); got != 256 {
		t.Fatalf("quark threads = %d, want 256", got)
	}

	// Update 修改为 AutoClean=false、SpeedTier=1(1024)、ThreadsQuark=900、Theme=dark
	updated, err := st.Update(func(s *appstore.Settings) {
		s.AutoClean = false
		s.StrictVerify = true
		s.SpeedTier = 1
		s.ThreadsQuark = 900
		s.Theme = appstore.ThemeDark
		s.ConcurrentTasks = 5
	})
	if err != nil {
		t.Fatalf("Update: %v", err)
	}
	if updated.AutoClean || !updated.StrictVerify || updated.ThreadsFor(provider.PanQuark) != 900 {
		t.Fatalf("unexpected updated settings: %+v", updated)
	}

	// 验证 0600 权限
	info, err := os.Stat(st.Path())
	if err != nil || info.Mode().Perm() != 0o600 {
		t.Fatalf("config.json stat/perm = (%v, %#o), want 0600", err, info.Mode().Perm())
	}

	// 重新加载验证 AutoClean=false 未被默认值覆盖
	st2, err := appstore.NewSettingsStore(dir)
	if err != nil {
		t.Fatalf("reload SettingsStore: %v", err)
	}
	got2 := st2.Get()
	if got2.AutoClean || !got2.StrictVerify || got2.Theme != appstore.ThemeDark || got2.ConcurrentTasks != 5 {
		t.Fatalf("reloaded settings mismatch: %+v", got2)
	}

	// 写入损坏 JSON，验证损坏文件被留档 (.broken-*) 并回落默认值
	if err := os.WriteFile(st.Path(), []byte("{broken json"), 0o600); err != nil {
		t.Fatalf("corrupt config: %v", err)
	}
	st3, err := appstore.NewSettingsStore(dir)
	if err != nil {
		t.Fatalf("load broken SettingsStore: %v", err)
	}
	if st3.Get().ConcurrentTasks != 3 || !st3.Get().AutoClean {
		t.Fatalf("broken config should fallback to defaults: %+v", st3.Get())
	}
	entries, _ := os.ReadDir(dir)
	foundBroken := false
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), "config.json.broken-") {
			foundBroken = true
		}
	}
	if !foundBroken {
		t.Fatal("expected broken config.json to be quarantined as config.json.broken-*")
	}
}

func TestHistoryAndFavoriteStoresEncryptionAndCRUD(t *testing.T) {
	dir := t.TempDir()
	prot, err := secret.New(dir)
	if err != nil {
		t.Fatalf("secret.New: %v", err)
	}

	hs, err := appstore.NewHistoryStore(dir, prot)
	if err != nil {
		t.Fatalf("NewHistoryStore: %v", err)
	}
	if err := hs.AddHistory(appstore.DownloadRecord{Name: "a.mp4", Size: 100, Path: "/tmp/a.mp4", Status: "完成"}); err != nil {
		t.Fatalf("AddHistory 1: %v", err)
	}
	if err := hs.AddHistory(appstore.DownloadRecord{Name: "b.mp4", Size: 200, Path: "/tmp/b.mp4", Status: "完成"}); err != nil {
		t.Fatalf("AddHistory 2: %v", err)
	}
	recs := hs.GetHistory()
	if len(recs) != 2 || recs[0].Name != "b.mp4" || recs[1].Name != "a.mp4" {
		t.Fatalf("GetHistory order unexpected: %+v", recs)
	}

	// 分享历史：置顶保持 + 提取码密文落盘 + 重命名 + 有效性批量写回
	_ = hs.AddShareHistory(appstore.ShareHistoryEntry{
		PwdID: "pwd1", Passcode: "8899", Name: "资源一", IsFolder: true, PanKind: provider.PanQuark,
	})
	_ = hs.SetSharePinned(provider.PanQuark, "pwd1", true)
	_ = hs.AddShareHistory(appstore.ShareHistoryEntry{
		PwdID: "pwd2", Passcode: "1234", Name: "资源二", PanKind: provider.PanQuark,
	})
	// 再次解析 pwd1 应保留 Pinned=true
	_ = hs.AddShareHistory(appstore.ShareHistoryEntry{
		PwdID: "pwd1", Passcode: "8899", Name: "资源一(新)", IsFolder: true, PanKind: provider.PanQuark,
	})
	_ = hs.SetShareValidity(map[string]int{"pwd1": 1, "pwd2": 2})
	ok, err := hs.RenameShareHistory(provider.PanQuark, "pwd2", "已重命名二")
	if err != nil || !ok {
		t.Fatalf("RenameShareHistory: (%v, %v)", ok, err)
	}

	rawHist, _ := os.ReadFile(hs.Path())
	if strings.Contains(string(rawHist), "8899") || strings.Contains(string(rawHist), "1234") {
		t.Fatalf("history.json leaked plaintext passcode: %s", string(rawHist))
	}
	shares := hs.GetShareHistory()
	if len(shares) != 2 || shares[0].PwdID != "pwd1" || !shares[0].Pinned || shares[0].Passcode != "8899" || shares[0].Validity != 1 {
		t.Fatalf("unexpected share history[0]: %+v", shares)
	}
	if shares[1].Name != "已重命名二" || shares[1].Validity != 2 {
		t.Fatalf("unexpected share history[1]: %+v", shares[1])
	}

	// FavoriteStore CRUD + 去重 + 加密提取码
	fs, err := appstore.NewFavoriteStore(dir, prot)
	if err != nil {
		t.Fatalf("NewFavoriteStore: %v", err)
	}
	e1 := appstore.FavoriteEntry{PanKind: provider.PanQuark, ShareID: "s1", Passcode: "ab12", Name: "电影合集", IsFile: false}
	added, err := fs.Add(e1)
	if err != nil || !added {
		t.Fatalf("Favorite Add 1: (%v, %v)", added, err)
	}
	addedDup, _ := fs.Add(e1)
	if addedDup {
		t.Fatal("duplicate favorite should not be added")
	}
	rawFav, _ := os.ReadFile(fs.Path())
	if strings.Contains(string(rawFav), "ab12") {
		t.Fatalf("favorites.json leaked plaintext passcode: %s", string(rawFav))
	}
	if renamed, err := fs.Rename(e1, "4K 电影合集"); err != nil || !renamed {
		t.Fatalf("Favorite Rename: (%v, %v)", renamed, err)
	}
	_ = fs.SetValidity(map[string]int{e1.ValidityKey(): 1})
	allFavs := fs.GetAll()
	if len(allFavs) != 1 || allFavs[0].Name != "4K 电影合集" || allFavs[0].Passcode != "ab12" || allFavs[0].Validity != 1 {
		t.Fatalf("unexpected favorites: %+v", allFavs)
	}
}

func TestSettingsStoreEnvDownloadDir(t *testing.T) {
	dir := t.TempDir()

	// 未设置 GEZI_DOWNLOAD_DIR 时回退 <dataDir>/downloads
	t.Setenv("GEZI_DOWNLOAD_DIR", "")
	if got := appstore.DefaultSettings(dir).OutDir; got != filepath.Join(dir, "downloads") {
		t.Fatalf("unset env OutDir = %q, want %q", got, filepath.Join(dir, "downloads"))
	}

	// 设置 GEZI_DOWNLOAD_DIR 时首次默认优先取该环境变量（容器内指向 /downloads）
	t.Setenv("GEZI_DOWNLOAD_DIR", "/downloads")
	st, err := appstore.NewSettingsStore(dir)
	if err != nil {
		t.Fatalf("NewSettingsStore: %v", err)
	}
	if got := st.Get().OutDir; got != "/downloads" {
		t.Fatalf("env OutDir = %q, want /downloads", got)
	}

	// Normalize 对空 OutDir 同样回落到 GEZI_DOWNLOAD_DIR
	s := st.Get()
	s.OutDir = "   "
	s.Normalize(dir)
	if s.OutDir != "/downloads" {
		t.Fatalf("normalized empty OutDir = %q, want /downloads", s.OutDir)
	}

	// 显式保存自定义目录后，重启重载不得被环境变量覆盖
	custom := filepath.Join(dir, "custom_dl")
	if _, err := st.Update(func(cfg *appstore.Settings) { cfg.OutDir = custom }); err != nil {
		t.Fatalf("Update custom OutDir: %v", err)
	}
	st2, err := appstore.NewSettingsStore(dir)
	if err != nil {
		t.Fatalf("reload SettingsStore: %v", err)
	}
	if got := st2.Get().OutDir; got != custom {
		t.Fatalf("reloaded custom OutDir = %q, want %q", got, custom)
	}
}
