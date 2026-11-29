// GeZi-Web —— 多网盘高并发下载器
// Copyright (C) 2026  GeZi contributors
// SPDX-License-Identifier: AGPL-3.0-or-later

package aliyun

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"math/big"
	"strconv"
	"strings"
)

// AppID 为阿里云盘网页版前端固定 appId（设备会话签名摘要前缀，对照 AliyunSignature.cs）。
const AppID = "5dde4e1bdf9e4966b387ba58f4b3fdc3"

// SignatureResult 为阿里云盘设备会话签名的输出。
type SignatureResult struct {
	// Signature 为紧凑签名：r(64 hex) + s(64 hex) + recovery_id(2 hex)，共 130 字符。
	Signature string
	// PublicKey 为未压缩公钥：04 + x(64 hex) + y(64 hex)，共 130 字符。
	PublicKey string
}

// secp256k1 曲线参数：y² = x³ + 7 (mod P)
var (
	curveP     = mustHexBigInt("FFFFFFFFFFFFFFFFFFFFFFFFFFFFFFFFFFFFFFFFFFFFFFFFFFFFFFFEFFFFFC2F")
	curveN     = mustHexBigInt("FFFFFFFFFFFFFFFFFFFFFFFFFFFFFFFEBAAEDCE6AF48A03BBFD25E8CD0364141")
	curveGx    = mustHexBigInt("79BE667EF9DCBBAC55A06295CE870B07029BFCDB2DCE28D959F2815B16F81798")
	curveGy    = mustHexBigInt("483ADA7726A3C4655DA4FBFC0E1108A8FD17B448A68554199C47D08FFB10D4B8")
	curveHalfN = new(big.Int).Rsh(curveN, 1)
	curveSqrtE = new(big.Int).Rsh(new(big.Int).Add(curveP, big.NewInt(1)), 2) // (P + 1) / 4，因 P ≡ 3 (mod 4)

	bigTwo   = big.NewInt(2)
	bigThree = big.NewInt(3)
	bigSeven = big.NewInt(7)
)

type ecPoint struct {
	x   *big.Int
	y   *big.Int
	inf bool
}

func pointInfinity() ecPoint {
	return ecPoint{inf: true}
}

func basePoint() ecPoint {
	return ecPoint{
		x: new(big.Int).Set(curveGx),
		y: new(big.Int).Set(curveGy),
	}
}

// NewPrivateKeyHex 生成一个满足 1 <= d < N 的 64 位小写十六进制 secp256k1 私钥。
func NewPrivateKeyHex() (string, error) {
	buf := make([]byte, 32)
	for {
		if _, err := rand.Read(buf); err != nil {
			return "", fmt.Errorf("aliyun: generate secp256k1 private key: %w", err)
		}
		d := new(big.Int).SetBytes(buf)
		if d.Sign() > 0 && d.Cmp(curveN) < 0 {
			return toHex32(d), nil
		}
	}
}

// NewDeviceID 生成 32 位小写十六进制设备 ID。
func NewDeviceID() (string, error) {
	buf := make([]byte, 16)
	if _, err := rand.Read(buf); err != nil {
		return "", fmt.Errorf("aliyun: generate device id: %w", err)
	}
	return hex.EncodeToString(buf), nil
}

// Digest 计算阿里设备签名摘要：sha256("{AppID}:{deviceID}:{userID}:{nonce}")。
func Digest(deviceID, userID string, nonce int) [32]byte {
	msg := AppID + ":" + deviceID + ":" + userID + ":" + strconv.Itoa(nonce)
	return sha256.Sum256([]byte(msg))
}

// DerivePublicKeyHex 从 64 位十六进制私钥推导未压缩公钥（04 || x || y，共 130 位小写 hex）。
func DerivePublicKeyHex(privateKeyHex string) (string, error) {
	d, err := parsePrivateKey(privateKeyHex)
	if err != nil {
		return "", err
	}
	pub := scalarMult(d, basePoint())
	if pub.inf {
		return "", errors.New("aliyun: failed to derive secp256k1 public key")
	}
	return "04" + toHex32(pub.x) + toHex32(pub.y), nil
}

