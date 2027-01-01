package web

import (
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	_ "embed"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"nano/internal/auth"
	"nano/internal/core"
	"nano/internal/i18n"
	"nano/internal/store"
	"nano/internal/tunnel"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"time"
)

//go:embed ui/index.html.gz
var uiGzip []byte

var uiGzipSig = func() string {
	sum := sha256.Sum256(uiGzip)
	return hex.EncodeToString(sum[:4])
}()

type counters interface {
	ActiveHandlesCount() int
	QueueLen() int
}

func (s *Server) activeCount() int {
	if c, ok := s.sched.(counters); ok {
		return c.ActiveHandlesCount()
	}
	return 0
}

func (s *Server) queueCount() int {
	if c, ok := s.sched.(counters); ok {
		return c.QueueLen()
	}
	return 0
}

type Server struct {
	store        *store.Store
	sched        any
	dl           any
	auth         *auth.Manager
	addr         string
	modeOverride string
	speedMu      sync.Mutex
	httpSrv      *http.Server
	tun          *tunnel.Manager
	toolsMu      sync.Mutex
	toolsHold    any
}

func (s *Server) panelMode() string {
	if s.modeOverride != "" {
		return s.modeOverride
	}
	return buildPanelMode()
}

func (s *Server) SetTunnelManager(tm *tunnel.Manager) { s.tun = tm }

func NewServer(st *store.Store, addr string, adminPasswordEnv string) (*Server, string, error) {
	return NewServerWithMode(st, addr, adminPasswordEnv, "")
}

func NewServerWithMode(st *store.Store, addr string, adminPasswordEnv string, mode string) (*Server, string, error) {
	a, initialPw, err := auth.LoadOrInit(st.Dir(), adminPasswordEnv)
	if err != nil {
		return nil, "", err
	}
	mode = strings.ToLower(strings.TrimSpace(mode))
	switch mode {
	case "full", "tasks", "media", "vault", "ops", "studio", "tools":
	default:
		mode = ""
	}
	s := &Server{
		store:        st,
		auth:         a,
		addr:         addr,
		modeOverride: mode,
	}
	s.httpSrv = &http.Server{
		Addr:              addr,
		Handler:           s.routes(),
		ReadHeaderTimeout: 10 * time.Second,
		IdleTimeout:       60 * time.Second,
		MaxHeaderBytes:    16 << 10,
		// WriteTimeout intentionally 0 so multi-GB live video streams can run indefinitely.
	}
	return s, initialPw, nil
}

func (s *Server) Handler() http.Handler { return s.httpSrv.Handler }

func (s *Server) ListenAndServe() error {
	ln, err := core.ListenOrInherit("tcp", s.addr)
	if err != nil {
		return err
	}
	return s.httpSrv.Serve(ln)
}

func (s *Server) Shutdown(ctx context.Context) error {
	return s.httpSrv.Shutdown(ctx)
}

type langResponseWriter struct {
	http.ResponseWriter
	lang string
}

func (lw *langResponseWriter) Unwrap() http.ResponseWriter { return lw.ResponseWriter }

func (lw *langResponseWriter) Flush() {
	if f, ok := lw.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
}

func langOfWriter(w http.ResponseWriter) string {
	if lw, ok := w.(*langResponseWriter); ok {
		return lw.lang
	}
	return i18n.ZH
}

func (s *Server) settingLang() string {
	var l string
	if s != nil && s.store != nil {
		s.store.View(func(d *store.Data) { l = d.Settings.Lang })
	}
	return i18n.Normalize(l)
}

func (s *Server) serverLang() string {
	if l := s.settingLang(); l != "" {
		return l
	}
	if s != nil && s.store != nil {
		if l := i18n.ServerLang(s.store.Dir()); l != "" {
			return l
		}
	}
	return i18n.ZH
}

func (s *Server) reqLang(r *http.Request) string {
	dataDir := ""
	if s != nil && s.store != nil {
		dataDir = s.store.Dir()
	}
	return i18n.FromRequest(r, dataDir, s.settingLang())
}

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(v)
}

func writeErr(w http.ResponseWriter, code int, msg string) {
	writeJSON(w, code, map[string]string{"error": i18n.Translate(langOfWriter(w), msg)})
}

func decodeBody(w http.ResponseWriter, r *http.Request, v any, maxBytes int64) error {
	r.Body = http.MaxBytesReader(w, r.Body, maxBytes)
	defer r.Body.Close()
	return json.NewDecoder(r.Body).Decode(v)
}

