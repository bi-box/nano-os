// Package paste implements a zero-plaintext-on-disk encrypted pastebin with
// burn-after-read and TTL expiry (PrivateBin-lite in ~150 lines of stdlib Go).
// All payloads are encrypted at rest with AES-256-GCM using a 0600 key at
// <data>/paste.key. Optional per-paste passwords are verified via SHA-256+salt.
package paste

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"
)

const (
	maxPastes     = 200
	maxPasteBytes = 256 << 10 // 256 KiB cap per paste
)

type Meta struct {
	ID            string `json:"id"`
	Title         string `json:"title"`
	Lang          string `json:"lang,omitempty"`
	BurnAfterRead bool   `json:"burn_after_read"`
	HasPassword   bool   `json:"has_password"`
	CreatedAt     int64  `json:"created_at"`
	ExpireAt      int64  `json:"expire_at,omitempty"`
	Size          int    `json:"size"`
	Views         int    `json:"views"`
}

type record struct {
	Meta
	PassSalt string `json:"pass_salt,omitempty"`
	PassHash string `json:"pass_hash,omitempty"`
	Content  string `json:"content"`
}

type Store struct {
	mu      sync.Mutex
	dataDir string
	key     [32]byte
}

func Open(dataDir string) (*Store, error) {
	if err := os.MkdirAll(filepath.Join(dataDir, "pastes"), 0o700); err != nil {
		return nil, err
	}
	s := &Store{dataDir: dataDir}
	if err := s.loadOrCreateKey(); err != nil {
		return nil, err
	}
	return s, nil
}

func (s *Store) keyPath() string   { return filepath.Join(s.dataDir, "paste.key") }
func (s *Store) pasteDir() string  { return filepath.Join(s.dataDir, "pastes") }
func (s *Store) filePath(id string) string { return filepath.Join(s.pasteDir(), id+".enc") }

func (s *Store) loadOrCreateKey() error {
	b, err := os.ReadFile(s.keyPath())
	if err == nil {
		raw, derr := hex.DecodeString(strings.TrimSpace(string(b)))
		if derr == nil && len(raw) == 32 {
			copy(s.key[:], raw)
			return nil
		}
	}
	if _, err := rand.Read(s.key[:]); err != nil {
		return err
	}
	tmp := s.keyPath() + ".tmp"
	if err := os.WriteFile(tmp, []byte(hex.EncodeToString(s.key[:])+"\n"), 0o600); err != nil {
		return err
	}
	_ = os.Chmod(tmp, 0o600)
	return os.Rename(tmp, s.keyPath())
}

func (s *Store) seal(plain []byte) ([]byte, error) {
	blk, err := aes.NewCipher(s.key[:])
	if err != nil {
		return nil, err
	}
	gcm, err := cipher.NewGCM(blk)
	if err != nil {
		return nil, err
	}
	nonce := make([]byte, gcm.NonceSize())
	if _, err := rand.Read(nonce); err != nil {
		return nil, err
	}
	return gcm.Seal(nonce, nonce, plain, nil), nil
}

func (s *Store) open(ct []byte) ([]byte, error) {
	blk, err := aes.NewCipher(s.key[:])
	if err != nil {
		return nil, err
	}
	gcm, err := cipher.NewGCM(blk)
	if err != nil {
		return nil, err
	}
	ns := gcm.NonceSize()
	if len(ct) < ns+gcm.Overhead() {
		return nil, errors.New("corrupted paste")
	}
	return gcm.Open(nil, ct[:ns], ct[ns:], nil)
}

func hashPass(saltHex, pass string) string {
	h := sha256.Sum256([]byte(saltHex + ":" + pass))
	return hex.EncodeToString(h[:])
}

func validID(id string) bool {
	if len(id) < 4 || len(id) > 32 {
		return false
	}
	for i := 0; i < len(id); i++ {
		c := id[i]
		if !((c >= 'a' && c <= 'z') || (c >= '0' && c <= '9')) {
			return false
		}
	}
	return true
}

