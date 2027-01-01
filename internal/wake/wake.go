// Package wake implements NanoEngine's 24x7 zero-resident wakeup scheduler.
// While the ~59 KiB C hub sleeps at ~1.1 MiB whole-cgroup RAM, it watches
// <data>/next_wake and spawns a short-lived `nano-full wake` process when due,
// executes due Cron tasks / Uptime probes / DDNS checks, refreshes the static
// public status page (<data>/status.html), writes the next wake timestamp, and exits.
package wake

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"html"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"nano/internal/core"
	"nano/internal/cron"
	"nano/internal/ddns"
	"nano/internal/i18n"
	"nano/internal/monitor"
	"nano/internal/runner"
	"nano/internal/store"
)

const (
	nextWakeFile   = "next_wake"
	statusHTMLFile = "status.html"
	wakeStateFile  = "wake_state.json"
	wakeLockFile   = "wake.lock"
)

type wakeState struct {
	LastTaskSlot  map[string]int64 `json:"last_task_slot,omitempty"`
	LastMonitorAt int64            `json:"last_monitor_at,omitempty"`
	LastDDNSAt    int64            `json:"last_ddns_at,omitempty"`
}

func loadWakeState(dataDir string) wakeState {
	ws := wakeState{LastTaskSlot: map[string]int64{}}
	b, err := os.ReadFile(filepath.Join(dataDir, wakeStateFile))
	if err != nil {
		return ws
	}
	_ = json.Unmarshal(b, &ws)
	if ws.LastTaskSlot == nil {
		ws.LastTaskSlot = map[string]int64{}
	}
	return ws
}

func saveWakeState(dataDir string, ws wakeState) {
	b, err := json.Marshal(ws)
	if err != nil {
		return
	}
	p := filepath.Join(dataDir, wakeStateFile)
	tmp := p + ".tmp"
	if os.WriteFile(tmp, b, 0o600) == nil {
		_ = os.Rename(tmp, p)
	}
}

// WriteNextWake atomically persists the next wakeup Unix timestamp to <data>/next_wake.
func WriteNextWake(dataDir string, nextUnix int64) error {
	if err := os.MkdirAll(dataDir, 0o700); err != nil {
		return err
	}
	p := filepath.Join(dataDir, nextWakeFile)
	tmp := p + ".tmp"
	val := "0\n"
	if nextUnix > 0 {
		val = strconv.FormatInt(nextUnix, 10) + "\n"
	}
	if err := os.WriteFile(tmp, []byte(val), 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, p)
}

// readStateRO reads state.json read-only WITHOUT calling store.Open (which would mutate
// running states or wipe data/tmp — AGENTS.md #5).
func readStateRO(dataDir string) *store.Data {
	b, err := os.ReadFile(filepath.Join(dataDir, "state.json"))
	if err != nil {
		return nil
	}
	var d store.Data
	if err := json.Unmarshal(b, &d); err != nil {
		return nil
	}
	return &d
}

// ComputeNextWake returns the earliest upcoming Unix timestamp across enabled Cron tasks,
// Uptime monitor checks, and DDNS records, or 0 if nothing is scheduled.
func ComputeNextWake(dataDir string, now time.Time) int64 {
	var earliest int64
	consider := func(ts int64) {
		if ts <= 0 {
			return
		}
		if earliest == 0 || ts < earliest {
			earliest = ts
		}
	}

	ws := loadWakeState(dataDir)

	if d := readStateRO(dataDir); d != nil {
		tz := d.Settings.Timezone
		if tz == "" {
			tz = "Asia/Shanghai"
		}
		loc, err := time.LoadLocation(tz)
		if err != nil {
			loc = time.FixedZone("CST", 8*3600)
		}
		nowLoc := now.In(loc)
		for _, t := range d.Tasks {
			if t == nil || !t.Enabled || strings.TrimSpace(t.Cron) == "" {
				continue
			}
			spec, err := cron.ParseIn(t.Cron, loc)
			if err != nil || spec.Reboot {
				continue
			}
			nxt := spec.Next(nowLoc)
			if !nxt.IsZero() {
				consider(nxt.Unix())
			}
		}
	}

	if m, err := monitor.Open(dataDir, nil); err == nil {
		minInt := 0
		for _, c := range m.List() {
			if !c.Target.Enabled {
				continue
			}
			iv := c.Target.IntervalSec
			if iv < 60 {
				iv = 60
			}
			if minInt == 0 || iv < minInt {
				minInt = iv
			}
		}
		if minInt > 0 {
			base := ws.LastMonitorAt
			if base <= 0 {
				base = now.Unix()
			}
			next := base + int64(minInt)
			if next < now.Unix()+15 {
				next = now.Unix() + 15
			}
			consider(next)
		}
	}

	if dm, err := ddns.Open(dataDir); err == nil {
		v := dm.View()
		minInt := 0
		for _, rec := range v.Records {
			if !rec.Enabled {
				continue
			}
			iv := rec.IntervalSec
			if iv < 60 {
				iv = 300
			}
			if minInt == 0 || iv < minInt {
				minInt = iv
			}
		}
		if minInt > 0 {
			base := ws.LastDDNSAt
			if base <= 0 {
				base = now.Unix()
			}
			next := base + int64(minInt)
			if next < now.Unix()+15 {
				next = now.Unix() + 15
			}
			consider(next)
		}
	}

	return earliest
}

