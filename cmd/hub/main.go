// NanoEngine hub: a tiny always-on launcher. Clicking a module replaces this
// process image with that module's dedicated binary via syscall.Exec (same PID,
// zero stacked Go runtimes), and the module execs back after being idle.
package main

import (
	"bytes"
	"compress/gzip"
	"context"
	_ "embed"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"time"

	"nano/internal/auth"
	"nano/internal/core"
	"nano/internal/i18n"
	"nano/internal/runner"
	"nano/internal/sysmon"
	"nano/internal/tunnel"
)

//go:embed hub.html.gz
var hubGzip []byte

type moduleInfo struct {
	Key  string `json:"key"`
	Tier string `json:"tier"`
	Name string `json:"name"`
	Desc string `json:"desc"`
	Bin  string `json:"-"`
}

var modules = []moduleInfo{
	{"sys", "c", "实时系统监控", "⚡ C微核(~140 KiB) · CPU / cgroup 细项 / 进程查杀 / 网卡 / 实时日志", "nano-c-sys"},
	{"files", "c", "零拷贝文件管理", "⚡ C微核(~150 KiB) · sendfile 下载 / 64K 流式上传 / 在线编辑 / 目录管理", "nano-c-files"},
	{"publish", "c", "短链·博客·瑞士军刀", "⚡ C微核(~140 KiB) · 24×7 短链 / Markdown 建站 / JWT·JSON·编码·正则", "nano-c-publish"},
	{"tasks", "go", "定时任务中枢", "青龙-lite 5/6位 Cron / 脚本沙箱 / 订阅拉库 / 环境变量 / 日志", "nano-mod-tasks"},
	{"media", "go", "媒体与零盘搬运", "B站 / YouTube / HLS(AES-128) 实时流与 WebDAV / S3 零盘搬运", "nano-mod-media"},
	{"vault", "go", "安全密码保险柜", "独立隔离 · AES-256-GCM 密码库 / 零分配 TOTP / 阅后即焚加密便签", "nano-mod-vault"},
	{"ops", "go", "运维监控与网络", "Uptime / DDNS / TCP追踪·端口矩阵·WHOIS / 测速 / S3备份 / 隧道·终端", "nano-mod-ops"},
	{"studio", "go", "RSS·图片·插件", "流式 RSS 阅读器 / YCbCr 低内存图片工坊 / Webhook / 外部插件 / TG Bot", "nano-mod-studio"},
	{"full", "go", "全功能超级面板", "单进程共享运行时 · 全部 20+ 纳米模块同屏一站式运行", "nano-full"},
}

var modulesEN = []moduleInfo{
	{"sys", "c", "System Monitor", "⚡ C Core (~140 KiB) · CPU / cgroup metrics / process killer / live logs", "nano-c-sys"},
	{"files", "c", "Zero-Copy Files", "⚡ C Core (~150 KiB) · sendfile download / 64K streaming upload / editor", "nano-c-files"},
	{"publish", "c", "Shortlinks & Blog", "⚡ C Core (~140 KiB) · 24×7 shortlinks / static blog / dev utilities", "nano-c-publish"},
	{"tasks", "go", "Task Scheduler", "5/6-field Cron / script sandbox / repo sync / env vars / live logs", "nano-mod-tasks"},
	{"media", "go", "Media & Cloud Push", "Bilibili / YouTube / HLS(AES-128) live stream & WebDAV / S3 zero-disk push", "nano-mod-media"},
	{"vault", "go", "Password Vault", "Isolated AES-256-GCM vault / zero-alloc TOTP / burn-after-read pastes", "nano-mod-vault"},
	{"ops", "go", "Ops & Network", "Uptime / DDNS / TCP trace · port matrix · WHOIS / speedtest / S3 / tunnel", "nano-mod-ops"},
	{"studio", "go", "RSS · Image · Plugins", "Streaming RSS / YCbCr image optimizer / Webhooks / plugins / TG Bot", "nano-mod-studio"},
	{"full", "go", "Full Workspace", "Single shared process · all 20+ nano modules in one workspace", "nano-full"},
}

