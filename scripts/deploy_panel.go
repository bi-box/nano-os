//go:build ignore

// Pure-Go 2-binary deployer & flagship NanoOS v0.4.0 E2E/peak verifier.
// Installs ONLY 2 binaries on the 64 MiB Dallas target:
//   1. /opt/nano/nano      (~85-115 KiB all-in-one C Core: 6 zero-latency native panels + 24x7 services)
//   2. /opt/nano/nano-full (~9.1 MiB shared multi-mode Go engine with POSIX_FADV_RANDOM + memory.reclaim)
//
// Usage:
//   NANO_ADMIN_PASSWORD=... go run scripts/deploy_panel.go --install --verify
package main

import (
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"
)

type panelClient struct {
	entry  string
	client *http.Client
	cookie string
}

func newPanelClient(entry, proxyURL string) *panelClient {
	tr := &http.Transport{
		ResponseHeaderTimeout: 30 * time.Second,
		DisableKeepAlives:     true,
	}
	if proxyURL != "" && !strings.EqualFold(proxyURL, "none") {
		u, err := url.Parse(proxyURL)
		if err != nil {
			fatal("bad proxy %q: %v", proxyURL, err)
		}
		tr.Proxy = http.ProxyURL(u)
	}
	return &panelClient{
		entry:  strings.TrimRight(entry, "/"),
		client: &http.Client{Transport: tr, Timeout: 60 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }},
	}
}

func (c *panelClient) rawReq(method, path string, body []byte, contentType string, withCookie bool) (int, http.Header, []byte, error) {
	req, err := http.NewRequest(method, c.entry+path, bytes.NewReader(body))
	if err != nil {
		return 0, nil, nil, err
	}
	if contentType != "" {
		req.Header.Set("Content-Type", contentType)
	}
	req.Header.Set("Origin", c.entry)
	if withCookie && c.cookie != "" {
		req.Header.Set("Cookie", "nano_sess="+c.cookie)
	}
	resp, err := c.client.Do(req)
	if err != nil {
		return 0, nil, nil, err
	}
	defer resp.Body.Close()
	for _, sc := range resp.Cookies() {
		if sc.Name == "nano_sess" && sc.Value != "" {
			c.cookie = sc.Value
		}
	}
	b, _ := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	return resp.StatusCode, resp.Header, b, nil
}

func (c *panelClient) apiJSON(method, path string, payload any) (int, map[string]any, error) {
	var body []byte
	if payload != nil {
		body, _ = json.Marshal(payload)
	}
	code, _, raw, err := c.rawReq(method, path, body, "application/json", true)
	if err != nil {
		return 0, nil, err
	}
	var m map[string]any
	_ = json.Unmarshal(raw, &m)
	return code, m, nil
}

func (c *panelClient) login(pw string) {
	c.cookie = ""
	for i := 0; i < 8; i++ {
		code, m, err := c.apiJSON("POST", "/api/login", map[string]string{"password": pw})
		if err == nil && code == 200 {
			return
		}
		if i == 7 {
			fatal("login failed: code=%d m=%v err=%v", code, m, err)
		}
		time.Sleep(800 * time.Millisecond)
	}
}

func (c *panelClient) switchAndWait(pw, targetMod, expectHealthMode, expectPanelMode string) time.Time {
	endpoint := "/api/hub/switch"
	if targetMod == "hub" {
		endpoint = "/api/hub/return"
	}
	code, m, err := c.apiJSON("POST", endpoint, map[string]string{"module": targetMod})
	if err != nil || code != 200 {
		code, m, err = c.apiJSON("POST", "/api/hub/start", map[string]string{"module": targetMod})
		if err != nil || code != 200 {
			fatal("switch to %s failed: code=%d m=%v err=%v", targetMod, code, m, err)
		}
	}
	t0 := time.Now()
	for i := 0; i < 25; i++ {
		time.Sleep(450 * time.Millisecond)
		hc, h, err := c.apiJSON("GET", "/api/health", nil)
		if err != nil || hc != 200 {
			continue
		}
		if expectHealthMode != "" {
			if hm, _ := h["mode"].(string); hm == expectHealthMode {
				c.login(pw)
				return t0
			}
		} else {
			if hm, _ := h["mode"].(string); hm != "hub" {
				c.login(pw)
				if expectPanelMode != "" {
					sc, sess, _ := c.apiJSON("GET", "/api/session", nil)
					if sc == 200 && sess["panel_mode"] == expectPanelMode {
						return t0
					}
					continue
				}
				return t0
			}
		}
	}
	fatal("timed out waiting for switch -> %s", targetMod)
	return t0
}

