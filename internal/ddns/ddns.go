// Package ddns implements a zero-dependency dynamic DNS updater for the
// 1 vCPU / 64 MiB NanoEngine target: it watches the machine's public IPv4 /
// IPv6 address and keeps A / AAAA records in sync on Cloudflare or Aliyun DNS.
//
// Design rules for the tiny target:
//   - 100% Go standard library (crypto/hmac + crypto/sha1 + net/http only);
//     no provider SDKs.
//   - Single scheduler goroutine (5s tick, inline cycle) — no per-record
//     goroutine/timer storm; at most one API cycle runs at a time.
//   - State + credentials live in <data>/ddns.json (0600, atomic rename).
//     The file is written only on CRUD or meaningful state transitions
//     (IP changed / error appeared / recovered), never on routine no-op
//     checks, so a stable IP produces zero disk writes.
//   - Package never imports internal/store: `nano ddns --once` CLI reads the
//     JSON directly and can never touch the daemon's live database.
package ddns

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"
)

const (
	maxRecords      = 50
	defaultInterval = 300
	minInterval     = 30
	maxInterval     = 86400
	maxErrorLen     = 240
)

// Record is one DNS record to keep in sync. Last* fields are runtime state
// persisted alongside the config so restarts keep history and avoid needless
// API calls when the IP is unchanged.
type Record struct {
	ID          string `json:"id"`
	Name        string `json:"name"` // fully qualified domain, e.g. nas.example.com
	Type        string `json:"type"` // A | AAAA
	Zone        string `json:"zone,omitempty"`
	TTL         int    `json:"ttl,omitempty"`
	Proxied     bool   `json:"proxied,omitempty"` // Cloudflare only
	Enabled     bool   `json:"enabled"`
	IntervalSec int    `json:"interval_sec,omitempty"`

	LastIP     string `json:"last_ip,omitempty"`
	Status     string `json:"status,omitempty"` // ok | error | unknown
	LastCheck  int64  `json:"last_check,omitempty"`
	LastUpdate int64  `json:"last_update,omitempty"`
	LastError  string `json:"last_error,omitempty"`
	LastMsg    string `json:"last_msg,omitempty"`
}

// Config is the persisted file layout (contains credentials, mode 0600).
type Config struct {
	Provider        string   `json:"provider"` // cloudflare | aliyun
	Token           string   `json:"token,omitempty"`
	AccessKeyID     string   `json:"access_key_id,omitempty"`
	AccessKeySecret string   `json:"access_key_secret,omitempty"`
	IPURL           string   `json:"ip_url,omitempty"`
	Records         []Record `json:"records"`
}

// View is the sanitized projection returned to the panel API. Secrets are
// always replaced with "****" when set, never echoed back.
type View struct {
	Provider        string   `json:"provider"`
	Token           string   `json:"token"`
	AccessKeyID     string   `json:"access_key_id"`
	AccessKeySecret string   `json:"access_key_secret"`
	IPURL           string   `json:"ip_url"`
	Records         []Record `json:"records"`

	LastCycle    int64  `json:"last_cycle,omitempty"`
	LastCycleErr string `json:"last_cycle_error,omitempty"`
	Running      bool   `json:"running"`
}

// Result reports the outcome of one record sync (for CLI / API responses).
type Result struct {
	ID      string `json:"id"`
	Name    string `json:"name"`
	Type    string `json:"type"`
	IP      string `json:"ip,omitempty"`
	Changed bool   `json:"changed"`
	Message string `json:"message"`
	Error   string `json:"error,omitempty"`
}

type Manager struct {
	mu       sync.Mutex
	dataDir  string
	cfg      Config
	dirty    bool
	lastSave time.Time
	now      func() time.Time

	// Injectable for offline tests; production uses real endpoints.
	cfBase    string
	aliBase   string
	client    *http.Client
	resolveIP func(ctx context.Context, typ, ipURL string) (string, error)

	zoneCache    map[string]string
	lastCycle    int64
	lastCycleErr string
	running      bool
}

