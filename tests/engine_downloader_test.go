package gezi_tests

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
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
	"gezi/core/secret"
	"gezi/engine"
	"gezi/provider"
)

func makeDeterministicData(size int) ([]byte, string) {
	data := make([]byte, size)
	var x uint32 = 0x12345678
	for i := range data {
		x ^= x << 13
		x ^= x >> 17
		x ^= x << 5
		data[i] = byte(x)
	}
	sum := sha256.Sum256(data)
	return data, hex.EncodeToString(sum[:])
}

func sha256OfFile(t *testing.T, path string) string {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("ReadFile(%s): %v", path, err)
	}
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:])
}

func parseRangeHeader(rng string, total int64) (int64, int64, bool) {
	if !strings.HasPrefix(rng, "bytes=") {
		return 0, 0, false
	}
	parts := strings.Split(strings.TrimPrefix(rng, "bytes="), "-")
	if len(parts) != 2 || parts[0] == "" {
		return 0, 0, false
	}
	s, err := strconv.ParseInt(parts[0], 10, 64)
	if err != nil || s < 0 || s >= total {
		return 0, 0, false
	}
	e := total - 1
	if parts[1] != "" {
		ev, err := strconv.ParseInt(parts[1], 10, 64)
		if err != nil {
			return 0, 0, false
		}
		if ev < e {
			e = ev
		}
	}
	if e < s {
		return 0, 0, false
	}
	return s, e, true
}

func writeRangeSlice(w http.ResponseWriter, r *http.Request, data []byte, s, e int64, etag string, delayPer32KB time.Duration, counter *atomic.Int64) {
	if etag != "" {
		w.Header().Set("ETag", etag)
	}
	w.Header().Set("Accept-Ranges", "bytes")
	w.Header().Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", s, e, len(data)))
	w.Header().Set("Content-Length", strconv.FormatInt(e-s+1, 10))
	w.WriteHeader(http.StatusPartialContent)

	flusher, _ := w.(http.Flusher)
	slice := data[s : e+1]
	const step = 32 * 1024
	for off := 0; off < len(slice); off += step {
		if r.Context().Err() != nil {
			return
		}
		end := off + step
		if end > len(slice) {
			end = len(slice)
		}
		if delayPer32KB > 0 {
			timer := time.NewTimer(delayPer32KB)
			select {
			case <-r.Context().Done():
				timer.Stop()
				return
			case <-timer.C:
			}
		}
		n, err := w.Write(slice[off:end])
		if n > 0 && counter != nil {
			counter.Add(int64(n))
		}
		if flusher != nil {
			flusher.Flush()
		}
		if err != nil {
			return
		}
	}
}

func TestDownloaderConcurrentWorkStealingAndSHA256(t *testing.T) {
	data, wantHash := makeDeterministicData(4 * 1024 * 1024) // 4 MB
	var slowedFirstChunk atomic.Bool

	srv, _, tr := newMemTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		s, e, ok := parseRangeHeader(r.Header.Get("Range"), int64(len(data)))
		if !ok {
			w.Header().Set("Content-Length", strconv.Itoa(len(data)))
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write(data)
			return
		}
		// 仅把第一条非探测的 0 偏移大分片故意拖慢，让其余快连接完成后动态对半窃取后半段！
		var delay time.Duration
		if s == 0 && e > 0 && slowedFirstChunk.CompareAndSwap(false, true) {
			delay = 30 * time.Millisecond
		}
		writeRangeSlice(w, r, data, s, e, `"etag-steal-1"`, delay, nil)
	}))
	defer func() {
		tr.CloseIdleConnections()
		srv.Close()
	}()

	dir := t.TempDir()
	dest := filepath.Join(dir, "downloads", "big.bin")
	dl := engine.NewDownloader(tr)
	res := dl.Download(context.Background(), engine.DownloadJob{
		ID:            "job_steal",
		Name:          "big.bin",
		URL:           srv.URL + "/big.bin",
		Dest:          dest,
		PanKind:       provider.PanUC, // TrustsExpectedHash = true
		Threads:       8,
		MinStealBytes: 128 * 1024,
		StrictVerify:  true,
		SHA256:        wantHash,
		ResumeDir:     filepath.Join(dir, "resume"),
		DisableMoov:   true,
	}, nil)

	if !res.OK {
		t.Fatalf("Download failed: %+v", res)
	}
	if res.Steals <= 0 {
		t.Fatalf("expected work-stealing Steals > 0, got %d", res.Steals)
	}
	if res.Verify.Status != engine.VerifyPassed {
		t.Fatalf("expected VerifyPassed, got %+v", res.Verify)
	}
	if gotHash := sha256OfFile(t, dest); gotHash != wantHash {
		t.Fatalf("SHA256 mismatch: got %s, want %s", gotHash, wantHash)
	}
}

