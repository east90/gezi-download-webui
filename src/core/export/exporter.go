// GeZi-Web —— 多网盘高并发下载器
// Copyright (C) 2026  GeZi contributors
// SPDX-License-Identifier: AGPL-3.0-or-later

// Package export 将直链导出为纯直链、curl、aria2c 等外部下载器可直接执行的格式
// （对照 LinkExporter.cs）。
package export

import (
	"fmt"
	"path"
	"strings"

	"gezi/core/redact"
	"gezi/provider"
)

// Format 指定导出格式。
type Format string

const (
	FormatPlain   Format = "plain"   // 纯直链（每行一条）
	FormatLabeled Format = "labeled" // 文件名 + Tab + 直链
	FormatCurl    Format = "curl"    // curl 命令行
	FormatAria2   Format = "aria2c"  // aria2c 命令行
	FormatMotrix  Format = "motrix"  // Motrix GUI 分段复制格式

	defaultConcurrency = 16
)

// Item 描述单条待导出文件。
type Item struct {
	URL        string `json:"url"`
	OutputPath string `json:"output_path,omitempty"`
}

// Options 控制导出时注入的客户端身份与 Cookie 处理策略。
type Options struct {
	Kind         provider.PanKind
	UserAgent    string
	Referer      string
	Cookie       string
	RedactCookie bool // 为 true 时导出脱敏 Cookie（供诊断分享，默认 false 导出真实可用 Cookie）
	Concurrency  int  // aria2c -x / -s 并发数，<=0 默认 16
}

// Build 根据指定格式生成导出文本。自动按 Options.Kind 从 ClientProfile 补齐缺失的 UA / Referer。
func Build(items []Item, opts Options, format Format) string {
	if len(items) == 0 {
		return ""
	}

	prof := provider.ProfileFor(opts.Kind)
	ua := opts.UserAgent
	if ua == "" {
		ua = prof.DownloadUserAgent
	}
	referer := opts.Referer
	if referer == "" {
		referer = prof.Referer
	}
	cookieVal := opts.Cookie
	if opts.RedactCookie && cookieVal != "" {
		cookieVal = redact.Redact(cookieVal)
	}
	conc := opts.Concurrency
	if conc <= 0 {
		conc = defaultConcurrency
	}

	var b strings.Builder
	for _, it := range items {
		if strings.TrimSpace(it.URL) == "" {
			continue
		}
		outPath := strings.ReplaceAll(it.OutputPath, "\\", "/")

		switch format {
		case FormatPlain:
			b.WriteString(it.URL)
			b.WriteByte('\n')

		case FormatLabeled:
			label := outPath
			if label == "" {
				label = "(未知文件)"
			}
			b.WriteString(label)
			b.WriteByte('\t')
			b.WriteString(it.URL)
			b.WriteByte('\n')

		case FormatAria2:
			appendMkdir(&b, outPath)
			fmt.Fprintf(&b, "aria2c -c -x %d -s %d %s", conc, conc, shellDoubleQuote(it.URL))
			if outPath != "" {
				b.WriteString(" -o ")
				b.WriteString(shellDoubleQuote(outPath))
			}
			if ua != "" {
				b.WriteString(" -U ")
				b.WriteString(shellDoubleQuote(ua))
			}
			if cookieVal != "" {
				b.WriteString(" --header=")
				b.WriteString(shellDoubleQuote("Cookie: " + cookieVal))
			}
			if referer != "" {
				b.WriteString(" --header=")
				b.WriteString(shellDoubleQuote("Referer: " + referer))
			}
			b.WriteString("\n\n")

		case FormatCurl:
			appendMkdir(&b, outPath)
			b.WriteString("curl -L -C - ")
			b.WriteString(shellDoubleQuote(it.URL))
			if outPath != "" {
				b.WriteString(" -o ")
				b.WriteString(shellDoubleQuote(outPath))
			}
			if ua != "" {
				b.WriteString(" -A ")
				b.WriteString(shellDoubleQuote(ua))
			}
			if cookieVal != "" {
				b.WriteString(" -b ")
				b.WriteString(shellDoubleQuote(cookieVal))
			}
			if referer != "" {
				b.WriteString(" -e ")
				b.WriteString(shellDoubleQuote(referer))
			}
			b.WriteString("\n\n")

		case FormatMotrix:
			if b.Len() > 0 {
				b.WriteString("──────────────────────────────\n\n")
			}
			fileName := path.Base(outPath)
			if outPath == "" || fileName == "." || fileName == "/" {
				fileName = ""
			}
			b.WriteString("【文件名】→ 粘到「高级 → 文件名」（留空则自动识别）\n")
			b.WriteString(fileName + "\n\n")
			b.WriteString("【链接】→ 粘到「新建任务」最上面的输入框\n")
			b.WriteString(it.URL + "\n\n")
			b.WriteString("【Referer】→ 粘到「高级 → Referer」\n")
			b.WriteString(referer + "\n\n")
			b.WriteString("【Cookie】→ 粘到「高级 → Cookie」   ★必填，不填会 412\n")
			b.WriteString(cookieVal + "\n\n")
			b.WriteString("【User-Agent】→ 粘到「高级 → User-Agent」（可留空）\n")
			b.WriteString(ua + "\n\n")
		}
	}
	return strings.TrimRight(b.String(), "\r\n ")
}

func appendMkdir(b *strings.Builder, posixPath string) {
	if posixPath == "" {
		return
	}
	slash := strings.LastIndexByte(posixPath, '/')
	if slash <= 0 {
		return
	}
	dir := posixPath[:slash]
	b.WriteString("mkdir -p ")
	b.WriteString(shellDoubleQuote(dir))
	b.WriteString(" && ")
}

// shellDoubleQuote 对双引号参数中的特殊字符进行转义，兼顾可读性与 POSIX Shell 安全性。
func shellDoubleQuote(s string) string {
	r := strings.NewReplacer(
		`\`, `\\`,
		`"`, `\"`,
		`$`, `\$`,
		"`", "\\`",
	)
	return `"` + r.Replace(s) + `"`
}