func StatePath(dataDir string) string { return filepath.Join(dataDir, "ddns.json") }

func NewManager(dataDir string) *Manager {
	return &Manager{
		dataDir:   dataDir,
		now:       time.Now,
		cfBase:    "https://api.cloudflare.com/client/v4",
		aliBase:   "https://alidns.aliyuncs.com",
		client:    &http.Client{Timeout: 10 * time.Second},
		resolveIP: resolvePublicIP,
		zoneCache: map[string]string{},
	}
}

func Open(dataDir string) (*Manager, error) {
	m := NewManager(dataDir)
	b, err := os.ReadFile(StatePath(dataDir))
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return m, nil
		}
		return nil, err
	}
	var cfg Config
	if err := json.Unmarshal(b, &cfg); err != nil {
		return nil, err
	}
	for i := range cfg.Records {
		r := &cfg.Records[i]
		if r.Status == "" {
			r.Status = "unknown"
		}
		if r.IntervalSec <= 0 {
			r.IntervalSec = defaultInterval
		}
	}
	m.cfg = cfg
	return m, nil
}

// Masked returns a deep copy of the config with secrets masked.
func Masked(cfg Config) View {
	v := View{
		Provider:    cfg.Provider,
		IPURL:       cfg.IPURL,
		AccessKeyID: cfg.AccessKeyID,
		Records:     append([]Record(nil), cfg.Records...),
	}
	if v.Records == nil {
		v.Records = []Record{}
	}
	if cfg.Token != "" {
		v.Token = "****"
	}
	if cfg.AccessKeySecret != "" {
		v.AccessKeySecret = "****"
	}
	return v
}

func (m *Manager) View() View {
	m.mu.Lock()
	defer m.mu.Unlock()
	v := Masked(m.cfg)
	v.LastCycle = m.lastCycle
	v.LastCycleErr = m.lastCycleErr
	v.Running = m.running
	return v
}