func (s *Server) routes() http.Handler {
	mux := http.NewServeMux()

	// Public health & login & UI shell.
	mux.HandleFunc("GET /api/health", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, http.StatusOK, map[string]any{
			"ok":      true,
			"version": core.Version,
			"engine":  "nano-go",
			"mode":    s.panelMode(),
		})
	})
	mux.HandleFunc("POST /api/login", s.handleLogin)
	mux.HandleFunc("GET /api/lang", s.handleGetLang)
	mux.HandleFunc("POST /api/lang", s.handleSetLang)
	mux.HandleFunc("GET /", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/" && r.URL.Path != "/index.html" {
			http.NotFound(w, r)
			return
		}
		etag := fmt.Sprintf(`"go-%s-%s-%s"`, core.Version, s.panelMode(), uiGzipSig)
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.Header().Set("Cache-Control", "no-cache")
		w.Header().Set("Vary", "Accept-Encoding")
		w.Header().Set("ETag", etag)
		if strings.Contains(r.Header.Get("If-None-Match"), etag) {
			w.WriteHeader(http.StatusNotModified)
			return
		}
		if strings.Contains(r.Header.Get("Accept-Encoding"), "gzip") {
			w.Header().Set("Content-Encoding", "gzip")
			w.Header().Set("Content-Length", strconv.Itoa(len(uiGzip)))
			w.Write(uiGzip)
			return
		}
		gz, err := gzip.NewReader(bytes.NewReader(uiGzip))
		if err != nil {
			return
		}
		defer gz.Close()
		_, _ = io.Copy(w, gz)
	})

	// Authenticated API.
	mux.HandleFunc("POST /api/logout", s.handleLogout)
	mux.HandleFunc("GET /api/session", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, http.StatusOK, map[string]any{
			"ok":              true,
			"version":         core.Version,
			"codename":        core.Codename,
			"panel_mode":      s.panelMode(),
			"can_return_hub":  core.HasHubReturn(),
			"enabled_modules": enabledModulesEnv(),
			"lang":            s.reqLang(r),
			"lang_setting":    s.settingLang(),
		})
	})
	mux.HandleFunc("POST /api/hub/return", func(w http.ResponseWriter, r *http.Request) {
		if !core.TriggerHubReturn(100 * time.Millisecond) {
			writeErr(w, http.StatusConflict, "当前并非由总面板启动，无法原地回切")
			return
		}
		w.Header().Set("Connection", "close")
		writeJSON(w, http.StatusOK, map[string]any{"ok": true, "returning": true})
	})
	mux.HandleFunc("POST /api/hub/switch", s.handleHubSwitch)
	mux.HandleFunc("POST /api/hub/start", s.handleHubSwitch)
	mux.HandleFunc("GET /api/overview", s.handleOverview)
	mux.HandleFunc("GET /api/runs/{id}/log", s.handleRunLog)

	pm := s.panelMode()
	if pm == "full" || pm == "tasks" {
		s.registerTasksRoutes(mux)
	}
	if pm == "full" || pm == "media" {
		s.registerMediaRoutes(mux)
	}
	if pm == "full" || pm == "tools" || pm == "vault" {
		s.registerVaultSuiteRoutes(mux)
	}
	if pm == "full" || pm == "tools" || pm == "ops" {
		s.registerOpsSuiteRoutes(mux)
	}
	if pm == "full" || pm == "tools" || pm == "studio" {
		s.registerStudioSuiteRoutes(mux)
	}
	mux.HandleFunc("GET /api/settings", s.handleGetSettings)
	mux.HandleFunc("PUT /api/settings", s.handleUpdateSettings)

	return s.middleware(mux)
}

func enabledModulesEnv() string {
	if v := strings.TrimSpace(os.Getenv("NANO_MODULES")); v != "" {
		return v
	}
	return "all"
}

func moduleEnabled(key string) bool {
	if key == "" || key == "hub" {
		return true
	}
	raw := enabledModulesEnv()
	if raw == "all" {
		return true
	}
	for _, tok := range strings.Split(raw, ",") {
		t := strings.TrimSpace(tok)
		if t == "all" || t == key {
			return true
		}
	}
	return false
}