// Refresh updates both <data>/next_wake and <data>/status.html.
// Safe to call right before a Go panel execs back to the C hub.
func Refresh(dataDir string) int64 {
	_ = RenderStatusHTML(dataDir)
	nxt := ComputeNextWake(dataDir, time.Now())
	_ = WriteNextWake(dataDir, nxt)
	return nxt
}

// RenderStatusHTML writes a self-contained dark/light bilingual static HTML status page to
// <data>/status.html so the C hub can serve GET /status via sendfile() 24x7 with 0 Go RAM.
func RenderStatusHTML(dataDir string) error {
	m, err := monitor.Open(dataDir, nil)
	if err != nil {
		return err
	}
	items := m.PublicSnapshot()
	srvLang := i18n.ServerLang(dataDir)
	en := i18n.IsEN(srvLang)
	nowStr := time.Now().Format("2006-01-02 15:04:05 MST")
	var sb strings.Builder
	sb.WriteString(`<!doctype html><html lang="` + i18n.Pick(srvLang, "zh-CN", "en") + `"><head><meta charset="utf-8"><meta name="viewport" content="width=device-width,initial-scale=1,viewport-fit=cover"><meta http-equiv="refresh" content="60"><title>` + i18n.Pick(srvLang, "NanoOS · 服务运行状态", "NanoOS · Service Status") + `</title><style>`)
	sb.WriteString(`:root{--bg:#09090b;--card:#111114;--bd:rgba(255,255,255,.08);--tx:#f4f4f6;--mu:#8e909c;--ok:#10b981;--err:#f43f5e}@media(prefers-color-scheme:light){:root{--bg:#f4f5f7;--card:#ffffff;--bd:rgba(9,9,11,.08);--tx:#09090b;--mu:#5c5f6b;--ok:#059669;--err:#e11d48}}`)
	sb.WriteString(`*{box-sizing:border-box}body{margin:0;background:var(--bg);color:var(--tx);font:14px/1.6 -apple-system,BlinkMacSystemFont,"SF Pro Text","PingFang SC","Segoe UI",sans-serif;-webkit-font-smoothing:antialiased}.w{max-width:740px;margin:0 auto;padding:32px 16px 56px}.hd{display:flex;align-items:center;justify-content:space-between;gap:12px}h1{margin:0 0 6px;font-size:24px;font-weight:700;letter-spacing:-.03em}.lang{padding:5px 12px;border-radius:999px;border:1px solid var(--bd);background:var(--card);color:var(--tx);font:600 12.5px/1.2 inherit;cursor:pointer}.sub{color:var(--mu);font-size:13.5px;margin-bottom:24px}.item{background:var(--card);border:1px solid var(--bd);border-radius:16px;padding:15px 18px;margin-bottom:10px;display:flex;align-items:center;gap:12px;flex-wrap:wrap}.dot{width:9px;height:9px;border-radius:50%;background:var(--mu)}.dot.up{background:var(--ok)}.dot.down{background:var(--err)}.nm{font-weight:620;font-size:15px}.meta{margin-left:auto;color:var(--mu);font-size:13px;font-variant-numeric:tabular-nums}.empty{color:var(--mu);text-align:center;padding:36px;border:1px dashed var(--bd);border-radius:16px}</style></head><body><div class="w">`)
	sb.WriteString(`<div class="hd"><h1 data-zh="NanoOS · 服务运行状态" data-en="NanoOS · Service Status">` + i18n.Pick(srvLang, "NanoOS · 服务运行状态", "NanoOS · Service Status") + `</h1><button class="lang" id="langBtn" type="button" onclick="toggleLang()">` + i18n.Pick(srvLang, "EN", "中文") + `</button></div>`)
	fmt.Fprintf(&sb, `<div class="sub" data-zh="更新时间：%s · 由 NanoEngine C 核心零拷贝直出" data-en="Updated: %s · Zero-copy static page by NanoEngine C Core">%s</div>`,
		nowStr, nowStr, i18n.Pick(srvLang, "更新时间："+nowStr+" · 由 NanoEngine C 核心零拷贝直出", "Updated: "+nowStr+" · Zero-copy static page by NanoEngine C Core"))
	if len(items) == 0 {
		sb.WriteString(`<div class="empty" data-zh="当前没有公开监控项。在面板「存活监控」勾选公开后自动同步。" data-en="No public monitors configured. Enable Public on any target in Uptime Monitor to publish here.">` +
			i18n.Pick(srvLang, "当前没有公开监控项。在面板「存活监控」勾选公开后自动同步。", "No public monitors configured. Enable Public on any target in Uptime Monitor to publish here.") + `</div>`)
	} else {
		for _, it := range items {
			cls := ""
			stZH, stEN := "待检测", "Pending"
			switch it.Status {
			case "up":
				cls = "up"
				stZH, stEN = "正常", "Up"
			case "down":
				cls = "down"
				stZH, stEN = "异常", "Down"
			}
			tlsZH, tlsEN := "", ""
			if it.TLSDaysLeft > 0 {
				tlsZH = fmt.Sprintf(" · TLS 剩 %d 天", it.TLSDaysLeft)
				tlsEN = fmt.Sprintf(" · TLS %dd left", it.TLSDaysLeft)
			}
			metaZH := fmt.Sprintf("%s · %dms · 24h %.2f%%%s", stZH, it.LastMS, it.Uptime24h, tlsZH)
			metaEN := fmt.Sprintf("%s · %dms · 24h %.2f%%%s", stEN, it.LastMS, it.Uptime24h, tlsEN)
			metaCur := metaZH
			if en {
				metaCur = metaEN
			}
			fmt.Fprintf(&sb, `<div class="item"><span class="dot %s"></span><div class="nm">%s</div><div class="meta" data-zh="%s" data-en="%s">%s</div></div>`,
				cls, html.EscapeString(it.Name), html.EscapeString(metaZH), html.EscapeString(metaEN), html.EscapeString(metaCur))
		}
	}
	sb.WriteString(`</div><script>
function getLang(){var q=new URLSearchParams(location.search).get('lang');if(q==='en'||q==='zh')return q;var m=document.cookie.match(/(?:^|;\s*)nano_lang=(en|zh)/);if(m)return m[1];try{var s=localStorage.getItem('nano_lang');if(s==='en'||s==='zh')return s}catch(e){}return /^zh/i.test(navigator.language||'')?'zh':'en';}
var curLang=getLang();
function applyLang(l){curLang=l;document.documentElement.lang=l==='en'?'en':'zh-CN';document.title=l==='en'?'NanoOS · Service Status':'NanoOS · 服务运行状态';document.querySelectorAll('[data-zh]').forEach(function(n){n.textContent=l==='en'?n.dataset.en:n.dataset.zh});var b=document.getElementById('langBtn');if(b)b.textContent=l==='en'?'中文':'EN';}
function toggleLang(){var n=curLang==='en'?'zh':'en';document.cookie='nano_lang='+n+';path=/;max-age=31536000;SameSite=Lax';try{localStorage.setItem('nano_lang',n)}catch(e){}applyLang(n);}
applyLang(curLang);
</script></body></html>`)
	p := filepath.Join(dataDir, statusHTMLFile)
	tmp := p + ".tmp"
	if err := os.WriteFile(tmp, []byte(sb.String()), 0o644); err != nil {
		return err
	}
	return os.Rename(tmp, p)
}

