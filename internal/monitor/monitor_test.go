package monitor

import (
	"context"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"nano/internal/tools"
)

type fakeClock struct {
	mu  sync.Mutex
	now time.Time
}

func (c *fakeClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}
func (c *fakeClock) Advance(d time.Duration) {
	c.mu.Lock()
	c.now = c.now.Add(d)
	c.mu.Unlock()
}

func TestMonitorValidationAndBounds(t *testing.T) {
	m, err := Open(t.TempDir(), nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, bad := range []string{"", "has space http://x", "ftp://example.com", "http://"} {
		if _, err := m.Create(&Target{URL: bad}); err == nil {
			t.Fatalf("expected error for URL %q", bad)
		}
	}
	if _, err := m.Create(&Target{URL: "https://example.com", Webhook: "javascript:alert(1)"}); err == nil {
		t.Fatal("expected webhook scheme rejection")
	}
	tg, err := m.Create(&Target{URL: "https://example.com", IntervalSec: 1, TimeoutSec: 999})
	if err != nil {
		t.Fatal(err)
	}
	if tg.IntervalSec != 15 || tg.TimeoutSec != 30 || tg.FailThreshold != 2 || tg.CertWarnDays != 7 {
		t.Fatalf("defaults not normalized: %+v", tg)
	}
	// Persistence across reopen
	m2, err := Open(m.dataDir, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(m2.List()) != 1 || m2.List()[0].Target.ID != tg.ID {
		t.Fatal("target not persisted across reopen")
	}
}

func TestDebounceTransitionAlertsAndRecovery(t *testing.T) {
	clk := &fakeClock{now: time.Unix(1_700_000_000, 0)}
	var sentMu sync.Mutex
	var titles []string
	m, _ := Open(t.TempDir(), func() string { return "tgbot://tok/12345" })
	m.now = clk.Now
	m.sender = func(ctx context.Context, target, title, body string) error {
		if target != "tgbot://tok/12345" {
			t.Errorf("unexpected alert target %q", target)
		}
		sentMu.Lock()
		titles = append(titles, title)
		sentMu.Unlock()
		return nil
	}
	// Scenario script: up, up, fail, up, fail, fail (DOWN), fail (no repeat alert), ok (RECOVER)
	script := []bool{true, true, false, true, false, false, false, true}
	var seq []tools.ProbeResult
	for _, ok := range script {
		seq = append(seq, tools.ProbeResult{OK: ok, LatencyMS: 42, Message: "probe-result"})
	}
	idx := 0
	m.prober = func(ctx context.Context, target string) tools.ProbeResult {
		r := seq[idx]
		idx++
		return r
	}
	tg, err := m.Create(&Target{Name: "官网", URL: "https://example.com", FailThreshold: 2, IntervalSec: 60})
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	for i := range script {
		if _, err := m.CheckNow(ctx, tg.ID); err != nil {
			t.Fatalf("step %d: %v", i, err)
		}
		clk.Advance(61 * time.Second)
		time.Sleep(30 * time.Millisecond) // allow async alert goroutines to land
	}
	sentMu.Lock()
	defer sentMu.Unlock()
	// Expected alerts:
	//   - 2 consecutive fails at index 4,5 -> 1 DOWN alert (index 6 also fails -> NO extra alert!)
	//   - recovery at index 7 -> 1 RECOVERY alert
	if len(titles) != 2 || !strings.Contains(titles[0], "DOWN") || !strings.Contains(titles[1], "恢复") {
		t.Fatalf("expected exactly 2 alerts (1 DOWN + 1 RECOVERY), got %v", titles)
	}
	l := m.List()
	// 8 samples: 4 OK, 4 fail -> 50% 24h availability, final status up.
	if l[0].State.Status != "up" || l[0].Uptime24h != 50 {
		t.Fatalf("unexpected state/uptime: %+v", l[0])
	}
	// Verify state persisted as 'up' (transition triggered save)
	m2, err := Open(m.dataDir, nil)
	if err != nil {
		t.Fatal(err)
	}
	if m2.List()[0].State.Status != "up" {
		t.Fatal("transition state not saved to disk")
	}
}

func TestCertExpiryWarnOncePerDay(t *testing.T) {
	clk := &fakeClock{now: time.Unix(1_700_000_000, 0)}
	var mu sync.Mutex
	var certAlerts int
	m, _ := Open(t.TempDir(), func() string { return "https://hook.example/h" })
	m.now = clk.Now
	m.prober = func(ctx context.Context, target string) tools.ProbeResult {
		return tools.ProbeResult{OK: true, LatencyMS: 10, TLSDaysLeft: 3, TLSExpiry: "2023-12-01"}
	}
	m.sender = func(ctx context.Context, target, title, body string) error {
		if strings.Contains(title, "证书") {
			mu.Lock()
			certAlerts++
			mu.Unlock()
		}
		return nil
	}
	tg, err := m.Create(&Target{URL: "https://example.com", CertWarnDays: 7})
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	_, _ = m.CheckNow(ctx, tg.ID)
	clk.Advance(30 * time.Minute)
	_, _ = m.CheckNow(ctx, tg.ID)
	time.Sleep(60 * time.Millisecond)
	mu.Lock()
	if certAlerts != 1 {
		t.Fatalf("expected 1 cert alert within cooldown, got %d", certAlerts)
	}
	mu.Unlock()
	// After 24h passes, next check warns again.
	clk.Advance(24 * time.Hour)
	_, _ = m.CheckNow(ctx, tg.ID)
	time.Sleep(60 * time.Millisecond)
	mu.Lock()
	got := certAlerts
	mu.Unlock()
	if got != 2 {
		t.Fatalf("expected 2nd cert alert after 24h, got %d", got)
	}
}

func TestDiskWriteDebouncingOnRoutineProbes(t *testing.T) {
	clk := &fakeClock{now: time.Unix(1_700_000_000, 0)}
	m, _ := Open(t.TempDir(), nil)
	m.now = clk.Now
	m.prober = func(ctx context.Context, target string) tools.ProbeResult {
		return tools.ProbeResult{OK: true, LatencyMS: 5, Message: "ok"}
	}
	tg, _ := m.Create(&Target{URL: "https://example.com", IntervalSec: 60})
	// First check transitions unknown -> up, which SHOULD persist once.
	m.checkTarget(context.Background(), tg, false)
	path := StatePath(m.dataDir)
	st0, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	// Now 20 steady-state routine probes (no state change) must cause ZERO disk writes
	// even as simulated clock advances past 20 minutes (debounce is scheduler-driven).
	for i := 0; i < 20; i++ {
		clk.Advance(61 * time.Second)
		m.checkTarget(context.Background(), tg, false)
	}
	st1, _ := os.Stat(path)
	if !st1.ModTime().Equal(st0.ModTime()) {
		t.Fatal("routine probes without state change wrote monitor.json to disk (write amplification!)")
	}
}

func TestPublicSnapshotNeverLeaksURLWebhookOrInternalMessage(t *testing.T) {
	m, _ := Open(t.TempDir(), nil)
	pub, _ := m.Create(&Target{Name: "公开网站", URL: "https://public.example.com", Public: true, Webhook: "https://secret-webhook.example/tok123"})
	priv, _ := m.Create(&Target{Name: "内网数据库", URL: "http://10.91.0.40:5432", Public: false})
	m.prober = func(ctx context.Context, target string) tools.ProbeResult {
		return tools.ProbeResult{OK: true, LatencyMS: 12, Message: "internal detail 10.91.0.40"}
	}
	_, _ = m.CheckNow(context.Background(), pub.ID)
	_, _ = m.CheckNow(context.Background(), priv.ID)
	snap := m.PublicSnapshot()
	if len(snap) != 1 || snap[0].Name != "公开网站" {
		t.Fatalf("expected only 1 public entry, got %+v", snap)
	}
}

func BenchmarkListAndPublicSnapshot20Targets(b *testing.B) {
	m, _ := Open(b.TempDir(), nil)
	for i := 0; i < 20; i++ {
		tg, err := m.Create(&Target{Name: "svc", URL: "https://example.com", Public: true})
		if err != nil {
			b.Fatal(err)
		}
		st := m.states[tg.ID]
		for j := 0; j < 360; j++ {
			st.History = append(st.History, Sample{TS: time.Now().Unix() - int64(j*60), OK: j%10 != 0, MS: 12})
		}
		st.Status = "up"
	}
	b.Run("List", func(b *testing.B) {
		b.ReportAllocs()
		for i := 0; i < b.N; i++ {
			_ = m.List()
		}
	})
	b.Run("PublicSnapshot", func(b *testing.B) {
		b.ReportAllocs()
		for i := 0; i < b.N; i++ {
			_ = m.PublicSnapshot()
		}
	})
}

func TestRenderStatusHTMLEscapesMaliciousName(t *testing.T) {
	items := []PublicEntry{{
		Name: `<script>alert("xss")</script><b>bold</b>`, Status: "up", Uptime24h: 99.5, LastMS: 12,
	}}
	rec := httptest.NewRecorder()
	RenderStatusHTML(rec, items)
	body := rec.Body.String()
	if strings.Contains(body, "<script>alert") || strings.Contains(body, "<b>bold</b>") {
		t.Fatalf("unescaped XSS in rendered status HTML: %s", body)
	}
	if !strings.Contains(body, "&lt;script&gt;") {
		t.Fatal("expected HTML-escaped script tag")
	}
}
