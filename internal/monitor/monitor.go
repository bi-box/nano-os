// Package monitor implements a zero-dependency lightweight Uptime-Kuma-style
// service monitor: HTTP(S)/TLS cert, TCP port and DNS checks with consecutive-fail
// debounce, transition-only alerting, bounded 24h history and public status page.
//
// Design rules for 1 vCPU / 64 MiB RAM:
//   - Single scheduler loop (2s tick) + bounded semaphore (max 3 concurrent probes);
//     no per-target goroutine/timer storm even with hundreds of targets.
//   - Atomic JSON state file saved on CRUD, status transition, or every 5 min when
//     dirty — NOT on every routine probe (prevents constant disk write amplification).
//   - Package never imports internal/store so `nano monitor --once` CLI can run
//     without store.Open() touching the daemon's live database.
package monitor

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"html"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"nano/internal/i18n"
	"nano/internal/notify"
	"nano/internal/tools"
)

const (
	maxTargets      = 200
	historyWindowS  = 24 * 3600
	maxHistoryItems = 360
	saveInterval    = 5 * time.Minute
)

type Target struct {
	ID            string `json:"id"`
	Name          string `json:"name"`
	URL           string `json:"url"` // https://... , host:port, or domain
	IntervalSec   int    `json:"interval_sec"`
	TimeoutSec    int    `json:"timeout_sec"`
	FailThreshold int    `json:"fail_threshold"` // consecutive failures before DOWN alert
	CertWarnDays  int    `json:"cert_warn_days"` // 0 (default)->7, -1 disables cert expiry alert
	Enabled       bool   `json:"enabled"`
	Public        bool   `json:"public"` // show on public /status page (never exposes URL/webhook)
	Webhook       string `json:"webhook,omitempty"`
	CreatedAt     int64  `json:"created_at"`
}

type Sample struct {
	TS int64 `json:"ts"` // unix seconds
	OK bool  `json:"ok"`
	MS int64 `json:"ms"` // latency ms
}

type State struct {
	Status       string   `json:"status"` // up | down | unknown
	Fails        int      `json:"fails"`  // consecutive failures
	DownSince    int64    `json:"down_since,omitempty"`
	LastCheck    int64    `json:"last_check,omitempty"`
	LastMS       int64    `json:"last_ms"`
	LastCode     int      `json:"last_code,omitempty"`
	TLSDaysLeft  int      `json:"tls_days_left,omitempty"`
	LastMsg      string   `json:"last_msg,omitempty"`
	LastCertWarn int64    `json:"last_cert_warn,omitempty"`
	History      []Sample `json:"history,omitempty"`
}

type Entry struct {
	Target     Target  `json:"target"`
	State      State   `json:"state"`
	Uptime24h  float64 `json:"uptime_24h"` // 0..100 percentage over last 24h samples
	Checks24h  int     `json:"checks_24h"`
}

// PublicEntry is the sanitized projection exposed on the unauthenticated
// /status and /status.json endpoints. Never includes URL, webhook or error text
// (which could reveal internal IPs / ports / hostnames).
type PublicEntry struct {
	Name        string  `json:"name"`
	Status      string  `json:"status"` // up | down | unknown
	Uptime24h   float64 `json:"uptime_24h"`
	LastMS      int64   `json:"last_ms"`
	TLSDaysLeft int     `json:"tls_days_left,omitempty"`
	LastCheck   int64   `json:"last_check,omitempty"`
}

type snapshotFile struct {
	Targets map[string]*Target `json:"targets"`
	States  map[string]*State  `json:"states"`
}

type Manager struct {
	mu          sync.Mutex
	dataDir     string
	targets     map[string]*Target
	states      map[string]*State
	notifyFn    func() string // resolves fallback notify target (settings.NotifyURL or TG bot)
	prober      func(ctx context.Context, target string) tools.ProbeResult
	now         func() time.Time
	inFlight    map[string]bool
	sem         chan struct{} // max 3 concurrent background probes
	dirty       bool
	lastSave    time.Time
	sender      func(ctx context.Context, target, title, body string) error
}

func StatePath(dataDir string) string { return filepath.Join(dataDir, "monitor.json") }

