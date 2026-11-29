package gezi_tests

import (
	"testing"

	"gezi/provider"
)

func TestPanURLParserAllFourPansAndEdgeCases(t *testing.T) {
	// 四家网盘标准链接 + 提取码 + 子目录 FID
	cases := []struct {
		name     string
		input    string
		wantKind provider.PanKind
		wantID   string
		wantPwd  string
		wantFID  string
	}{
		{
			name:     "quark share with pwd and subdir fid",
			input:    "我用夸克网盘分享了文件 链接：https://pan.quark.cn/s/abcdef123456/0123456789abcdef0123456789abcdef?pwd=xy89",
			wantKind: provider.PanQuark,
			wantID:   "abcdef123456",
			wantPwd:  "xy89",
			wantFID:  "0123456789abcdef0123456789abcdef",
		},
		{
			name:     "uc bare url with chinese passcode",
			input:    "drive.uc.cn/s/ucshare9988 提取码：aB12",
			wantKind: provider.PanUC,
			wantID:   "ucshare9988",
			wantPwd:  "aB12",
			wantFID:  "0",
		},
		{
			name:     "aliyun alipan share",
			input:    "https://www.alipan.com/s/AliShare001?pwd=9988",
			wantKind: provider.PanAliyun,
			wantID:   "AliShare001",
			wantPwd:  "9988",
			wantFID:  "0",
		},
		{
			name:     "xunlei share",
			input:    "https://pan.xunlei.com/s/VNxunlei_123?pwd=ab12#",
			wantKind: provider.PanXunlei,
			wantID:   "VNxunlei_123",
			wantPwd:  "ab12",
			wantFID:  "0",
		},
		{
			name:     "pwd1234 trap must not misparse shareId as passcode",
			input:    "https://pan.quark.cn/s/pwd1234",
			wantKind: provider.PanQuark,
			wantID:   "pwd1234",
			wantPwd:  "",
			wantFID:  "0",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ref, ok := provider.ParseShareURL(tc.input)
			if !ok || ref == nil {
				t.Fatalf("ParseShareURL(%q) returned false", tc.input)
			}
			if ref.Kind != tc.wantKind || ref.ShareID != tc.wantID || ref.Passcode != tc.wantPwd || ref.StartFID != tc.wantFID {
				t.Fatalf("got %+v, want kind=%s id=%s pwd=%s fid=%s",
					ref, tc.wantKind, tc.wantID, tc.wantPwd, tc.wantFID)
			}
		})
	}

	// 域名伪装必须拒绝
	spoofed := []string{
		"https://quark.cn.evil.com/s/abcdef1234",
		"https://pan.uc.cn.attacker.org/s/abcdef1234",
		"https://alipan.com.fake.net/s/abcdef1234",
		"https://xunlei.com.bad.io/s/abcdef1234",
	}
	for _, s := range spoofed {
		if ref, ok := provider.ParseShareURL(s); ok || ref != nil {
			t.Fatalf("spoofed domain %q should be rejected, got %+v", s, ref)
		}
	}
}

func TestShareKoulingAndCommandDetection(t *testing.T) {
	res := provider.ParseShareInput("/~469d3M9zTu~:/")
	if !res.IsKouling || res.Kouling != "469d3M9zTu" || res.Ref != nil {
		t.Fatalf("ParseShareInput kouling = %+v", res)
	}
	if !provider.LooksLikeCommand("/~469d3M9zTu~:/") {
		t.Fatalf("LooksLikeCommand should recognize quark kouling")
	}
	if provider.LooksLikeCommand("https://pan.quark.cn/s/abcdef1234") {
		t.Fatalf("URL must not be classified as command")
	}
}

func TestClientProfilesAndForbiddenHeaders(t *testing.T) {
	xl := provider.ProfileFor(provider.PanXunlei)
	headers := map[string]string{"Sec-Ch-Ua": "should-stay-if-explicit"}
	// 迅雷 CommonHeaders 不含 Sec-Ch-Ua，且 ForbiddenHeaders 显式屏蔽
	xl.ApplyHeaders(headers)
	if _, banned := xl.ForbiddenHeaders["sec-ch-ua"]; !banned {
		t.Fatalf("xunlei profile must forbid sec-ch-ua")
	}

	qk := provider.ProfileFor(provider.PanQuark)
	if qk.APIUserAgent != qk.DownloadUserAgent {
		t.Fatalf("quark API UA and Download UA must stay identical")
	}
	if q := qk.QueryString(); q == "" {
		t.Fatalf("quark profile query string should not be empty")
	}
}
