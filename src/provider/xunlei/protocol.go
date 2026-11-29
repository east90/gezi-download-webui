// GeZi-Web —— 多网盘高并发下载器
// Copyright (C) 2026  GeZi contributors
// SPDX-License-Identifier: AGPL-3.0-or-later

package xunlei

import (
	"crypto/md5"
	"crypto/rand"
	"crypto/sha1"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"strconv"
	"strings"
	"time"
)

// RecordPrefix 为迅雷多字段打包凭据前缀：xlrec:access|refresh|sub|device|captcha。
const RecordPrefix = "xlrec:"

// ParsedCredential 为从多种迅雷凭据文本中解析出的结构化字段。
type ParsedCredential struct {
	PanToken     string `json:"pan_token,omitempty"`
	RefreshToken string `json:"refresh_token,omitempty"`
	UserID       string `json:"user_id,omitempty"`
	DeviceID     string `json:"device_id,omitempty"`
	AltDeviceID  string `json:"alt_device_id,omitempty"`
	CaptchaToken string `json:"captcha_token,omitempty"`
}

// HasAny 返回解析结果是否包含可用访问或刷新令牌。
func (p ParsedCredential) HasAny() bool {
	return p.PanToken != "" || p.RefreshToken != ""
}

// BuildRecord 将 5 个迅雷凭据字段打包为 xlrec:access|refresh|sub|device|captcha。
func BuildRecord(accessToken, refreshToken, sub, deviceID, captchaToken string) string {
	clean := func(s string) string {
		r := strings.NewReplacer("|", "", "\r", "", "\n", "")
		return strings.TrimSpace(r.Replace(s))
	}
	return RecordPrefix +
		clean(accessToken) + "|" +
		clean(refreshToken) + "|" +
		clean(sub) + "|" +
		clean(deviceID) + "|" +
		clean(captchaToken)
}

// IsRecord 判断字符串是否为 xlrec: 打包凭据。
func IsRecord(text string) bool {
	return strings.HasPrefix(strings.TrimSpace(text), RecordPrefix)
}

// TryParseRecord 拆解 xlrec:access|refresh|sub|device|captcha 打包记录。
func TryParseRecord(text string) (ParsedCredential, bool) {
	s := strings.TrimSpace(text)
	if !strings.HasPrefix(s, RecordPrefix) {
		return ParsedCredential{}, false
	}
	parts := strings.Split(strings.TrimPrefix(s, RecordPrefix), "|")
	var out ParsedCredential
	if len(parts) > 0 {
		out.PanToken = strings.TrimSpace(parts[0])
	}
	if len(parts) > 1 {
		out.RefreshToken = strings.TrimSpace(parts[1])
	}
	if len(parts) > 2 {
		out.UserID = strings.TrimSpace(parts[2])
	}
	if len(parts) > 3 {
		out.DeviceID = strings.TrimSpace(parts[3])
	}
	if len(parts) > 4 {
		out.CaptchaToken = strings.TrimSpace(parts[4])
	}
	if out.UserID == "" && out.PanToken != "" {
		out.UserID = ExtractJWTUserID(out.PanToken)
	}
	return out, true
}

// ParseCredentialInput 解析多种迅雷云盘凭据输入格式：
//  1. xlrec:access|refresh|sub|device|captcha 打包串；
//  2. pan.xunlei.com 浏览器 DevTools 导出的 JSON（支持 credentials_<clientId> / captcha_<clientId> 键及标准字段）；
//  3. 裸 Bearer / JWT pan_token。
func ParseCredentialInput(raw string) ParsedCredential {
	s := strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(raw), "\uFEFF"))
	if s == "" {
		return ParsedCredential{}
	}

	// 兼容浏览器控制台复制带外层双引号的字符串
	if len(s) >= 2 && s[0] == '"' && s[len(s)-1] == '"' {
		var unquoted string
		if err := json.Unmarshal([]byte(s), &unquoted); err == nil {
			s = strings.TrimSpace(unquoted)
		}
	}

	// 1) xlrec: 打包串
	if rec, ok := TryParseRecord(s); ok {
		return rec
	}

	// 2) JSON 对象（localStorage 导出或标准键值对象）
	if strings.HasPrefix(s, "{") {
		var obj map[string]any
		if err := json.Unmarshal([]byte(s), &obj); err == nil && len(obj) > 0 {
			if parsed := parseCredentialJSON(obj); parsed.HasAny() {
				return parsed
			}
		}
	}

	// 3) 裸 Bearer / JWT pan_token
	if len(s) > 7 && strings.EqualFold(s[:7], "bearer ") {
		s = strings.TrimSpace(s[7:])
	}
	s = strings.Trim(s, `"'`)
	if s == "" {
		return ParsedCredential{}
	}
	return ParsedCredential{
		PanToken: s,
		UserID:   ExtractJWTUserID(s),
	}
}