func Open(dataDir string, notifyFn func() string) (*Manager, error) {
	m := &Manager{
		dataDir:  dataDir,
		targets:  map[string]*Target{},
		states:   map[string]*State{},
		notifyFn: notifyFn,
		prober:   tools.Probe,
		now:      time.Now,
		inFlight: map[string]bool{},
		sem:      make(chan struct{}, 3),
		sender:   notify.Send,
	}
	b, err := os.ReadFile(StatePath(dataDir))
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return m, nil
		}
		return nil, err
	}
	var sf snapshotFile
	if err := json.Unmarshal(b, &sf); err != nil {
		return nil, err
	}
	for id, t := range sf.Targets {
		if t == nil || id == "" {
			continue
		}
		m.targets[id] = t
		st := sf.States[id]
		if st == nil {
			st = &State{Status: "unknown"}
		}
		if st.Status == "" {
			st.Status = "unknown"
		}
		m.states[id] = st
	}
	return m, nil
}

func (t *Target) normalize() error {
	t.Name = strings.TrimSpace(t.Name)
	t.URL = strings.TrimSpace(t.URL)
	t.Webhook = strings.TrimSpace(t.Webhook)
	if t.URL == "" || len(t.URL) > 500 || strings.ContainsAny(t.URL, " \t\r\n") {
		return errors.New("监控地址不能为空且不能包含空白字符")
	}
	if strings.Contains(t.URL, "://") {
		u, err := url.Parse(t.URL)
		if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
			return errors.New("URL 仅支持 http:// 或 https:// 开头")
		}
	}
	if t.Name == "" {
		t.Name = t.URL
	}
	if len(t.Name) > 80 {
		t.Name = t.Name[:80]
	}
	if t.IntervalSec == 0 {
		t.IntervalSec = 60
	}
	if t.IntervalSec < 15 {
		t.IntervalSec = 15
	}
	if t.IntervalSec > 86400 {
		t.IntervalSec = 86400
	}
	if t.TimeoutSec == 0 {
		t.TimeoutSec = 10
	}
	if t.TimeoutSec < 2 {
		t.TimeoutSec = 2
	}
	if t.TimeoutSec > 30 {
		t.TimeoutSec = 30
	}
	if t.FailThreshold <= 0 {
		t.FailThreshold = 2 // debounce transient network blips by default
	}
	if t.FailThreshold > 20 {
		t.FailThreshold = 20
	}
	if t.CertWarnDays == 0 {
		t.CertWarnDays = 7
	}
	if t.CertWarnDays < -1 {
		t.CertWarnDays = -1
	}
	if t.Webhook != "" {
		if !strings.HasPrefix(t.Webhook, "https://") && !strings.HasPrefix(t.Webhook, "http://") && !strings.HasPrefix(t.Webhook, "tgbot://") {
			return errors.New("告警 Webhook 仅支持 http(s):// 或 tgbot:// 格式")
		}
	}
	return nil
}

func (m *Manager) List() []Entry {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([]Entry, 0, len(m.targets))
	for id, t := range m.targets {
		st := m.states[id]
		stCopy := State{}
		if st != nil {
			stCopy = *st
			stCopy.History = append([]Sample(nil), st.History...)
		} else {
			stCopy.Status = "unknown"
		}
		pct, checks := uptime24h(stCopy.History, m.now().Unix())
		out = append(out, Entry{Target: *t, State: stCopy, Uptime24h: pct, Checks24h: checks})
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Target.CreatedAt != out[j].Target.CreatedAt {
			return out[i].Target.CreatedAt < out[j].Target.CreatedAt
		}
		return out[i].Target.ID < out[j].Target.ID
	})
	return out
}

func (m *Manager) Get(id string) (*Target, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	t, ok := m.targets[id]
	if !ok {
		return nil, false
	}
	cp := *t
	return &cp, true
}

func (m *Manager) Create(t *Target) (*Target, error) {
	cp := *t
	cp.Enabled = true // newly created monitors start enabled; pause via Update
	if err := cp.normalize(); err != nil {
		return nil, err
	}
	var raw [8]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return nil, err
	}
	cp.ID = hex.EncodeToString(raw[:])
	cp.CreatedAt = m.now().Unix()

	m.mu.Lock()
	defer m.mu.Unlock()
	if len(m.targets) >= maxTargets {
		return nil, fmt.Errorf("监控目标已达上限 %d 个", maxTargets)
	}
	m.targets[cp.ID] = &cp
	m.states[cp.ID] = &State{Status: "unknown"}
	m.dirty = true
	return &cp, m.saveLocked()
}

