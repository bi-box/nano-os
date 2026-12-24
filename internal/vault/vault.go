// Package vault implements an ultra-light AES-256-GCM encrypted password & TOTP vault.
// Pure stdlib, single JSON envelope file (0600) atomically replaced. Master key is derived
// via stdlib crypto/pbkdf2 (PBKDF2-HMAC-SHA256, 100k iterations) and held only in memory
// while unlocked; Lock() zeroes key bytes and drops decrypted entries.
package vault

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/pbkdf2"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"
)

const (
	fileName   = "vault.json"
	keyIters   = 100_000
	minPassLen = 8
	maxFileB   = 16 << 20 // 16 MiB hard cap for envelope read
)

var (
	aadEnvelope = []byte("nano-vault-envelope-v1")
)

// Entry is a single vault item.
type Entry struct {
	ID         string `json:"id"`
	Title      string `json:"title"`
	Username   string `json:"username,omitempty"`
	Password   string `json:"password,omitempty"`
	URL        string `json:"url,omitempty"`
	Notes      string `json:"notes,omitempty"`
	TOTPSecret string `json:"totp_secret,omitempty"`
	TOTPDigits int    `json:"totp_digits,omitempty"`
	TOTPPeriod int    `json:"totp_period,omitempty"`
	TOTPAlg    string `json:"totp_alg,omitempty"`
	CreatedAt  int64  `json:"created_at"`
	UpdatedAt  int64  `json:"updated_at"`
}

type envelope struct {
	Version int    `json:"version"`
	KDFIter int    `json:"kdf_iter"`
	Salt    string `json:"salt"`
	Nonce   string `json:"nonce"`
	Data    string `json:"data"`
}

type innerPayload struct {
	Version int     `json:"version"`
	Entries []Entry `json:"entries"`
}

// Store represents an unlocked (or locked) vault handle. Safe for concurrent use.
type Store struct {
	mu      sync.Mutex
	path    string
	key     []byte
	salt    []byte
	entries map[string]Entry
}

func pathFor(dataDir string) string {
	return filepath.Join(dataDir, fileName)
}

// Exists reports whether a vault file has been initialized at dataDir.
func Exists(dataDir string) bool {
	_, err := os.Stat(pathFor(dataDir))
	return err == nil
}

func deriveKey(pass string, salt []byte, iter int) ([]byte, error) {
	if iter <= 0 {
		iter = keyIters
	}
	return pbkdf2.Key(sha256.New, pass, salt, iter, 32)
}

func wipe(b []byte) {
	for i := range b {
		b[i] = 0
	}
}

// Init creates a brand new encrypted vault and returns it unlocked.
func Init(dataDir, pass string) (*Store, error) {
	if len(pass) < minPassLen {
		return nil, fmt.Errorf("主密码长度至少 %d 个字符", minPassLen)
	}
	if Exists(dataDir) {
		return nil, errors.New("保险库已存在（如需改主密码请使用改密功能，拒绝覆盖现有数据）")
	}
	if err := os.MkdirAll(dataDir, 0o755); err != nil {
		return nil, err
	}
	salt := make([]byte, 16)
	if _, err := io.ReadFull(rand.Reader, salt); err != nil {
		return nil, err
	}
	key, err := deriveKey(pass, salt, keyIters)
	if err != nil {
		return nil, err
	}
	s := &Store{
		path:    pathFor(dataDir),
		key:     key,
		salt:    salt,
		entries: map[string]Entry{},
	}
	if err := s.persistLocked(s.entries); err != nil {
		wipe(key)
		return nil, err
	}
	return s, nil
}

// Unlock opens an existing vault with master password.
func Unlock(dataDir, pass string) (*Store, error) {
	b, err := os.ReadFile(pathFor(dataDir))
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, errors.New("保险库尚未初始化")
		}
		return nil, err
	}
	if len(b) > maxFileB {
		return nil, errors.New("保险库文件异常过大")
	}
	var env envelope
	if err := json.Unmarshal(b, &env); err != nil || env.Version != 1 {
		return nil, errors.New("保险库文件格式损坏")
	}
	salt, err := base64.StdEncoding.DecodeString(env.Salt)
	if err != nil || len(salt) != 16 {
		return nil, errors.New("保险库 salt 损坏")
	}
	nonce, err := base64.StdEncoding.DecodeString(env.Nonce)
	if err != nil || len(nonce) != 12 {
		return nil, errors.New("保险库 nonce 损坏")
	}
	ct, err := base64.StdEncoding.DecodeString(env.Data)
	if err != nil {
		return nil, errors.New("保险库密文编码损坏")
	}
	key, err := deriveKey(pass, salt, env.KDFIter)
	if err != nil {
		return nil, err
	}
	pt, err := openAEAD(key, nonce, ct)
	if err != nil {
		wipe(key)
		return nil, errors.New("主密码错误或保险库数据已损坏")
	}
	var pl innerPayload
	if err := json.Unmarshal(pt, &pl); err != nil {
		wipe(key)
		return nil, errors.New("保险库内部数据损坏")
	}
	m := make(map[string]Entry, len(pl.Entries))
	for _, e := range pl.Entries {
		m[e.ID] = e
	}
	return &Store{path: pathFor(dataDir), key: key, salt: salt, entries: m}, nil
}