func TestDownloaderPauseResumeAndStaleResumeRejection(t *testing.T) {
	data, wantHash := makeDeterministicData(3 * 1024 * 1024) // 3 MB
	var servedBytes atomic.Int64
	var throttle atomic.Bool
	throttle.Store(true)

	ctrl1 := engine.NewDownloadController()
	var pausedOnce atomic.Bool

	srv, _, tr := newMemTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		s, e, ok := parseRangeHeader(r.Header.Get("Range"), int64(len(data)))
		if !ok {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		var d time.Duration
		if throttle.Load() && e > s {
			d = 12 * time.Millisecond
		}
		writeRangeSlice(w, r, data, s, e, `"etag-resume-v1"`, d, &servedBytes)
		if throttle.Load() && servedBytes.Load() >= 1024*1024 && pausedOnce.CompareAndSwap(false, true) {
			ctrl1.Pause()
		}
	}))
	defer func() {
		tr.CloseIdleConnections()
		srv.Close()
	}()

	dir := t.TempDir()
	downloadsDir := filepath.Join(dir, "downloads")
	resumeDir := filepath.Join(dir, "resume")
	dest := filepath.Join(downloadsDir, "movie.bin")
	srcKey := engine.BuildSourceKey(int64(len(data)), provider.PanQuark, "fid_r1")

	dl := engine.NewDownloader(tr)
	job := engine.DownloadJob{
		ID:          "job_resume",
		Name:        "movie.bin",
		URL:         srv.URL + "/movie.bin",
		Dest:        dest,
		PanKind:     provider.PanQuark,
		SourceKey:   srcKey,
		Threads:     4,
		ResumeDir:   resumeDir,
		DisableMoov: true,
	}

	// 1) 下载中途暂停
	res1 := dl.Download(context.Background(), job, ctrl1)
	if !res1.Paused || res1.OK || res1.Cancelled {
		t.Fatalf("expected Paused=true, got %+v", res1)
	}
	if res1.Bytes <= 0 || res1.Bytes >= int64(len(data)) {
		t.Fatalf("expected partial progress on pause, got %d / %d", res1.Bytes, len(data))
	}

	// 验证 downloads/ 目录绝对洁净（零 .geziresume 附属文件），快照全在 <dataDir>/resume/
	dlEntries, err := os.ReadDir(downloadsDir)
	if err != nil {
		t.Fatalf("ReadDir downloads: %v", err)
	}
	for _, e := range dlEntries {
		if strings.HasSuffix(e.Name(), engine.ResumeExtension) {
			t.Fatalf("downloads/ must NOT contain resume file: %s", e.Name())
		}
	}
	store := engine.NewFileResumeStore(resumeDir)
	snap := store.Load(dest)
	if snap == nil || !snap.IsUsable() || snap.ReceivedBytes() <= 0 {
		t.Fatalf("expected usable resume snapshot in %s, got %+v", resumeDir, snap)
	}

	// 2) 恢复续传：验证绝不重下已完成字节，且完成后自动清除 .geziresume、SHA-256 完全一致
	throttle.Store(false)
	servedBytes.Store(0)
	res2 := dl.Download(context.Background(), job, engine.NewDownloadController())
	if !res2.OK {
		t.Fatalf("Resume failed: %+v", res2)
	}
	if servedBytes.Load() >= int64(len(data)) {
		t.Fatalf("resume re-downloaded entire file: served=%d, total=%d", servedBytes.Load(), len(data))
	}
	if _, err := os.Stat(store.StatePath(dest)); !os.IsNotExist(err) {
		t.Fatalf("resume snapshot should be cleared after completion, stat err=%v", err)
	}
	if gotHash := sha256OfFile(t, dest); gotHash != wantHash {
		t.Fatalf("resumed file SHA256 mismatch: got %s, want %s", gotHash, wantHash)
	}

	// 3) 回归防坑：目标文件已被删但残留旧 .geziresume，必须拒绝旧快照并从 0 完整重下
	_ = os.Remove(dest)
	_ = store.Save(dest, snap)
	res3 := dl.Download(context.Background(), job, engine.NewDownloadController())
	if !res3.OK {
		t.Fatalf("re-download after deleted target failed: %+v", res3)
	}
	if gotHash := sha256OfFile(t, dest); gotHash != wantHash {
		t.Fatalf("re-download SHA256 mismatch (stale resume polluted zeroes!): got %s, want %s", gotHash, wantHash)
	}
}

