package gezi_tests

import (
	"archive/tar"
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/x509"
	"debug/elf"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"gezi/server"
)

func TestLANWebUISameOriginAndPlatformCapabilityHiding(t *testing.T) {
	dataDir := t.TempDir()
	app, err := server.NewAppService(server.AppConfig{
		Version:           "1.0.0-docker-test",
		DataDir:           dataDir,
		DisableSleepGuard: true,
		DisableKeepAlive:  true,
		DisableMoov:       true,
	})
	if err != nil {
		t.Fatalf("NewAppService: %v", err)
	}
	defer app.Shutdown(context.Background())

	h := server.NewHTTPServer(app).Handler()

	// 局域网 IP 直连同源写请求放行
	lanReq := httptest.NewRequest(http.MethodPost, "http://192.168.1.88:8976/api/v1/tasks/pause-all", nil)
	lanReq.Host = "192.168.1.88:8976"
	lanReq.Header.Set("Origin", "http://192.168.1.88:8976")
	lanReq.Header.Set("X-GeZi-Client", "webui")
	lanRec := httptest.NewRecorder()
	h.ServeHTTP(lanRec, lanReq)
	if lanRec.Code != http.StatusOK {
		t.Fatalf("LAN same-origin POST got %d, want 200: %s", lanRec.Code, lanRec.Body.String())
	}

	// 不同局域网 Origin 依然被严格拦截
	otherLAN := httptest.NewRequest(http.MethodPost, "http://192.168.1.88:8976/api/v1/tasks/pause-all", nil)
	otherLAN.Host = "192.168.1.88:8976"
	otherLAN.Header.Set("Origin", "http://192.168.1.99:8976")
	otherLAN.Header.Set("X-GeZi-Client", "webui")
	otherRec := httptest.NewRecorder()
	h.ServeHTTP(otherRec, otherLAN)
	if otherRec.Code != http.StatusForbidden {
		t.Fatalf("cross-LAN POST got %d, want 403", otherRec.Code)
	}

	// 内嵌 app.js 必须依据 can_reveal 与 vlc_available 动态隐藏本机专用按钮
	jsRec := doAPIReq(t, h, http.MethodGet, "/assets/app.js", nil, false)
	if jsRec.Code != http.StatusOK {
		t.Fatalf("GET /assets/app.js got %d", jsRec.Code)
	}
	jsBody := jsRec.Body.String()
	for _, needle := range []string{"applyPlatformCapabilities", "state.platform.can_reveal", "state.platform.vlc_available"} {
		if !strings.Contains(jsBody, needle) {
			t.Fatalf("app.js missing platform capability guard %q", needle)
		}
	}
}