func (m *Manager) Update(id string, in *Target) (*Target, error) {
	cp := *in
	cp.ID = id
	if err := cp.normalize(); err != nil {
		return nil, err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	old, ok := m.targets[id]
	if !ok {
		return nil, errors.New("监控目标不存在")
	}
	cp.CreatedAt = old.CreatedAt
	// Keep recent history across edits, reset fail counter on interval/threshold change.
	st := m.states[id]
	if st != nil && (old.IntervalSec != cp.IntervalSec || old.FailThreshold != cp.FailThreshold) {
		st.Fails = 0
	}
	m.targets[id] = &cp
	m.dirty = true
	return &cp, m.saveLocked()
}

func (m *Manager) Delete(id string) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, ok := m.targets[id]; !ok {
		return false
	}
	delete(m.targets, id)
	delete(m.states, id)
	m.dirty = true
	_ = m.saveLocked()
	return true
}

func uptime24h(hist []Sample, nowUnix int64) (float64, int) {
	cutoff := nowUnix - historyWindowS
	ok, total := 0, 0
	for _, s := range hist {
		if s.TS >= cutoff {
			total++
			if s.OK {
				ok++
			}
		}
	}
	if total == 0 {
		return 100, 0 // no data yet: don't claim 0% uptime
	}
	return float64(ok) * 100 / float64(total), total
}

func (m *Manager) saveLocked() error {
	if err := os.MkdirAll(m.dataDir, 0o700); err != nil {
		return err
	}
	sf := snapshotFile{Targets: m.targets, States: m.states}
	b, err := json.Marshal(sf)
	if err != nil {
		return err
	}
	p := StatePath(m.dataDir)
	tmp := p + ".tmp"
	if err := os.WriteFile(tmp, b, 0o600); err != nil {
		return err
	}
	_ = os.Chmod(tmp, 0o600)
	if err := os.Rename(tmp, p); err != nil {
		return err
	}
	m.dirty = false
	m.lastSave = m.now()
	return nil
}

// Run drives the background scheduler until ctx is canceled, then waits for any
// in-flight probes to finish (their contexts derive from ctx and cancel promptly).
func (m *Manager) Run(ctx context.Context) {
	t := time.NewTicker(2 * time.Second)
	defer t.Stop()
	var wg sync.WaitGroup
	defer wg.Wait()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
		now := m.now()
		var due []*Target
		m.mu.Lock()
		for id, tgt := range m.targets {
			if !tgt.Enabled || m.inFlight[id] {
				continue
			}
			st := m.states[id]
			var last int64
			if st != nil {
				last = st.LastCheck
			}
			if now.Unix()-last >= int64(tgt.IntervalSec) {
				cp := *tgt
				due = append(due, &cp)
				m.inFlight[id] = true
			}
		}
		needFlush := m.dirty && now.Sub(m.lastSave) >= saveInterval
		m.mu.Unlock()

		for _, tgt := range due {
			wg.Add(1)
			go func(id string, t *Target) {
				defer wg.Done()
				defer func() {
					m.mu.Lock()
					delete(m.inFlight, id)
					m.mu.Unlock()
				}()
				// Bounded concurrency (3 slots) prevents burst probes from spiking RSS.
				select {
				case m.sem <- struct{}{}:
					m.checkTarget(ctx, t, false)
					<-m.sem
				case <-ctx.Done():
				}
			}(tgt.ID, tgt)
		}
		if needFlush {
			m.mu.Lock()
			if m.dirty && m.now().Sub(m.lastSave) >= saveInterval {
				_ = m.saveLocked()
			}
			m.mu.Unlock()
		}
	}
}

// CheckNow synchronously checks a target (for manual "立即检测" and CLI).
func (m *Manager) CheckNow(ctx context.Context, id string) (Entry, error) {
	m.mu.Lock()
	t, ok := m.targets[id]
	if !ok {
		m.mu.Unlock()
		return Entry{}, errors.New("监控目标不存在")
	}
	if m.inFlight[id] {
		m.mu.Unlock()
		return Entry{}, errors.New("该目标正在检测中，请稍候")
	}
	cp := *t
	m.inFlight[id] = true
	m.mu.Unlock()

	m.checkTarget(ctx, &cp, true)

	m.mu.Lock()
	delete(m.inFlight, id)
	defer m.mu.Unlock()
	st := m.states[id]
	sc := State{Status: "unknown"}
	if st != nil {
		sc = *st
		sc.History = append([]Sample(nil), st.History...)
	}
	pct, checks := uptime24h(sc.History, m.now().Unix())
	return Entry{Target: cp, State: sc, Uptime24h: pct, Checks24h: checks}, nil
}