func (h *hub) reqLang(r *http.Request) string {
	return i18n.FromRequest(r, h.dir, "")
}

func (h *hub) writeErr(w http.ResponseWriter, r *http.Request, code int, msg string) {
	h.writeJSON(w, code, map[string]string{"error": i18n.Translate(h.reqLang(r), msg)})
}

type hub struct {
	dir     string
	addr    string
	auth    *auth.Manager
	tun     *tunnel.Manager
	idleSec int64
}

func main() {
	fs := flag.NewFlagSet("hub", flag.ExitOnError)
	addr := fs.String("addr", envOr("NANO_LISTEN", ":80"), "listen address")
	dataDir := fs.String("data", envOr("NANO_DATA_DIR", "./data"), "data directory on real disk")
	fs.Parse(os.Args[1:])

	core.TuneRuntime(3 << 20)
	absData, err := filepath.Abs(*dataDir)
	if err != nil {
		fatal("data dir: %v", err)
	}
	_ = os.MkdirAll(filepath.Join(absData, "tmp"), 0o700)
	_ = os.Setenv("TMPDIR", filepath.Join(absData, "tmp"))

	a, initialPw, err := auth.LoadOrInit(absData, os.Getenv("NANO_ADMIN_PASSWORD"))
	if err != nil {
		fatal("auth: %v", err)
	}
	idleSec, _ := strconv.ParseInt(envOr("NANO_HUB_IDLE_SEC", "180"), 10, 64)
	if idleSec < 30 {
		idleSec = 30
	}
	h := &hub{
		dir:     absData,
		addr:    *addr,
		auth:    a,
		tun:     tunnel.NewManager(absData),
		idleSec: idleSec,
	}
	core.TouchActivity()
	fmt.Fprintf(os.Stderr, "[nano-hub] %s %s starting on %s, idle=%ds\n", core.Name, core.Version, *addr, idleSec)
	if initialPw != "" {
		fmt.Fprintf(os.Stderr, "[nano-hub] INITIAL ADMIN PASSWORD (save it now): %s\n", initialPw)
	}

	runner.EnsureKernelMemHigh()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	// Both guards sleep before their first probe; never block the HTTP listener.
	go sysmon.StartSSHDGuard(ctx)
	go func() {
		time.Sleep(time.Second)
		h.tun.RestoreOnBoot()
	}()
	core.StartPageCacheJanitor(ctx, h.binDir())

	srv := &http.Server{
		Addr:              *addr,
		Handler:           h.routes(),
		ReadHeaderTimeout: 10 * time.Second,
		IdleTimeout:       60 * time.Second,
		MaxHeaderBytes:    16 << 10,
	}
	ln, err := core.ListenOrInherit("tcp", *addr)
	if err != nil {
		fatal("listen: %v", err)
	}
	go func() {
		if err := srv.Serve(ln); err != nil && err != http.ErrServerClosed {
			fatal("http server: %v", err)
		}
	}()

	sigCh := make(chan os.Signal, 2)
	signal.Notify(sigCh, syscall.SIGINT, syscall.SIGTERM)
	<-sigCh
	cancel()
	h.tun.ShutdownChild()
	shutCtx, shutCancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer shutCancel()
	_ = srv.Shutdown(shutCtx)
}

func envOr(k, def string) string {
	if v := os.Getenv(k); v != "" {
		return v
	}
	return def
}

func fatal(format string, args ...any) {
	fmt.Fprintf(os.Stderr, "[nano-hub] "+format+"\n", args...)
	os.Exit(1)
}

func (h *hub) writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(v)
}