func (s *Server) handleHubSwitch(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Module string `json:"module"`
	}
	if err := decodeBody(w, r, &in, 4096); err != nil {
		writeErr(w, http.StatusBadRequest, "请求格式错误")
		return
	}
	key := strings.TrimSpace(in.Module)
	if key != "" && key != "hub" && !moduleEnabled(key) {
		writeErr(w, http.StatusForbidden, "该模块未安装，请运行 nano-menu 添加")
		return
	}
	if key != "" && key == s.panelMode() {
		writeJSON(w, http.StatusOK, map[string]any{"ok": true, "module": key, "already": true})
		return
	}
	if key == "" || key == "hub" || key == "sys" || key == "files" || key == "publish" || key == "shell" || key == "net" {
		if !core.TriggerHubReturn(100 * time.Millisecond) {
			writeErr(w, http.StatusConflict, "当前并非由总面板启动，无法原地切换")
			return
		}
		hash := ""
		if key != "" && key != "hub" {
			hash = "#" + key
		}
		w.Header().Set("Connection", "close")
		writeJSON(w, http.StatusOK, map[string]any{"ok": true, "module": key, "redirect": "/" + hash})
		return
	}
	hubBin, idleSec := core.HubExecTarget()
	if hubBin == "" {
		writeErr(w, http.StatusConflict, "当前并非由总面板启动，无法原地切换模块")
		return
	}
	if idleSec < 30 {
		idleSec = 180
	}
	binDir := os.Getenv("NANO_BIN_DIR")
	if binDir == "" {
		binDir = filepath.Dir(s.store.Dir())
	}
	cBins := map[string]string{
		"sys":     "nano-c-sys",
		"files":   "nano-c-files",
		"publish": "nano-c-publish",
	}
	goModes := map[string]string{
		"tasks":  "nano-mod-tasks",
		"media":  "nano-mod-media",
		"vault":  "nano-mod-vault",
		"ops":    "nano-mod-ops",
		"studio": "nano-mod-studio",
		"tools":  "nano-mod-tools",
		"full":   "nano-full",
	}
	var target string
	var args []string
	if cb, ok := cBins[key]; ok {
		target = filepath.Join(binDir, cb)
		if fi, err := os.Stat(target); err != nil || fi.IsDir() {
			writeErr(w, http.StatusNotFound, "C 微核二进制不存在: "+cb)
			return
		}
		args = []string{
			target, "serve",
			"--addr", s.addr,
			"--data", s.store.Dir(),
			"--idle-exec", hubBin,
			"--idle-sec", strconv.FormatInt(idleSec, 10),
		}
	} else if modBin, ok := goModes[key]; ok {
		// Prefer single shared nano-full with --mode <key> so switching across Go roles
		// reuses one ELF inode in page cache instead of stacking 4x 7 MiB binaries!
		shared := filepath.Join(binDir, "nano-full")
		if fi, err := os.Stat(shared); err == nil && !fi.IsDir() {
			target = shared
			args = []string{
				target, "serve",
				"--mode", key,
				"--addr", s.addr,
				"--data", s.store.Dir(),
				"--idle-exec", hubBin,
				"--idle-sec", strconv.FormatInt(idleSec, 10),
			}
		} else {
			cand := filepath.Join(binDir, modBin)
			if fi2, err2 := os.Stat(cand); err2 == nil && !fi2.IsDir() {
				target = cand
				args = []string{
					target, "serve",
					"--addr", s.addr,
					"--data", s.store.Dir(),
					"--idle-exec", hubBin,
					"--idle-sec", strconv.FormatInt(idleSec, 10),
				}
			} else {
				writeErr(w, http.StatusNotFound, "模块二进制不存在: "+modBin)
				return
			}
		}
	} else {
		writeErr(w, http.StatusBadRequest, "未知模块: "+key)
		return
	}
	if !core.TriggerExec(target, args, 100*time.Millisecond) {
		writeErr(w, http.StatusConflict, "已有面板切换正在进行")
		return
	}
	w.Header().Set("Connection", "close")
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "module": key})
}

