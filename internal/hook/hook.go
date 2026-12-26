// Package hook implements a lightweight inbound Webhook hub.
// External services (GitHub, Uptime, CI, IoT) POST to /hook/<id>; NanoEngine
// verifies the shared secret or GitHub X-Hub-Signature-256 (HMAC-SHA256) in
// constant time and routes the event to Telegram/WeCom/DingTalk notifications
// and/or triggers a configured NanoEngine task.
package hook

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
	"sort"
	"strings"
	"sync"
	"time"
)

const maxHooks = 64

type Rule struct {
	ID         string `json:"id"`
	Name       string `json:"name"`
	Secret     string `json:"secret"`
	Action     string `json:"action"` // "notify", "task", "both"
	TaskID     string `json:"task_id,omitempty"`
	NotifyURL  string `json:"notify_url,omitempty"` // optional override; falls back to global notify
	Enabled    bool   `json:"enabled"`
	Hits       int64  `json:"hits"`
	LastAt     int64  `json:"last_at,omitempty"`
	LastSource string `json:"last_source,omitempty"`
}

type Store struct {
	mu      sync.Mutex
	dataDir string
	rules   map[string]*Rule
}

func Open(dataDir string) (*Store, error) {
	if err := os.MkdirAll(dataDir, 0o700); err != nil {
		return nil, err
	}
	s := &Store{dataDir: dataDir, rules: map[string]*Rule{}}
	_ = s.loadLocked()
	return s, nil
}

func (s *Store) path() string { return filepath.Join(s.dataDir, "hooks.json") }

func (s *Store) loadLocked() error {
	b, err := os.ReadFile(s.path())
	if err != nil {
		return err
	}
	var list []*Rule
	if err := json.Unmarshal(b, &list); err != nil {
		return err
	}
	for _, r := range list {
		if r != nil && r.ID != "" {
			s.rules[r.ID] = r
		}
	}
	return nil
}

func (s *Store) saveLocked() error {
	list := make([]*Rule, 0, len(s.rules))
	for _, r := range s.rules {
		list = append(list, r)
	}
	sort.Slice(list, func(i, j int) bool { return list[i].Name < list[j].Name })
	b, err := json.Marshal(list)
	if err != nil {
		return err
	}
	tmp := s.path() + ".tmp"
	if err := os.WriteFile(tmp, b, 0o600); err != nil {
		return err
	}
	_ = os.Chmod(tmp, 0o600)
	return os.Rename(tmp, s.path())
}

func randHex(nBytes int) string {
	b := make([]byte, nBytes)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

func (s *Store) Upsert(in Rule) (*Rule, error) {
	in.Name = strings.TrimSpace(in.Name)
	if in.Name == "" {
		return nil, errors.New("名称不能为空")
	}
	if in.Action == "" {
		in.Action = "notify"
	}
	if in.Action != "notify" && in.Action != "task" && in.Action != "both" {
		return nil, fmt.Errorf("不支持的动作类型 %q", in.Action)
	}
	if (in.Action == "task" || in.Action == "both") && strings.TrimSpace(in.TaskID) == "" {
		return nil, errors.New("触发任务动作必须指定 task_id")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if in.ID == "" {
		if len(s.rules) >= maxHooks {
			return nil, fmt.Errorf("Webhook 数量已达上限 %d", maxHooks)
		}
		in.ID = "hk_" + randHex(6)
		in.Enabled = true
	}
	if old, ok := s.rules[in.ID]; ok {
		in.Hits = old.Hits
		in.LastAt = old.LastAt
		in.LastSource = old.LastSource
		if in.Secret == "" || strings.Contains(in.Secret, "****") {
			in.Secret = old.Secret
		}
	}
	if strings.TrimSpace(in.Secret) == "" {
		in.Secret = randHex(16)
	}
	cp := in
	s.rules[cp.ID] = &cp
	if err := s.saveLocked(); err != nil {
		return nil, err
	}
	out := cp
	return &out, nil
}

func (s *Store) List() []Rule {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]Rule, 0, len(s.rules))
	for _, r := range s.rules {
		out = append(out, *r)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out
}

func (s *Store) Get(id string) (*Rule, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	r, ok := s.rules[id]
	if !ok {
		return nil, false
	}
	cp := *r
	return &cp, true
}

func (s *Store) Delete(id string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, ok := s.rules[id]; !ok {
		return errors.New("Webhook 不存在")
	}
	delete(s.rules, id)
	return s.saveLocked()
}

func (s *Store) RecordHit(id, src string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if r, ok := s.rules[id]; ok {
		r.Hits++
		r.LastAt = time.Now().Unix()
		r.LastSource = src
		_ = s.saveLocked()
	}
}

// Verify checks either direct secret (header/query) or GitHub-style X-Hub-Signature-256.
func Verify(secret, providedSecret, hubSig256 string, body []byte) bool {
	if secret == "" {
		return false
	}
	if providedSecret != "" && subtle.ConstantTimeCompare([]byte(providedSecret), []byte(secret)) == 1 {
		return true
	}
	if strings.HasPrefix(hubSig256, "sha256=") {
		mac := hmac.New(sha256.New, []byte(secret))
		mac.Write(body)
		want := "sha256=" + hex.EncodeToString(mac.Sum(nil))
		return subtle.ConstantTimeCompare([]byte(strings.ToLower(hubSig256)), []byte(want)) == 1
	}
	return false
}

// SummarizePayload extracts a compact human-readable message from GitHub or generic JSON/text bodies.
func SummarizePayload(ruleName, eventHeader string, body []byte) string {
	var m map[string]any
	if json.Unmarshal(body, &m) == nil && len(m) > 0 {
		// GitHub push / release / issue summary.
		if repo, ok := m["repository"].(map[string]any); ok {
			rname, _ := repo["full_name"].(string)
			ref, _ := m["ref"].(string)
			msg := ""
			if hc, ok := m["head_commit"].(map[string]any); ok {
				msg, _ = hc["message"].(string)
			}
			if idx := strings.IndexByte(msg, '\n'); idx >= 0 {
				msg = msg[:idx]
			}
			return fmt.Sprintf("[Webhook:%s] %s %s %s %s", ruleName, eventHeader, rname, ref, msg)
		}
		for _, k := range []string{"message", "text", "content", "title", "status"} {
			if v, ok := m[k].(string); ok && strings.TrimSpace(v) != "" {
				return fmt.Sprintf("[Webhook:%s] %s", ruleName, truncateStr(v, 300))
			}
		}
	}
	txt := strings.TrimSpace(string(body))
	if txt == "" {
		txt = "(空载荷)"
	}
	return fmt.Sprintf("[Webhook:%s] %s", ruleName, truncateStr(txt, 300))
}

func truncateStr(s string, max int) string {
	r := []rune(s)
	if len(r) > max {
		return string(r[:max]) + "…"
	}
	return s
}
