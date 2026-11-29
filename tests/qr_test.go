package gezi_tests

import (
	"context"
	"encoding/json"
	"encoding/xml"
	"fmt"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"gezi/provider/qr"
)

func TestQREncodeMatrixAndSVG(t *testing.T) {
	if _, err := qr.Encode(""); err == nil {
		t.Fatal("empty text should return error")
	}
	if _, err := qr.Encode(strings.Repeat("A", 700)); err == nil {
		t.Fatal("overlong text should return error")
	}

	samples := []struct {
		name      string
		text      string
		wantMinSz int
	}{
		{"v1 short", "https://quark.cn", 21},
		{
			"quark login url",
			"https://su.quark.cn/4_eMHBJ?token=tok_abcdef1234567890&client_id=532&ssb=weblogin&uc_param_str=&uc_biz_str=S:custom|OPT:SAREA@0|OPT:IMMERSIVE@1|OPT:BACK_BTN_STYLE@0",
			45, // >= Version 7 (exercises alignment + version info bits)
		},
		{"utf8 long", "夸克网盘扫码登录-" + strings.Repeat("0123456789abcdef", 18), 61},
	}

	for _, tc := range samples {
		t.Run(tc.name, func(t *testing.T) {
			m, err := qr.Encode(tc.text)
			if err != nil {
				t.Fatalf("Encode: %v", err)
			}
			sz := len(m)
			if sz < tc.wantMinSz || (sz-17)%4 != 0 {
				t.Fatalf("invalid QR matrix size %d (want >= %d and 4v+17)", sz, tc.wantMinSz)
			}
			for r := 0; r < sz; r++ {
				if len(m[r]) != sz {
					t.Fatalf("row %d length = %d, want %d", r, len(m[r]), sz)
				}
			}

			// 校验 3 个 7x7 定位块（外框全黑、内框全白、中心 3x3 全黑）
			corners := [][2]int{{0, 0}, {0, sz - 7}, {sz - 7, 0}}
			for _, c := range corners {
				for dr := 0; dr < 7; dr++ {
					for dc := 0; dc < 7; dc++ {
						wantDark := dr == 0 || dr == 6 || dc == 0 || dc == 6 ||
							(dr >= 2 && dr <= 4 && dc >= 2 && dc <= 4)
						if m[c[0]+dr][c[1]+dc] != wantDark {
							t.Fatalf("finder mismatch at corner=%v (%d,%d): got %v want %v", c, dr, dc, m[c[0]+dr][c[1]+dc], wantDark)
						}
					}
				}
			}

			// 校验深色固定点 (size-8, 8) 与定时图形 (row 6 / col 6)
			if !m[sz-8][8] {
				t.Fatalf("dark module (%d, 8) must be true", sz-8)
			}
			for i := 8; i <= sz-9; i++ {
				want := (i % 2) == 0
				if m[6][i] != want || m[i][6] != want {
					t.Fatalf("timing pattern mismatch at %d", i)
				}
			}

			// 校验 SVG 矢量输出为合法 XML，且 viewBox 含 quietZone
			svg, err := qr.EncodeSVG(tc.text, 4)
			if err != nil {
				t.Fatalf("EncodeSVG: %v", err)
			}
			var parsed struct {
				XMLName xml.Name `xml:"svg"`
				ViewBox string   `xml:"viewBox,attr"`
				Path    struct {
					D string `xml:"d,attr"`
				} `xml:"path"`
			}
			if err := xml.Unmarshal([]byte(svg), &parsed); err != nil {
				t.Fatalf("SVG is not valid XML: %v\n%s", err, svg)
			}
			wantVB := fmt.Sprintf("0 0 %d %d", sz+8, sz+8)
			if parsed.ViewBox != wantVB {
				t.Fatalf("viewBox = %q, want %q", parsed.ViewBox, wantVB)
			}
			if !strings.HasPrefix(parsed.Path.D, "M") {
				t.Fatalf("SVG path d unexpected: %q", parsed.Path.D)
			}
		})
	}
}