// handleRunLog serves incremental or tail log reads for both task runs and ops web terminal.
func (s *Server) handleRunLog(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	var run *store.Run
	s.store.View(func(d *store.Data) {
		if r0, ok := d.Runs[id]; ok {
			cp := *r0
			run = &cp
		}
	})
	if run == nil {
		writeErr(w, http.StatusNotFound, "运行记录不存在")
		return
	}
	f, err := os.Open(s.store.LogPath(id))
	if err != nil {
		writeJSON(w, http.StatusOK, map[string]any{"text": "", "offset": 0, "status": run.Status, "exit_code": run.ExitCode, "size": 0})
		return
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	size := st.Size()
	maxRead := int64(256 * 1024)
	var start int64
	offsetParam := r.URL.Query().Get("offset")
	if offsetParam != "" {
		off, _ := strconv.ParseInt(offsetParam, 10, 64)
		if off < 0 || off > size {
			off = 0
		}
		start = off
	} else {
		tail, _ := strconv.ParseInt(r.URL.Query().Get("tail"), 10, 64)
		if tail <= 0 || tail > maxRead {
			tail = 64 * 1024
		}
		start = size - tail
		if start < 0 {
			start = 0
		}
	}
	length := size - start
	if length > maxRead {
		length = maxRead
	}
	buf := make([]byte, length)
	if length > 0 {
		_, err = f.ReadAt(buf, start)
		if err != nil && !errors.Is(err, io.EOF) {
			writeErr(w, http.StatusInternalServerError, err.Error())
			return
		}
	}
	endOff := start + int64(len(buf))
	writeJSON(w, http.StatusOK, map[string]any{
		"text":         string(buf),
		"offset":       endOff,
		"size":         size,
		"status":       run.Status,
		"exit_code":    run.ExitCode,
		"peak_rss_kb":  run.PeakRSSKB,
		"start_offset": start,
		"truncated":    start > 0 && offsetParam == "",
	})
}

// fallbackNotifyTarget resolves alert destination without importing internal/tgbot:
// 1. settings.NotifyURL; 2. enabled Telegram Bot owner chat from data/tgbot.json.
func (s *Server) fallbackNotifyTarget() string {
	var notifyURL string
	s.store.View(func(d *store.Data) { notifyURL = d.Settings.NotifyURL })
	if notifyURL != "" {
		return notifyURL
	}
	if b, err := os.ReadFile(filepath.Join(s.store.Dir(), "tgbot.json")); err == nil {
		var cfg struct {
			Enabled bool   `json:"enabled"`
			Token   string `json:"token"`
			ChatID  string `json:"chat_id"`
		}
		if json.Unmarshal(b, &cfg) == nil && cfg.Enabled {
			tok, cid := strings.TrimSpace(cfg.Token), strings.TrimSpace(cfg.ChatID)
			if tok != "" && cid != "" {
				return "tgbot://" + tok + "/" + cid
			}
		}
	}
	return ""
}

func (s *Server) middleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		core.TouchActivity()
		lang := s.reqLang(r)
		r = r.WithContext(i18n.WithLang(r.Context(), lang))
		lw := &langResponseWriter{ResponseWriter: w, lang: lang}
		w = lw
		// Security headers
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("X-Frame-Options", "DENY")
		w.Header().Set("Referrer-Policy", "no-referrer")
		w.Header().Set("Content-Security-Policy", "default-src 'self'; script-src 'self' 'unsafe-inline'; style-src 'self' 'unsafe-inline'; img-src 'self' data: https:; media-src 'self' blob:; connect-src 'self'")

		defer func() {
			if rec := recover(); rec != nil {
				if rec == http.ErrAbortHandler {
					panic(http.ErrAbortHandler)
				}
				fmt.Fprintf(os.Stderr, "[nano] http panic %s %s: %v\n", r.Method, r.URL.Path, rec)
				writeErr(w, http.StatusInternalServerError, "internal server error")
			}
		}()

		p := r.URL.Path
		isPublicAPI := p == "/api/login" || p == "/api/health" || p == "/api/lang"
		if strings.HasPrefix(p, "/api/") && !isPublicAPI {
			c, err := r.Cookie(auth.SessionCookie)
			if err != nil || !s.auth.ValidToken(c.Value, time.Now()) {
				writeErr(w, http.StatusUnauthorized, "未登录或会话已过期")
				return
			}
			if r.Method != http.MethodGet && r.Method != http.MethodHead && r.Method != http.MethodOptions {
				if origin := r.Header.Get("Origin"); origin != "" {
					ou, err := url.Parse(origin)
					if err != nil || !strings.EqualFold(ou.Host, r.Host) {
						writeErr(w, http.StatusForbidden, "cross-origin request rejected")
						return
					}
				}
			}
		}
		next.ServeHTTP(w, r)
	})
}

