// GeZi-Web —— 多网盘高并发下载器
// Copyright (C) 2026  GeZi contributors
// SPDX-License-Identifier: AGPL-3.0-or-later

// Package cookie 提供多格式 Cookie 解析、去重合并、Set-Cookie 合并与关键字段校验（对照 CookieText.cs）。
package cookie

import (
	"encoding/json"
	"sort"
	"strings"

	"gezi/provider"
)

// knownPanDomains 覆盖四家网盘的域名关键字白名单（用于过滤整浏览器导出的 JSON Cookie）。
var knownPanDomains = []string{
	"quark",
	"uc.cn",
	"ucweb",
	"alipan",
	"aliyundrive",
	"aliyun",
	"xunlei",
}

// Parse 将用户粘贴的原始 Cookie 文本或浏览器扩展导出的 JSON 规整为 "k=v; k2=v2" 格式。
// 支持：
//  1. JSON 数组（Cookie-Editor / EditThisCookie 导出格式）
//  2. JSON 对象（{name, value}、{cookie: "..."} 或 {k: v} 映射）
//  3. 原始 Cookie 串（允许带 BOM、"Cookie:" 前缀、跨行）
//
// 无法解析时返回空串。
func Parse(raw string) string {
	s := strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(raw), "\uFEFF"))
	if s == "" {
		return ""
	}
	if s[0] == '[' || s[0] == '{' {
		if parsed := tryParseJSON(s); parsed != "" {
			return parsed
		}
	}
	return normalizeRaw(s)
}

// ParsePairs 将 Cookie 文本解析为键值映射（保留规范键名，按大小写不敏感去重，后出现覆盖先出现）。
func ParsePairs(raw string) map[string]string {
	normalized := Parse(raw)
	if normalized == "" {
		return map[string]string{}
	}
	return parseRawPairs(normalized)
}

// Merge 将 updates 中的非空键值对合并到 base Cookie 串中（大小写不敏感去重），输出确定性排序结果。
func Merge(base string, updates map[string]string) string {
	merged := parseRawPairs(normalizeRaw(base))
	// 建立小写索引用于大小写不敏感覆盖
	lowerIdx := make(map[string]string, len(merged))
	for k := range merged {
		lowerIdx[strings.ToLower(k)] = k
	}

	for k, v := range updates {
		k = strings.TrimSpace(k)
		v = strings.TrimSpace(v)
		if k == "" || v == "" {
			continue
		}
		lk := strings.ToLower(k)
		if existingKey, ok := lowerIdx[lk]; ok && existingKey != k {
			delete(merged, existingKey)
		}
		merged[k] = v
		lowerIdx[lk] = k
	}
	return Format(merged)
}

// MergeSetCookies 解析 HTTP 响应中的多条 Set-Cookie 头，仅提取非空 name=value 合并入 base。
// 忽略空值 Set-Cookie，防止鉴权失败响应下发的清空指令把有效登录态冲掉。
func MergeSetCookies(base string, setCookies []string) string {
	updates := make(map[string]string, len(setCookies))
	for _, sc := range setCookies {
		first, _, _ := strings.Cut(sc, ";")
		first = strings.TrimSpace(first)
		if first == "" {
			continue
		}
		k, v, ok := strings.Cut(first, "=")
		if !ok {
			continue
		}
		k = strings.TrimSpace(k)
		v = strings.TrimSpace(v)
		if k == "" || v == "" {
			continue
		}
		updates[k] = v
	}
	return Merge(base, updates)
}

// RemoveKeys 返回移除指定名称（大小写不敏感）后的 Cookie 串（例如刷新夸克 __puus 前先剔除旧 __puus）。
func RemoveKeys(raw string, keys ...string) string {
	pairs := parseRawPairs(normalizeRaw(raw))
	drop := make(map[string]struct{}, len(keys))
	for _, k := range keys {
		drop[strings.ToLower(strings.TrimSpace(k))] = struct{}{}
	}
	for k := range pairs {
		if _, ok := drop[strings.ToLower(k)]; ok {
			delete(pairs, k)
		}
	}
	return Format(pairs)
}

// Get 获取指定键的值（大小写不敏感）。
func Get(raw string, key string) (string, bool) {
	target := strings.ToLower(strings.TrimSpace(key))
	if target == "" {
		return "", false
	}
	for k, v := range parseRawPairs(normalizeRaw(raw)) {
		if strings.ToLower(k) == target {
			return v, true
		}
	}
	return "", false
}

// HasRequiredKeys 检查 Cookie 是否包含目标网盘所需的最低关键字段。
func HasRequiredKeys(raw string, kind provider.PanKind) bool {
	pairs := ParsePairs(raw)
	if len(pairs) == 0 {
		return false
	}
	has := func(name string) bool {
		for k, v := range pairs {
			if strings.EqualFold(k, name) && strings.TrimSpace(v) != "" {
				return true
			}
		}
		return false
	}

	switch kind {
	case provider.PanQuark:
		return has("__puus") || has("__pus")
	case provider.PanUC:
		return has("__puus")
	default:
		return len(pairs) > 0
	}
}