func (h *hub) routes() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /api/health", func(w http.ResponseWriter, r *http.Request) {
		h.writeJSON(w, http.StatusOK, map[string]any{"ok": true, "version": core.Version, "mode": "hub"})
	})
	mux.HandleFunc("POST /api/login", h.handleLogin)
	mux.HandleFunc("GET /api/lang", func(w http.ResponseWriter, r *http.Request) {
		h.writeJSON(w, http.StatusOK, map[string]any{"ok": true, "lang": h.reqLang(r), "setting": i18n.ServerLang(h.dir)})
	})
	mux.HandleFunc("POST /api/lang", func(w http.ResponseWriter, r *http.Request) {
		var in struct {
			Lang string `json:"lang"`
		}
		if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1024)).Decode(&in); err != nil {
			h.writeErr(w, r, http.StatusBadRequest, "请求格式错误")
			return
		}
		lang := i18n.Normalize(in.Lang)
		i18n.SetCookie(w, r, lang)
		if h.auth.ValidToken(cookieOf(r), time.Now()) {
			_ = i18n.SaveFile(h.dir, lang)
		}
		eff := lang
		if eff == "" {
			eff = h.reqLang(r)
		}
		h.writeJSON(w, http.StatusOK, map[string]any{"ok": true, "lang": eff, "setting": lang})
	})
	mux.HandleFunc("POST /api/logout", func(w http.ResponseWriter, r *http.Request) {
		http.SetCookie(w, &http.Cookie{Name: auth.SessionCookie, Value: "", Path: "/", HttpOnly: true, MaxAge: -1})
		h.writeJSON(w, http.StatusOK, map[string]any{"ok": true})
	})
	serveUI := func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.Header().Set("Cache-Control", "no-cache")
		if strings.Contains(r.Header.Get("Accept-Encoding"), "gzip") {
			w.Header().Set("Content-Encoding", "gzip")
			w.Header().Set("Content-Length", strconv.Itoa(len(hubGzip)))
			_, _ = w.Write(hubGzip)
			return
		}
		gz, err := gzip.NewReader(bytes.NewReader(hubGzip))
		if err != nil {
			return
		}
		defer gz.Close()
		_, _ = io.Copy(w, gz)
	}
	// "GET /{$}" matches only the root; "GET /" would hijack every GET in Go 1.22+ ServeMux.
	mux.HandleFunc("GET /{$}", serveUI)
	mux.HandleFunc("GET /index.html", serveUI)
	mux.HandleFunc("GET /api/hub/state", h.handleState)
	mux.HandleFunc("POST /api/hub/start", h.handleStart)

	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		core.TouchActivity()
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("X-Frame-Options", "DENY")
		w.Header().Set("Referrer-Policy", "no-referrer")
		w.Header().Set("Content-Security-Policy", "default-src 'self'; script-src 'self' 'unsafe-inline'; style-src 'self' 'unsafe-inline'; img-src 'self' data:; connect-src 'self'; media-src 'self' blob:")
		defer func() {
			if rec := recover(); rec != nil {
				fmt.Fprintf(os.Stderr, "[nano-hub] http panic %s %s: %v\n", r.Method, r.URL.Path, rec)
			}
		}()
		p := r.URL.Path
		if strings.HasPrefix(p, "/api/") && p != "/api/login" && p != "/api/health" && p != "/api/lang" {
			if !h.auth.ValidToken(cookieOf(r), time.Now()) {
				h.writeErr(w, r, http.StatusUnauthorized, "未登录或会话已过期")
				return
			}
			if r.Method != http.MethodGet && r.Method != http.MethodHead && r.Method != http.MethodOptions {
				if origin := r.Header.Get("Origin"); origin != "" {
					ou, err := url.Parse(origin)
					if err != nil || !strings.EqualFold(ou.Host, r.Host) {
						h.writeJSON(w, http.StatusForbidden, map[string]string{"error": "cross-origin request rejected"})
						return
					}
				}
			}
		}
		mux.ServeHTTP(w, r)
	})
}

func cookieOf(r *http.Request) string {
	c, err := r.Cookie(auth.SessionCookie)
	if err != nil {
		return ""
	}
	return c.Value
}