// Sign 使用纯 Go 标准库 RFC 6979 确定性 secp256k1 ECDSA 计算阿里设备会话签名。
// 直接对 digest = sha256("{AppID}:{deviceID}:{userID}:{nonce}") 签名（严禁二次哈希），
// 规范化到 low-s（s <= N/2），并精确计算与校验 recovery_id（00..03）。
func Sign(privateKeyHex, deviceID, userID string, nonce int) (SignatureResult, error) {
	d, err := parsePrivateKey(privateKeyHex)
	if err != nil {
		return SignatureResult{}, err
	}
	if strings.TrimSpace(deviceID) == "" {
		return SignatureResult{}, errors.New("aliyun: deviceID must not be empty")
	}
	if strings.TrimSpace(userID) == "" {
		return SignatureResult{}, errors.New("aliyun: userID must not be empty")
	}

	pub := scalarMult(d, basePoint())
	if pub.inf {
		return SignatureResult{}, errors.New("aliyun: derived public key is point at infinity")
	}

	digest := Digest(deviceID, userID, nonce)
	r, s, recovery, err := signDigestRFC6979(d, pub, digest[:])
	if err != nil {
		return SignatureResult{}, err
	}

	return SignatureResult{
		Signature: toHex32(r) + toHex32(s) + fmt.Sprintf("%02x", recovery),
		PublicKey: "04" + toHex32(pub.x) + toHex32(pub.y),
	}, nil
}

// Verify 校验紧凑签名（130 hex，含 low-s 检查）是否与未压缩公钥及摘要匹配。
func Verify(pubKeyHex string, digest []byte, sigHex string) bool {
	if len(digest) != 32 || len(sigHex) != 130 {
		return false
	}
	pub, err := parseUncompressedPublicKey(pubKeyHex)
	if err != nil {
		return false
	}
	r, s, _, err := parseCompactSignature(sigHex)
	if err != nil {
		return false
	}
	if r.Sign() <= 0 || r.Cmp(curveN) >= 0 || s.Sign() <= 0 || s.Cmp(curveN) >= 0 {
		return false
	}
	if s.Cmp(curveHalfN) > 0 {
		return false
	}

	e := new(big.Int).SetBytes(digest)
	w := new(big.Int).ModInverse(s, curveN)
	if w == nil {
		return false
	}
	u1 := new(big.Int).Mod(new(big.Int).Mul(e, w), curveN)
	u2 := new(big.Int).Mod(new(big.Int).Mul(r, w), curveN)

	pt := pointAdd(scalarMult(u1, basePoint()), scalarMult(u2, pub))
	if pt.inf {
		return false
	}
	rx := new(big.Int).Mod(pt.x, curveN)
	return rx.Cmp(r) == 0
}

// RecoverPublicKey 从紧凑签名 (r, s, recovery_id) 与 32 字节摘要数学反推未压缩公钥：
// Q = r⁻¹ · (s·R − e·G)。
func RecoverPublicKey(sigHex string, digest []byte) (string, error) {
	if len(digest) != 32 {
		return "", errors.New("aliyun: digest must be 32 bytes")
	}
	r, s, recovery, err := parseCompactSignature(sigHex)
	if err != nil {
		return "", err
	}
	if r.Sign() <= 0 || r.Cmp(curveN) >= 0 || s.Sign() <= 0 || s.Cmp(curveN) >= 0 {
		return "", errors.New("aliyun: signature r/s out of range")
	}
	if recovery < 0 || recovery > 3 {
		return "", fmt.Errorf("aliyun: invalid recovery id %d", recovery)
	}

	x := new(big.Int).Set(r)
	if (recovery & 2) != 0 {
		x.Add(x, curveN)
	}
	if x.Cmp(curveP) >= 0 {
		return "", errors.New("aliyun: recovered x out of field range")
	}

	// y² = x³ + 7 (mod P)
	x3 := new(big.Int).Mul(x, x)
	x3.Mod(x3, curveP)
	x3.Mul(x3, x)
	x3.Add(x3, bigSeven)
	alpha := x3.Mod(x3, curveP)

	// P ≡ 3 (mod 4) => sqrt(alpha) = alpha^((P+1)/4) mod P
	beta := new(big.Int).Exp(alpha, curveSqrtE, curveP)
	check := new(big.Int).Mul(beta, beta)
	check.Mod(check, curveP)
	if check.Cmp(alpha) != 0 {
		return "", errors.New("aliyun: recovered x is not on secp256k1")
	}

	y := new(big.Int).Set(beta)
	if int(beta.Bit(0)) != (recovery & 1) {
		y.Sub(curveP, beta)
		y.Mod(y, curveP)
	}
	pointR := ecPoint{x: x, y: y}

	e := new(big.Int).SetBytes(digest)
	rInv := new(big.Int).ModInverse(r, curveN)
	if rInv == nil {
		return "", errors.New("aliyun: r has no modular inverse")
	}

	sR := scalarMult(s, pointR)
	eG := scalarMult(e, basePoint())
	negEG := pointInfinity()
	if !eG.inf {
		negY := new(big.Int).Sub(curveP, eG.y)
		negY.Mod(negY, curveP)
		negEG = ecPoint{x: eG.x, y: negY}
	}

	q := scalarMult(rInv, pointAdd(sR, negEG))
	if q.inf {
		return "", errors.New("aliyun: recovered public key is point at infinity")
	}
	return "04" + toHex32(q.x) + toHex32(q.y), nil
}