func parseCredentialJSON(obj map[string]any) ParsedCredential {
	var out ParsedCredential
	maps := []map[string]any{obj}

	// 展开 localStorage 常见嵌套键（credentials_<clientId> / captcha_<clientId> / token / data）
	for k, v := range obj {
		lk := strings.ToLower(k)
		if strings.HasPrefix(lk, "captcha_") {
			if str := extractCaptchaValue(v); str != "" && out.CaptchaToken == "" {
				out.CaptchaToken = str
			}
		}
		if m := asMap(v); len(m) > 0 {
			maps = append(maps, m)
		} else if str := strings.TrimSpace(asString(v)); strings.HasPrefix(str, "{") {
			var sub map[string]any
			if err := json.Unmarshal([]byte(str), &sub); err == nil && len(sub) > 0 {
				if strings.HasPrefix(lk, "captcha_") && out.CaptchaToken == "" {
					if ct := firstNonEmpty(asString(sub["token"]), asString(sub["captcha_token"])); ct != "" {
						out.CaptchaToken = ct
					}
				}
				maps = append(maps, sub)
			}
		}
	}

	for _, m := range maps {
		if out.PanToken == "" {
			out.PanToken = firstNonEmpty(
				asString(m["pan_token"]),
				asString(m["access_token"]),
				asString(m["accessToken"]),
			)
		}
		if out.RefreshToken == "" {
			out.RefreshToken = firstNonEmpty(
				asString(m["refresh_token"]),
				asString(m["refreshToken"]),
			)
		}
		if out.UserID == "" {
			out.UserID = firstNonEmpty(
				asString(m["sub"]),
				asString(m["user_id"]),
				asString(m["userId"]),
			)
		}
		if out.DeviceID == "" {
			out.DeviceID = firstNonEmpty(
				asString(m["device_id"]),
				asString(m["deviceId"]),
				asString(m["deviceid"]),
			)
		}
		if out.AltDeviceID == "" {
			out.AltDeviceID = firstNonEmpty(
				asString(m["alt_device_id"]),
				asString(m["altDeviceId"]),
			)
		}
		if out.CaptchaToken == "" {
			out.CaptchaToken = firstNonEmpty(
				asString(m["captcha_token"]),
				asString(m["captchaToken"]),
				asString(m["x-captcha-token"]),
			)
		}
	}
	if out.PanToken != "" && len(out.PanToken) > 7 && strings.EqualFold(out.PanToken[:7], "bearer ") {
		out.PanToken = strings.TrimSpace(out.PanToken[7:])
	}
	if out.UserID == "" && out.PanToken != "" {
		out.UserID = ExtractJWTUserID(out.PanToken)
	}
	return out
}

func extractCaptchaValue(v any) string {
	switch x := v.(type) {
	case string:
		s := strings.TrimSpace(x)
		if strings.HasPrefix(s, "{") {
			var m map[string]any
			if err := json.Unmarshal([]byte(s), &m); err == nil {
				return firstNonEmpty(asString(m["token"]), asString(m["captcha_token"]))
			}
		}
		return s
	case map[string]any:
		return firstNonEmpty(asString(x["token"]), asString(x["captcha_token"]))
	default:
		return ""
	}
}

// ---------------- 协议签名与标识 ----------------

// NewIdentifier 生成 32 位小写十六进制设备标识（device_id / peer_id）。
func NewIdentifier() string {
	buf := make([]byte, 16)
	_, _ = rand.Read(buf)
	return hex.EncodeToString(buf)
}

// IsIdentifier 校验是否为合法的 32 位小写十六进制标识（刻意拒绝大写，防 devicesign 漂移）。
func IsIdentifier(value string) bool {
	if len(value) != 32 {
		return false
	}
	for i := 0; i < len(value); i++ {
		c := value[i]
		if !((c >= '0' && c <= '9') || (c >= 'a' && c <= 'f')) {
			return false
		}
	}
	return true
}

// DeviceSign 计算迅雷设备签名："div101." + id + md5(sha1_hex(id + AppPackageName + DeviceSignSalt))。
// 对 32 位 deviceId 输出精确 71 字符（7 + 32 + 32）。
func DeviceSign(deviceID string) (string, error) {
	if strings.TrimSpace(deviceID) == "" {
		return "", errors.New("xunlei: deviceID must not be empty")
	}
	inner := deviceID + AppPackageName + DeviceSignSalt
	shaSum := sha1.Sum([]byte(inner))
	shaHex := hex.EncodeToString(shaSum[:])
	md5Sum := md5.Sum([]byte(shaHex))
	return "div101." + deviceID + hex.EncodeToString(md5Sum[:]), nil
}

