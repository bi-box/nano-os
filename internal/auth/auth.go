// Package auth provides shared PBKDF2 + HMAC session authentication so the hub
// and every on-demand sub-panel accept the exact same auth.json and session cookie.
package auth

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	SessionCookie = "nano_sess"
	SessionTTL    = 7 * 24 * time.Hour
)

var ErrBadCredentials = errors.New("密码错误")

type authFile struct {
	Salt   string `json:"salt"`
	Hash   string `json:"hash"`
	Secret string `json:"secret"`
	Iter   int    `json:"iter"`
}

type Manager struct {
	mu       sync.RWMutex
	path     string
	salt     []byte
	hash     []byte
	secret   []byte
	iter     int
	attempts map[string][]int64
}

func LoadOrInit(dir, envPassword string) (*Manager, string, error) {
	a := &Manager{
		path:     filepath.Join(dir, "auth.json"),
		iter:     60000,
		attempts: map[string][]int64{},
	}
	created := false
	initialPassword := ""
	b, err := os.ReadFile(a.path)
	if err == nil {
		var af authFile
		if json.Unmarshal(b, &af) == nil {
			a.salt, _ = hex.DecodeString(af.Salt)
			a.hash, _ = hex.DecodeString(af.Hash)
			a.secret, _ = hex.DecodeString(af.Secret)
			if af.Iter >= 10000 {
				a.iter = af.Iter
			}
		}
	}
	if len(a.secret) != 32 {
		a.secret = make([]byte, 32)
		if _, err := rand.Read(a.secret); err != nil {
			return nil, "", err
		}
	}
	if len(a.salt) != 16 || len(a.hash) != 32 {
		pw := envPassword
		if pw == "" {
			pw = RandomPassword(20)
			initialPassword = pw
		}
		a.salt = make([]byte, 16)
		if _, err := rand.Read(a.salt); err != nil {
			return nil, "", err
		}
		a.hash = pbkdf2SHA256([]byte(pw), a.salt, a.iter, 32)
		created = true
	} else if envPassword != "" {
		// Keep configured password in env file authoritative so password reset via env works reliably.
		h := pbkdf2SHA256([]byte(envPassword), a.salt, a.iter, 32)
		if subtle.ConstantTimeCompare(h, a.hash) != 1 {
			a.hash = h
			created = true
		}
	}
	if created {
		if err := a.save(); err != nil {
			return nil, "", err
		}
	}
	return a, initialPassword, nil
}

func (a *Manager) save() error {
	af := authFile{
		Salt:   hex.EncodeToString(a.salt),
		Hash:   hex.EncodeToString(a.hash),
		Secret: hex.EncodeToString(a.secret),
		Iter:   a.iter,
	}
	b, _ := json.Marshal(af)
	tmp := a.path + ".tmp"
	if err := os.WriteFile(tmp, b, 0o600); err != nil {
		return err
	}
	_ = os.Chmod(tmp, 0o600)
	return os.Rename(tmp, a.path)
}

func RandomPassword(n int) string {
	const alphabet = "abcdefghijkmnopqrstuvwxyzABCDEFGHJKLMNPQRSTUVWXYZ23456789"
	b := make([]byte, n)
	_, _ = rand.Read(b)
	for i := range b {
		b[i] = alphabet[int(b[i])%len(alphabet)]
	}
	return string(b)
}

func pbkdf2SHA256(password, salt []byte, iter, keyLen int) []byte {
	// Pure stdlib PBKDF2-HMAC-SHA256 (RFC 8018).
	prf := hmac.New(sha256.New, password)
	hashLen := prf.Size()
	numBlocks := (keyLen + hashLen - 1) / hashLen
	dk := make([]byte, 0, numBlocks*hashLen)
	buf := make([]byte, 4)
	for block := 1; block <= numBlocks; block++ {
		prf.Reset()
		prf.Write(salt)
		buf[0] = byte(block >> 24)
		buf[1] = byte(block >> 16)
		buf[2] = byte(block >> 8)
		buf[3] = byte(block)
		prf.Write(buf)
		u := prf.Sum(nil)
		t := append([]byte(nil), u...)
		for i := 1; i < iter; i++ {
			prf.Reset()
			prf.Write(u)
			u = prf.Sum(nil)
			for x := range t {
				t[x] ^= u[x]
			}
		}
		dk = append(dk, t...)
	}
	return dk[:keyLen]
}

func (a *Manager) VerifyPassword(pw string) bool {
	if len(pw) > 256 {
		return false
	}
	a.mu.RLock()
	defer a.mu.RUnlock()
	h := pbkdf2SHA256([]byte(pw), a.salt, a.iter, 32)
	return subtle.ConstantTimeCompare(h, a.hash) == 1
}

func (a *Manager) MakeToken(now time.Time) string {
	exp := strconv.FormatInt(now.Add(SessionTTL).Unix(), 10)
	mac := hmac.New(sha256.New, a.secret)
	mac.Write([]byte("sess:" + exp))
	sig := hex.EncodeToString(mac.Sum(nil))
	return exp + "." + sig
}

func (a *Manager) ValidToken(tok string, now time.Time) bool {
	i := strings.IndexByte(tok, '.')
	if i <= 0 || i == len(tok)-1 {
		return false
	}
	expStr := tok[:i]
	sigHex := tok[i+1:]
	exp, err := strconv.ParseInt(expStr, 10, 64)
	if err != nil || now.Unix() > exp || exp > now.Add(SessionTTL+time.Hour).Unix() {
		return false
	}
	mac := hmac.New(sha256.New, a.secret)
	mac.Write([]byte("sess:" + expStr))
	want := hex.EncodeToString(mac.Sum(nil))
	return subtle.ConstantTimeCompare([]byte(want), []byte(sigHex)) == 1
}

// AllowAttempt rate-limits failed logins to 8 per 5 minutes per client IP.
func (a *Manager) AllowAttempt(ip string) (bool, int) {
	a.mu.Lock()
	defer a.mu.Unlock()
	now := time.Now().UnixMilli()
	cutoff := now - 5*60*1000
	list := a.attempts[ip]
	kept := list[:0]
	for _, t := range list {
		if t > cutoff {
			kept = append(kept, t)
		}
	}
	if len(kept) >= 8 {
		oldest := kept[0]
		retrySec := int((oldest + 5*60*1000 - now + 999) / 1000)
		return false, retrySec
	}
	a.attempts[ip] = append(kept, now)
	if len(a.attempts) > 2048 {
		// Drop old entries lazily to bound memory.
		for k, ts := range a.attempts {
			if len(ts) == 0 || ts[len(ts)-1] < cutoff {
				delete(a.attempts, k)
			}
		}
	}
	return true, 0
}

func (a *Manager) ClearAttempts(ip string) {
	a.mu.Lock()
	delete(a.attempts, ip)
	a.mu.Unlock()
}

func ClientIP(remoteAddr string) string {
	if i := strings.LastIndexByte(remoteAddr, ':'); i > 0 {
		s := strings.Trim(remoteAddr[:i], "[]")
		if s != "" {
			return s
		}
	}
	return fmt.Sprint(remoteAddr)
}