// Format 将键值映射按 key 字典序拼接为标准 "k=v; k2=v2" 请求头值。
func Format(pairs map[string]string) string {
	if len(pairs) == 0 {
		return ""
	}
	keys := make([]string, 0, len(pairs))
	for k, v := range pairs {
		if strings.TrimSpace(k) == "" || strings.TrimSpace(v) == "" {
			continue
		}
		keys = append(keys, k)
	}
	if len(keys) == 0 {
		return ""
	}
	sort.Strings(keys)
	var b strings.Builder
	for i, k := range keys {
		if i > 0 {
			b.WriteString("; ")
		}
		b.WriteString(k)
		b.WriteByte('=')
		b.WriteString(pairs[k])
	}
	return b.String()
}

func normalizeRaw(s string) string {
	t := strings.TrimSpace(s)
	if len(t) >= 7 && strings.EqualFold(t[:7], "cookie:") {
		t = t[7:]
	}
	t = strings.ReplaceAll(t, "\r", " ")
	t = strings.ReplaceAll(t, "\n", " ")
	return Format(parseRawPairs(t))
}

func parseRawPairs(s string) map[string]string {
	res := make(map[string]string)
	lowerIdx := make(map[string]string)
	for _, part := range strings.Split(s, ";") {
		p := strings.TrimSpace(part)
		if p == "" {
			continue
		}
		k, v, ok := strings.Cut(p, "=")
		if !ok {
			continue
		}
		k = strings.TrimSpace(k)
		v = strings.TrimSpace(v)
		if k == "" || v == "" {
			continue
		}
		lk := strings.ToLower(k)
		if oldKey, exists := lowerIdx[lk]; exists && oldKey != k {
			delete(res, oldKey)
		}
		res[k] = v
		lowerIdx[lk] = k
	}
	return res
}

func isKnownPanDomain(domain string) bool {
	if domain == "" {
		return false
	}
	ld := strings.ToLower(domain)
	for _, d := range knownPanDomains {
		if strings.Contains(ld, d) {
			return true
		}
	}
	return false
}

func tryParseJSON(raw string) string {
	var parsed any
	if err := json.Unmarshal([]byte(raw), &parsed); err != nil {
		return ""
	}

	switch v := parsed.(type) {
	case []any:
		filtered := make(map[string]string)
		all := make(map[string]string)
		for _, item := range v {
			obj, ok := item.(map[string]any)
			if !ok {
				continue
			}
			name := lookupStr(obj, "name", "Name", "key", "Key")
			val := lookupStr(obj, "value", "Value")
			if name == "" || val == "" {
				continue
			}
			setCI(all, name, val)
			domain := lookupStr(obj, "domain", "Domain")
			if domain == "" || isKnownPanDomain(domain) {
				setCI(filtered, name, val)
			}
		}
		// 兜底：白名单一条未命中时返回全部，绝不让外层回落把整段 JSON 原文当 Cookie
		if len(filtered) == 0 {
			return Format(all)
		}
		return Format(filtered)

	case map[string]any:
		// 单个 cookie 对象：{name, value}
		if n := lookupStr(v, "name", "Name"); n != "" {
			if val := lookupStr(v, "value", "Value"); val != "" {
				return Format(map[string]string{n: val})
			}
		}
		// 包装了整串 cookie 的对象：{cookie: "a=1; b=2"}
		for _, key := range []string{"cookie", "cookieString", "cookie_string", "raw"} {
			if cs := lookupStr(v, key); cs != "" {
				return normalizeRaw(cs)
			}
		}
		// 退化为 name -> value 映射
		pairs := make(map[string]string)
		for k, rawVal := range v {
			s, ok := rawVal.(string)
			if !ok || strings.TrimSpace(k) == "" || strings.TrimSpace(s) == "" {
				continue
			}
			setCI(pairs, strings.TrimSpace(k), strings.TrimSpace(s))
		}
		return Format(pairs)
	}
	return ""
}

func setCI(m map[string]string, k, v string) {
	for existing := range m {
		if strings.EqualFold(existing, k) {
			if existing != k {
				delete(m, existing)
			}
			break
		}
	}
	m[k] = v
}

func lookupStr(obj map[string]any, keys ...string) string {
	for _, want := range keys {
		if raw, ok := obj[want]; ok {
			if s, ok := raw.(string); ok && strings.TrimSpace(s) != "" {
				return strings.TrimSpace(s)
			}
		}
		for k, raw := range obj {
			if strings.EqualFold(k, want) {
				if s, ok := raw.(string); ok && strings.TrimSpace(s) != "" {
					return strings.TrimSpace(s)
				}
			}
		}
	}
	return ""
}