func TestQRLoginServiceStateMachineAndBridgeRedirectCookies(t *testing.T) {
	var pollStep atomic.Int32
	var sawRedirectCookie atomic.Bool
	var sawEnrichCookies atomic.Bool

	mux := http.NewServeMux()
	mux.HandleFunc("/cas/ajax/getTokenForQrcodeLogin", func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		if q.Get("client_id") != "532" || q.Get("v") != "1.2" || q.Get("request_id") == "" {
			http.Error(w, "missing required params", http.StatusBadRequest)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"status":  qr.StatusOK,
			"message": "ok",
			"data": map[string]any{
				"members": map[string]any{"token": "TOK_TEST_12345"},
			},
		})
	})

	mux.HandleFunc("/cas/ajax/getServiceTicketByQrcodeToken", func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		// 硬核约束：轮询必须带 client_id=532&v=1.2，否则模拟 uop 返回 50004002
		if q.Get("client_id") != "532" || q.Get("v") != "1.2" {
			_ = json.NewEncoder(w).Encode(map[string]any{
				"status":  qr.StatusTokenMissing,
				"message": "Token Not Found",
			})
			return
		}
		if q.Get("token") == "EXPIRED_TOK" {
			_ = json.NewEncoder(w).Encode(map[string]any{
				"status":  qr.StatusTokenExpired,
				"message": "Token Expired",
			})
			return
		}

		step := pollStep.Add(1)
		switch step {
		case 1, 2: // 连续两次未扫码（测试 onStage 去重）
			_ = json.NewEncoder(w).Encode(map[string]any{
				"status":  qr.StatusWaitingScan,
				"message": "Query result is empty",
			})
		case 3: // 已扫码待确认
			_ = json.NewEncoder(w).Encode(map[string]any{
				"status":  50004008,
				"message": "Scanned, waiting confirm",
			})
		default: // 确认成功拿到 service_ticket
			_ = json.NewEncoder(w).Encode(map[string]any{
				"status":  qr.StatusOK,
				"message": "ok",
				"data": map[string]any{
					"members": map[string]any{"service_ticket": "ST_OK_999"},
				},
			})
		}
	})

	// AccountBridge: /account/info 先 302 种下 __pus，再跳到 /account/info-final 返回昵称/头像/UID
	mux.HandleFunc("/account/info", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("st") == "ST_OK_999" {
			http.SetCookie(w, &http.Cookie{Name: "__pus", Value: "PUS_FROM_302_HOP", Path: "/"})
			http.Redirect(w, r, "/account/info-final", http.StatusFound)
			return
		}
		// FetchAccountInfo 直接访问
		if strings.Contains(r.Header.Get("Cookie"), "__pus=PUS_FROM_302_HOP") {
			_ = json.NewEncoder(w).Encode(map[string]any{
				"success": true,
				"data": map[string]any{
					"nickname":  "扫码测试号",
					"avatarUri": "https://img.quark.cn/av.jpg",
					"id":        987654,
				},
			})
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"success": true, "data": map[string]any{}})
	})
	mux.HandleFunc("/account/info-final", func(w http.ResponseWriter, r *http.Request) {
		if strings.Contains(r.Header.Get("Cookie"), "__pus=PUS_FROM_302_HOP") {
			sawRedirectCookie.Store(true)
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"success": true,
			"data": map[string]any{
				"nickname":  "扫码测试号",
				"avatarUri": "https://img.quark.cn/av.jpg",
				"id":        "UID_778899",
			},
		})
	})

	// 3 条补全 URL：第 2 条下发 __puus，第 3 条验证 __pus 与 __puus 均已带出
	mux.HandleFunc("/enrich/1", func(w http.ResponseWriter, r *http.Request) {
		http.SetCookie(w, &http.Cookie{Name: "b-user-id", Value: "b123", Path: "/"})
		w.WriteHeader(http.StatusOK)
	})
	mux.HandleFunc("/enrich/2", func(w http.ResponseWriter, r *http.Request) {
		http.SetCookie(w, &http.Cookie{Name: "__puus", Value: "PUUS_FROM_ENRICH2", Path: "/"})
		w.WriteHeader(http.StatusOK)
	})
	mux.HandleFunc("/enrich/3", func(w http.ResponseWriter, r *http.Request) {
		ck := r.Header.Get("Cookie")
		if strings.Contains(ck, "__pus=PUS_FROM_302_HOP") && strings.Contains(ck, "__puus=PUUS_FROM_ENRICH2") {
			sawEnrichCookies.Store(true)
		}
		w.WriteHeader(http.StatusOK)
	})

	srv, _, tr := newMemTLSServer(mux)
	defer srv.Close()

	bridge := qr.NewAccountBridge(qr.BridgeConfig{
		Transport:  tr,
		PanBaseURL: srv.URL,
		EnrichURLs: []string{
			srv.URL + "/enrich/1",
			srv.URL + "/enrich/2",
			srv.URL + "/enrich/3",
		},
		Timeout: 5 * time.Second,
	})
	svc := qr.NewLoginService(qr.LoginConfig{
		Transport:    tr,
		Bridge:       bridge,
		UOPBaseURL:   srv.URL,
		PollInterval: 10 * time.Millisecond,
		Timeout:      5 * time.Second,
	})

	ctx := context.Background()

	// 1) GetQRCode
	code, err := svc.GetQRCode(ctx)
	if err != nil {
		t.Fatalf("GetQRCode: %v", err)
	}
	if code.Token != "TOK_TEST_12345" || !strings.Contains(code.QRURL, "TOK_TEST_12345") || !strings.Contains(code.QRSVG, "<svg") {
		t.Fatalf("unexpected QRCodeResult: %+v", code)
	}

	// 2) PollOnce 过期码
	expRes, err := svc.PollOnce(ctx, "EXPIRED_TOK")
	if err != nil || expRes.Stage != qr.StageExpired || expRes.Status != qr.StatusTokenExpired {
		t.Fatalf("expired poll = (%+v, %v)", expRes, err)
	}

	// 3) PollLoop 四态完整流转 + 重复状态去重回调
	var stages []qr.Stage
	res, err := svc.PollLoop(ctx, code.Token, 2*time.Second, func(r qr.PollResult) {
		stages = append(stages, r.Stage)
	})
	if err != nil {
		t.Fatalf("PollLoop: %v", err)
	}
	if res.Stage != qr.StageGotTicket || res.Ticket != "ST_OK_999" {
		t.Fatalf("PollLoop final = %+v", res)
	}
	wantStages := []qr.Stage{qr.StageWaitingScan, qr.StageScannedWaitConfirm, qr.StageGotTicket}
	if len(stages) != len(wantStages) {
		t.Fatalf("callback stages = %v, want %v (duplicate WaitingScan should be deduplicated)", stages, wantStages)
	}
	for i := range wantStages {
		if stages[i] != wantStages[i] {
			t.Fatalf("stage[%d] = %q, want %q", i, stages[i], wantStages[i])
		}
	}

	// 4) ExchangeTicket（验证 302 中间跳 __pus 收集与转发 + 3 跳 Enrich 补全 __puus）
	outcome := svc.ExchangeTicket(ctx, res.Ticket)
	if !outcome.OK {
		t.Fatalf("ExchangeTicket failed: %+v", outcome)
	}
	if !sawRedirectCookie.Load() {
		t.Fatal("302 hop Set-Cookie __pus was NOT forwarded to redirect target")
	}
	if !sawEnrichCookies.Load() {
		t.Fatal("EnrichURLs did NOT receive accumulated __pus + __puus")
	}
	if !strings.Contains(outcome.Cookie, "__pus=PUS_FROM_302_HOP") || !strings.Contains(outcome.Cookie, "__puus=PUUS_FROM_ENRICH2") {
		t.Fatalf("unexpected exchanged cookie: %q", outcome.Cookie)
	}
	if outcome.Nickname != "扫码测试号" || outcome.Avatar != "https://img.quark.cn/av.jpg" || outcome.UID != "UID_778899" {
		t.Fatalf("unexpected account metadata: %+v", outcome)
	}

	// 5) FetchAccountInfo
	info := bridge.FetchAccountInfo(ctx, outcome.Cookie)
	if !info.OK || info.Nickname != "扫码测试号" || info.UID != "987654" {
		t.Fatalf("FetchAccountInfo = %+v", info)
	}
}