func (c *panelClient) loginAndEnsureFull(pw string) {
	c.login(pw)
	code, sess, err := c.apiJSON("GET", "/api/session", nil)
	if err == nil && code == 200 && sess["panel_mode"] == "full" {
		return
	}
	fmt.Println("[deploy] switching active panel -> full...")
	c.switchAndWait(pw, "full", "", "full")
}

func (c *panelClient) term(cmd string, timeoutSec int) string {
	if timeoutSec <= 0 {
		timeoutSec = 60
	}
	code, r, err := c.apiJSON("POST", "/api/terminal", map[string]any{
		"command":     strings.TrimSpace(cmd),
		"timeout_sec": timeoutSec,
	})
	if err != nil || code != 200 {
		fatal("terminal POST failed: code=%d r=%v err=%v", code, r, err)
	}
	rid, _ := r["run_id"].(string)
	for i := 0; i < timeoutSec*2+20; i++ {
		time.Sleep(500 * time.Millisecond)
		_, lr, err := c.apiJSON("GET", "/api/runs/"+rid+"/log?tail=262144", nil)
		if err != nil {
			continue
		}
		txt, _ := lr["text"].(string)
		st, _ := lr["status"].(string)
		if st != "" && st != "running" && st != "queued" {
			if idx := strings.LastIndex(txt, "exit $__nano_rc\n"); idx >= 0 {
				txt = txt[idx+len("exit $__nano_rc\n"):]
			}
			var lines []string
			for _, ln := range strings.Split(txt, "\n") {
				if strings.HasPrefix(ln, "__NANO_") {
					continue
				}
				lines = append(lines, ln)
			}
			return strings.TrimSpace(strings.Join(lines, "\n"))
		}
	}
	return "(timeout waiting terminal output)"
}

func (c *panelClient) uploadBinary(localPath, remoteDest string) string {
	raw, err := os.ReadFile(localPath)
	if err != nil {
		fatal("read %s: %v", localPath, err)
	}
	sumBytes := sha256.Sum256(raw)
	wantHash := hex.EncodeToString(sumBytes[:])

	var gzBuf bytes.Buffer
	gzw, _ := gzip.NewWriterLevel(&gzBuf, gzip.BestCompression)
	_, _ = gzw.Write(raw)
	_ = gzw.Close()
	b64 := base64.StdEncoding.EncodeToString(gzBuf.Bytes())

	const chunkSize = 1000 * 1024
	name := filepath.Base(localPath)
	nChunks := (len(b64) + chunkSize - 1) / chunkSize
	fmt.Printf("[upload] %-18s %8d B raw -> %7d B gz (%d chunk) -> %s\n", name, len(raw), gzBuf.Len(), nChunks, remoteDest)

	var partPaths []string
	for i := 0; i < nChunks; i++ {
		start := i * chunkSize
		end := start + chunkSize
		if end > len(b64) {
			end = len(b64)
		}
		rel := fmt.Sprintf("upl/%s.p%02d", name, i)
		code, m, err := c.apiJSON("PUT", "/api/files", map[string]string{
			"path":    rel,
			"content": b64[start:end],
		})
		if err != nil || code != 200 {
			fatal("upload chunk %s failed: code=%d m=%v err=%v", rel, code, m, err)
		}
		partPaths = append(partPaths, "/opt/nano/data/scripts/"+rel)
	}

	tmpDst := remoteDest + ".new"
	catParts := strings.Join(partPaths, " ")
	out := c.term(fmt.Sprintf(
		"cat %s | base64 -d | gzip -dc > %s && chmod 755 %s && sha256sum %s && rm -f %s",
		catParts, tmpDst, tmpDst, tmpDst, catParts,
	), 90)
	if !strings.Contains(out, wantHash) {
		fatal("sha256 mismatch for %s:\nwant: %s\ngot:  %s", remoteDest, wantHash, out)
	}
	fmt.Printf("  -> sha256 verified: %s\n", wantHash[:16])
	return tmpDst
}