// CaptchaSign 计算 captcha/init 签名：以 AppClientId+AppVersion+AppPackageName+deviceId+timestamp
// 为初值，按 CaptchaSalts 10 个固定盐依次迭代 md5，结果加 "1." 前缀。
func CaptchaSign(deviceID, timestamp string) (string, error) {
	if strings.TrimSpace(deviceID) == "" {
		return "", errors.New("xunlei: deviceID must not be empty")
	}
	if strings.TrimSpace(timestamp) == "" {
		return "", errors.New("xunlei: timestamp must not be empty")
	}
	digest := AppClientID + AppVersion + AppPackageName + deviceID + timestamp
	for _, salt := range CaptchaSalts {
		sum := md5.Sum([]byte(digest + salt))
		digest = hex.EncodeToString(sum[:])
	}
	return "1." + digest, nil
}

// NowTimestamp 返回当前 UTC 毫秒时间戳字符串。
func NowTimestamp() string {
	return strconv.FormatInt(time.Now().UTC().UnixMilli(), 10)
}

// PeerIDFor 从 deviceID 确定性派生 32 位小写 hex peerID。
func PeerIDFor(deviceID string) string {
	sum := md5.Sum([]byte("gezi-peer:" + deviceID))
	return hex.EncodeToString(sum[:])
}

// BaseBody 构造迅雷安卓协议登录公共请求体（每次通过加密随机源生成不同 sequenceNo 防重放）。
func BaseBody(deviceID, sdkVersion, creditKey string) map[string]any {
	devSign, _ := DeviceSign(deviceID)
	return map[string]any{
		"protocolVersion": "301",
		"sequenceNo":      strconv.Itoa(10000000 + cryptoRandIntN(89999999)),
		"platformVersion": "10",
		"isCompressed":    "0",
		"appid":           "40",
		"clientVersion":   AppVersion,
		"peerID":          PeerIDFor(deviceID),
		"appName":         "ANDROID-" + AppPackageName,
		"sdkVersion":      sdkVersion,
		"devicesign":      devSign,
		"netWorkType":     "WIFI",
		"providerName":    "NONE",
		"deviceModel":     "M2004J7AC",
		"deviceName":      "Xiaomi_M2004j7ac",
		"OSVersion":       "12",
		"creditkey":       creditKey,
		"hl":              "zh-CN",
	}
}

func cryptoRandIntN(maxExclusive int) int {
	if maxExclusive <= 1 {
		return 0
	}
	var b [4]byte
	_, _ = rand.Read(b[:])
	return int(binary.LittleEndian.Uint32(b[:]) % uint32(maxExclusive))
}

// ---------------- JWT 载荷解析 ----------------

// DecodeJWTPayload 解析三段式 JWT 的第二段 payload JSON；非 JWT 或解析失败返回 nil。
func DecodeJWTPayload(token string) map[string]any {
	t := strings.TrimSpace(token)
	parts := strings.Split(t, ".")
	if len(parts) < 2 || parts[1] == "" {
		return nil
	}
	raw, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		// 兼容带 '=' 填充或标准 Base64 字符
		padded := strings.NewReplacer("-", "+", "_", "/").Replace(parts[1])
		switch len(padded) % 4 {
		case 2:
			padded += "=="
		case 3:
			padded += "="
		}
		raw, err = base64.StdEncoding.DecodeString(padded)
		if err != nil {
			return nil
		}
	}
	var obj map[string]any
	if err := json.Unmarshal(raw, &obj); err != nil {
		return nil
	}
	return obj
}

// ExtractJWTClientID 从 pan_token 的 JWT aud 提取签发方 client_id（支持字符串或数组），回落 WebClientID。
func ExtractJWTClientID(token string) string {
	payload := DecodeJWTPayload(token)
	if payload == nil {
		return WebClientID
	}
	if aud := strings.TrimSpace(asString(payload["aud"])); aud != "" {
		return aud
	}
	if arr := asSlice(payload["aud"]); len(arr) > 0 {
		if first := strings.TrimSpace(asString(arr[0])); first != "" {
			return first
		}
	}
	return WebClientID
}

// ExtractJWTUserID 从 pan_token 的 JWT payload 提取 sub / user_id。
func ExtractJWTUserID(token string) string {
	payload := DecodeJWTPayload(token)
	if payload == nil {
		return ""
	}
	return firstNonEmpty(asString(payload["sub"]), asString(payload["user_id"]))
}
