// GeZi-Web —— 多网盘高并发下载器
// Copyright (C) 2026  GeZi contributors
// SPDX-License-Identifier: AGPL-3.0-or-later

package xunlei

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"time"

	"gezi/core/tlstransport"
)

// LoginConfig 配置迅雷账号登录与双通道令牌刷新服务。
type LoginConfig struct {
	DeviceID  string
	AuthBase  string
	Transport *tlstransport.Transport
	Timeout   time.Duration
}

// SMSSession 表示短信登录第一步下发的验证会话上下文。
type SMSSession struct {
	DeviceID  string
	Mobile    string
	CreditKey string
	SMSToken  string
}

// LoginResult 表示登录或续期后得到的长效业务凭据。
type LoginResult struct {
	AccessToken  string `json:"access_token"`
	RefreshToken string `json:"refresh_token"`
	NickName     string `json:"nick_name"`
	UserID       string `json:"user_id"`
	DeviceID     string `json:"device_id"`
	CaptchaToken string `json:"captcha_token,omitempty"`
}

// OK 返回是否成功取得非空 AccessToken。
func (r *LoginResult) OK() bool {
	return r != nil && strings.TrimSpace(r.AccessToken) != ""
}

// LoginService 实现迅雷原生登录（手机号短信两步登录 / 账号密码登录）与 App/Web 双通道 refresh_token 续期。
//
// 安全与合规边界：
//   - 若服务端返回 review_panel / errorCode=1007 / verifyType 安全验证要求，直接返回 VerificationRequiredError，
//     引导用户在官方页面完成验证或改用粘贴网页 Token，绝不包含任何验证码绕过逻辑。
//   - 所有令牌接口失败均只抽取安全错误字段，严禁拼接原始 HTTP 响应体，防止凭据泄入日志。
type LoginService struct {
	transport *tlstransport.Transport
	authBase  string
	deviceID  string
	timeout   time.Duration
}

// NewLoginService 创建迅雷账号登录服务。若未提供合法 32 位小写 hex deviceID 则自动生成。
func NewLoginService(cfg LoginConfig) *LoginService {
	tr := cfg.Transport
	if tr == nil {
		tr = tlstransport.New(tlstransport.Config{})
	}
	devID := strings.TrimSpace(cfg.DeviceID)
	if !IsIdentifier(devID) {
		devID = NewIdentifier()
	}
	base := strings.TrimRight(cfg.AuthBase, "/")
	if base == "" {
		base = AuthBase
	}
	to := cfg.Timeout
	if to <= 0 {
		to = 30 * time.Second
	}
	return &LoginService{
		transport: tr,
		authBase:  base,
		deviceID:  devID,
		timeout:   to,
	}
}

// DeviceID 返回本次登录会话绑定的 32 位小写 hex 设备标识。
func (s *LoginService) DeviceID() string { return s.deviceID }

// NormalizeMobile 剥离非数字字符及 +86 / 86 国家码，返回裸数字串。
func NormalizeMobile(value string) string {
	var b strings.Builder
	b.Grow(len(value))
	for i := 0; i < len(value); i++ {
		if value[i] >= '0' && value[i] <= '9' {
			b.WriteByte(value[i])
		}
	}
	digits := b.String()
	if len(digits) == 13 && strings.HasPrefix(digits, "86") {
		digits = digits[2:]
	}
	return digits
}

// IsMobile 严格校验是否为中国大陆 11 位手机号（1 开头，允许带 +86/86 前缀）。
func IsMobile(value string) bool {
	digits := NormalizeMobile(value)
	return len(digits) == 11 && digits[0] == '1'
}