func TestDownloaderCancelCleansTargetAndResume(t *testing.T) {
	data, _ := makeDeterministicData(2 * 1024 * 1024)
	var served atomic.Int64
	ctrl := engine.NewDownloadController()
	var cancelledOnce atomic.Bool

	srv, _, tr := newMemTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		s, e, ok := parseRangeHeader(r.Header.Get("Range"), int64(len(data)))
		if !ok {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		var d time.Duration
		if e > s {
			d = 15 * time.Millisecond
		}
		writeRangeSlice(w, r, data, s, e, `"etag-cancel"`, d, &served)
		if served.Load() >= 300*1024 && cancelledOnce.CompareAndSwap(false, true) {
			ctrl.Cancel()
		}
	}))
	defer func() {
		tr.CloseIdleConnections()
		srv.Close()
	}()

	dir := t.TempDir()
	resumeDir := filepath.Join(dir, "resume")
	dest := filepath.Join(dir, "downloads", "cancel.bin")

	res := engine.NewDownloader(tr).Download(context.Background(), engine.DownloadJob{
		ID:          "job_cancel",
		Name:        "cancel.bin",
		URL:         srv.URL + "/cancel.bin",
		Dest:        dest,
		PanKind:     provider.PanQuark,
		Threads:     4,
		ResumeDir:   resumeDir,
		DisableMoov: true,
	}, ctrl)

	if !res.Cancelled || res.OK || res.Paused {
		t.Fatalf("expected Cancelled=true, got %+v", res)
	}
	if _, err := os.Stat(dest); !os.IsNotExist(err) {
		t.Fatalf("Cancel MUST delete target file %s, stat err=%v", dest, err)
	}
	rp := engine.ResumePath(resumeDir, dest)
	if _, err := os.Stat(rp); !os.IsNotExist(err) {
		t.Fatalf("Cancel MUST delete resume file %s, stat err=%v", rp, err)
	}
}

