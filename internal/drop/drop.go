// Package drop implements a tiny zero-dependency temporary file sharing
// ("文件闪传") engine for NanoEngine: upload -> store on real disk with strict
// disk-watermark protection -> shareable time-limited or one-time download URL.
// Streaming is done in fixed 32 KiB pooled buffers, so memory stays O(32 KiB)
// regardless of file size, and large transfers never touch tmpfs /tmp.
package drop

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"nano/internal/core"
)

type Item struct {
	ID          string `json:"id"`
	Name        string `json:"name"`
	Size        int64  `json:"size"`
	CreatedAt   int64  `json:"created_at"`          // unix seconds
	ExpiresAt   int64  `json:"expires_at,omitempty"` // unix seconds, 0 = never
	Once        bool   `json:"once,omitempty"`       // one-time download
	Downloads   int    `json:"downloads"`
	Consumed    bool   `json:"-"` // in-memory tombstone for used one-time links (410 Gone)
	ContentType string `json:"content_type,omitempty"`
}

func (it *Item) Expired(now time.Time) bool {
	return it.ExpiresAt > 0 && now.Unix() >= it.ExpiresAt
}

type Store struct {
	mu        sync.Mutex
	dir       string
	minFreeMB int
	maxSizeMB int
	items     map[string]*Item
}

func Open(dataDir string, minFreeMB, maxSizeMB int) (*Store, error) {
	dir := filepath.Join(dataDir, "drop")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, err
	}
	if minFreeMB <= 0 {
		minFreeMB = 128
	}
	if maxSizeMB <= 0 {
		maxSizeMB = 256
	}
	s := &Store{dir: dir, minFreeMB: minFreeMB, maxSizeMB: maxSizeMB, items: make(map[string]*Item)}

	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, err
	}
	for _, e := range entries {
		name := e.Name()
		if e.IsDir() || !strings.HasSuffix(name, ".json") {
			// Remove orphaned temp uploads from a previous crash (never valid .bin/.json).
			if strings.HasSuffix(name, ".part") {
				_ = os.Remove(filepath.Join(dir, name))
			}
			continue
		}
		b, rerr := os.ReadFile(filepath.Join(dir, name))
		if rerr != nil {
			continue
		}
		var it Item
		if json.Unmarshal(b, &it) != nil || !ValidID(it.ID) {
			continue
		}
		if it.Expired(time.Now()) {
			s.purgeLocked(&it)
			continue
		}
		it.Consumed = false
		s.items[it.ID] = &it
	}
	// Remove any orphan .bin with no metadata (crash mid-write).
	entries, _ = os.ReadDir(dir)
	for _, e := range entries {
		n := e.Name()
		if strings.HasSuffix(n, ".bin") && !e.IsDir() {
			id := strings.TrimSuffix(n, ".bin")
			if _, ok := s.items[id]; !ok {
				_ = os.Remove(filepath.Join(dir, n))
			}
		}
	}
	return s, nil
}

func ValidID(id string) bool {
	if len(id) != 32 {
		return false
	}
	for i := 0; i < len(id); i++ {
		c := id[i]
		if !(c >= '0' && c <= '9' || c >= 'a' && c <= 'f') {
			return false
		}
	}
	return true
}

func randomID() (string, error) {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", err
	}
	return hex.EncodeToString(b[:]), nil
}

func sanitizeName(name string) string {
	name = filepath.Base(strings.TrimSpace(name))
	name = strings.Map(func(r rune) rune {
		if r < 32 || r == 127 || r == '"' || r == '\\' || r == '/' {
			return -1
		}
		return r
	}, name)
	runes := []rune(name)
	if len(runes) > 120 {
		name = string(runes[:120])
	}
	if name == "" || name == "." {
		return "file"
	}
	return name
}

func (s *Store) FilePath(id string) string {
	if !ValidID(id) {
		return ""
	}
	return filepath.Join(s.dir, id+".bin")
}

func (s *Store) metaPath(id string) string { return filepath.Join(s.dir, id+".json") }

