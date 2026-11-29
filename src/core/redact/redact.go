// GeZi-Web —— 多网盘高并发下载器
// Copyright (C) 2026  GeZi contributors
// SPDX-License-Identifier: AGPL-3.0-or-later

// Package redact 提供纯函数、幂等的日志凭证脱敏能力（对照原版 LogRedactor）。
//
// 规则：
//   - 查询参数/键值对（Signature|sign|st|auth_key|authkey|token|access_token|refresh_token|
//     pan_token|__puus|__pus|ckey|expires_key|e）：长度 >= 8 保留前 4 位 + "***"，否则全 "***"。
//   - 请求头（Authorization|Cookie|Set-Cookie|Bearer）：统一打码为 "<name>=***"。
//   - JWT 三段式（eyJ...）：整体替换为 "***"。
//   - 全部正则均兼容 Go RE2（无负向后行断言），使用前导边界捕获确保绝不误伤
//     design / signature / signed 及正常中文句子。
package redact

import (
	"regexp"
	"strings"
)

const (
	// Mask 为脱敏占位符。
	Mask = "***"

	minSecretLength = 8
)

var (
	// 查询参数/键值对敏感字段：长名优先以保证 leftmost-first 完整捕获参数名。
	// 前导边界 (^|[^A-Za-z0-9_]) 防止命中 design=、signature=、signed=、mytoken= 等普通词。
	// 注意：__puus / __pus 本身以下划线开头，所以前导边界用 (^|[^A-Za-z0-9]) 以确保匹配前导非字母数字即可，
	// 而下划线词如 my_token 仍需避免？等等：在 URL 中 `?__puus=...` 前面是 `?`、`; __puus=...` 前面是空格，
	// 前导用 (^|[^A-Za-z0-9]) 与原版 C# `(?<![A-Za-z0-9])` 逐字符等价！
	querySecretRe = regexp.MustCompile(
		`(?i)(^|[^A-Za-z0-9])` +
			`(Signature|device_private_key|captcha_token|pass_code_token|signin_token|client_secret|access_token|refresh_token|pan_token|expires_key|auth_key|authkey|__puus|__pus|token|sign|ckey|st|e)` +
			`([=:])([^&\s"'<>;]{4,})`,
	)

	// 请求头/凭证行：Authorization: ... / Cookie: ... / Set-Cookie: ... / Bearer: ... / X-Signature: ... / X-Share-Token: ... / X-Captcha-Token: ...
	headerSecretRe = regexp.MustCompile(
		`(?i)(^|[^A-Za-z0-9])(Set-Cookie|Authorization|Cookie|Bearer|X-Signature|X-Share-Token|X-Captcha-Token)\s*[:=]\s*([^\r\n，。]{8,})`,
	)

	// 独立的 "Bearer <token>" 形态（常见于日志直接打印鉴权头值）
	bearerSpaceRe = regexp.MustCompile(
		`(?i)(^|[^A-Za-z0-9])(Bearer)\s+([^\s\r\n，。]{8,})`,
	)

	// JWT 三段式令牌
	jwtSecretRe = regexp.MustCompile(
		`\beyJ[A-Za-z0-9_\-]{8,}\.[A-Za-z0-9_\-]{8,}\.[A-Za-z0-9_\-]{4,}`,
	)
)

// Redact 脱敏一条日志文本。空串原样返回；对已脱敏文本重复调用结果完全一致（幂等）。
func Redact(text string) string {
	if text == "" {
		return text
	}

	s := redactQuerySecrets(text)
	s = redactHeaderSecrets(s)
	s = redactBearerSpace(s)
	s = jwtSecretRe.ReplaceAllString(s, Mask)
	return s
}

func redactQuerySecrets(s string) string {
	return replaceSubmatchesLoop(querySecretRe, s, func(sub []string) string {
		prefix := sub[1]
		name := sub[2]
		val := sub[4]
		return prefix + name + "=" + maskValue(val)
	})
}

func redactHeaderSecrets(s string) string {
	return headerSecretRe.ReplaceAllStringFunc(s, func(match string) string {
		sub := headerSecretRe.FindStringSubmatch(match)
		if len(sub) < 4 {
			return match
		}
		return sub[1] + sub[2] + "=" + Mask
	})
}

func redactBearerSpace(s string) string {
	return bearerSpaceRe.ReplaceAllStringFunc(s, func(match string) string {
		sub := bearerSpaceRe.FindStringSubmatch(match)
		if len(sub) < 4 {
			return match
		}
		val := sub[3]
		if strings.Contains(val, Mask) {
			return match
		}
		return sub[1] + sub[2] + " " + Mask
	})
}

// replaceSubmatchesLoop 解决前导边界字符被消费导致相邻匹配漏检的问题
// （例如 "a=1&st=12345678&e=abcdefgh" 中 '&' 作为边界字符时）。
func replaceSubmatchesLoop(re *regexp.Regexp, s string, fn func(sub []string) string) string {
	var b strings.Builder
	b.Grow(len(s))

	pos := 0
	for pos < len(s) {
		loc := re.FindStringSubmatchIndex(s[pos:])
		if loc == nil {
			b.WriteString(s[pos:])
			break
		}
		// 写入匹配前的原文
		b.WriteString(s[pos : pos+loc[0]])

		// 提取所有子组
		n := len(loc) / 2
		sub := make([]string, n)
		for i := 0; i < n; i++ {
			start, end := loc[2*i], loc[2*i+1]
			if start >= 0 && end >= 0 {
				sub[i] = s[pos+start : pos+end]
			}
		}
		b.WriteString(fn(sub))

		// 推进到本次匹配的末尾（因 value 不包含分隔符 & / ; / 空白，后续分隔符留给下一轮作前导边界）
		if loc[1] == 0 {
			b.WriteByte(s[pos])
			pos++
		} else {
			pos += loc[1]
		}
	}
	return b.String()
}

// maskValue 对敏感值打码：已含 "***" 保持幂等；长度 < 8 全 "***"；>= 8 保留前 4 位 + "***"。
func maskValue(v string) string {
	if v == "" {
		return v
	}
	if strings.Contains(v, Mask) {
		return v
	}
	if len(v) < minSecretLength {
		return Mask
	}
	return v[:4] + Mask
}