// SendSMS 第一步（短信登录）：校验手机号并发送短信验证码，返回后续 VerifySMS 所需的会话上下文。
func (s *LoginService) SendSMS(ctx context.Context, mobile string) (*SMSSession, error) {
	if !IsMobile(mobile) {
		return nil, errors.New("请输入正确的手机号（11 位，1 开头）")
	}
	mobileDigits := NormalizeMobile(mobile)
	body := BaseBody(s.deviceID, SMSSdkVersion, "")
	body["mobile"] = mobileDigits
	body["register"] = "0"

	res, err := s.postJSON(ctx, SendSMSPath, body, SMSSdkUA, "")
	if err != nil {
		return nil, err
	}

	errCode := strings.TrimSpace(asString(res["errorCode"]))
	errStr := strings.TrimSpace(asString(res["error"]))
	creditKey := strings.TrimSpace(asString(res["creditkey"]))
	if !isLoginOKCode(errCode, errStr) {
		if isVerificationChallenge(res) {
			return nil, &VerificationRequiredError{
				Message: "迅雷短信发送触发安全验证，请在官方客户端/网页完成验证后再试，或改用粘贴网页 Token 登录：" + describeAuthError(res, ""),
			}
		}
		return nil, &APIError{Message: describeAuthError(res, "短信发送失败，请稍后重试")}
	}
	if creditKey == "" {
		return nil, &APIError{Message: describeAuthError(res, "短信发送失败（服务端未返回 creditkey）")}
	}

	return &SMSSession{
		DeviceID:  s.deviceID,
		Mobile:    mobileDigits,
		CreditKey: creditKey,
		SMSToken:  strings.TrimSpace(asString(res["token"])),
	}, nil
}

// VerifySMS 第二步（短信登录）：提交短信验证码并完成二段令牌交换。
func (s *LoginService) VerifySMS(ctx context.Context, sess *SMSSession, code string) (*LoginResult, error) {
	smsCode := strings.TrimSpace(code)
	if len(smsCode) < 4 || len(smsCode) > 8 {
		return nil, errors.New("请输入正确的短信验证码（4~8 位）")
	}
	if sess == nil || strings.TrimSpace(sess.CreditKey) == "" {
		return nil, errors.New("短信验证会话已失效，请重新发送验证码")
	}
	devID := sess.DeviceID
	if !IsIdentifier(devID) {
		devID = s.deviceID
	}

	body := BaseBody(devID, SMSSdkVersion, sess.CreditKey)
	body["mobile"] = sess.Mobile
	body["smsCode"] = smsCode
	body["token"] = sess.SMSToken
	body["register"] = "0"

	res, err := s.postJSONWithDevice(ctx, SMSLoginPath, body, SMSSdkUA, "", devID)
	if err != nil {
		return nil, err
	}
	return s.finishLogin(ctx, res, sess.Mobile, devID)
}

// LoginWithPassword 账号密码登录并完成二段令牌交换。
func (s *LoginService) LoginWithPassword(ctx context.Context, username, password string) (*LoginResult, error) {
	account := strings.TrimSpace(username)
	if account == "" || password == "" {
		return nil, errors.New("请输入迅雷账号和密码")
	}
	body := BaseBody(s.deviceID, PasswordSdkVersion, "")
	body["userName"] = account
	body["passWord"] = password
	body["verifyKey"] = ""
	body["verifyCode"] = ""
	body["isMd5Pwd"] = "0"

	res, err := s.postJSON(ctx, PasswordPath, body, PasswordSdkUA, "")
	if err != nil {
		return nil, err
	}
	return s.finishLogin(ctx, res, account, s.deviceID)
}

