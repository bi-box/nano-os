// Package shortlink implements an ultra-light URL shortener with click tracking.
// Every mutation atomically writes both <data>/shortlinks.json (rich metadata)
// and <data>/shortlinks.tsv (plain TSV read directly by Nano Core C's /s/<code>
// redirector with 0 Go memory resident). Clicks logged by C into shortlinks.hits
// are folded into hit counters automatically on load/sync.
package shortlink

import (
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	maxLinks = 512
	alphabet = "abcdefghijkmnopqrstuvwxyzABCDEFGHJKLMNPQRSTUVWXYZ23456789"
)

type Link struct {
	Code      string `json:"code"`
	URL       string `json:"url"`
	Note      string `json:"note,omitempty"`
	Hits      int64  `json:"hits"`
	CreatedAt int64  `json:"created_at"`
	ExpireAt  int64  `json:"expire_at,omitempty"` // unix sec, 0 = never
	LastHitAt int64  `json:"last_hit_at,omitempty"`
}

type Store struct {
	mu      sync.Mutex
	dataDir string
	links   map[string]*Link
}

func Open(dataDir string) (*Store, error) {
	if err := os.MkdirAll(dataDir, 0o700); err != nil {
		return nil, err
	}
	s := &Store{dataDir: dataDir, links: map[string]*Link{}}
	_ = s.loadLocked()
	s.absorbHitsLocked()
	return s, nil
}

func (s *Store) jsonPath() string { return filepath.Join(s.dataDir, "shortlinks.json") }
func (s *Store) tsvPath() string  { return filepath.Join(s.dataDir, "shortlinks.tsv") }
func (s *Store) hitsPath() string { return filepath.Join(s.dataDir, "shortlinks.hits") }

func (s *Store) loadLocked() error {
	b, err := os.ReadFile(s.jsonPath())
	if err != nil {
		return err
	}
	var list []*Link
	if err := json.Unmarshal(b, &list); err != nil {
		return err
	}
	for _, l := range list {
		if l != nil && l.Code != "" {
			s.links[l.Code] = l
		}
	}
	return nil
}

// absorbHitsLocked folds append-only click events written by the C hub into JSON counters.
func (s *Store) absorbHitsLocked() {
	hp := s.hitsPath()
	b, err := os.ReadFile(hp)
	if err != nil || len(b) == 0 {
		return
	}
	changed := false
	for _, line := range strings.Split(string(b), "\n") {
		parts := strings.SplitN(strings.TrimSpace(line), "\t", 2)
		if len(parts) < 1 || parts[0] == "" {
			continue
		}
		if l, ok := s.links[parts[0]]; ok {
			l.Hits++
			if len(parts) == 2 {
				if ts, err := strconv.ParseInt(parts[1], 10, 64); err == nil && ts > l.LastHitAt {
					l.LastHitAt = ts
				}
			}
			changed = true
		}
	}
	_ = os.Truncate(hp, 0)
	if changed {
		_ = s.saveLocked()
	}
}

func (s *Store) saveLocked() error {
	list := make([]*Link, 0, len(s.links))
	for _, l := range s.links {
		list = append(list, l)
	}
	sort.Slice(list, func(i, j int) bool { return list[i].CreatedAt > list[j].CreatedAt })

	jb, err := json.Marshal(list)
	if err != nil {
		return err
	}
	jtmp := s.jsonPath() + ".tmp"
	if err := os.WriteFile(jtmp, jb, 0o600); err != nil {
		return err
	}
	if err := os.Rename(jtmp, s.jsonPath()); err != nil {
		return err
	}

	var tsv strings.Builder
	for _, l := range list {
		tsv.WriteString(l.Code)
		tsv.WriteByte('\t')
		tsv.WriteString(l.URL)
		tsv.WriteByte('\t')
		tsv.WriteString(strconv.FormatInt(l.ExpireAt, 10))
		tsv.WriteByte('\n')
	}
	ttmp := s.tsvPath() + ".tmp"
	if err := os.WriteFile(ttmp, []byte(tsv.String()), 0o600); err != nil {
		return err
	}
	return os.Rename(ttmp, s.tsvPath())
}

func ValidCode(code string) bool {
	if len(code) == 0 || len(code) > 48 {
		return false
	}
	for i := 0; i < len(code); i++ {
		c := code[i]
		ok := (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '-' || c == '_'
		if !ok {
			return false
		}
	}
	return true
}

func genCode(n int) string {
	b := make([]byte, n)
	rb := make([]byte, n)
	_, _ = rand.Read(rb)
	for i := range b {
		b[i] = alphabet[int(rb[i])%len(alphabet)]
	}
	return string(b)
}

func (s *Store) Create(code, rawURL, note string, ttlSec int64) (*Link, error) {
	rawURL = strings.TrimSpace(rawURL)
	if !strings.HasPrefix(rawURL, "http://") && !strings.HasPrefix(rawURL, "https://") {
		return nil, errors.New("目标链接必须以 http:// 或 https:// 开头")
	}
	if len(rawURL) > 2000 || strings.ContainsAny(rawURL, "\r\n\t") {
		return nil, errors.New("目标链接过长或包含非法字符")
	}
	code = strings.TrimSpace(code)

	s.mu.Lock()
	defer s.mu.Unlock()
	s.absorbHitsLocked()

	if len(s.links) >= maxLinks && s.links[code] == nil {
		return nil, fmt.Errorf("短链数量已达上限 %d", maxLinks)
	}
	if code == "" {
		for i := 0; i < 16; i++ {
			cand := genCode(6)
			if s.links[cand] == nil {
				code = cand
				break
			}
		}
	} else if !ValidCode(code) {
		return nil, errors.New("短码仅允许字母、数字、-、_（最长 48 字符）")
	}
	now := time.Now().Unix()
	var exp int64
	if ttlSec > 0 {
		exp = now + ttlSec
	}
	l := &Link{
		Code:      code,
		URL:       rawURL,
		Note:      strings.TrimSpace(note),
		CreatedAt: now,
		ExpireAt:  exp,
	}
	if old, ok := s.links[code]; ok {
		l.Hits = old.Hits
		l.LastHitAt = old.LastHitAt
	}
	s.links[code] = l
	if err := s.saveLocked(); err != nil {
		return nil, err
	}
	cp := *l
	return &cp, nil
}

func (s *Store) List() []Link {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.absorbHitsLocked()
	out := make([]Link, 0, len(s.links))
	for _, l := range s.links {
		out = append(out, *l)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].CreatedAt > out[j].CreatedAt })
	return out
}

func (s *Store) Delete(code string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.absorbHitsLocked()
	if _, ok := s.links[code]; !ok {
		return errors.New("短链不存在")
	}
	delete(s.links, code)
	return s.saveLocked()
}

// Resolve looks up a shortlink, checks expiry, increments its hit counter, and returns its URL.
func (s *Store) Resolve(code string) (string, bool, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.absorbHitsLocked()
	l, ok := s.links[code]
	if !ok {
		return "", false, false
	}
	now := time.Now().Unix()
	if l.ExpireAt > 0 && now > l.ExpireAt {
		return "", true, true
	}
	l.Hits++
	l.LastHitAt = now
	_ = s.saveLocked()
	return l.URL, true, false
}
