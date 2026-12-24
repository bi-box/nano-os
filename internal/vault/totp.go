package vault

import (
	"crypto/sha1"
	"crypto/sha256"
	"encoding/base32"
	"encoding/binary"
	"errors"
	"fmt"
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
	useSHA256 := false
	switch strings.ToUpper(alg) {
	case "", "SHA1":
	case "SHA256":
		useSHA256 = true
	default:
		return TOTPResult{}, fmt.Errorf("unsupported TOTP algorithm %q", alg)
	}
	// Stack-only base32 decode + pure stack HMAC using sha1.Sum / sha256.Sum256.
	// Avoids hmac.New's heap digest/ipad/opad allocations and strings.Repeat / fmt.Sprintf.
	var keyBuf [64]byte
	nKey := 0
	var acc uint32
	bits := 0
	clean := len(secret) > 0 && len(secret) <= 128
	for i := 0; clean && i < len(secret); i++ {
		c := secret[i]
		if c == '=' {
			break // ignore trailing standard base32 padding
		}
		if c >= 'a' && c <= 'z' {
			c -= 'a' - 'A'
		}
		var v byte
		switch {
		case c >= 'A' && c <= 'Z':
			v = c - 'A'
		case c >= '2' && c <= '7':
			v = c - '2' + 26
		default:
			clean = false
		}
		if !clean {
			break
		}
		acc = (acc << 5) | uint32(v)
		bits += 5
		if bits >= 8 {
			bits -= 8
			if nKey >= len(keyBuf) {
				clean = false
				break
			}
			keyBuf[nKey] = byte(acc >> uint(bits))
			nKey++
		}
	}
	var kFull []byte
	var kBuf [32]byte
	if clean && nKey > 0 {
		kFull = keyBuf[:nKey]
	} else {
		k2, err := decodeBase32(secret)
		if err != nil || len(k2) == 0 {
			return TOTPResult{}, errors.New("invalid base32 TOTP secret")
		}
		kFull = k2
	}
	// Prepare HMAC key block (block size is 64 bytes for both SHA1 and SHA256).
	var kBlock [64]byte
	if len(kFull) > 64 {
		if useSHA256 {
			s := sha256.Sum256(kFull)
			copy(kBuf[:], s[:])
		} else {
			s := sha1.Sum(kFull)
			copy(kBuf[:20], s[:])
		}
		copy(kBlock[:], kBuf[:])
	} else {
		copy(kBlock[:], kFull)
	}
	unix := now.Unix()
	if unix < 0 {
		unix = 0
	}
	counter := uint64(unix) / uint64(period)

	// inner = H((K^ipad) || counterBE8); outer = H((K^opad) || inner).
	var innerMsg [72]byte
	binary.BigEndian.PutUint64(innerMsg[64:], counter)
	for i := 0; i < 64; i++ {
		innerMsg[i] = kBlock[i] ^ 0x36
	}
	var outerMsg [104]byte // 64 + max hash size (32 for SHA256, 20 for SHA1)
	for i := 0; i < 64; i++ {
		outerMsg[i] = kBlock[i] ^ 0x5c
	}
	var sum [32]byte
	if useSHA256 {
		is := sha256.Sum256(innerMsg[:])
		copy(outerMsg[64:], is[:])
		osum := sha256.Sum256(outerMsg[:64+len(is)])
		sum = osum
	} else {
		is := sha1.Sum(innerMsg[:])
		copy(outerMsg[64:], is[:])
		osum := sha1.Sum(outerMsg[:64+len(is)])
		copy(sum[:20], osum[:])
	}
	sumLen := 20
	if useSHA256 {
		sumLen = 32
	}
	offset := sum[sumLen-1] & 0x0f
	bin := (uint32(sum[offset])&0x7f)<<24 |
		uint32(sum[offset+1])<<16 |
		uint32(sum[offset+2])<<8 |
		uint32(sum[offset+3])
	mod := uint32(1)
	for i := 0; i < digits; i++ {
		mod *= 10
	}
	codeNum := bin % mod
	var numBuf [10]byte
	for i := digits - 1; i >= 0; i-- {
		numBuf[i] = byte('0') + byte(codeNum%10)
		codeNum /= 10
	}
	code := string(numBuf[:digits])
	rem := period - int(unix%int64(period))
	return TOTPResult{Code: code, Remaining: rem, Period: period, Digits: digits}, nil
}