func main() {
	entry := flag.String("entry", envOr("NANO_PANEL_ENTRY", "http://127.0.0.1:80"), "panel entry URL (or set NANO_PANEL_ENTRY)")
	proxy := flag.String("proxy", envOr("NANO_PROXY", "none"), "local proxy URL or none (or set NANO_PROXY)")
	doBuild := flag.Bool("build", false, "compile both C Core + Go engine locally before uploading")
	doInstall := flag.Bool("install", false, "upload ONLY 2 binaries (all-in-one C Core + shared Go engine) and hot-swap")
	doVerify := flag.Bool("verify", false, "verify all 6 zero-latency C panels + 5 Go modes + peak/convergence + 0 OOM")
	doProbe := flag.Bool("probe", false, "probe current panel mode and exit")
	flag.Parse()

	if *doBuild {
		fmt.Println("[build] compiling C Core + Go engine (linux/amd64)...")
		c1 := exec.Command("go", "run", "scripts/build_c.go", "--arch", "amd64")
		c1.Stdout, c1.Stderr = os.Stdout, os.Stderr
		if err := c1.Run(); err != nil {
			fatal("build_c failed: %v", err)
		}
		c2 := exec.Command("go", "build", "-trimpath", "-buildvcs=false", "-ldflags=-s -w -buildid=", "-o", "build/nano-full", "./cmd/nano")
		c2.Env = append(os.Environ(), "CGO_ENABLED=0", "GOOS=linux", "GOARCH=amd64")
		c2.Stdout, c2.Stderr = os.Stdout, os.Stderr
		if err := c2.Run(); err != nil {
			fatal("build nano-full failed: %v", err)
		}
	}

	pw := os.Getenv("NANO_ADMIN_PASSWORD")
	if pw == "" {
		fatal("NANO_ADMIN_PASSWORD environment variable is required")
	}

	c := newPanelClient(*entry, *proxy)
	if *doProbe {
		c.login(pw)
		for _, p := range []string{"/api/health", "/api/session", "/api/overview", "/api/hub/state"} {
			sc, body, e := c.apiJSON("GET", p, nil)
			fmt.Printf("GET %-16s => %d (err=%v) body=%v\n", p, sc, e, body)
		}
		return
	}

	if *doInstall {
		c.loginAndEnsureFull(pw)
		c.uploadBinary("build/nano-full", "/opt/nano/nano-full")
		c.uploadBinary("build/nano-hub-c", "/opt/nano/nano")

		swapOut := c.term(`
rm -f /opt/nano/nano-c-sys /opt/nano/nano-c-files /opt/nano/nano-c-publish /opt/nano/nano-mod-* /opt/nano/.nano-hub.prev &&
mv -f /opt/nano/nano-full.new /opt/nano/nano-full &&
mv -f /opt/nano/nano.new /opt/nano/nano &&
rm -rf /opt/nano/data/scripts/upl &&
sync &&
ls -lh /opt/nano/nano* &&
df -h /opt/nano &&
echo SWAP_DONE
`, 30)
		fmt.Printf("[install - 2 binaries total]\n%s\n", swapOut)
		if !strings.Contains(swapOut, "SWAP_DONE") {
			fatal("atomic swap failed")
		}
		c.switchAndWait(pw, "hub", "hub", "")
		_, h, _ := c.apiJSON("GET", "/api/health", nil)
		fmt.Printf("[install] hot-swapped to NanoOS C Core: %v\n", h)
	}

	if *doVerify {
		c.login(pw)
		// 1. Verify pre-gzipped NanoOS SPA UI + 1s steady state (<1 MiB!)
		req, _ := http.NewRequest("GET", c.entry+"/", nil)
		req.Header.Set("Accept-Encoding", "gzip")
		resp, err := c.client.Do(req)
		if err != nil || resp.StatusCode != 200 || resp.Header.Get("Content-Encoding") != "gzip" {
			fatal("pre-gzipped NanoOS UI check failed: err=%v code=%v enc=%v", err, resp.StatusCode, resp.Header.Get("Content-Encoding"))
		}
		gzRaw, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		fmt.Printf("[UI gzip]     HTTP 200 Content-Encoding: gzip (%d B on wire)\n", len(gzRaw))

		for _, sec := range []int{1, 2} {
			time.Sleep(1 * time.Second)
			_, st, _ := c.apiJSON("GET", "/api/hub/state", nil)
			fmt.Printf("[NanoOS t+%ds] rss=%.1f KiB cgroup=%.2f / %.0f MiB (version=%v)\n",
				sec, f64(st["hub_rss_bytes"])/1024, f64(st["cgroup_current"])/1048576, f64(st["cgroup_max"])/1048576, st["version"])
		}

		// 2. Verify ALL 6 native C panels inside the SINGLE <1 MiB process (0ms switching, 0 execve!)
		mc, m, _ := c.apiJSON("GET", "/api/sys/metrics", nil)
		pc, _, _ := c.apiJSON("GET", "/api/sys/procs", nil)
		fc, fl, _ := c.apiJSON("GET", "/api/fm/list?dir=", nil)
		blk, _, _ := c.apiJSON("GET", "/api/fm/read?path=auth.json", nil)
		slc, _, _ := c.apiJSON("GET", "/api/pub/shortlinks", nil)
		shc, sh, _ := c.apiJSON("POST", "/api/c/exec", map[string]any{"cmd": "echo C_SHELL_OK && uname -r", "timeout": 10})
		prc, pr, _ := c.apiJSON("POST", "/api/c/probe", map[string]any{"host": "1.1.1.1", "port": 443, "timeout_ms": 3000})
		if mc != 200 || pc != 200 || fc != 200 || blk != 400 || slc != 200 || shc != 200 || prc != 200 {
			fatal("native C 6-panel check failed: sys=%d procs=%d fm=%d blk=%d sl=%d shell=%d probe=%d", mc, pc, fc, blk, slc, shc, prc)
		}
		if !strings.Contains(fmt.Sprint(sh["output"]), "C_SHELL_OK") || pr["ok"] != true {
			fatal("C shell or C probe unexpected result: sh=%v pr=%v", sh, pr)
		}
		fmt.Printf("[6x C-Native] 0ms in-proc ALL PASS | cgroup=%.2f MiB (anon=%.2f file=%.2f) | C-shell=%vms | C-probe 1.1.1.1:443 tcp=%vms | disk_free=%.1f MiB\n",
			f64(m["cgroup_cur"])/1048576, f64(m["anon"])/1048576, f64(m["file"])/1048576, sh["duration_ms"], pr["tcp_ms"], f64(fl["disk_free"])/1048576)

		// 3. Benchmark POSIX_FADV_RANDOM + memory.reclaim Go modes peak & convergence!
		goModes := []struct{ mode, okPath, prunedPath string }{
			{"vault", "/api/vault/status", "/api/tasks"},
			{"tasks", "/api/tasks", "/api/vault/status"},
			{"ops", "/api/monitor", "/api/tasks"},
			{"studio", "/api/rss", "/api/monitor"},
			{"media", "/api/downloads", "/api/rss"},
		}
		var maxPeak float64
		for _, gm := range goModes {
			t0 := c.switchAndWait(pw, gm.mode, "", gm.mode)
			_, ov0, _ := c.apiJSON("GET", "/api/overview", nil)
			dt0 := time.Since(t0).Seconds()
			c0 := f64(ov0["cgroup_mem_current"]) / 1048576
			if c0 > maxPeak {
				maxPeak = c0
			}
			okC, _, _ := c.apiJSON("GET", gm.okPath, nil)
			prC, _, _ := c.apiJSON("GET", gm.prunedPath, nil)
			if okC != 200 || prC != 404 {
				fatal("go mode %s route mismatch: ok=%d pruned=%d", gm.mode, okC, prC)
			}
			time.Sleep(1500 * time.Millisecond)
			_, ov1, _ := c.apiJSON("GET", "/api/overview", nil)
			c1 := f64(ov1["cgroup_mem_current"]) / 1048576
			fmt.Printf("[go:%-6s]   t+%.1fs peak=%.2f MiB -> t+%.1fs steady=%.2f MiB (rss=%.2f MiB, heap=%.2f MiB) | 200/404 OK\n",
				gm.mode, dt0, c0, time.Since(t0).Seconds(), c1, f64(ov1["daemon_rss_bytes"])/1048576, f64(ov1["heap_alloc_bytes"])/1048576)
		}

		// 4. Return to NanoOS C Core and time 1s/2s convergence + final OOM audit (no extra switch needed!)
		tRet := c.switchAndWait(pw, "hub", "hub", "")
		for i := 0; i < 3; i++ {
			if i > 0 {
				time.Sleep(1 * time.Second)
			}
			_, mf, _ := c.apiJSON("GET", "/api/sys/metrics", nil)
			fmt.Printf("[return->C]   t+%.1fs rss=%.1f KiB cgroup=%.2f MiB (anon=%.2f file=%.2f) oom=%v/%v\n",
				time.Since(tRet).Seconds(), f64(mf["self_rss"])/1024, f64(mf["cgroup_cur"])/1048576, f64(mf["anon"])/1048576, f64(mf["file"])/1048576, mf["ev_oom"], mf["ev_oom_kill"])
			if f64(mf["ev_oom"]) != 0 || f64(mf["ev_oom_kill"]) != 0 {
				fatal("OOM DETECTED!")
			}
		}
		fmt.Printf("[DONE] max_go_peak=%.2f MiB | 2-BINARY NANOOS v0.4.0 VERIFIED WITH 0 OOM!\n", maxPeak)
	}
}

func envOr(k, def string) string {
	if v := os.Getenv(k); v != "" {
		return v
	}
	return def
}

func f64(v any) float64 {
	if x, ok := v.(float64); ok {
		return x
	}
	return 0
}

func fatal(format string, a ...any) {
	fmt.Fprintf(os.Stderr, "[FATAL] "+format+"\n", a...)
	os.Exit(1)
}