// finishLogin 二段交换：先调 /v1/shield/captcha/init 取得 captcha_token，
// 再带 X-Captcha-Token 调 /v1/auth/signin/token 将 sessionID 换为长效 access_token + refresh_token。
func (s *LoginService) finishLogin(ctx context.Context, loginRes map[string]any, username, devID string) (*LoginResult, error) {
	errCode := strings.TrimSpace(asString(loginRes["errorCode"]))
	errStr := strings.TrimSpace(asString(loginRes["error"]))
	sessionID := strings.TrimSpace(asString(loginRes["sessionID"]))

	if !isLoginOKCode(errCode, errStr) || sessionID == "" {
		if isVerificationChallenge(loginRes) {
			detail := describeAuthError(loginRes, "")
			msg := "迅雷要求安全验证：请前往迅雷官方页面完成验证后再试，或改用「粘贴网页 Token」方式登录"
			if detail != "" {
				msg += "（" + detail + "）"
			}
			return nil, &VerificationRequiredError{Message: msg}
		}
		return nil, &APIError{Message: describeAuthError(loginRes, "登录失败，请检查账号、密码或验证码")}
	}

	userID := strings.TrimSpace(asString(loginRes["userID"]))
	nickName := strings.TrimSpace(asString(loginRes["nickName"]))

	// ① captcha/init
	ts := NowTimestamp()
	capSign, err := CaptchaSign(devID, ts)
	if err != nil {
		return nil, err
	}
	captchaBody := map[string]any{
		"action":        "POST:/auth/signin/token",
		"captcha_token": "",
		"client_id":     AppClientID,
		"device_id":     devID,
		"meta": map[string]any{
			"username":       username,
			"client_version": AppVersion,
			"package_name":   AppPackageName,
			"timestamp":      ts,
			"captcha_sign":   capSign,
			"user_id":        userID,
		},
		"redirect_uri": "xlaccsdk01://xunlei.com/callback?state=harbor",
	}
	capRes, err := s.postJSONWithDevice(ctx, CaptchaInitPath, captchaBody, AppUA, "", devID)
	if err != nil {
		return nil, err
	}
	captchaToken := strings.TrimSpace(asString(capRes["captcha_token"]))
	if captchaToken == "" {
		if isVerificationChallenge(capRes) || strings.TrimSpace(asString(capRes["url"])) != "" {
			return nil, &VerificationRequiredError{
				Message: "迅雷安全验证初始化要求人机验证，请在官方页面完成后改用粘贴网页 Token 登录",
			}
		}
		return nil, &APIError{Message: describeAuthError(capRes, "安全验证初始化失败，请重试")}
	}

	// ② auth/signin/token
	tokenBody := map[string]any{
		"client_id":     AppClientID,
		"client_secret": AppClientSecret,
		"provider":      "access_end_point_token",
		"signin_token":  sessionID,
	}
	tokenRes, err := s.postJSONWithDevice(ctx, SigninTokenPath, tokenBody, AppUA, captchaToken, devID)
	if err != nil {
		return nil, err
	}

	access := firstNonEmpty(asString(tokenRes["access_token"]), asString(tokenRes["accessToken"]))
	refresh := firstNonEmpty(asString(tokenRes["refresh_token"]), asString(tokenRes["refreshToken"]))
	if access == "" {
		return nil, &APIError{Message: describeAuthError(tokenRes, "登录凭证获取失败，请重新登录")}
	}
	if userID == "" {
		userID = ExtractJWTUserID(access)
	}
	return &LoginResult{
		AccessToken:  access,
		RefreshToken: refresh,
		NickName:     nickName,
		UserID:       userID,
		DeviceID:     devID,
		CaptchaToken: captchaToken,
	}, nil
}