func (s *Server) handleLogin(w http.ResponseWriter, r *http.Request) {
	ip := auth.ClientIP(r.RemoteAddr)
	if ok, retry := s.auth.AllowAttempt(ip); !ok {
		w.Header().Set("Retry-After", strconv.Itoa(retry))
		writeErr(w, http.StatusTooManyRequests, fmt.Sprintf("尝试次数过多，请 %d 秒后重试", retry))
		return
	}
	var in struct {
		Password string `json:"password"`
	}
	if err := decodeBody(w, r, &in, 4<<10); err != nil {
		writeErr(w, http.StatusBadRequest, "请求格式错误")
		return
	}
	if !s.auth.VerifyPassword(in.Password) {
		writeErr(w, http.StatusUnauthorized, auth.ErrBadCredentials.Error())
		return
	}
	s.auth.ClearAttempts(ip)
	cookie := &http.Cookie{
		Name:     auth.SessionCookie,
		Value:    s.auth.MakeToken(time.Now()),
		Path:     "/",
		HttpOnly: true,
		Secure:   r.TLS != nil,
		SameSite: http.SameSiteLaxMode,
		MaxAge:   int(auth.SessionTTL.Seconds()),
	}
	http.SetCookie(w, cookie)
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (s *Server) handleLogout(w http.ResponseWriter, r *http.Request) {
	http.SetCookie(w, &http.Cookie{
		Name:     auth.SessionCookie,
		Value:    "",
		Path:     "/",
		HttpOnly: true,
		SameSite: http.SameSiteLaxMode,
		MaxAge:   -1,
	})
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

// --- Overview & metrics ---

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

func readLoadAvg() string {
	b, err := os.ReadFile("/proc/loadavg")
	if err != nil {
		return ""
	}
	fields := strings.Fields(string(b))
	if len(fields) >= 3 {
		return strings.Join(fields[:3], " ")
	}
	return ""
}

func (s *Server) handleOverview(w http.ResponseWriter, r *http.Request) {
	taskCount, enabledTasks, envCount, subCount := 0, 0, 0, 0
	settings := store.DefaultSettings()
	wantRuns := r.URL.Query().Get("with_runs") == "1"
	var recentRuns []*store.Run
	s.store.View(func(d *store.Data) {
		taskCount = len(d.Tasks)
		envCount = len(d.Envs)
		subCount = len(d.Subs)
		settings = d.Settings
		for _, t := range d.Tasks {
			if t.Enabled {
				enabledTasks++
			}
		}
		if wantRuns && len(d.Runs) > 0 {
			recentRuns = topRuns(d.Runs, "", 8)
		}
	})
	mo := core.ReadMemOverview()
	rss := mo.SelfRSS
	if rss == 0 {
		rss = selfRSSBytes()
	}
	diskFree, _ := core.DiskFree(s.store.Dir())
	diskTotal, _ := core.DiskTotal(s.store.Dir())
	var ms runtime.MemStats
	runtime.ReadMemStats(&ms)

	out := map[string]any{
		"version":            core.Version,
		"codename":           core.Codename,
		"panel_mode":         s.panelMode(),
		"uptime_sec":         core.UptimeSec(),
		"timezone":           settings.Timezone,
		"max_parallel":       settings.MaxParallel,
		"task_count":         taskCount,
		"enabled_tasks":      enabledTasks,
		"env_count":          envCount,
		"sub_count":          subCount,
		"active_jobs":        s.activeCount(),
		"queue_len":          s.queueCount(),
		"mem_scope":          mo.Scope,
		"mem_limit_mb":       core.ParseMemLimitMB(os.Getenv("NANO_MEM_LIMIT_MB")),
		"daemon_rss_bytes":   rss,
		"heap_alloc_bytes":   ms.HeapAlloc,
		"heap_sys_bytes":     ms.HeapSys,
		"goroutines":         runtime.NumGoroutine(),
		"cgroup_mem_current": mo.Current,
		"cgroup_mem_max":     mo.Max,
		"cgroup_mem_high":    mo.High,
		"disk_free_bytes":    diskFree,
		"disk_total_bytes":   diskTotal,
		"load_avg":           readLoadAvg(),
		"server_time_ms":     core.NowMS(),
	}
	if wantRuns {
		if recentRuns == nil {
			recentRuns = []*store.Run{}
		}
		out["recent_runs"] = recentRuns
	}
	writeJSON(w, http.StatusOK, out)
}

// --- Tasks ---

type taskInput struct {
	Name        string   `json:"name"`
	Kind        string   `json:"kind"`
	Command     string   `json:"command"`
	OptionID    string   `json:"option_id"`
	SubID       string   `json:"sub_id"`
	Cron        string   `json:"cron"`
	Enabled     *bool    `json:"enabled"`
	Workdir     string   `json:"workdir"`
	TimeoutSec  int      `json:"timeout_sec"`
	MemLimitMB  int      `json:"mem_limit_mb"`
	DiskLimitMB int      `json:"disk_limit_mb"`
	InheritEnv  *bool    `json:"inherit_env"`
	EnvAllow    []string `json:"env_allow"`
	Tags        []string `json:"tags"`
}

func (s *Server) handleGetLang(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":      true,
		"lang":    s.reqLang(r),
		"setting": s.settingLang(),
	})
}