// SelfCheck 执行完整自检：随机私钥 -> 公钥推导 -> 签名 -> 公钥验签 -> recovery_id 数学反推公钥比对。
func SelfCheck() error {
	priv, err := NewPrivateKeyHex()
	if err != nil {
		return err
	}
	pubHex, err := DerivePublicKeyHex(priv)
	if err != nil {
		return err
	}
	const (
		testDeviceID = "00112233445566778899aabbccddeeff"
		testUserID   = "0123456789abcdef0123456789abcdef"
	)
	res, err := Sign(priv, testDeviceID, testUserID, 0)
	if err != nil {
		return err
	}
	if len(res.Signature) != 130 {
		return fmt.Errorf("signature length = %d, want 130", len(res.Signature))
	}
	if res.PublicKey != pubHex {
		return errors.New("Sign public key mismatches DerivePublicKeyHex")
	}
	digest := Digest(testDeviceID, testUserID, 0)
	if !Verify(pubHex, digest[:], res.Signature) {
		return errors.New("ECDSA public key verification failed")
	}
	recovered, err := RecoverPublicKey(res.Signature, digest[:])
	if err != nil {
		return fmt.Errorf("RecoverPublicKey failed: %w", err)
	}
	if recovered != pubHex {
		return errors.New("recovered public key mismatches original public key")
	}
	return nil
}

// signDigestRFC6979 按 RFC 6979 Section 3.2（HMAC-SHA256）确定性生成 k 并签名。
func signDigestRFC6979(d *big.Int, pub ecPoint, digest []byte) (r, s *big.Int, recovery int, err error) {
	bx := toBytes32(d)
	z1 := new(big.Int).SetBytes(digest)
	z2 := new(big.Int).Mod(z1, curveN)
	bh := toBytes32(z2)

	v := make([]byte, 32)
	for i := range v {
		v[i] = 0x01
	}
	k := make([]byte, 32) // 0x00 * 32

	k = hmacSHA256(k, v, []byte{0x00}, bx, bh)
	v = hmacSHA256(k, v)
	k = hmacSHA256(k, v, []byte{0x01}, bx, bh)
	v = hmacSHA256(k, v)

	e := new(big.Int).SetBytes(digest)
	for attempts := 0; attempts < 1000; attempts++ {
		v = hmacSHA256(k, v)
		cand := new(big.Int).SetBytes(v)
		if cand.Sign() > 0 && cand.Cmp(curveN) < 0 {
			ptR := scalarMult(cand, basePoint())
			if !ptR.inf {
				r = new(big.Int).Mod(ptR.x, curveN)
				if r.Sign() != 0 {
					kInv := new(big.Int).ModInverse(cand, curveN)
					if kInv != nil {
						// s = k⁻¹ · (e + r·d) mod N
						rd := new(big.Int).Mul(r, d)
						num := new(big.Int).Add(e, rd)
						s = new(big.Int).Mul(kInv, num)
						s.Mod(s, curveN)
						if s.Sign() != 0 {
							rec := int(ptR.y.Bit(0))
							if ptR.x.Cmp(curveN) >= 0 {
								rec |= 2
							}
							// 规范化到 low-s：s -> N - s 等价于对签名点 R 取负，y 奇偶位翻转
							if s.Cmp(curveHalfN) > 0 {
								s.Sub(curveN, s)
								rec ^= 1
							}
							// 与 AliyunSignature.ComputeRecovery 交叉校验，确保 recovery_id 100% 正确
							if checkRec := computeRecovery(r, s, digest, pub); checkRec != rec {
								return nil, nil, 0, fmt.Errorf("aliyun: recovery id cross-check mismatch (%d != %d)", rec, checkRec)
							}
							return r, s, rec, nil
						}
					}
				}
			}
		}
		k = hmacSHA256(k, v, []byte{0x00})
		v = hmacSHA256(k, v)
	}
	return nil, nil, 0, errors.New("aliyun: RFC 6979 nonce generation exhausted")
}

