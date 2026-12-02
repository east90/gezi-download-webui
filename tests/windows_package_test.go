package gezi_tests

import (
	"bytes"
	"debug/pe"
	"encoding/binary"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestWindowsPackagePEIntegrityAndSrcPurity(t *testing.T) {
	rootDir, err := filepath.Abs("..")
	if err != nil {
		t.Fatalf("resolve repo root: %v", err)
	}

	// 1. 严格校验 src/ 目录纯洁性：零测试文件、零构建产物、零 .syso/.exe/.dll、零第三方依赖
	srcDir := filepath.Join(rootDir, "src")
	if err := filepath.WalkDir(srcDir, func(path string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if d.IsDir() {
			return nil
		}
		name := strings.ToLower(d.Name())
		for _, badSuffix := range []string{"_test.go", ".exe", ".syso", ".dll", ".so", ".dylib", ".zip", ".tar", ".tmp"} {
			if strings.HasSuffix(name, badSuffix) {
				t.Errorf("src/ directory purity violated by unexpected file: %s", path)
			}
		}
		return nil
	}); err != nil {
		t.Fatalf("walk src/: %v", err)
	}

	goModBytes, err := os.ReadFile(filepath.Join(srcDir, "go.mod"))
	if err != nil {
		t.Fatalf("read src/go.mod: %v", err)
	}
	if strings.Contains(string(goModBytes), "require ") {
		t.Fatalf("src/go.mod must stay zero third-party dependencies:\n%s", string(goModBytes))
	}

	// 2. 检查 dist/gezi-windows-amd64/GeZi.exe（若尚未打包则在临时目录执行打包脚本）
	outDir := filepath.Join(rootDir, "dist", "gezi-windows-amd64")
	exePath := filepath.Join(outDir, "GeZi.exe")
	if _, err := os.Stat(exePath); err != nil {
		tmpOut := t.TempDir()
		tmpZip := filepath.Join(tmpOut, "GeZi-test.zip")
		script := filepath.Join(rootDir, "scripts", "package-windows-app.sh")
		cmd := exec.Command("bash", script)
		cmd.Env = append(os.Environ(),
			"GEZI_WIN_OUT_DIR="+tmpOut,
			"GEZI_WIN_ZIP_PATH="+tmpZip,
		)
		if out, runErr := cmd.CombinedOutput(); runErr != nil {
			t.Fatalf("package-windows-app.sh failed: %v\n%s", runErr, string(out))
		}
		outDir = tmpOut
		exePath = filepath.Join(outDir, "GeZi.exe")
	}

	rawExe, err := os.ReadFile(exePath)
	if err != nil {
		t.Fatalf("read GeZi.exe: %v", err)
	}

	// 3. 校验 SHA256SUMS.txt 与 GeZi.exe 一致
	sumsRaw, err := os.ReadFile(filepath.Join(outDir, "SHA256SUMS.txt"))
	if err != nil {
		t.Fatalf("read SHA256SUMS.txt: %v", err)
	}
	wantSum := sha256Hex(rawExe)
	if !strings.Contains(string(sumsRaw), wantSum+"  GeZi.exe") {
		t.Fatalf("SHA256SUMS.txt missing expected GeZi.exe hash %s:\n%s", wantSum, string(sumsRaw))
	}

	// 4. 深入解析 Windows PE32+ 头与 .rsrc 资源目录
	pf, err := pe.NewFile(bytes.NewReader(rawExe))
	if err != nil {
		t.Fatalf("GeZi.exe is not a valid PE binary: %v", err)
	}
	defer pf.Close()

	if pf.FileHeader.Machine != pe.IMAGE_FILE_MACHINE_AMD64 {
		t.Fatalf("PE Machine = 0x%x, want IMAGE_FILE_MACHINE_AMD64 (0x%x)", pf.FileHeader.Machine, pe.IMAGE_FILE_MACHINE_AMD64)
	}
	opt64, ok := pf.OptionalHeader.(*pe.OptionalHeader64)
	if !ok {
		t.Fatalf("PE OptionalHeader is not PE32+ (*pe.OptionalHeader64)")
	}
	const imageSubsystemWindowsGUI = 2
	if opt64.Subsystem != imageSubsystemWindowsGUI {
		t.Fatalf("PE Subsystem = %d, want %d (IMAGE_SUBSYSTEM_WINDOWS_GUI)", opt64.Subsystem, imageSubsystemWindowsGUI)
	}

	rsrcSec := pf.Section(".rsrc")
	if rsrcSec == nil {
		t.Fatal("GeZi.exe missing .rsrc resource section")
	}
	rsrcData, err := rsrcSec.Data()
	if err != nil {
		t.Fatalf("read .rsrc section: %v", err)
	}

	var (
		iconFrames   int
		hasGroupIcon bool
		hasVersion   bool
		hasManifest  bool
	)
	walkPEResources(t, rsrcData, rsrcSec.VirtualAddress, func(resType, resID uint32, blob []byte) {
		switch resType {
		case 3: // RT_ICON
			if len(blob) == 0 {
				t.Errorf("empty RT_ICON frame id=%d", resID)
			}
			iconFrames++
		case 14: // RT_GROUP_ICON
			hasGroupIcon = true
			if len(blob) < 6 {
				t.Errorf("RT_GROUP_ICON too short: %d", len(blob))
			}
		case 16: // RT_VERSION
			hasVersion = true
			if !bytes.Contains(blob, []byte{0xBD, 0x04, 0xEF, 0xFE}) {
				t.Errorf("RT_VERSION missing VS_FIXEDFILEINFO signature 0xFEEF04BD")
			}
		case 24: // RT_MANIFEST
			hasManifest = true
			xml := string(blob)
			for _, needle := range []string{"PerMonitorV2", "Microsoft.Windows.Common-Controls", `level="asInvoker"`} {
				if !strings.Contains(xml, needle) {
					t.Errorf("RT_MANIFEST missing %q", needle)
				}
			}
		}
	})
	if iconFrames < 4 {
		t.Fatalf("RT_ICON frame count = %d, want >= 4", iconFrames)
	}
	if !hasGroupIcon || !hasVersion || !hasManifest {
		t.Fatalf("missing required PE resources: groupIcon=%v version=%v manifest=%v", hasGroupIcon, hasVersion, hasManifest)
	}

	// 5. 物理隔离校验：Windows PE 绝不能混入 macOS Cocoa/WebKit 专属符号
	for _, forbidden := range []string{
		"WKWebView",
		"NSStatusBar",
		"NSApplication",
		"gezi_darwin_run",
		"/usr/bin/caffeinate",
		"/Applications/VLC.app",
	} {
		if bytes.Contains(rawExe, []byte(forbidden)) {
			t.Fatalf("Windows GeZi.exe must not contain macOS symbol or path %q", forbidden)
		}
	}

	// 6. 确认临时 .syso 已被打包脚本彻底清理，未遗留在 desktop/ 目录
	desktopDir := filepath.Join(rootDir, "desktop")
	if err := filepath.WalkDir(desktopDir, func(path string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if !d.IsDir() && strings.HasSuffix(strings.ToLower(d.Name()), ".syso") {
			t.Errorf("temporary .syso was not cleaned up from desktop/: %s", path)
		}
		return nil
	}); err != nil {
		t.Fatalf("walk desktop/: %v", err)
	}
}

func walkPEResources(t *testing.T, rsrc []byte, sectionRVA uint32, visit func(resType, resID uint32, blob []byte)) {
	t.Helper()
	parseDir := func(off uint32) [][2]uint32 {
		if int(off)+16 > len(rsrc) {
			t.Fatalf("resource directory offset %d out of range (%d)", off, len(rsrc))
		}
		nNamed := binary.LittleEndian.Uint16(rsrc[off+12 : off+14])
		nID := binary.LittleEndian.Uint16(rsrc[off+14 : off+16])
		count := int(nNamed) + int(nID)
		entries := make([][2]uint32, 0, count)
		pos := int(off) + 16
		for i := 0; i < count; i++ {
			if pos+8 > len(rsrc) {
				t.Fatalf("resource entry offset %d out of range", pos)
			}
			id := binary.LittleEndian.Uint32(rsrc[pos : pos+4])
			next := binary.LittleEndian.Uint32(rsrc[pos+4 : pos+8])
			entries = append(entries, [2]uint32{id, next})
			pos += 8
		}
		return entries
	}

	for _, te := range parseDir(0) {
		resType, tOff := te[0], te[1]
		if tOff&0x80000000 == 0 {
			continue
		}
		for _, ie := range parseDir(tOff & 0x7FFFFFFF) {
			resID, iOff := ie[0], ie[1]
			if iOff&0x80000000 == 0 {
				continue
			}
			for _, le := range parseDir(iOff & 0x7FFFFFFF) {
				lOff := le[1]
				if lOff&0x80000000 != 0 {
					continue
				}
				if int(lOff)+16 > len(rsrc) {
					t.Fatalf("resource data entry offset %d out of range", lOff)
				}
				dataRVA := binary.LittleEndian.Uint32(rsrc[lOff : lOff+4])
				size := binary.LittleEndian.Uint32(rsrc[lOff+4 : lOff+8])
				if dataRVA < sectionRVA {
					t.Fatalf("resource data RVA 0x%x < section RVA 0x%x", dataRVA, sectionRVA)
				}
				rel := int(dataRVA - sectionRVA)
				if rel+int(size) > len(rsrc) {
					t.Fatalf("resource data range [%d:%d] exceeds .rsrc size %d", rel, rel+int(size), len(rsrc))
				}
				visit(resType, resID, rsrc[rel:rel+int(size)])
			}
		}
	}
}