func (h *hub) handleLogin(w http.ResponseWriter, r *http.Request) {
	ip := auth.ClientIP(r.RemoteAddr)
	if ok, retry := h.auth.AllowAttempt(ip); !ok {
		w.Header().Set("Retry-After", strconv.Itoa(retry))
		h.writeErr(w, r, http.StatusTooManyRequests, "尝试次数过多")
		return
	}
	var in struct {
		Password string `json:"password"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4<<10)).Decode(&in); err != nil {
		h.writeErr(w, r, http.StatusBadRequest, "请求格式错误")
		return
	}
	if !h.auth.VerifyPassword(in.Password) {
		h.writeErr(w, r, http.StatusUnauthorized, auth.ErrBadCredentials.Error())
		return
	}
	h.auth.ClearAttempts(ip)
	http.SetCookie(w, &http.Cookie{
		Name: auth.SessionCookie, Value: h.auth.MakeToken(time.Now()),
		Path: "/", HttpOnly: true, Secure: r.TLS != nil, SameSite: http.SameSiteLaxMode,
		MaxAge: int(auth.SessionTTL.Seconds()),
	})
	h.writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (h *hub) handleState(w http.ResponseWriter, r *http.Request) {
	mo := core.ReadMemOverview()
	rss := mo.SelfRSS
	if rss == 0 {
		rss = selfRSSBytes()
	}
	var ms runtime.MemStats
	runtime.ReadMemStats(&ms)
	lang := h.reqLang(r)
	mods := modules
	if i18n.IsEN(lang) {
		mods = modulesEN
	}
	h.writeJSON(w, http.StatusOK, map[string]any{
		"version":          core.Version,
		"uptime_sec":       core.UptimeSec(),
		"lang":             lang,
		"modules":          mods,
		"active":           "",
		"idle_sec":         h.idleSec,
		"mem_scope":        mo.Scope,
		"mem_limit_mb":     core.ParseMemLimitMB(os.Getenv("NANO_MEM_LIMIT_MB")),
		"hub_rss_bytes":    rss,
		"heap_alloc_bytes": ms.HeapAlloc,
		"cgroup_current":   mo.Current,
		"cgroup_max":       mo.Max,
	})
}

func (h *hub) handleStart(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Module string `json:"module"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4<<10)).Decode(&in); err != nil {
		h.writeErr(w, r, http.StatusBadRequest, "请求格式错误")
		return
	}
	bin, ok := h.binFor(in.Module)
	if !ok {
		h.writeErr(w, r, http.StatusBadRequest, "未知模块: "+in.Module)
		return
	}
	selfBin, _ := os.Executable()
	args := []string{bin, "serve", "--addr", h.addr, "--data", h.dir,
		"--idle-exec", selfBin, "--idle-sec", strconv.FormatInt(h.idleSec, 10)}
	h.writeJSON(w, http.StatusOK, map[string]any{"ok": true, "module": in.Module})
	if f, ok := w.(http.Flusher); ok {
		f.Flush()
	}
	// Replace this process image AFTER the response is flushed: same PID, zero
	// stacked runtimes, no proxy, no dual SSH tunnel.
	go func() {
		time.Sleep(300 * time.Millisecond)
		h.tun.ShutdownChild()
		if err := syscall.Exec(bin, args, os.Environ()); err != nil {
			fmt.Fprintf(os.Stderr, "[nano-hub] exec %s: %v\n", bin, err)
		}
	}()
}

func (h *hub) binFor(key string) (string, bool) {
	binDir := h.binDir()
	for _, m := range modules {
		if m.Key == key {
			p := filepath.Join(binDir, m.Bin)
			if st, err := os.Stat(p); err == nil && !st.IsDir() {
				return p, true
			}
			if key != "full" {
				fallback := filepath.Join(binDir, "nano-full")
				if st, err := os.Stat(fallback); err == nil && !st.IsDir() {
					return fallback, true
				}
			}
		}
	}
	return "", false
}

func (h *hub) binDir() string { return envOr("NANO_BIN_DIR", filepath.Dir(h.dir)) }

func selfRSSBytes() int64 {
	b, err := os.ReadFile("/proc/self/status")
	if err != nil {
		return 0
	}
	i := bytes.Index(b, []byte("VmRSS:"))
	if i < 0 {
		return 0
	}
	f := bytes.Fields(b[i+len("VmRSS:"):])
	if len(f) == 0 {
		return 0
	}
	v, _ := strconv.ParseInt(string(f[0]), 10, 64)
	return v * 1024
}