// computeRecovery 按 R = u1·G + u2·Q 计算 recovery_id（对照 AliyunSignature.cs:ComputeRecovery）。
func computeRecovery(r, s *big.Int, digest []byte, pub ecPoint) int {
	e := new(big.Int).SetBytes(digest)
	w := new(big.Int).ModInverse(s, curveN)
	u1 := new(big.Int).Mod(new(big.Int).Mul(e, w), curveN)
	u2 := new(big.Int).Mod(new(big.Int).Mul(r, w), curveN)
	pt := pointAdd(scalarMult(u1, basePoint()), scalarMult(u2, pub))
	if pt.inf {
		return 0
	}
	rec := int(pt.y.Bit(0))
	if pt.x.Cmp(curveN) >= 0 {
		rec |= 2
	}
	return rec
}

func hmacSHA256(key []byte, parts ...[]byte) []byte {
	mac := hmac.New(sha256.New, key)
	for _, p := range parts {
		_, _ = mac.Write(p)
	}
	return mac.Sum(nil)
}

// ---------------- secp256k1 仿射点运算 ----------------

func pointDouble(p ecPoint) ecPoint {
	if p.inf || p.y.Sign() == 0 {
		return pointInfinity()
	}
	// λ = (3x²) / (2y) mod P
	num := new(big.Int).Mul(p.x, p.x)
	num.Mod(num, curveP)
	num.Mul(num, bigThree)
	num.Mod(num, curveP)

	den := new(big.Int).Mul(bigTwo, p.y)
	den.Mod(den, curveP)
	denInv := new(big.Int).ModInverse(den, curveP)
	if denInv == nil {
		return pointInfinity()
	}

	lambda := new(big.Int).Mul(num, denInv)
	lambda.Mod(lambda, curveP)

	// x3 = λ² - 2x mod P
	x3 := new(big.Int).Mul(lambda, lambda)
	x3.Sub(x3, new(big.Int).Mul(bigTwo, p.x))
	x3.Mod(x3, curveP)

	// y3 = λ(x - x3) - y mod P
	y3 := new(big.Int).Sub(p.x, x3)
	y3.Mul(lambda, y3)
	y3.Sub(y3, p.y)
	y3.Mod(y3, curveP)

	return ecPoint{x: x3, y: y3}
}

func pointAdd(p, q ecPoint) ecPoint {
	if p.inf {
		return q
	}
	if q.inf {
		return p
	}
	if p.x.Cmp(q.x) == 0 {
		sumY := new(big.Int).Add(p.y, q.y)
		sumY.Mod(sumY, curveP)
		if sumY.Sign() == 0 {
			return pointInfinity()
		}
		return pointDouble(p)
	}

	num := new(big.Int).Sub(q.y, p.y)
	num.Mod(num, curveP)
	den := new(big.Int).Sub(q.x, p.x)
	den.Mod(den, curveP)
	denInv := new(big.Int).ModInverse(den, curveP)
	if denInv == nil {
		return pointInfinity()
	}

	lambda := new(big.Int).Mul(num, denInv)
	lambda.Mod(lambda, curveP)

	x3 := new(big.Int).Mul(lambda, lambda)
	x3.Sub(x3, p.x)
	x3.Sub(x3, q.x)
	x3.Mod(x3, curveP)

	y3 := new(big.Int).Sub(p.x, x3)
	y3.Mul(lambda, y3)
	y3.Sub(y3, p.y)
	y3.Mod(y3, curveP)

	return ecPoint{x: x3, y: y3}
}