func sealAEAD(key, plaintext []byte) (nonce, ct []byte, err error) {
	blk, err := aes.NewCipher(key)
	if err != nil {
		return nil, nil, err
	}
	gcm, err := cipher.NewGCM(blk)
	if err != nil {
		return nil, nil, err
	}
	nonce = make([]byte, gcm.NonceSize())
	if _, err := io.ReadFull(rand.Reader, nonce); err != nil {
		return nil, nil, err
	}
	return nonce, gcm.Seal(nil, nonce, plaintext, aadEnvelope), nil
}

func openAEAD(key, nonce, ct []byte) ([]byte, error) {
	blk, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	gcm, err := cipher.NewGCM(blk)
	if err != nil {
		return nil, err
	}
	return gcm.Open(nil, nonce, ct, aadEnvelope)
}

// persistLocked writes encrypted snapshot atomically; caller must hold s.mu and have s.key != nil.
func (s *Store) persistLocked(entries map[string]Entry) error {
	if s.key == nil {
		return errors.New("保险库已锁定")
	}
	list := make([]Entry, 0, len(entries))
	for _, e := range entries {
		list = append(list, e)
	}
	sort.Slice(list, func(i, j int) bool {
		if list[i].CreatedAt != list[j].CreatedAt {
			return list[i].CreatedAt < list[j].CreatedAt
		}
		return list[i].ID < list[j].ID
	})
	pt, err := json.Marshal(innerPayload{Version: 1, Entries: list})
	if err != nil {
		return err
	}
	nonce, ct, err := sealAEAD(s.key, pt)
	if err != nil {
		return err
	}
	env := envelope{
		Version: 1,
		KDFIter: keyIters,
		Salt:    base64.StdEncoding.EncodeToString(s.salt),
		Nonce:   base64.StdEncoding.EncodeToString(nonce),
		Data:    base64.StdEncoding.EncodeToString(ct),
	}
	b, err := json.Marshal(env)
	if err != nil {
		return err
	}
	dir := filepath.Dir(s.path)
	tmp := filepath.Join(dir, fmt.Sprintf(".vault-%d.tmp", time.Now().UnixNano()))
	f, err := os.OpenFile(tmp, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	if _, err := f.Write(b); err != nil {
		f.Close()
		os.Remove(tmp)
		return err
	}
	if err := f.Chmod(0o600); err != nil {
		f.Close()
		os.Remove(tmp)
		return err
	}
	if err := f.Sync(); err != nil {
		f.Close()
		os.Remove(tmp)
		return err
	}
	if err := f.Close(); err != nil {
		os.Remove(tmp)
		return err
	}
	if err := os.Rename(tmp, s.path); err != nil {
		os.Remove(tmp)
		return err
	}
	return nil
}

// Lock wipes key material and decrypted entries from memory.
func (s *Store) Lock() {
	s.mu.Lock()
	defer s.mu.Unlock()
	wipe(s.key)
	s.key = nil
	s.salt = nil
	for k := range s.entries {
		e := s.entries[k]
		e.Password = ""
		e.Notes = ""
		e.TOTPSecret = ""
		s.entries[k] = e
		delete(s.entries, k)
	}
	s.entries = nil
}

// IsUnlocked returns whether key material is currently loaded.
func (s *Store) IsUnlocked() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.key != nil
}

// Count returns number of entries if unlocked, else 0.
func (s *Store) Count() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.key == nil {
		return 0
	}
	return len(s.entries)
}