// Validate checks credentials and normalizes records in place. Secrets equal
// to "" or "****" are treated as "keep the existing value" when merging.
func normalizeConfig(cfg *Config, old *Config) error {
	cfg.Provider = strings.ToLower(strings.TrimSpace(cfg.Provider))
	if cfg.Provider != "" && cfg.Provider != "cloudflare" && cfg.Provider != "aliyun" {
		return errors.New("provider 仅支持 cloudflare 或 aliyun")
	}
	cfg.Token = strings.TrimSpace(cfg.Token)
	cfg.AccessKeyID = strings.TrimSpace(cfg.AccessKeyID)
	cfg.AccessKeySecret = strings.TrimSpace(cfg.AccessKeySecret)
	cfg.IPURL = strings.TrimSpace(cfg.IPURL)
	if old != nil {
		// Empty or masked secret means "keep the stored credential".
		if cfg.Token == "" || cfg.Token == "****" {
			cfg.Token = old.Token
		}
		if cfg.AccessKeySecret == "" || cfg.AccessKeySecret == "****" {
			cfg.AccessKeySecret = old.AccessKeySecret
		}
	}
	// Drop credentials that do not belong to the selected provider. This also
	// gives operators a way to wipe secrets: clear the provider (and records).
	if cfg.Provider != "cloudflare" {
		cfg.Token = ""
	}
	if cfg.Provider != "aliyun" {
		cfg.AccessKeyID = ""
		cfg.AccessKeySecret = ""
	}
	if cfg.IPURL != "" {
		u, err := url.Parse(cfg.IPURL)
		if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
			return errors.New("IPURL 仅支持 http:// 或 https:// 地址")
		}
	}
	if len(cfg.Records) > maxRecords {
		return fmt.Errorf("记录数超过上限 %d", maxRecords)
	}
	seen := map[string]bool{}
	out := make([]Record, 0, len(cfg.Records))
	for i := range cfg.Records {
		r := cfg.Records[i]
		r.Name = strings.ToLower(strings.TrimSuffix(strings.TrimSpace(r.Name), "."))
		r.Zone = strings.ToLower(strings.TrimSuffix(strings.TrimSpace(r.Zone), "."))
		r.Type = strings.ToUpper(strings.TrimSpace(r.Type))
		if r.Type == "" {
			r.Type = "AAAA"
		}
		if r.Type != "A" && r.Type != "AAAA" {
			return fmt.Errorf("记录 %q 类型仅支持 A 或 AAAA", r.Name)
		}
		if !validDNSName(r.Name) {
			return fmt.Errorf("记录名 %q 不是合法域名", r.Name)
		}
		if r.Zone != "" {
			if !validDNSName(r.Zone) {
				return fmt.Errorf("根域名 %q 不合法", r.Zone)
			}
			if r.Name != r.Zone && !strings.HasSuffix(r.Name, "."+r.Zone) {
				return fmt.Errorf("记录 %q 不属于根域名 %q", r.Name, r.Zone)
			}
		}
		key := r.Type + "|" + r.Name
		if seen[key] {
			return fmt.Errorf("重复记录 %s %s", r.Type, r.Name)
		}
		seen[key] = true
		if r.TTL < 0 {
			r.TTL = 0
		}
		if r.TTL > 86400 {
			r.TTL = 86400
		}
		if r.TTL > 1 && r.TTL < 60 {
			r.TTL = 60
		}
		if r.IntervalSec <= 0 {
			r.IntervalSec = defaultInterval
		}
		if r.IntervalSec < minInterval {
			r.IntervalSec = minInterval
		}
		if r.IntervalSec > maxInterval {
			r.IntervalSec = maxInterval
		}
		if r.Status == "" {
			r.Status = "unknown"
		}
		r.LastError = truncate(r.LastError, maxErrorLen)
		r.LastMsg = truncate(r.LastMsg, maxErrorLen)
		// Preserve previous runtime state when the UI sends back an existing
		// record with the same ID, or when it lost the ID but kept name+type.
		if old != nil {
			for _, prev := range old.Records {
				if (r.ID != "" && prev.ID == r.ID) || (r.ID == "" && prev.Name == r.Name && prev.Type == r.Type) {
					if r.ID == "" {
						r.ID = prev.ID
					}
					r.LastIP = prev.LastIP
					r.Status = prev.Status
					r.LastCheck = prev.LastCheck
					r.LastUpdate = prev.LastUpdate
					r.LastError = prev.LastError
					r.LastMsg = prev.LastMsg
					break
				}
			}
		}
		out = append(out, r)
	}
	cfg.Records = out
	if len(cfg.Records) > 0 && cfg.Provider == "" {
		return errors.New("请先选择 DNS 服务商（cloudflare 或 aliyun）")
	}
	if cfg.Provider == "cloudflare" && cfg.Token == "" && len(cfg.Records) > 0 {
		return errors.New("Cloudflare 需要填写 API Token")
	}
	if cfg.Provider == "aliyun" && (cfg.AccessKeyID == "" || cfg.AccessKeySecret == "") && len(cfg.Records) > 0 {
		return errors.New("阿里云 DNS 需要填写 AccessKey ID 与 AccessKey Secret")
	}
	return nil
}

// Update replaces the config (secrets masked/empty keep old values), assigns
// IDs to new records and persists atomically.
func (m *Manager) Update(in Config) (View, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	old := m.cfg
	cfg := in
	cfg.Records = append([]Record(nil), in.Records...)
	if err := normalizeConfig(&cfg, &old); err != nil {
		return View{}, err
	}
	for i := range cfg.Records {
		if cfg.Records[i].ID == "" {
			id, err := randID()
			if err != nil {
				return View{}, err
			}
			cfg.Records[i].ID = id
		}
	}
	m.cfg = cfg
	m.dirty = true
	if err := m.saveLocked(); err != nil {
		return View{}, err
	}
	return Masked(m.cfg), nil
}