// RunDue executes due scheduled jobs (Cron shell tasks, Uptime checks, DDNS) in a
// short-lived process, updates status.html and next_wake, and returns.
func RunDue(ctx context.Context, dataDir string, logf func(string, ...any)) error {
	if logf == nil {
		logf = func(string, ...any) {}
	}
	lockPath := filepath.Join(dataDir, wakeLockFile)
	if fi, err := os.Stat(lockPath); err == nil && time.Since(fi.ModTime()) > 10*time.Minute {
		_ = os.Remove(lockPath)
	}
	lf, err := os.OpenFile(lockPath, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		if errors.Is(err, os.ErrExist) {
			return nil
		}
		return err
	}
	_, _ = fmt.Fprintf(lf, "%d\n", os.Getpid())
	_ = lf.Close()
	defer os.Remove(lockPath)

	now := time.Now()
	ws := loadWakeState(dataDir)
	ran := 0

	// 1. Run due shell Cron tasks inside NanoEngine's full resource sandbox.
	if d := readStateRO(dataDir); d != nil {
		tz := d.Settings.Timezone
		if tz == "" {
			tz = "Asia/Shanghai"
		}
		loc, err := time.LoadLocation(tz)
		if err != nil {
			loc = time.FixedZone("CST", 8*3600)
		}
		windowStart := now.Add(-75 * time.Second).In(loc)
		nowLoc := now.In(loc)
		envList := buildEnvList(d, dataDir)
		for _, t := range d.Tasks {
			if t == nil || !t.Enabled || t.Kind != "shell" || strings.TrimSpace(t.Cron) == "" {
				continue
			}
			spec, err := cron.ParseIn(t.Cron, loc)
			if err != nil || spec.Reboot {
				continue
			}
			slot := spec.Next(windowStart)
			if slot.IsZero() || slot.After(nowLoc) {
				continue
			}
			slotUnix := slot.Unix()
			if ws.LastTaskSlot[t.ID] >= slotUnix {
				continue
			}
			ws.LastTaskSlot[t.ID] = slotUnix
			saveWakeState(dataDir, ws)
			logf("[wake] running task %s (%s)\n", t.Name, t.ID)
			timeout := time.Duration(t.TimeoutSec) * time.Second
			if timeout <= 0 {
				timeout = 60 * time.Second
			}
			memMB := t.MemLimitMB
			if memMB <= 0 {
				memMB = 24
			}
			logFile := filepath.Join(dataDir, "logs", core.NewID("wake")+".log")
			_ = os.MkdirAll(filepath.Dir(logFile), 0o700)
			lfOut, _ := os.OpenFile(logFile, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
			h, serr := runner.Start(runner.Options{
				Command:     t.Command,
				Workdir:     filepath.Join(dataDir, "scripts"),
				Env:         envList,
				LogWriter:   lfOut,
				Timeout:     timeout,
				MemLimitMB:  memMB,
				DiskLimitMB: t.DiskLimitMB,
				MaxLogBytes: 256 << 10,
			})
			if serr == nil {
				res := h.Wait()
				logf("[wake] task %s finished: status=%s exit=%d\n", t.Name, res.Status, res.ExitCode)
			}
			if lfOut != nil {
				_ = lfOut.Close()
			}
			ran++
		}
	}

	// 2. Run Uptime monitor probe if due.
	if m, err := monitor.Open(dataDir, nil); err == nil {
		entries := m.List()
		minInt := 0
		for _, c := range entries {
			if c.Target.Enabled {
				iv := c.Target.IntervalSec
				if iv < 60 {
					iv = 60
				}
				if minInt == 0 || iv < minInt {
					minInt = iv
				}
			}
		}
		if minInt > 0 && now.Unix()-ws.LastMonitorAt >= int64(minInt)-5 {
			pctx, cancel := context.WithTimeout(ctx, 25*time.Second)
			for _, c := range entries {
				if c.Target.Enabled {
					_, _ = m.CheckNow(pctx, c.Target.ID)
				}
			}
			cancel()
			ws.LastMonitorAt = now.Unix()
			ran++
		}
	}
	_ = RenderStatusHTML(dataDir)

	// 3. Run DDNS once if any record is enabled and due.
	if dm, err := ddns.Open(dataDir); err == nil {
		v := dm.View()
		minInt := 0
		for _, rec := range v.Records {
			if rec.Enabled {
				iv := rec.IntervalSec
				if iv < 60 {
					iv = 300
				}
				if minInt == 0 || iv < minInt {
					minInt = iv
				}
			}
		}
		if minInt > 0 && now.Unix()-ws.LastDDNSAt >= int64(minInt)-5 {
			dctx, cancel := context.WithTimeout(ctx, 20*time.Second)
			_, _ = dm.RunOnce(dctx, false)
			cancel()
			ws.LastDDNSAt = now.Unix()
			ran++
		}
	}

	saveWakeState(dataDir, ws)
	nxt := ComputeNextWake(dataDir, time.Now())
	_ = WriteNextWake(dataDir, nxt)
	logf("[wake] done (ran=%d, next_wake=%d)\n", ran, nxt)
	return nil
}

func buildEnvList(d *store.Data, dataDir string) []string {
	tmpDir := filepath.Join(dataDir, "tmp")
	_ = os.MkdirAll(tmpDir, 0o700)
	out := []string{
		"PATH=" + os.Getenv("PATH"),
		"TMPDIR=" + tmpDir,
		"TMP=" + tmpDir,
		"TEMP=" + tmpDir,
		"NANO_DATA_DIR=" + dataDir,
	}
	for _, e := range d.Envs {
		if e != nil && e.Enabled && store.ValidEnvName(e.Name) {
			out = append(out, e.Name+"="+e.Value)
		}
	}
	return out
}