// List returns entries sorted by Title (case-insensitive) then CreatedAt.
func (s *Store) List() ([]Entry, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.key == nil {
		return nil, errors.New("保险库已锁定")
	}
	out := make([]Entry, 0, len(s.entries))
	for _, e := range s.entries {
		out = append(out, e)
	}
	sort.Slice(out, func(i, j int) bool {
		li, lj := strings.ToLower(out[i].Title), strings.ToLower(out[j].Title)
		if li != lj {
			return li < lj
		}
		return out[i].CreatedAt < out[j].CreatedAt
	})
	return out, nil
}

// Get returns a single entry by exact ID.
func (s *Store) Get(id string) (Entry, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	e, ok := s.entries[id]
	return e, ok && s.key != nil
}

// Put creates or updates an entry and atomically persists the vault. On write failure
// the in-memory map is left untouched.
func (s *Store) Put(in Entry) (Entry, error) {
	in.Title = strings.TrimSpace(in.Title)
	if in.Title == "" {
		return Entry{}, errors.New("标题不能为空")
	}
	if len(in.Title) > 200 || len(in.Username) > 512 || len(in.Password) > 8192 || len(in.Notes) > 16384 || len(in.URL) > 2048 {
		return Entry{}, errors.New("字段长度超出限制")
	}
	digits, period := 0, 0
	alg := ""
	if strings.TrimSpace(in.TOTPSecret) != "" {
		sec, d, p, a, err := ParseTOTPSecret(in.TOTPSecret)
		if err != nil {
			return Entry{}, err
		}
		in.TOTPSecret = sec
		digits, period, alg = d, p, a
	} else {
		in.TOTPSecret = ""
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	if s.key == nil {
		return Entry{}, errors.New("保险库已锁定")
	}
	now := time.Now().Unix()
	cp := make(map[string]Entry, len(s.entries)+1)
	for k, v := range s.entries {
		cp[k] = v
	}
	if in.ID == "" {
		var rb [8]byte
		if _, err := io.ReadFull(rand.Reader, rb[:]); err != nil {
			return Entry{}, err
		}
		in.ID = "v_" + hex.EncodeToString(rb[:])
	} else if old, exists := cp[in.ID]; exists {
		in.CreatedAt = old.CreatedAt
	}
	if digits != 0 {
		in.TOTPDigits, in.TOTPPeriod, in.TOTPAlg = digits, period, alg
	}
	if in.CreatedAt == 0 {
		in.CreatedAt = now
	}
	in.UpdatedAt = now
	cp[in.ID] = in
	if err := s.persistLocked(cp); err != nil {
		return Entry{}, err
	}
	s.entries = cp
	return in, nil
}

// Delete removes an entry by ID and atomically persists.
func (s *Store) Delete(id string) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.key == nil {
		return false, errors.New("保险库已锁定")
	}
	if _, ok := s.entries[id]; !ok {
		return false, nil
	}
	cp := make(map[string]Entry, len(s.entries))
	for k, v := range s.entries {
		if k != id {
			cp[k] = v
		}
	}
	if err := s.persistLocked(cp); err != nil {
		return false, err
	}
	s.entries = cp
	return true, nil
}

// ChangePassword re-encrypts the vault under a new master password with fresh salt.
func (s *Store) ChangePassword(newPass string) error {
	if len(newPass) < minPassLen {
		return fmt.Errorf("新主密码长度至少 %d 个字符", minPassLen)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.key == nil {
		return errors.New("保险库已锁定")
	}
	newSalt := make([]byte, 16)
	if _, err := io.ReadFull(rand.Reader, newSalt); err != nil {
		return err
	}
	newKey, err := deriveKey(newPass, newSalt, keyIters)
	if err != nil {
		return err
	}
	oldKey, oldSalt := s.key, s.salt
	s.key, s.salt = newKey, newSalt
	if err := s.persistLocked(s.entries); err != nil {
		s.key, s.salt = oldKey, oldSalt
		wipe(newKey)
		return err
	}
	wipe(oldKey)
	return nil
}

// TOTPFor computes current TOTP code for an entry.
func (s *Store) TOTPFor(id string, now time.Time) (TOTPResult, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.key == nil {
		return TOTPResult{}, errors.New("保险库已锁定")
	}
	e, ok := s.entries[id]
	if !ok || e.TOTPSecret == "" {
		return TOTPResult{}, errors.New("该条目未配置 TOTP 密钥")
	}
	return GenerateTOTP(e.TOTPSecret, e.TOTPDigits, e.TOTPPeriod, e.TOTPAlg, now)
}