func TestDockerImageTarIntegrity(t *testing.T) {
	rootDir, err := filepath.Abs("..")
	if err != nil {
		t.Fatalf("resolve repo root: %v", err)
	}

	tarPath := filepath.Join(rootDir, "dist", "gezi-synology-amd64", "gezi-web-amd64.tar")
	if _, err := os.Stat(tarPath); err != nil {
		// 若 dist 产物尚未构建，则调用打包脚本生成到临时目录再验收
		tmpOut := t.TempDir()
		script := filepath.Join(rootDir, "scripts", "package-docker.sh")
		cmd := exec.Command("bash", script)
		cmd.Env = append(os.Environ(), "GEZI_DOCKER_OUT_DIR="+tmpOut)
		if out, runErr := cmd.CombinedOutput(); runErr != nil {
			t.Fatalf("package-docker.sh failed: %v\n%s", runErr, string(out))
		}
		tarPath = filepath.Join(tmpOut, "gezi-web-amd64.tar")
	}

	outerFiles := readTarFiles(t, tarPath)

	// 1. 校验 manifest.json
	manifestRaw, ok := outerFiles["manifest.json"]
	if !ok {
		t.Fatal("missing manifest.json in Docker tar")
	}
	var manifest []struct {
		Config   string   `json:"Config"`
		RepoTags []string `json:"RepoTags"`
		Layers   []string `json:"Layers"`
	}
	if err := json.Unmarshal(manifestRaw.data, &manifest); err != nil {
		t.Fatalf("unmarshal manifest.json: %v", err)
	}
	if len(manifest) != 1 {
		t.Fatalf("manifest entries = %d, want 1", len(manifest))
	}
	m := manifest[0]
	if !containsStr(m.RepoTags, "gezi-web:latest") {
		t.Fatalf("RepoTags missing gezi-web:latest: %v", m.RepoTags)
	}
	if len(m.Layers) != 1 {
		t.Fatalf("Layers count = %d, want 1", len(m.Layers))
	}

	// 2. 校验 <config_sha256>.json 文件名与内容 SHA256 逐字节精确匹配
	if !strings.HasSuffix(m.Config, ".json") {
		t.Fatalf("unexpected Config filename: %q", m.Config)
	}
	cfgEntry, ok := outerFiles[m.Config]
	if !ok {
		t.Fatalf("missing config file %q in Docker tar", m.Config)
	}
	cfgSum := sha256Hex(cfgEntry.data)
	if m.Config != cfgSum+".json" {
		t.Fatalf("config filename %q != sha256 %q.json", m.Config, cfgSum)
	}

	var imgCfg struct {
		Architecture string `json:"architecture"`
		OS           string `json:"os"`
		Config       struct {
			Env          []string            `json:"Env"`
			Entrypoint   []string            `json:"Entrypoint"`
			WorkingDir   string              `json:"WorkingDir"`
			ExposedPorts map[string]struct{} `json:"ExposedPorts"`
			Volumes      map[string]struct{} `json:"Volumes"`
		} `json:"config"`
		RootFS struct {
			Type    string   `json:"type"`
			DiffIDs []string `json:"diff_ids"`
		} `json:"rootfs"`
	}
	if err := json.Unmarshal(cfgEntry.data, &imgCfg); err != nil {
		t.Fatalf("unmarshal image config: %v", err)
	}
	if imgCfg.OS != "linux" || imgCfg.Architecture != "amd64" {
		t.Fatalf("unexpected os/arch: %s/%s", imgCfg.OS, imgCfg.Architecture)
	}
	if len(imgCfg.Config.Entrypoint) != 1 || imgCfg.Config.Entrypoint[0] != "/gezi" {
		t.Fatalf("unexpected Entrypoint: %v", imgCfg.Config.Entrypoint)
	}
	if imgCfg.Config.WorkingDir != "/" {
		t.Fatalf("unexpected WorkingDir: %q", imgCfg.Config.WorkingDir)
	}
	for _, wantEnv := range []string{
		"TZ=Asia/Shanghai",
		"GEZI_ADDR=0.0.0.0:8976",
		"GEZI_DATA_DIR=/config",
		"GEZI_DOWNLOAD_DIR=/downloads",
	} {
		if !containsStr(imgCfg.Config.Env, wantEnv) {
			t.Fatalf("image config Env missing %q: %v", wantEnv, imgCfg.Config.Env)
		}
	}
	if _, ok := imgCfg.Config.ExposedPorts["8976/tcp"]; !ok {
		t.Fatalf("ExposedPorts missing 8976/tcp: %+v", imgCfg.Config.ExposedPorts)
	}
	if _, ok := imgCfg.Config.Volumes["/config"]; !ok {
		t.Fatalf("Volumes missing /config: %+v", imgCfg.Config.Volumes)
	}
	if _, ok := imgCfg.Config.Volumes["/downloads"]; !ok {
		t.Fatalf("Volumes missing /downloads: %+v", imgCfg.Config.Volumes)
	}
	if imgCfg.RootFS.Type != "layers" || len(imgCfg.RootFS.DiffIDs) != 1 {
		t.Fatalf("unexpected rootfs: %+v", imgCfg.RootFS)
	}

	// 3. 校验 layer.tar 与 diff_ids SHA256 精确一致，并验证兼容文件 repositories / VERSION / json
	layerPath := m.Layers[0]
	layerEntry, ok := outerFiles[layerPath]
	if !ok {
		t.Fatalf("missing layer %q in Docker tar", layerPath)
	}
	layerDiffID := "sha256:" + sha256Hex(layerEntry.data)
	if imgCfg.RootFS.DiffIDs[0] != layerDiffID {
		t.Fatalf("diff_id mismatch: config=%s actual=%s", imgCfg.RootFS.DiffIDs[0], layerDiffID)
	}
	layerDir := strings.TrimSuffix(layerPath, "/layer.tar")
	if v, ok := outerFiles[layerDir+"/VERSION"]; !ok || string(v.data) != "1.0" {
		t.Fatalf("missing or invalid %s/VERSION", layerDir)
	}
	if _, ok := outerFiles[layerDir+"/json"]; !ok {
		t.Fatalf("missing %s/json", layerDir)
	}
	if _, ok := outerFiles["repositories"]; !ok {
		t.Fatal("missing repositories file in Docker tar")
	}

	// 4. 深入校验 layer.tar 内部结构：ELF x86_64 静态二进制、CA 证书束、挂载点目录权限
	layerFiles := readTarBytes(t, layerEntry.data)

	geziBin, ok := layerFiles["gezi"]
	if !ok {
		t.Fatal("layer.tar missing gezi binary")
	}
	if geziBin.mode&0o777 != 0o755 {
		t.Fatalf("gezi mode = %#o, want 0755", geziBin.mode)
	}
	ef, err := elf.NewFile(bytes.NewReader(geziBin.data))
	if err != nil {
		t.Fatalf("gezi is not a valid ELF binary: %v", err)
	}
	defer ef.Close()
	if ef.Class != elf.ELFCLASS64 || ef.Data != elf.ELFDATA2LSB || ef.Machine != elf.EM_X86_64 {
		t.Fatalf("unexpected ELF arch: class=%v data=%v machine=%v", ef.Class, ef.Data, ef.Machine)
	}
	for _, prog := range ef.Progs {
		if prog.Type == elf.PT_INTERP {
			t.Fatal("gezi binary must be statically linked (no PT_INTERP) for FROM scratch")
		}
	}
	// 物理隔离红线校验：Linux/Docker ELF 绝不能混入任何 macOS/Windows GUI 符号或平台专属命令
	for _, forbidden := range []string{
		"WKWebView",
		"NSStatusBar",
		"NSApplication",
		"gezi_darwin_run",
		"/usr/bin/caffeinate",
		"/Applications/VLC.app",
		"Shell_NotifyIconW",
		"EmbeddedBrowserWebView",
		"CreateWebViewEnvironmentWithOptionsInternal",
		"PowerCreateRequest",
	} {
		if bytes.Contains(geziBin.data, []byte(forbidden)) {
			t.Fatalf("Linux Docker ELF must not contain macOS/Windows GUI symbol or command %q", forbidden)
		}
	}

	caFile, ok := layerFiles["etc/ssl/certs/ca-certificates.crt"]
	if !ok || len(caFile.data) == 0 {
		t.Fatal("layer.tar missing non-empty etc/ssl/certs/ca-certificates.crt")
	}
	if caFile.mode&0o777 != 0o644 {
		t.Fatalf("ca-certificates.crt mode = %#o, want 0644", caFile.mode)
	}
	pool := x509.NewCertPool()
	if !pool.AppendCertsFromPEM(caFile.data) {
		t.Fatal("ca-certificates.crt does not contain valid PEM X.509 root certificates")
	}

	for dirName, wantMode := range map[string]int64{
		"config":    0o777,
		"downloads": 0o777,
		"tmp":       0o1777,
	} {
		d, ok := layerFiles[dirName]
		if !ok {
			d, ok = layerFiles[dirName+"/"]
		}
		if !ok || d.typeflag != tar.TypeDir {
			t.Fatalf("layer.tar missing directory %q", dirName)
		}
		if d.mode&0o7777 != wantMode {
			t.Fatalf("dir %q mode = %#o, want %#o", dirName, d.mode&0o7777, wantMode)
		}
	}
}

type tarItem struct {
	typeflag byte
	mode     int64
	data     []byte
}

func readTarFiles(t *testing.T, path string) map[string]tarItem {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read tar %s: %v", path, err)
	}
	return readTarBytes(t, raw)
}

func readTarBytes(t *testing.T, raw []byte) map[string]tarItem {
	t.Helper()
	tr := tar.NewReader(bytes.NewReader(raw))
	out := make(map[string]tarItem)
	for {
		hdr, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatalf("read tar header: %v", err)
		}
		var data []byte
		if hdr.Typeflag == tar.TypeReg {
			data, err = io.ReadAll(tr)
			if err != nil {
				t.Fatalf("read tar entry %s: %v", hdr.Name, err)
			}
		}
		out[hdr.Name] = tarItem{
			typeflag: hdr.Typeflag,
			mode:     hdr.Mode,
			data:     data,
		}
	}
	return out
}

func sha256Hex(b []byte) string {
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

func containsStr(list []string, target string) bool {
	for _, s := range list {
		if s == target {
			return true
		}
	}
	return false
}