func scalarMult(k *big.Int, p ecPoint) ecPoint {
	if p.inf || k == nil || k.Sign() == 0 {
		return pointInfinity()
	}
	sc := new(big.Int).Mod(k, curveN)
	if sc.Sign() == 0 {
		return pointInfinity()
	}

	res := pointInfinity()
	addend := p
	for i := 0; i < sc.BitLen(); i++ {
		if sc.Bit(i) == 1 {
			res = pointAdd(res, addend)
		}
		addend = pointDouble(addend)
	}
	return res
}

// ---------------- 编码与校验辅助 ----------------

func mustHexBigInt(h string) *big.Int {
	v, ok := new(big.Int).SetString(h, 16)
	if !ok {
		panic("aliyun: invalid curve hex constant: " + h)
	}
	return v
}

func parsePrivateKey(privateKeyHex string) (*big.Int, error) {
	s := strings.TrimSpace(privateKeyHex)
	if len(s) != 64 {
		return nil, errors.New("aliyun: device private key must be 64 hex chars")
	}
	raw, err := hex.DecodeString(s)
	if err != nil || len(raw) != 32 {
		return nil, errors.New("aliyun: invalid hex in device private key")
	}
	d := new(big.Int).SetBytes(raw)
	if d.Sign() <= 0 || d.Cmp(curveN) >= 0 {
		return nil, errors.New("aliyun: device private key out of secp256k1 order range")
	}
	return d, nil
}

func parseUncompressedPublicKey(pubKeyHex string) (ecPoint, error) {
	s := strings.TrimSpace(pubKeyHex)
	if len(s) != 130 || !strings.HasPrefix(strings.ToLower(s), "04") {
		return pointInfinity(), errors.New("aliyun: uncompressed public key must be 04 + 128 hex")
	}
	raw, err := hex.DecodeString(s[2:])
	if err != nil || len(raw) != 64 {
		return pointInfinity(), errors.New("aliyun: invalid public key hex")
	}
	x := new(big.Int).SetBytes(raw[:32])
	y := new(big.Int).SetBytes(raw[32:])
	if x.Cmp(curveP) >= 0 || y.Cmp(curveP) >= 0 {
		return pointInfinity(), errors.New("aliyun: public key coordinate out of field")
	}
	// 验证点确实在曲线 y² = x³ + 7 (mod P) 上
	lhs := new(big.Int).Mod(new(big.Int).Mul(y, y), curveP)
	rhs := new(big.Int).Mul(x, x)
	rhs.Mod(rhs, curveP)
	rhs.Mul(rhs, x)
	rhs.Add(rhs, bigSeven)
	rhs.Mod(rhs, curveP)
	if lhs.Cmp(rhs) != 0 {
		return pointInfinity(), errors.New("aliyun: public key not on secp256k1")
	}
	return ecPoint{x: x, y: y}, nil
}

func parseCompactSignature(sigHex string) (r, s *big.Int, recovery int, err error) {
	if len(sigHex) != 130 {
		return nil, nil, 0, errors.New("aliyun: compact signature must be 130 hex chars")
	}
	raw, err := hex.DecodeString(sigHex)
	if err != nil || len(raw) != 65 {
		return nil, nil, 0, errors.New("aliyun: invalid compact signature hex")
	}
	return new(big.Int).SetBytes(raw[:32]), new(big.Int).SetBytes(raw[32:64]), int(raw[64]), nil
}

func toBytes32(v *big.Int) []byte {
	out := make([]byte, 32)
	v.FillBytes(out)
	return out
}

func toHex32(v *big.Int) string {
	return hex.EncodeToString(toBytes32(v))
}
