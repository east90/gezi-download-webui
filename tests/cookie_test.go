package gezi_tests

import (
	"testing"

	"gezi/core/cookie"
	"gezi/provider"
)

func TestCookieParseFormats(t *testing.T) {
	// 1. 原始串（带 BOM、Cookie: 前缀、跨行、大小写重复）
	raw := "\uFEFFCookie: __pus=old1; a=1;\n__PUS=new2; __puus=val3"
	got := cookie.Parse(raw)
	if v, ok := cookie.Get(got, "__pus"); !ok || v != "new2" {
		t.Fatalf("case-insensitive dedup failed: got=%q (__pus=%q)", got, v)
	}
	if !cookie.HasRequiredKeys(got, provider.PanQuark) {
		t.Fatalf("expected HasRequiredKeys(quark)=true for %q", got)
	}

	// 2. JSON 数组（Cookie-Editor 导出：过滤非网盘域名）
	jsonArr := `[
		{"name":"__puus","value":"quark_val","domain":".quark.cn"},
		{"name":"other","value":"noise","domain":".google.com"}
	]`
	parsedArr := cookie.Parse(jsonArr)
	if parsedArr != "__puus=quark_val" {
		t.Fatalf("json array domain filter = %q, want \"__puus=quark_val\"", parsedArr)
	}

	// 3. JSON 数组全未知域名时兜底全收（绝不回落把 JSON 原文当 Cookie）
	jsonUnknown := `[{"name":"sid","value":"abc","domain":".example.org"}]`
	if gotUnknown := cookie.Parse(jsonUnknown); gotUnknown != "sid=abc" {
		t.Fatalf("json array fallback = %q, want \"sid=abc\"", gotUnknown)
	}

	// 4. JSON 对象包装形态
	jsonWrapped := `{"cookie":"__puus=uc_token; ctoken=xyz"}`
	if gotW := cookie.Parse(jsonWrapped); !cookie.HasRequiredKeys(gotW, provider.PanUC) {
		t.Fatalf("json wrapped cookie failed: %q", gotW)
	}
}

func TestCookieMergeAndSetCookies(t *testing.T) {
	base := "__pus=keep1; __puus=old_puus"
	// 空值 Set-Cookie 不得清空已有登录态
	updated := cookie.MergeSetCookies(base, []string{
		"__puus=; Path=/; Expires=Thu, 01 Jan 1970 00:00:00 GMT",
		"__puus=fresh_puus; Path=/; HttpOnly",
		"ctoken=abc999; Domain=.quark.cn",
	})
	if v, ok := cookie.Get(updated, "__puus"); !ok || v != "fresh_puus" {
		t.Fatalf("MergeSetCookies __puus = %q, want fresh_puus", v)
	}
	if v, ok := cookie.Get(updated, "__pus"); !ok || v != "keep1" {
		t.Fatalf("MergeSetCookies lost __pus: %q", updated)
	}
	if v, ok := cookie.Get(updated, "ctoken"); !ok || v != "abc999" {
		t.Fatalf("MergeSetCookies missing ctoken: %q", updated)
	}

	// RemoveKeys 用于刷新 __puus 前剔除旧值
	stripped := cookie.RemoveKeys(updated, "__puus")
	if _, ok := cookie.Get(stripped, "__puus"); ok {
		t.Fatalf("RemoveKeys failed to remove __puus: %q", stripped)
	}
}