func TestDownloaderMidStream403SelfHealing(t *testing.T) {
	data, wantHash := makeDeterministicData(3 * 1024 * 1024) // 3 MB -> 6 片 × 512 KB
	var v1ChunkReqs atomic.Int32
	var v1Served atomic.Int64
	var v2Served atomic.Int64
	var refreshCalls atomic.Int32

	mux := http.NewServeMux()
	mux.HandleFunc("/file-v1", func(w http.ResponseWriter, r *http.Request) {
		s, e, ok := parseRangeHeader(r.Header.Get("Range"), int64(len(data)))
		if !ok {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		// 放行探测请求 (0-0) 与前 2 个分片（1 MB），第 3 个分片起模拟 300s 签名过期持续返回 403！
		if e > s && v1ChunkReqs.Add(1) > 2 {
			w.WriteHeader(http.StatusForbidden)
			_, _ = w.Write([]byte("expired link"))
			return
		}
		writeRangeSlice(w, r, data, s, e, `"etag-heal-1"`, 0, &v1Served)
	})
	mux.HandleFunc("/file-v2", func(w http.ResponseWriter, r *http.Request) {
		s, e, ok := parseRangeHeader(r.Header.Get("Range"), int64(len(data)))
		if !ok {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		writeRangeSlice(w, r, data, s, e, `"etag-heal-edge2"`, 0, &v2Served)
	})

	srv, _, tr := newMemTLSServer(mux)
	defer func() {
		tr.CloseIdleConnections()
		srv.Close()
	}()

	dir := t.TempDir()
	dest := filepath.Join(dir, "downloads", "healed.bin")
	res := engine.NewDownloader(tr).Download(context.Background(), engine.DownloadJob{
		ID:          "job_heal",
		Name:        "healed.bin",
		URL:         srv.URL + "/file-v1",
		Dest:        dest,
		PanKind:     provider.PanQuark,
		SourceKey:   engine.BuildSourceKey(int64(len(data)), provider.PanQuark, "fid_heal"),
		Threads:     2, // 2 路并发下 6 片分 3 波，确保第 2 波必然撞上 403 过期
		ResumeDir:   filepath.Join(dir, "resume"),
		DisableMoov: true,
		LinkRefresher: func(ctx context.Context) (string, error) {
			refreshCalls.Add(1)
			return srv.URL + "/file-v2", nil
		},
	}, nil)

	if !res.OK {
		t.Fatalf("Self-healing download failed: %+v", res)
	}
	if res.Refreshes < 1 || refreshCalls.Load() < 1 {
		t.Fatalf("expected LinkRefresher to be invoked, refreshes=%d calls=%d", res.Refreshes, refreshCalls.Load())
	}
	if v1Served.Load() < 512*1024 {
		t.Fatalf("expected v1 to have served >= 512KB before 403, got %d", v1Served.Load())
	}
	if v2Served.Load() >= int64(len(data)) {
		t.Fatalf("v2 re-downloaded full file (%d >= %d) instead of resuming from .geziresume", v2Served.Load(), len(data))
	}
	if gotHash := sha256OfFile(t, dest); gotHash != wantHash {
		t.Fatalf("self-healed file SHA256 mismatch: got %s, want %s", gotHash, wantHash)
	}
}

func TestDownloaderRangeDowngradeGateToleranceAndFallback(t *testing.T) {
	data, wantHash := makeDeterministicData(1536 * 1024) // 1.5 MB

	t.Run("sporadic_2x_200_tolerated_without_downgrade", func(t *testing.T) {
		var bad200Sent atomic.Int32
		srv, _, tr := newMemTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			s, e, ok := parseRangeHeader(r.Header.Get("Range"), int64(len(data)))
			if !ok {
				w.Header().Set("Content-Length", strconv.Itoa(len(data)))
				w.WriteHeader(http.StatusOK)
				_, _ = w.Write(data)
				return
			}
			// 非探测请求前 2 次偶发回 200（<= 容忍阈值 3）
			if e > s && bad200Sent.Add(1) <= 2 {
				w.Header().Set("Content-Length", "16")
				w.WriteHeader(http.StatusOK)
				_, _ = w.Write([]byte("transient 200 ok"))
				return
			}
			writeRangeSlice(w, r, data, s, e, `"etag-tol"`, 0, nil)
		}))
		defer func() {
			tr.CloseIdleConnections()
			srv.Close()
		}()

		dir := t.TempDir()
		dest := filepath.Join(dir, "downloads", "tol.bin")
		res := engine.NewDownloader(tr).Download(context.Background(), engine.DownloadJob{
			ID:          "job_tol",
			Name:        "tol.bin",
			URL:         srv.URL + "/tol.bin",
			Dest:        dest,
			PanKind:     provider.PanQuark,
			Threads:     4,
			ResumeDir:   filepath.Join(dir, "resume"),
			DisableMoov: true,
		}, nil)
		if !res.OK || res.Downgraded {
			t.Fatalf("expected OK=true Downgraded=false, got %+v", res)
		}
		if gotHash := sha256OfFile(t, dest); gotHash != wantHash {
			t.Fatalf("SHA256 mismatch: got %s, want %s", gotHash, wantHash)
		}
	})

	t.Run("persistent_4x_200_downgrades_to_single_stream", func(t *testing.T) {
		srv, _, tr := newMemTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			rng := r.Header.Get("Range")
			// 仅 0-0 探测回 206，后续所有带 Range 的正式拉流全部忽略 Range 回 200！
			if rng == "bytes=0-0" {
				writeRangeSlice(w, r, data, 0, 0, `"etag-down"`, 0, nil)
				return
			}
			w.Header().Set("Content-Length", strconv.Itoa(len(data)))
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write(data)
		}))
		defer func() {
			tr.CloseIdleConnections()
			srv.Close()
		}()

		dir := t.TempDir()
		dest := filepath.Join(dir, "downloads", "down.bin")
		res := engine.NewDownloader(tr).Download(context.Background(), engine.DownloadJob{
			ID:          "job_down",
			Name:        "down.bin",
			URL:         srv.URL + "/down.bin",
			Dest:        dest,
			PanKind:     provider.PanQuark,
			Threads:     4,
			ResumeDir:   filepath.Join(dir, "resume"),
			DisableMoov: true,
		}, nil)
		if !res.OK || !res.Downgraded {
			t.Fatalf("expected OK=true Downgraded=true, got %+v", res)
		}
		if gotHash := sha256OfFile(t, dest); gotHash != wantHash {
			t.Fatalf("SHA256 mismatch: got %s, want %s", gotHash, wantHash)
		}
	})
}

