package gezi_tests

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"gezi/core/tlstransport"
	"gezi/provider"
)

func TestTLSTransportDoAndRangeChunk(t *testing.T) {
	payload := bytes.Repeat([]byte("0123456789ABCDEF"), 1024) // 16 KB

	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/info":
			if r.Header.Get("X-Test-Header") != "gezi-ok" {
				http.Error(w, "missing header", http.StatusBadRequest)
				return
			}
			http.SetCookie(w, &http.Cookie{Name: "__pus", Value: "pus_val_123"})
			http.SetCookie(w, &http.Cookie{Name: "__puus", Value: "puus_val_456"})
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"code":0,"ok":true}`))

		case "/cdn/file.bin":
			w.Header().Set("ETag", `"etag-v1"`)
			w.Header().Set("Last-Modified", "Wed, 21 Oct 2025 07:28:00 GMT")
			if r.Header.Get("Range") == "bytes=100-599" {
				w.Header().Set("Content-Range", fmt.Sprintf("bytes 100-599/%d", len(payload)))
				w.WriteHeader(http.StatusPartialContent)
				_, _ = w.Write(payload[100:600])
				return
			}
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write(payload)
		case "/cdn/slow":
			time.Sleep(250 * time.Millisecond)
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte("slow"))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	// 1. 严禁跳过证书校验：不信任自签 CA 时必须失败
	defaultTr := tlstransport.New(tlstransport.Config{Timeout: 5 * time.Second})
	defer defaultTr.CloseIdleConnections()
	if _, err := defaultTr.Do(context.Background(), tlstransport.Request{
		Method: http.MethodGet,
		URL:    srv.URL + "/api/info",
	}); err == nil {
		t.Fatalf("transport must reject untrusted self-signed cert")
	}

	// 2. 注入测试服务 CA 后验证主机名校验（httptest 证书 SAN 不含 localhost）
	pool := x509.NewCertPool()
	pool.AddCert(srv.Certificate())
	tr := tlstransport.New(tlstransport.Config{
		Timeout: 5 * time.Second,
		RootCAs: pool,
	})
	defer tr.CloseIdleConnections()

	wrongHostURL := strings.Replace(srv.URL, "127.0.0.1", "localhost", 1) + "/api/info"
	if _, err := tr.Do(context.Background(), tlstransport.Request{
		Method: http.MethodGet,
		URL:    wrongHostURL,
	}); err == nil {
		t.Fatalf("transport must reject hostname mismatch for %q", wrongHostURL)
	}

	// 3. 验证正常 Do 与 Set-Cookie 解析
	resp, err := tr.Do(context.Background(), tlstransport.Request{
		Method:  http.MethodGet,
		URL:     srv.URL + "/api/info",
		Headers: map[string]string{"X-Test-Header": "gezi-ok"},
	})
	if err != nil {
		t.Fatalf("Do failed: %v", err)
	}
	if !resp.OK() || resp.StatusCode != 200 || string(resp.Body) != `{"code":0,"ok":true}` {
		t.Fatalf("unexpected Do response: status=%d body=%q", resp.StatusCode, string(resp.Body))
	}
	if len(resp.Cookies) != 2 {
		t.Fatalf("expected 2 cookies, got %+v", resp.Cookies)
	}

	// 4. 验证流式 Range 下载 OpenChunk（含首字节 Timeout 参数与完整流读取）
	chunk, err := tr.OpenChunk(context.Background(), tlstransport.ChunkRequest{
		URL:       srv.URL + "/cdn/file.bin",
		Start:     100,
		End:       599,
		Timeout:   2 * time.Second,
		UserAgent: provider.ProfileFor(provider.PanQuark).DownloadUserAgent,
		Referer:   "https://pan.quark.cn/",
	})
	if err != nil {
		t.Fatalf("OpenChunk failed: %v", err)
	}
	defer chunk.Body.Close()

	gotBytes, err := io.ReadAll(chunk.Body)
	if err != nil {
		t.Fatalf("read chunk body: %v", err)
	}
	if chunk.StatusCode != http.StatusPartialContent {
		t.Fatalf("chunk status = %d, want 206", chunk.StatusCode)
	}
	if chunk.ContentRangeStart != 100 || chunk.ContentRangeEnd != 599 || chunk.ContentRangeTotal != int64(len(payload)) {
		t.Fatalf("unexpected Content-Range: start=%d end=%d total=%d",
			chunk.ContentRangeStart, chunk.ContentRangeEnd, chunk.ContentRangeTotal)
	}
	if chunk.ETag != `"etag-v1"` || chunk.LastModified == "" {
		t.Fatalf("missing ETag/Last-Modified: etag=%q lm=%q", chunk.ETag, chunk.LastModified)
	}
	if !bytes.Equal(gotBytes, payload[100:600]) {
		t.Fatalf("chunk bytes mismatch (len=%d)", len(gotBytes))
	}

	// 5. 验证 OpenChunk 慢响应头超时生效
	if slowChunk, err := tr.OpenChunk(context.Background(), tlstransport.ChunkRequest{
		URL:     srv.URL + "/cdn/slow",
		Start:   0,
		End:     -1,
		Timeout: 50 * time.Millisecond,
	}); err == nil {
		_ = slowChunk.Body.Close()
		t.Fatalf("expected timeout error on slow response header")
	}
}

// TestLiveQuarkTLS 实测 pan.quark.cn 与 Go 1.27 原生 PQ-TLS（X25519MLKEM768）的真实连通性。
// 默认跳过，设置 GEZI_LIVE_TLS_TEST=1 时执行。
func TestLiveQuarkTLS(t *testing.T) {
	if os.Getenv("GEZI_LIVE_TLS_TEST") != "1" {
		t.Skip("set GEZI_LIVE_TLS_TEST=1 to run live pan.quark.cn TLS probe")
	}

	// 1. 直接握手检查协商出的 TLS 版本与曲线
	dialer := &tls.Dialer{
		Config: &tls.Config{
			MinVersion: tls.VersionTLS12,
			CurvePreferences: []tls.CurveID{
				tls.X25519MLKEM768,
				tls.X25519,
				tls.CurveP256,
				tls.CurveP384,
			},
		},
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	rawConn, err := dialer.DialContext(ctx, "tcp", "pan.quark.cn:443")
	if err != nil {
		t.Fatalf("direct TLS dial pan.quark.cn failed: %v", err)
	}
	tlsConn := rawConn.(*tls.Conn)
	state := tlsConn.ConnectionState()
	t.Logf("pan.quark.cn handshake OK: version=0x%x cipher=0x%x curve=%v server=%s",
		state.Version, state.CipherSuite, state.CurveID, state.ServerName)
	_ = rawConn.Close()

	// 2. 使用 TlsTransport 发真实请求
	tr := tlstransport.New(tlstransport.Config{Timeout: 15 * time.Second})
	defer tr.CloseIdleConnections()

	prof := provider.ProfileFor(provider.PanQuark)
	resp, err := tr.Do(ctx, tlstransport.Request{
		Method: http.MethodGet,
		URL:    "https://pan.quark.cn/account/info?fr=pc&platform=pc",
		Headers: map[string]string{
			"User-Agent":      prof.DownloadUserAgent,
			"Referer":         prof.Referer,
			"Accept":          "application/json, text/plain, */*",
			"Accept-Language": "zh-CN,zh;q=0.9",
		},
	})
	if err != nil {
		t.Fatalf("TlsTransport.Do(pan.quark.cn) failed: %v", err)
	}
	preview := string(resp.Body)
	if len(preview) > 200 {
		preview = preview[:200] + "..."
	}
	t.Logf("pan.quark.cn response: backend=%s status=%d cookies=%d body=%s",
		tr.Backend(), resp.StatusCode, len(resp.Cookies), strings.ReplaceAll(preview, "\n", " "))
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("expected HTTP 200 from pan.quark.cn, got %d", resp.StatusCode)
	}
}