func (m *Manager) saveLocked() error {
	if err := os.MkdirAll(m.dataDir, 0o700); err != nil {
		return err
	}
	b, err := json.MarshalIndent(&m.cfg, "", "  ")
	if err != nil {
		return err
	}
	path := StatePath(m.dataDir)
	tmp := filepath.Join(m.dataDir, ".ddns.json.tmp")
	if err := os.WriteFile(tmp, b, 0o600); err != nil {
		return err
	}
	_ = os.Chmod(tmp, 0o600)
	if err := os.Rename(tmp, path); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	m.dirty = false
	m.lastSave = m.now()
	return nil
}

// Run drives the lightweight scheduler: one 5s ticker, cycles run inline so
// at most one API pass is ever in flight. Returns when ctx is cancelled.
func (m *Manager) Run(ctx context.Context) {
	t := time.NewTicker(5 * time.Second)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			if !m.hasDue() {
				continue
			}
			cctx, cancel := context.WithTimeout(ctx, 45*time.Second)
			_, _ = m.RunOnce(cctx, false)
			cancel()
		}
	}
}

func (m *Manager) hasDue() bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.running || len(m.cfg.Records) == 0 {
		return false
	}
	now := m.now().Unix()
	for _, r := range m.cfg.Records {
		if !r.Enabled {
			continue
		}
		if r.LastCheck == 0 || now-r.LastCheck >= int64(r.IntervalSec) {
			return true
		}
	}
	return false
}

// RunOnce checks enabled records (all of them when force is true, otherwise
// only those whose interval elapsed) and updates DNS when the public IP
// differs from the record. State is persisted only when something meaningful
// changed.
func (m *Manager) RunOnce(ctx context.Context, force bool) ([]Result, error) {
	m.mu.Lock()
	if m.running {
		m.mu.Unlock()
		return nil, errors.New("已有更新任务正在执行，请稍后再试")
	}
	m.running = true
	cfg := m.cfg
	cfg.Records = append([]Record(nil), m.cfg.Records...)
	m.mu.Unlock()
	defer func() {
		m.mu.Lock()
		m.running = false
		m.mu.Unlock()
	}()

	if cfg.Provider == "" || len(cfg.Records) == 0 {
		err := errors.New("尚未配置 DDNS 记录")
		m.setCycleResult(err)
		return nil, err
	}

	nowUnix := m.now().Unix()
	ipCache := map[string]string{}
	ipErr := map[string]error{}
	results := make([]Result, 0, len(cfg.Records))
	var firstErr error

	for i := range cfg.Records {
		r := &cfg.Records[i]
		if !r.Enabled {
			continue
		}
		if !force && r.LastCheck != 0 && nowUnix-r.LastCheck < int64(r.IntervalSec) {
			continue
		}
		res := Result{ID: r.ID, Name: r.Name, Type: r.Type}

		ip, ok := ipCache[r.Type]
		if !ok {
			var err error
			ip, err = m.resolveIP(ctx, r.Type, cfg.IPURL)
			if err != nil {
				ipErr[r.Type] = err
			} else {
				ipCache[r.Type] = ip
			}
		}
		if err := ipErr[r.Type]; err != nil {
			res.Error = "获取公网 IP 失败: " + err.Error()
			res.Message = res.Error
			results = append(results, res)
			m.applyResult(r, "", false, res.Error, nowUnix)
			if firstErr == nil {
				firstErr = errors.New(res.Error)
			}
			continue
		}
		res.IP = ip
		changed, msg, err := m.syncRecord(ctx, &cfg, r, ip)
		if err != nil {
			res.Error = err.Error()
			res.Message = res.Error
			m.applyResult(r, "", false, res.Error, nowUnix)
			if firstErr == nil {
				firstErr = err
			}
		} else {
			res.Changed = changed
			res.Message = msg
			m.applyResult(r, ip, changed, "", nowUnix)
		}
		results = append(results, res)
	}

	m.commitStates(cfg.Records)
	m.setCycleResult(firstErr)
	return results, firstErr
}