func (s *Server) handleSetLang(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Lang string `json:"lang"`
	}
	if err := decodeBody(w, r, &in, 1024); err != nil {
		writeErr(w, http.StatusBadRequest, "请求格式错误")
		return
	}
	lang := i18n.Normalize(in.Lang)
	i18n.SetCookie(w, r, lang)
	// Persist server-wide language only when authenticated.
	if c, err := r.Cookie(auth.SessionCookie); err == nil && s.auth.ValidToken(c.Value, time.Now()) {
		_ = s.store.Update(func(d *store.Data) error {
			d.Settings.Lang = lang
			return nil
		})
		_ = i18n.SaveFile(s.store.Dir(), lang)
	}
	eff := lang
	if eff == "" {
		eff = i18n.FromAcceptLanguage(r.Header.Get("Accept-Language"))
		if eff == "" {
			eff = i18n.ZH
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "lang": eff, "setting": lang})
}

func (s *Server) handleGetSettings(w http.ResponseWriter, r *http.Request) {
	var st store.Settings
	s.store.View(func(d *store.Data) { st = d.Settings })
	writeJSON(w, http.StatusOK, st)
}

func (s *Server) handleUpdateSettings(w http.ResponseWriter, r *http.Request) {
	var in store.Settings
	if err := decodeBody(w, r, &in, 256<<10); err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	if in.Timezone != "" {
		if _, err := time.LoadLocation(in.Timezone); err != nil {
			writeErr(w, http.StatusBadRequest, "无效时区: "+in.Timezone)
			return
		}
	}
	normLang := i18n.Normalize(in.Lang)
	langTouched := normLang != "" || strings.EqualFold(strings.TrimSpace(in.Lang), "auto")
	_ = s.store.Update(func(d *store.Data) error {
		cur := d.Settings
		if langTouched {
			cur.Lang = normLang
		}
		if in.Timezone != "" {
			cur.Timezone = in.Timezone
		}
		if in.MaxParallel >= 1 && in.MaxParallel <= 8 {
			cur.MaxParallel = in.MaxParallel
		}
		if in.DefaultMemMB >= 8 && in.DefaultMemMB <= 48 {
			cur.DefaultMemMB = in.DefaultMemMB
		}
		if in.DefaultTimeoutSec >= 5 {
			cur.DefaultTimeoutSec = in.DefaultTimeoutSec
		}
		if in.DefaultDiskLimitMB >= 16 {
			cur.DefaultDiskLimitMB = in.DefaultDiskLimitMB
		}
		if in.MaxLogKB >= 128 {
			cur.MaxLogKB = in.MaxLogKB
		}
		if in.KeepRunsPerTask >= 5 {
			cur.KeepRunsPerTask = in.KeepRunsPerTask
		}
		if in.MinFreeDiskMB >= 32 {
			cur.MinFreeDiskMB = in.MinFreeDiskMB
		}
		cur.NotifyURL = strings.TrimSpace(in.NotifyURL)
		cur.NotifyOnFailure = in.NotifyOnFailure
		cur.NotifyOnSuccess = in.NotifyOnSuccess
		cur.BilibiliCookie = strings.TrimSpace(in.BilibiliCookie)
		cur.YouTubeCookie = strings.TrimSpace(in.YouTubeCookie)
		cur.YouTubePoToken = strings.TrimSpace(in.YouTubePoToken)
		cur.InstagramCookie = strings.TrimSpace(in.InstagramCookie)
		cur.TwitterCookie = strings.TrimSpace(in.TwitterCookie)
		cur.DouyinCookie = strings.TrimSpace(in.DouyinCookie)
		cur.DownloadProxy = strings.TrimSpace(in.DownloadProxy)
		d.Settings = cur
		return nil
	})
	if langTouched {
		_ = i18n.SaveFile(s.store.Dir(), normLang)
		i18n.SetCookie(w, r, normLang)
	}
	if r, ok := s.sched.(interface{ ReloadSchedule() }); ok {
		r.ReloadSchedule()
	}
	if d, ok := s.dl.(interface{ ClearCache() }); ok {
		d.ClearCache()
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}