func (s *Store) writeMetaLocked(it *Item) error {
	b, err := json.Marshal(it)
	if err != nil {
		return err
	}
	tmp := s.metaPath(it.ID) + ".tmp"
	if err := os.WriteFile(tmp, b, 0o600); err != nil {
		return err
	}
	_ = os.Chmod(tmp, 0o600)
	return os.Rename(tmp, s.metaPath(it.ID))
}

func (s *Store) purgeLocked(it *Item) {
	_ = os.Remove(s.FilePath(it.ID))
	_ = os.Remove(s.metaPath(it.ID))
	delete(s.items, it.ID)
}

// Create streams r to disk with strict size & free-disk limits (peak heap O(32 KiB)).
// ttlSec <= 0 defaults to 3600s (1 hour). maxAllowed <= 0 uses store default cap.
func (s *Store) Create(name, contentType string, r io.Reader, ttlSec int64, once bool) (*Item, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	// Check free disk watermark before writing a single byte.
	free, err := core.DiskFree(s.dir)
	if err != nil {
		return nil, err
	}
	reserveBytes := uint64(s.minFreeMB) << 20
	if free < reserveBytes+1<<20 {
		return nil, fmt.Errorf("磁盘可用空间不足（剩余 %s，安全水位 %d MiB）", core.FormatBytes(free), s.minFreeMB)
	}
	// Ceiling for this upload: min(configured cap, free - reserve).
	maxBytes := int64(s.maxSizeMB) << 20
	availBytes := int64(free - reserveBytes)
	if availBytes < maxBytes {
		maxBytes = availBytes
	}

	id, err := randomID()
	if err != nil {
		return nil, err
	}
	tmpPath := filepath.Join(s.dir, id+".part")
	f, err := os.OpenFile(tmpPath, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return nil, err
	}
	cleanupFail := func() {
		_ = f.Close()
		_ = os.Remove(tmpPath)
	}

	bufPtr := bufPool.Get().(*[]byte)
	n, copyErr := io.CopyBuffer(f, io.LimitReader(r, maxBytes+1), *bufPtr)
	bufPool.Put(bufPtr)
	if copyErr != nil {
		cleanupFail()
		return nil, fmt.Errorf("写入失败: %w", copyErr)
	}
	if n > maxBytes {
		cleanupFail()
		return nil, fmt.Errorf("文件超过大小或磁盘余量限制（上限 %s）", core.FormatBytes(uint64(maxBytes)))
	}
	if err := f.Sync(); err != nil {
		cleanupFail()
		return nil, err
	}
	if err := f.Close(); err != nil {
		_ = os.Remove(tmpPath)
		return nil, err
	}
	if err := os.Rename(tmpPath, s.FilePath(id)); err != nil {
		_ = os.Remove(tmpPath)
		return nil, err
	}

	if ttlSec <= 0 {
		ttlSec = 3600
	}
	now := time.Now()
	ct := contentType
	if ct == "" {
		ct = "application/octet-stream"
	}
	it := &Item{
		ID: id, Name: sanitizeName(name), Size: n, CreatedAt: now.Unix(),
		ExpiresAt: now.Add(time.Duration(ttlSec) * time.Second).Unix(),
		Once: once, ContentType: ct,
	}
	if err := s.writeMetaLocked(it); err != nil {
		_ = os.Remove(s.FilePath(id))
		return nil, err
	}
	s.items[id] = it
	cp := *it
	return &cp, nil
}

var bufPool = sync.Pool{
	New: func() any {
		b := make([]byte, 32*1024)
		return &b
	},
}

func (s *Store) List() []Item {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := time.Now()
	out := make([]Item, 0, len(s.items))
	for _, it := range s.items {
		if it.Consumed {
			if it.ExpiresAt > 0 && now.Unix() >= it.ExpiresAt {
				s.purgeLocked(it)
			}
			continue
		}
		if it.Expired(now) {
			s.purgeLocked(it)
			continue
		}
		out = append(out, *it)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].CreatedAt > out[j].CreatedAt })
	return out
}

func (s *Store) Delete(id string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	it, ok := s.items[id]
	if !ok {
		return errors.New("分享不存在或已过期")
	}
	s.purgeLocked(it)
	return nil
}