func (s *Store) Create(title, content, lang, password string, burn bool, ttlSec int64) (*Meta, error) {
	if content == "" {
		return nil, errors.New("便签内容不能为空")
	}
	if len(content) > maxPasteBytes {
		return nil, fmt.Errorf("便签内容超过 %d KiB 上限", maxPasteBytes>>10)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.sweepLocked()

	entries, _ := os.ReadDir(s.pasteDir())
	if len(entries) >= maxPastes {
		return nil, fmt.Errorf("便签数量已达上限 %d，请先清理", maxPastes)
	}

	rb := make([]byte, 6)
	_, _ = rand.Read(rb)
	id := hex.EncodeToString(rb)
	now := time.Now().Unix()
	var exp int64
	if ttlSec > 0 {
		exp = now + ttlSec
	}
	if title = strings.TrimSpace(title); title == "" {
		title = "加密便签 " + id[:6]
	}
	rec := record{
		Meta: Meta{
			ID:            id,
			Title:         title,
			Lang:          strings.TrimSpace(lang),
			BurnAfterRead: burn,
			HasPassword:   password != "",
			CreatedAt:     now,
			ExpireAt:      exp,
			Size:          len(content),
		},
		Content: content,
	}
	if password != "" {
		sb := make([]byte, 12)
		_, _ = rand.Read(sb)
		rec.PassSalt = hex.EncodeToString(sb)
		rec.PassHash = hashPass(rec.PassSalt, password)
	}
	if err := s.writeRecordLocked(&rec); err != nil {
		return nil, err
	}
	m := rec.Meta
	return &m, nil
}

func (s *Store) writeRecordLocked(rec *record) error {
	plain, err := json.Marshal(rec)
	if err != nil {
		return err
	}
	ct, err := s.seal(plain)
	if err != nil {
		return err
	}
	p := s.filePath(rec.ID)
	tmp := p + ".tmp"
	if err := os.WriteFile(tmp, ct, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, p)
}

func (s *Store) readRecordLocked(id string) (*record, error) {
	if !validID(id) {
		return nil, os.ErrNotExist
	}
	ct, err := os.ReadFile(s.filePath(id))
	if err != nil {
		return nil, err
	}
	plain, err := s.open(ct)
	if err != nil {
		return nil, err
	}
	var rec record
	if err := json.Unmarshal(plain, &rec); err != nil {
		return nil, err
	}
	if rec.ExpireAt > 0 && time.Now().Unix() > rec.ExpireAt {
		_ = os.Remove(s.filePath(id))
		return nil, os.ErrNotExist
	}
	return &rec, nil
}

func (s *Store) sweepLocked() {
	entries, err := os.ReadDir(s.pasteDir())
	if err != nil {
		return
	}
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".enc") {
			continue
		}
		id := strings.TrimSuffix(e.Name(), ".enc")
		_, _ = s.readRecordLocked(id) // removes expired ones automatically
	}
}

func (s *Store) List() []Meta {
	s.mu.Lock()
	defer s.mu.Unlock()
	entries, err := os.ReadDir(s.pasteDir())
	if err != nil {
		return []Meta{}
	}
	out := []Meta{}
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".enc") {
			continue
		}
		id := strings.TrimSuffix(e.Name(), ".enc")
		if rec, err := s.readRecordLocked(id); err == nil {
			out = append(out, rec.Meta)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].CreatedAt > out[j].CreatedAt })
	return out
}

// Peek returns metadata only (without triggering burn-after-read).
func (s *Store) Peek(id string) (*Meta, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	rec, err := s.readRecordLocked(id)
	if err != nil {
		return nil, err
	}
	m := rec.Meta
	return &m, nil
}

var ErrWrongPassword = errors.New("访问密码错误")

// Read decrypts and returns content; if BurnAfterRead is true, permanently destroys the paste file.
func (s *Store) Read(id, password string) (*Meta, string, bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	rec, err := s.readRecordLocked(id)
	if err != nil {
		return nil, "", false, err
	}
	if rec.HasPassword {
		got := hashPass(rec.PassSalt, password)
		if subtle.ConstantTimeCompare([]byte(got), []byte(rec.PassHash)) != 1 {
			return nil, "", false, ErrWrongPassword
		}
	}
	rec.Views++
	burned := false
	if rec.BurnAfterRead {
		_ = os.Remove(s.filePath(id))
		burned = true
	} else {
		_ = s.writeRecordLocked(rec)
	}
	m := rec.Meta
	return &m, rec.Content, burned, nil
}

func (s *Store) Delete(id string) error {
	if !validID(id) {
		return errors.New("非法 ID")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return os.Remove(s.filePath(id))
}