type alertMsg struct {
	target, title, body string
}

func (m *Manager) checkTarget(ctx context.Context, t *Target, manual bool) {
	pctx, cancel := context.WithTimeout(ctx, time.Duration(t.TimeoutSec)*time.Second)
	res := m.prober(pctx, t.URL)
	cancel()

	now := m.now()
	nowUnix := now.Unix()
	var alerts []alertMsg

	m.mu.Lock()
	st := m.states[t.ID]
	if st == nil {
		st = &State{Status: "unknown"}
		m.states[t.ID] = st
	}
	prev := st.Status
	st.LastCheck = nowUnix
	st.LastMS = res.LatencyMS
	st.LastCode = res.StatusCode
	st.TLSDaysLeft = res.TLSDaysLeft
	msg := res.Message
	if len(msg) > 300 {
		msg = msg[:300]
	}
	st.LastMsg = msg

	en := i18n.IsEN(i18n.ServerLang(m.dataDir))
	if res.OK {
		st.Fails = 0
		st.DownSince = 0
		st.Status = "up"
		if prev == "down" {
			var title, body string
			if en {
				title = "✅ Back Online: " + t.Name
				body = fmt.Sprintf("Monitor: %s\nTarget: %s\nResponse: %s\nRecovered: %s", t.Name, t.URL, res.Message, now.Format("2006-01-02 15:04:05"))
			} else {
				title = "✅ 恢复在线: " + t.Name
				body = fmt.Sprintf("监控项: %s\n地址: %s\n最新响应: %s\n恢复时间: %s", t.Name, t.URL, res.Message, now.Format("2006-01-02 15:04:05"))
			}
			alerts = append(alerts, m.makeAlertLocked(t, title, body))
		}
	} else {
		st.Fails++
		if st.Status != "down" && st.Fails >= t.FailThreshold {
			st.Status = "down"
			if st.DownSince == 0 {
				st.DownSince = nowUnix - int64(t.FailThreshold-1)*int64(t.IntervalSec)
			}
			var title, body string
			if en {
				title = "🔴 Service DOWN: " + t.Name
				body = fmt.Sprintf("Monitor: %s\nTarget: %s\nReason: %s\nConsecutive fails: %d\nAlert time: %s", t.Name, t.URL, res.Message, st.Fails, now.Format("2006-01-02 15:04:05"))
			} else {
				title = "🔴 服务异常 DOWN: " + t.Name
				body = fmt.Sprintf("监控项: %s\n地址: %s\n原因: %s\n连续失败: %d 次\n告警时间: %s", t.Name, t.URL, res.Message, st.Fails, now.Format("2006-01-02 15:04:05"))
			}
			alerts = append(alerts, m.makeAlertLocked(t, title, body))
		} else if prev != "down" {
			// Below debounce threshold: record failure in history as not-OK but keep overall status.
			if prev == "unknown" && st.Fails == 1 {
				st.Status = "unknown" // stays unknown until threshold confirmed or first success
			}
		}
	}

	st.History = append(st.History, Sample{TS: nowUnix, OK: res.OK, MS: res.LatencyMS})
	cutoff := nowUnix - historyWindowS
	first := 0
	for first < len(st.History) && st.History[first].TS < cutoff {
		first++
	}
	if first > 0 {
		st.History = append([]Sample(nil), st.History[first:]...)
	}
	if len(st.History) > maxHistoryItems {
		st.History = append([]Sample(nil), st.History[len(st.History)-maxHistoryItems:]...)
	}

	// TLS certificate expiry warning (at most once per 24h per target).
	if res.TLSExpiry != "" && t.CertWarnDays >= 0 && res.TLSDaysLeft <= t.CertWarnDays && nowUnix-st.LastCertWarn >= historyWindowS {
		st.LastCertWarn = nowUnix
		var title, body string
		if en {
			title = "🔐 TLS Certificate Expiring: " + t.Name
			body = fmt.Sprintf("Monitor: %s\nTarget: %s\nExpires: %s (%d days left)\nPlease renew the certificate soon.", t.Name, t.URL, res.TLSExpiry, res.TLSDaysLeft)
		} else {
			title = "🔐 证书即将到期: " + t.Name
			body = fmt.Sprintf("监控项: %s\n地址: %s\n证书到期日: %s（剩余 %d 天）\n请及时续期证书。", t.Name, t.URL, res.TLSExpiry, res.TLSDaysLeft)
		}
		alerts = append(alerts, m.makeAlertLocked(t, title, body))
	}

	// Save to disk ONLY on state transition (or manual check on transition); routine
	// successful polls only mark dirty and flush at most once per 5 minutes.
	if st.Status != prev || manual {
		m.dirty = true
		if st.Status != prev {
			_ = m.saveLocked()
		}
	}
	m.mu.Unlock()

	for _, a := range alerts {
		if a.target == "" {
			continue
		}
		go func(am alertMsg) {
			cctx, cancel := context.WithTimeout(context.Background(), 12*time.Second)
			defer cancel()
			if err := m.sender(cctx, am.target, am.title, am.body); err != nil {
				fmt.Fprintf(os.Stderr, "[nano monitor] alert send failed: %v\n", err)
			}
		}(a)
	}
}