// ClaimDownload atomically reserves a download slot so two concurrent requests
// cannot both consume a one-time link. For one-time links the file is deleted
// via FinishOneTime after the stream finishes (or immediately if client aborts).
func (s *Store) ClaimDownload(id string) (*Item, error) {
	if !ValidID(id) {
		return nil, errors.New("invalid id")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	it, ok := s.items[id]
	if !ok {
		return nil, errors.New("分享不存在或已删除")
	}
	if it.Consumed {
		s.purgeLocked(it)
		return nil, errors.New("一次性链接已被下载使用")
	}
	if it.Expired(time.Now()) {
		s.purgeLocked(it)
		return nil, errors.New("分享已过期")
	}
	if it.Once && it.Downloads >= 1 {
		_ = os.Remove(s.FilePath(it.ID))
		it.Consumed = true
		it.ExpiresAt = time.Now().Add(time.Hour).Unix()
		return nil, errors.New("一次性链接已被下载使用")
	}
	it.Downloads++
	if err := s.writeMetaLocked(it); err != nil {
		it.Downloads--
		return nil, err
	}
	if _, err := os.Stat(s.FilePath(it.ID)); err != nil {
		it.Downloads--
		return nil, errors.New("文件已丢失")
	}
	cp := *it
	return &cp, nil
}

// FinishOneTime removes a one-time item after its download finishes.
func (s *Store) FinishOneTime(id string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if it, ok := s.items[id]; ok && it.Once {
		_ = os.Remove(s.FilePath(it.ID))
		_ = os.Remove(s.metaPath(it.ID))
		it.Consumed = true
		it.ExpiresAt = time.Now().Add(time.Hour).Unix() // purge tombstone after 1h
	}
}

func (s *Store) PurgeExpired() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := time.Now()
	n := 0
	for _, it := range s.items {
		if it.Expired(now) {
			s.purgeLocked(it)
			n++
		}
	}
	return n
}

// RunCleaner sleeps dynamically until the next expiry (30s..5min granularity),
// so idle memory and CPU wakeups are essentially zero, and exits on ctx.Done.
func (s *Store) RunCleaner(ctx context.Context) {
	for {
		s.mu.Lock()
		next := time.Duration(5 * time.Minute)
		now := time.Now().Unix()
		found := false
		for _, it := range s.items {
			if it.ExpiresAt <= 0 {
				continue
			}
			d := time.Duration(it.ExpiresAt-now) * time.Second
			if !found || d < next {
				next = d
				found = true
			}
		}
		s.mu.Unlock()

		if !found {
			next = 2 * time.Minute // periodic sweep for long-lived items
		} else if next < 15*time.Second {
			next = 15 * time.Second
		}
		timer := time.NewTimer(next)
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case <-timer.C:
			s.PurgeExpired()
		}
	}
}

// ContentDisposition builds an RFC 5987 safe attachment header.
func ContentDisposition(name string) string {
	ascii := strings.Map(func(r rune) rune {
		if r < 32 || r >= 127 || r == '"' || r == '\\' {
			return '_'
		}
		return r
	}, name)
	return "attachment; filename=\"" + ascii + "\"; filename*=UTF-8''" + escapeRFC5987(name)
}

func escapeRFC5987(s string) string {
	var b strings.Builder
	const hexdig = "0123456789ABCDEF"
	for i := 0; i < len(s); i++ {
		c := s[i]
		if (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '-' || c == '.' || c == '_' || c == '~' {
			b.WriteByte(c)
		} else {
			b.WriteByte('%')
			b.WriteByte(hexdig[c>>4])
			b.WriteByte(hexdig[c&15])
		}
	}
	return b.String()
}

// FormatTTL formats remaining TTL in human seconds for CLI text.
func FormatTTL(expiresAt int64) string {
	if expiresAt == 0 {
		return "0"
	}
	rem := expiresAt - time.Now().Unix()
	if rem < 0 {
		rem = 0
	}
	return strconv.FormatInt(rem, 10) + "s"
}