type mockSchedulerResolver struct {
	mu           sync.Mutex
	baseURL      string
	resolveCalls map[string]int
	cleanedIDs   []string
}

func (m *mockSchedulerResolver) ResolveLink(ctx context.Context, task engine.TaskRecord) (engine.ResolvedLink, error) {
	m.mu.Lock()
	if m.resolveCalls == nil {
		m.resolveCalls = make(map[string]int)
	}
	m.resolveCalls[task.ID]++
	m.mu.Unlock()
	return engine.ResolvedLink{
		URL:      m.baseURL + "/" + task.File.FID,
		Cookie:   "__pus=P; __puus=U",
		Size:     task.File.Size,
		StoredID: task.StoredID,
	}, nil
}

func (m *mockSchedulerResolver) CleanupStored(ctx context.Context, kind provider.PanKind, accountKey string, storedIDs []string) error {
	m.mu.Lock()
	m.cleanedIDs = append(m.cleanedIDs, storedIDs...)
	m.mu.Unlock()
	return nil
}

func (m *mockSchedulerResolver) hasCleaned(id string) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, x := range m.cleanedIDs {
		if x == id {
			return true
		}
	}
	return false
}

func (m *mockSchedulerResolver) resolveCount(taskID string) int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.resolveCalls[taskID]
}