// applyResult mutates the local copy of a record's runtime state.
func (m *Manager) applyResult(r *Record, ip string, changed bool, errMsg string, nowUnix int64) {
	r.LastCheck = nowUnix
	if errMsg != "" {
		r.Status = "error"
		r.LastError = truncate(errMsg, maxErrorLen)
		return
	}
	r.Status = "ok"
	r.LastError = ""
	r.LastIP = ip
	if changed {
		r.LastUpdate = nowUnix
		r.LastMsg = "已更新为 " + ip
	} else {
		r.LastMsg = "已是最新 " + ip
	}
}

// commitStates merges runtime state back into m.cfg and persists only when
// status/IP/error/update time changed (routine no-op checks write nothing).
func (m *Manager) commitStates(updated []Record) {
	m.mu.Lock()
	defer m.mu.Unlock()
	changed := false
	for _, u := range updated {
		for i := range m.cfg.Records {
			cur := &m.cfg.Records[i]
			if cur.ID != u.ID {
				continue
			}
			if cur.Status != u.Status || cur.LastIP != u.LastIP || cur.LastError != u.LastError || cur.LastUpdate != u.LastUpdate {
				changed = true
			}
			// Keep config-owned fields (credentials/name edits may have raced);
			// only copy runtime state.
			cur.LastIP = u.LastIP
			cur.Status = u.Status
			cur.LastCheck = u.LastCheck
			cur.LastUpdate = u.LastUpdate
			cur.LastError = u.LastError
			cur.LastMsg = u.LastMsg
			break
		}
	}
	if changed {
		m.dirty = true
		_ = m.saveLocked()
	}
}

func (m *Manager) setCycleResult(err error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.lastCycle = m.now().Unix()
	if err != nil {
		m.lastCycleErr = truncate(err.Error(), maxErrorLen)
	} else {
		m.lastCycleErr = ""
	}
}

// syncRecord dispatches to the configured provider.
func (m *Manager) syncRecord(ctx context.Context, cfg *Config, r *Record, ip string) (bool, string, error) {
	switch cfg.Provider {
	case "cloudflare":
		return m.syncCloudflare(ctx, cfg, r, ip)
	case "aliyun":
		return m.syncAliyun(ctx, cfg, r, ip)
	default:
		return false, "", fmt.Errorf("不支持的服务商 %q", cfg.Provider)
	}
}

func randID() (string, error) {
	var b [8]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", err
	}
	return hex.EncodeToString(b[:]), nil
}

func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n]
}

// validDNSName accepts lowercase hostnames with optional leading "*." wildcard.
func validDNSName(name string) bool {
	if name == "" || len(name) > 253 || strings.ContainsAny(name, " \t\r\n/:@") {
		return false
	}
	labels := strings.Split(name, ".")
	if len(labels) < 2 {
		return false
	}
	for i, l := range labels {
		if l == "" || len(l) > 63 {
			return false
		}
		if l == "*" {
			if i != 0 {
				return false
			}
			continue
		}
		for j := 0; j < len(l); j++ {
			c := l[j]
			if !(c >= 'a' && c <= 'z' || c >= '0' && c <= '9' || c == '-' || c == '_') {
				return false
			}
		}
		if l[0] == '-' || l[len(l)-1] == '-' {
			return false
		}
	}
	return true
}

// SortedRecordNames is a tiny helper used by CLI output / tests.
func (m *Manager) SortedRecordNames() []string {
	m.mu.Lock()
	defer m.mu.Unlock()
	names := make([]string, 0, len(m.cfg.Records))
	for _, r := range m.cfg.Records {
		names = append(names, r.Type+" "+r.Name)
	}
	sort.Strings(names)
	return names
}