func (m *Manager) makeAlertLocked(t *Target, title, body string) alertMsg {
	target := t.Webhook
	if target == "" && m.notifyFn != nil {
		target = m.notifyFn()
	}
	return alertMsg{target: target, title: title, body: body}
}

// PublicSnapshot returns only Public && Enabled monitors with sanitized fields.
// Computes directly from live state without deep-copying History slices.
func (m *Manager) PublicSnapshot() []PublicEntry {
	m.mu.Lock()
	defer m.mu.Unlock()
	nowUnix := m.now().Unix()
	out := make([]PublicEntry, 0, len(m.targets))
	for _, t := range m.targets {
		if !t.Public || !t.Enabled {
			continue
		}
		st := m.states[t.ID]
		if st == nil {
			continue
		}
		status := st.Status
		if status == "" {
			status = "unknown"
		}
		pct, _ := uptime24h(st.History, nowUnix)
		days := 0
		if st.TLSDaysLeft > 0 {
			days = st.TLSDaysLeft
		}
		out = append(out, PublicEntry{
			Name: t.Name, Status: status, Uptime24h: pct,
			LastMS: st.LastMS, TLSDaysLeft: days, LastCheck: st.LastCheck,
		})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out
}

// RenderStatusHTML renders the public status page in default language (zh).
func RenderStatusHTML(w http.ResponseWriter, items []PublicEntry) {
	RenderStatusHTMLWithLang(w, items, i18n.ZH)
}

// RenderStatusHTMLWithLang renders the public status page in English or Chinese
// with a built-in language toggle, using strings.Builder + html.EscapeString.
func RenderStatusHTMLWithLang(w http.ResponseWriter, items []PublicEntry, lang string) {
	en := i18n.IsEN(lang)
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	var b strings.Builder
	b.Grow(1400 + len(items)*440)
	htmlLang := i18n.Pick(lang, "zh-CN", "en")
	title := i18n.Pick(lang, "服务运行状态 · NanoOS", "Service Status · NanoOS")
	heading := i18n.Pick(lang, "服务运行状态", "Service Status")
	sub := i18n.Pick(lang, "每 60 秒自动刷新 · 统计窗口：近 24 小时", "Auto-refreshes every 60s · Window: last 24 hours")
	nextLang := i18n.Pick(lang, "en", "zh")
	switchLbl := i18n.Pick(lang, "EN", "中文")
	b.WriteString(`<!DOCTYPE html>
<html lang="` + htmlLang + `"><head><meta charset="utf-8"><meta name="viewport" content="width=device-width,initial-scale=1,viewport-fit=cover">
<meta http-equiv="refresh" content="60"><title>` + title + `</title>
<style>
:root{--bg:#09090b;--card:#111114;--bd:rgba(255,255,255,.08);--tx:#f4f4f6;--mu:#8e909c;--ok:#10b981;--err:#f43f5e;--warn:#f59e0b}
@media(prefers-color-scheme:light){:root{--bg:#f4f5f7;--card:#ffffff;--bd:rgba(9,9,11,.08);--tx:#09090b;--mu:#5c5f6b;--ok:#059669;--err:#e11d48;--warn:#d97706}}
*{box-sizing:border-box}body{font-family:-apple-system,BlinkMacSystemFont,"SF Pro Text","PingFang SC","Segoe UI",sans-serif;background:var(--bg);color:var(--tx);margin:0;padding:32px 16px 56px;-webkit-font-smoothing:antialiased}
.wrap{max-width:740px;margin:0 auto}.hd{display:flex;align-items:center;justify-content:space-between;gap:12px}h1{font-size:24px;font-weight:700;letter-spacing:-.03em;margin:0 0 6px}.sub{color:var(--mu);font-size:13.5px;margin-bottom:24px}
.lang{padding:5px 12px;border-radius:999px;border:1px solid var(--bd);background:var(--card);color:var(--tx);font-size:12.5px;font-weight:600;text-decoration:none}
.card{background:var(--card);border:1px solid var(--bd);border-radius:16px;padding:16px 20px;margin-bottom:10px;display:flex;justify-content:space-between;align-items:center;flex-wrap:wrap;gap:12px}
.name{font-weight:620;font-size:15px}.meta{font-size:13px;color:var(--mu);margin-top:4px;font-variant-numeric:tabular-nums}
.badge{padding:4px 12px;border-radius:999px;font-size:12.5px;font-weight:600;border:1px solid transparent}
.up{background:rgba(16,185,129,.12);color:var(--ok);border-color:rgba(16,185,129,.26)}.down{background:rgba(244,63,94,.12);color:var(--err);border-color:rgba(244,63,94,.26)}.unknown{background:rgba(245,158,11,.12);color:var(--warn);border-color:rgba(245,158,11,.26)}
.foot{font-size:13px;color:var(--mu);margin-top:28px;text-align:center}
</style></head><body><div class="wrap">
<div class="hd"><h1>` + heading + `</h1><a class="lang" href="?lang=` + nextLang + `" onclick="document.cookie='nano_lang=` + nextLang + `;path=/;max-age=31536000;SameSite=Lax';try{localStorage.setItem('nano_lang','` + nextLang + `')}catch(e){}">` + switchLbl + `</a></div><div class="sub">` + sub + `</div>
`)
	if len(items) == 0 {
		if en {
			b.WriteString(`<div class="card">No public monitors configured.</div>`)
		} else {
			b.WriteString(`<div class="card">当前没有公开监控项。</div>`)
		}
	}
	for _, it := range items {
		cls := "unknown"
		label := i18n.Pick(lang, "待检测", "Pending")
		if it.Status == "up" {
			cls, label = "up", i18n.Pick(lang, "运行正常", "Operational")
		} else if it.Status == "down" {
			cls, label = "down", i18n.Pick(lang, "服务异常", "Down")
		}
		b.WriteString(`<div class="card"><div><div class="name">`)
		b.WriteString(html.EscapeString(it.Name))
		if en {
			b.WriteString(`</div><div class="meta">Latency `)
		} else {
			b.WriteString(`</div><div class="meta">延迟 `)
		}
		b.WriteString(strconv.FormatInt(it.LastMS, 10))
		b.WriteString(` ms`)
		if it.TLSDaysLeft > 0 {
			if en {
				b.WriteString(` · TLS `)
				b.WriteString(strconv.Itoa(it.TLSDaysLeft))
				b.WriteString(`d left`)
			} else {
				b.WriteString(` · TLS 证书剩余 `)
				b.WriteString(strconv.Itoa(it.TLSDaysLeft))
				b.WriteString(` 天`)
			}
		}
		if en {
			b.WriteString(` · 24h Uptime `)
		} else {
			b.WriteString(` · 24h 可用率 `)
		}
		b.WriteString(strconv.FormatFloat(it.Uptime24h, 'f', 2, 64))
		b.WriteString(`%</div></div><span class="badge ` + cls + `">` + label + `</span></div>`)
	}
	if en {
		b.WriteString(`<div class="foot">Powered by NanoEngine · Lightweight Zero-Dependency Monitoring</div>`)
	} else {
		b.WriteString(`<div class="foot">Powered by NanoEngine · 轻量零依赖监控</div>`)
	}
	b.WriteString(`
</div></body></html>`)
	_, _ = io.WriteString(w, b.String())
}