// RefreshApp 使用安卓 App 通道刷新令牌（表单 POST /v1/auth/token，携带 AppClientId + AppClientSecret）。
func (s *LoginService) RefreshApp(ctx context.Context, refreshToken, deviceID string) (*LoginResult, error) {
	if strings.TrimSpace(refreshToken) == "" {
		return nil, errors.New("缺少迅雷 App refresh_token，请重新登录")
	}
	dev := strings.TrimSpace(deviceID)
	if dev == "" {
		dev = s.deviceID
	}
	form := url.Values{
		"client_id":     {AppClientID},
		"client_secret": {AppClientSecret},
		"grant_type":    {"refresh_token"},
		"refresh_token": {refreshToken},
	}

	resp, err := s.transport.Do(ctx, tlstransport.Request{
		Method: http.MethodPost,
		URL:    s.authBase + AuthTokenPath,
		Headers: map[string]string{
			"User-Agent":       AppUA,
			"Accept":           "application/json;charset=UTF-8",
			"Content-Type":     "application/x-www-form-urlencoded",
			"X-Client-Id":      AppClientID,
			"X-Device-Id":      dev,
			"X-Client-Version": AppVersion,
		},
		Body:    []byte(form.Encode()),
		Timeout: s.timeout,
	})
	if err != nil {
		return nil, fmt.Errorf("刷新迅雷 App 令牌网络失败: %w", err)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		// 🚨 绝不拼接原始响应体，防止可能含令牌的报文落入日志
		return nil, &APIError{
			Message:    fmt.Sprintf("刷新迅雷令牌失败（HTTP %d）：%s", resp.StatusCode, safeReason(resp.Body, "服务端未给出原因")),
			HTTPStatus: resp.StatusCode,
		}
	}
	return parseTokenRefreshResponse(resp.Body, refreshToken, dev, "刷新迅雷令牌失败")
}

// RefreshWeb 使用网页端通道刷新令牌（JSON POST /v1/auth/token，使用 WebClientID + 桌面 Sec-Ch-Ua，严禁携带 client_secret）。
func (s *LoginService) RefreshWeb(ctx context.Context, refreshToken, deviceID, clientID string) (*LoginResult, error) {
	if strings.TrimSpace(refreshToken) == "" {
		return nil, errors.New("缺少迅雷网页 refresh_token，请重新登录")
	}
	dev := strings.TrimSpace(deviceID)
	if dev == "" {
		dev = s.deviceID
	}
	cid := strings.TrimSpace(clientID)
	if cid == "" || cid == AppClientID {
		cid = WebClientID
	}

	payload, err := json.Marshal(map[string]string{
		"grant_type":    "refresh_token",
		"client_id":     cid,
		"refresh_token": refreshToken,
	})
	if err != nil {
		return nil, err
	}

	headers := map[string]string{
		"User-Agent":         DesktopUA,
		"Accept":             "application/json, text/plain, */*",
		"Content-Type":       "application/json",
		"Origin":             Origin,
		"Referer":            Referer,
		"X-Client-Id":        cid,
		"Sec-Ch-Ua":          DesktopSecChUA,
		"Sec-Ch-Ua-Mobile":   DesktopSecChUAMobile,
		"Sec-Ch-Ua-Platform": DesktopSecChUAPlatform,
	}
	if dev != "" {
		headers["X-Device-Id"] = dev
	}

	resp, err := s.transport.Do(ctx, tlstransport.Request{
		Method:  http.MethodPost,
		URL:     s.authBase + AuthTokenPath,
		Headers: headers,
		Body:    payload,
		Timeout: s.timeout,
	})
	if err != nil {
		return nil, fmt.Errorf("刷新迅雷网页令牌网络失败: %w", err)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, &APIError{
			Message:    fmt.Sprintf("刷新迅雷网页令牌失败（HTTP %d）：%s", resp.StatusCode, safeReason(resp.Body, "服务端未给出原因")),
			HTTPStatus: resp.StatusCode,
		}
	}
	return parseTokenRefreshResponse(resp.Body, refreshToken, dev, "刷新迅雷网页令牌失败")
}

func parseTokenRefreshResponse(raw []byte, oldRefresh, devID, errPrefix string) (*LoginResult, error) {
	var obj map[string]any
	if err := json.Unmarshal(raw, &obj); err != nil {
		return nil, &APIError{Message: errPrefix + "：响应无法解析"}
	}
	access := firstNonEmpty(asString(obj["access_token"]), asString(obj["accessToken"]))
	refresh := firstNonEmpty(asString(obj["refresh_token"]), asString(obj["refreshToken"]))
	if access == "" {
		return nil, &APIError{Message: describeAuthError(obj, errPrefix)}
	}
	if refresh == "" {
		refresh = oldRefresh
	}
	return &LoginResult{
		AccessToken:  access,
		RefreshToken: refresh,
		UserID:       ExtractJWTUserID(access),
		DeviceID:     devID,
	}, nil
}

