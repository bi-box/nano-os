package vault

import (
	"crypto/hmac"
	"crypto/sha1"
	"crypto/sha256"
	"encoding/base32"
	"encoding/binary"
	"errors"
	"fmt"
	"hash"
	"net/url"
	"strconv"
	"strings"
	"time"
)

// TOTPResult holds a computed one-time password and its validity window.
type TOTPResult struct {
	Code      string `json:"code"`
	Remaining int    `json:"remaining_sec"`
	Period    int    `json:"period_sec"`
	Digits    int    `json:"digits"`
}

// ParseTOTPSecret accepts either an otpauth:// URI or a raw base32 secret and returns
// canonical parameters ready for code generation.
func ParseTOTPSecret(input string) (secret string, digits, period int, alg string, err error) {
	digits, period, alg = 6, 30, "SHA1"
	s := strings.TrimSpace(input)
	if s == "" {
		return "", 0, 0, "", errors.New("TOTP 密钥为空")
	}
	if strings.HasPrefix(strings.ToLower(s), "otpauth://") {
		u, uerr := url.Parse(s)
		if uerr != nil {
			return "", 0, 0, "", fmt.Errorf("otpauth URI 解析失败: %w", uerr)
		}
		q := u.Query()
		s = q.Get("secret")
		if v := q.Get("digits"); v != "" {
			d, derr := strconv.Atoi(v)
			if derr != nil || d < 6 || d > 8 {
				return "", 0, 0, "", errors.New("TOTP digits 仅支持 6–8 位")
			}
			digits = d
		}
		if v := q.Get("period"); v != "" {
			p, perr := strconv.Atoi(v)
			if perr != nil || p < 10 || p > 600 {
				return "", 0, 0, "", errors.New("TOTP period 需在 10–600 秒之间")
			}
			period = p
		}
		if a := strings.ToUpper(q.Get("algorithm")); a == "SHA256" {
			alg = "SHA256"
		} else if a != "" && a != "SHA1" {
			return "", 0, 0, "", fmt.Errorf("不支持的 TOTP 哈希算法 %s（支持 SHA1/SHA256）", a)
		}
	}
	secret, err = NormalizeBase32(s)
	if err != nil {
		return "", 0, 0, "", err
	}
	raw, err := decodeBase32(secret)
	if err != nil || len(raw) < 10 {
		return "", 0, 0, "", errors.New("TOTP base32 密钥无效或过短（至少 16 个 base32 字符）")
	}
	return secret, digits, period, alg, nil
}

func NormalizeBase32(s string) (string, error) {
	up := strings.ToUpper(strings.TrimSpace(s))
	up = strings.NewReplacer(" ", "", "-", "", "\t", "").Replace(up)
	up = strings.TrimRight(up, "=")
	if up == "" {
		return "", errors.New("base32 为空")
	}
	if _, err := decodeBase32(up); err != nil {
		return "", errors.New("base32 包含非法字符")
	}
	return up, nil
}

func decodeBase32(s string) ([]byte, error) {
	pad := (8 - len(s)%8) % 8
	return base32.StdEncoding.DecodeString(s + strings.Repeat("=", pad))
}

// GenerateTOTP computes an RFC 6238 code for the given secret at time now.
func GenerateTOTP(secret string, digits, period int, alg string, now time.Time) (TOTPResult, error) {
	if period <= 0 {
		period = 30
	}
	if digits < 6 || digits > 8 {
		digits = 6
	}
	var newHash func() hash.Hash
	switch strings.ToUpper(alg) {
	case "", "SHA1":
		newHash = sha1.New
	case "SHA256":
		newHash = sha256.New
	default:
		return TOTPResult{}, fmt.Errorf("unsupported TOTP algorithm %q", alg)
	}
	key, err := decodeBase32(secret)
	if err != nil || len(key) == 0 {
		return TOTPResult{}, errors.New("invalid base32 TOTP secret")
	}
	unix := now.Unix()
	if unix < 0 {
		unix = 0
	}
	counter := uint64(unix) / uint64(period)
	var msg [8]byte
	binary.BigEndian.PutUint64(msg[:], counter)
	mac := hmac.New(newHash, key)
	_, _ = mac.Write(msg[:])
	sum := mac.Sum(nil)
	offset := sum[len(sum)-1] & 0x0f
	bin := (uint32(sum[offset])&0x7f)<<24 |
		uint32(sum[offset+1])<<16 |
		uint32(sum[offset+2])<<8 |
		uint32(sum[offset+3])
	mod := uint32(1)
	for i := 0; i < digits; i++ {
		mod *= 10
	}
	codeNum := bin % mod
	code := fmt.Sprintf("%0*d", digits, codeNum)
	rem := period - int(unix%int64(period))
	return TOTPResult{Code: code, Remaining: rem, Period: period, Digits: digits}, nil
}