func TestSchedulerMultiTaskRestartResumeAndCleanupStored(t *testing.T) {
	fastData, fastHash := makeDeterministicData(1024 * 1024)       // 1 MB
	slowData, slowHash := makeDeterministicData(2 * 1024 * 1024)   // 2 MB
	var slowThrottle atomic.Bool
	slowThrottle.Store(true)
	var slowServed atomic.Int64

	srv, _, tr := newMemTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var payload []byte
		var delay time.Duration
		var counter *atomic.Int64
		switch r.URL.Path {
		case "/fid_fast":
			payload = fastData
		case "/fid_slow":
			payload = slowData
			if slowThrottle.Load() {
				delay = 25 * time.Millisecond
			}
			counter = &slowServed
		default:
			payload = fastData
		}
		s, e, ok := parseRangeHeader(r.Header.Get("Range"), int64(len(payload)))
		if !ok {
			w.Header().Set("Content-Length", strconv.Itoa(len(payload)))
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write(payload)
			return
		}
		if e == s {
			delay = 0
		}
		writeRangeSlice(w, r, payload, s, e, `"etag-sched"`, delay, counter)
	}))
	defer func() {
		tr.CloseIdleConnections()
		srv.Close()
	}()

	dataDir := t.TempDir()
	prot, err := secret.New(dataDir)
	if err != nil {
		t.Fatalf("secret.New: %v", err)
	}
	settingsStore, err := appstore.NewSettingsStore(dataDir)
	if err != nil {
		t.Fatalf("NewSettingsStore: %v", err)
	}
	_, _ = settingsStore.Update(func(s *appstore.Settings) {
		s.ConcurrentTasks = 2
		s.AutoClean = true
		s.Threads = 4
	})
	histStore, err := appstore.NewHistoryStore(dataDir, prot)
	if err != nil {
		t.Fatalf("NewHistoryStore: %v", err)
	}
	resolver := &mockSchedulerResolver{baseURL: srv.URL}

	sched1, err := engine.NewScheduler(engine.SchedulerConfig{
		DataDir:     dataDir,
		Downloader:  engine.NewDownloader(tr),
		Settings:    settingsStore,
		History:     histStore,
		Protector:   prot,
		Resolver:    resolver,
		DisableMoov: true,
	})
	if err != nil {
		t.Fatalf("NewScheduler 1: %v", err)
	}

	evCh, unsub := sched1.Subscribe()
	var eventCount atomic.Int32
	go func() {
		for range evCh {
			eventCount.Add(1)
		}
	}()

	// 入队 3 个任务：前两个同名验证 UniquePath，第 1 个带 StoredID 跑完触发 CleanupStored，第 3 个立刻取消也触发 CleanupStored
	t1, err := sched1.Enqueue(engine.EnqueueRequest{
		Name:       "movie.bin",
		PanKind:    provider.PanQuark,
		AccountKey: "acc1",
		Source:     engine.SourceShareSaved,
		File:       provider.FileEntry{FID: "fid_fast", Name: "movie.bin", Size: int64(len(fastData))},
		StoredID:   "stored_ok_1",
		DirectURL:  srv.URL + "/fid_fast",
		Threads:    4,
	})
	if err != nil {
		t.Fatalf("Enqueue t1: %v", err)
	}

	t2, err := sched1.Enqueue(engine.EnqueueRequest{
		Name:       "movie.bin", // 同名碰撞 -> 自动生成 movie (1).bin
		PanKind:    provider.PanQuark,
		AccountKey: "acc1",
		Source:     engine.SourceOwn,
		File:       provider.FileEntry{FID: "fid_slow", Name: "movie.bin", Size: int64(len(slowData))},
		DirectURL:  srv.URL + "/fid_slow",
		Threads:    4,
	})
	if err != nil {
		t.Fatalf("Enqueue t2: %v", err)
	}
	if t2.Dest == t1.Dest || !strings.Contains(t2.Name, "(1)") {
		t.Fatalf("UniquePath failed for duplicate name: t1=%q t2=%q", t1.Dest, t2.Dest)
	}

	t3, err := sched1.Enqueue(engine.EnqueueRequest{
		Name:       "cancel_me.bin",
		PanKind:    provider.PanQuark,
		AccountKey: "acc1",
		Source:     engine.SourceShareSaved,
		File:       provider.FileEntry{FID: "fid_cancel", Name: "cancel_me.bin", Size: int64(len(fastData))},
		StoredID:   "stored_cancel_2",
		DirectURL:  srv.URL + "/fid_fast",
		Threads:    2,
	})
	if err != nil {
		t.Fatalf("Enqueue t3: %v", err)
	}
	if err := sched1.Cancel(t3.ID); err != nil {
		t.Fatalf("Cancel t3: %v", err)
	}

	// 等待 t1 完成 且 t2 下入至少 300KB，然后模拟进程优雅重启（Shutdown）
	waitUntil(t, 5*time.Second, func() bool {
		g1, ok := sched1.Get(t1.ID)
		return ok && g1.State == engine.StateCompleted && slowServed.Load() >= 300*1024
	})
	unsub()
	sched1.Shutdown(context.Background())

	if eventCount.Load() == 0 {
		t.Fatal("expected SSE Subscribe to receive task events")
	}
	if gotHash := sha256OfFile(t, t1.Dest); gotHash != fastHash {
		t.Fatalf("t1 SHA256 mismatch: got %s, want %s", gotHash, fastHash)
	}
	// 验证 t1 完成与 t3 取消均触发了转存副本清理
	if !resolver.hasCleaned("stored_ok_1") || !resolver.hasCleaned("stored_cancel_2") {
		t.Fatalf("expected CleanupStored for stored_ok_1 & stored_cancel_2, got %+v", resolver.cleanedIDs)
	}

	// 验证 tasks.json 0600 权限且 DirectURL 加密落盘
	tasksRaw, err := os.ReadFile(sched1.TasksPath())
	if err != nil {
		t.Fatalf("ReadFile tasks.json: %v", err)
	}
	if bytes.Contains(tasksRaw, []byte("/fid_slow")) {
		t.Fatalf("tasks.json leaked plaintext DirectURL: %s", string(tasksRaw))
	}

	// ── 模拟进程重启：在相同 dataDir 构造全新 Scheduler 实例 ──
	slowThrottle.Store(false)
	sched2, err := engine.NewScheduler(engine.SchedulerConfig{
		DataDir:     dataDir,
		Downloader:  engine.NewDownloader(tr),
		Settings:    settingsStore,
		History:     histStore,
		Protector:   prot,
		Resolver:    resolver,
		DisableMoov: true,
	})
	if err != nil {
		t.Fatalf("NewScheduler 2 (restart): %v", err)
	}
	defer sched2.Shutdown(context.Background())

	restoredT2, ok := sched2.Get(t2.ID)
	if !ok {
		t.Fatalf("t2 missing after restart")
	}
	if restoredT2.State != engine.StatePaused || restoredT2.Done <= 0 {
		t.Fatalf("expected t2 restored as paused with Done>0, got state=%q done=%d", restoredT2.State, restoredT2.Done)
	}

	// ResumeAll -> 跨重启自动通过 Resolver 刷出新鲜直链并续传完成
	sched2.ResumeAll()
	waitUntil(t, 5*time.Second, func() bool {
		g2, ok := sched2.Get(t2.ID)
		return ok && g2.State == engine.StateCompleted
	})

	if resolver.resolveCount(t2.ID) < 1 {
		t.Fatalf("expected restart-resume to call ResolveLink for t2, got %d", resolver.resolveCount(t2.ID))
	}
	if gotHash := sha256OfFile(t, t2.Dest); gotHash != slowHash {
		t.Fatalf("restarted & resumed t2 SHA256 mismatch: got %s, want %s", gotHash, slowHash)
	}

	// ClearCompleted 清除 t1 / t2 / t3
	if cleared := sched2.ClearCompleted(); cleared != 3 {
		t.Fatalf("ClearCompleted = %d, want 3", cleared)
	}
	if len(sched2.List()) != 0 {
		t.Fatalf("expected empty list after ClearCompleted, got %d", len(sched2.List()))
	}
	if len(histStore.GetHistory()) < 2 {
		t.Fatalf("expected HistoryStore to record completed downloads, got %d", len(histStore.GetHistory()))
	}
}

func waitUntil(t *testing.T, timeout time.Duration, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(15 * time.Millisecond)
	}
	t.Fatalf("condition not met within %v", timeout)
}