func (s *LoginService) postJSON(ctx context.Context, apiPath string, body map[string]any, ua, captchaToken string) (map[string]any, error) {
	return s.postJSONWithDevice(ctx, apiPath, body, ua, captchaToken, s.deviceID)
}

func (s *LoginService) postJSONWithDevice(ctx context.Context, apiPath string, body map[string]any, ua, captchaToken, devID string) (map[string]any, error) {
	payload, err := json.Marshal(body)
	if err != nil {
		return nil, err
	}
	headers := map[string]string{
		"User-Agent":       ua,
		"Accept":           "application/json;charset=UTF-8",
		"Content-Type":     "application/json",
		"X-Client-Id":      AppClientID,
		"X-Device-Id":      devID,
		"X-Client-Version": AppVersion,
	}
	if captchaToken != "" {
		headers["X-Captcha-Token"] = captchaToken
	}

	resp, err := s.transport.Do(ctx, tlstransport.Request{
		Method:  http.MethodPost,
		URL:     s.authBase + apiPath,
		Headers: headers,
		Body:    payload,
		Timeout: s.timeout,
	})
	if err != nil {
		return nil, fmt.Errorf("迅雷登录请求失败: %w", err)
	}
	if resp.StatusCode == http.StatusRequestTimeout || resp.StatusCode == http.StatusTooManyRequests || resp.StatusCode >= 500 {
		return nil, &APIError{
			Message:    fmt.Sprintf("迅雷登录服务暂不可用，请稍后重试（HTTP %d）", resp.StatusCode),
			HTTPStatus: resp.StatusCode,
		}
	}
	var obj map[string]any
	if err := json.Unmarshal(resp.Body, &obj); err != nil {
		if resp.StatusCode < 200 || resp.StatusCode >= 300 {
			return nil, &APIError{
				Message:    fmt.Sprintf("迅雷登录请求失败（HTTP %d）：%s", resp.StatusCode, safeReason(resp.Body, "服务端未给出原因")),
				HTTPStatus: resp.StatusCode,
			}
		}
		return nil, &APIError{Message: fmt.Sprintf("迅雷登录响应无法解析（HTTP %d）", resp.StatusCode)}
	}
	return obj, nil
}

func isLoginOKCode(errCode, errStr string) bool {
	codeOK := errCode == "" || errCode == "0"
	strOK := errStr == "" || strings.EqualFold(errStr, "success")
	return codeOK && strOK
}

func isVerificationChallenge(obj map[string]any) bool {
	if obj == nil {
		return false
	}
	errStr := strings.TrimSpace(asString(obj["error"]))
	errCode := strings.TrimSpace(asString(obj["errorCode"]))
	verifyType := strings.TrimSpace(asString(obj["verifyType"]))
	return strings.EqualFold(errStr, "review_panel") || errCode == "1007" || verifyType != ""
}

func describeAuthError(obj map[string]any, fallback string) string {
	if obj == nil {
		return fallback
	}
	msg := firstNonEmpty(
		asString(obj["errorDesc"]),
		asString(obj["error_description"]),
		asString(obj["message"]),
		asString(obj["error"]),
	)
	if detail := strings.TrimSpace(asString(obj["detail"])); detail != "" {
		if msg == "" {
			msg = detail
		} else if !strings.Contains(msg, detail) {
			msg += "（" + detail + "）"
		}
	}
	if msg != "" {
		return msg
	}
	return fallback
}

// safeReason 仅从 JSON 错误字段抽取可展示原因，绝不回吐可能含令牌的原始响应体。
func safeReason(raw []byte, fallback string) string {
	if len(raw) == 0 {
		return fallback
	}
	var obj map[string]any
	if err := json.Unmarshal(raw, &obj); err != nil || obj == nil {
		return fallback
	}
	return describeAuthError(obj, fallback)
}
