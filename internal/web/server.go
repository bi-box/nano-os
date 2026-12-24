package web

import (
	"bytes"
	"compress/gzip"
	"context"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"nano/internal/core"
	"nano/internal/cron"
	"nano/internal/ddns"
	"nano/internal/dl"
	"nano/internal/drop"
	"nano/internal/monitor"
	"nano/internal/runner"
	"nano/internal/s3"
	"nano/internal/sched"
	"nano/internal/store"
	"nano/internal/tools"
	"nano/internal/tunnel"
)

//go:embed ui/index.html
var uiHTML []byte

var uiGzip []byte

func init() {
	var b bytes.Buffer
	gw, _ := gzip.NewWriterLevel(&b, gzip.BestCompression)
	_, _ = gw.Write(uiHTML)
	_ = gw.Close()
	uiGzip = b.Bytes()
}

type Server struct {
	store   *store.Store
	sched   *sched.Service
	dl      *dl.Service
	auth    *authManager
	addr    string
	speedMu sync.Mutex
	httpSrv *http.Server
	tun     *tunnel.Manager
	drop    *drop.Store
	dropMu  sync.Mutex
	mon     *monitor.Manager
	monMu   sync.Mutex
	ddns    *ddns.Manager
	ddnsMu  sync.Mutex

	vaultState *vaultSessionState
}

func (s *Server) SetTunnelManager(tm *tunnel.Manager) { s.tun = tm }

func NewServer(st *store.Store, sc *sched.Service, dls *dl.Service, addr string, adminPasswordEnv string) (*Server, string, error) {
	a, initialPw, err := loadOrInitAuth(st.Dir(), adminPasswordEnv)
	if err != nil {
		return nil, "", err
	}
	s := &Server{
		store:      st,
		sched:      sc,
		dl:         dls,
		auth:       a,
		addr:       addr,
		vaultState: &vaultSessionState{},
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
	ln, err := net.Listen("tcp", s.addr)
	if err != nil {
		return err
	}
	return s.httpSrv.Serve(ln)
}

func (s *Server) Shutdown(ctx context.Context) error {
	return s.httpSrv.Shutdown(ctx)
}

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(v)
}

func writeErr(w http.ResponseWriter, code int, msg string) {
	writeJSON(w, code, map[string]string{"error": msg})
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
		writeJSON(w, http.StatusOK, map[string]any{"ok": true, "version": core.Version})
	})
	mux.HandleFunc("POST /api/login", s.handleLogin)
	mux.HandleFunc("GET /", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/" && r.URL.Path != "/index.html" {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.Header().Set("Cache-Control", "no-cache")
		if strings.Contains(r.Header.Get("Accept-Encoding"), "gzip") {
			w.Header().Set("Content-Encoding", "gzip")
			w.Header().Set("Content-Length", strconv.Itoa(len(uiGzip)))
			w.Write(uiGzip)
			return
		}
		w.Write(uiHTML)
	})

	// Authenticated API.
	mux.HandleFunc("POST /api/logout", s.handleLogout)
	mux.HandleFunc("GET /api/session", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, http.StatusOK, map[string]any{"ok": true, "version": core.Version, "codename": core.Codename})
	})
	mux.HandleFunc("GET /api/overview", s.handleOverview)

	mux.HandleFunc("GET /api/tasks", s.handleListTasks)
	mux.HandleFunc("POST /api/tasks", s.handleCreateTask)
	mux.HandleFunc("PUT /api/tasks/{id}", s.handleUpdateTask)
	mux.HandleFunc("DELETE /api/tasks/{id}", s.handleDeleteTask)
	mux.HandleFunc("POST /api/tasks/{id}/run", s.handleRunTask)
	mux.HandleFunc("POST /api/tasks/{id}/toggle", s.handleToggleTask)

	mux.HandleFunc("GET /api/runs", s.handleListRuns)
	mux.HandleFunc("GET /api/runs/{id}", s.handleGetRun)
	mux.HandleFunc("GET /api/runs/{id}/log", s.handleRunLog)
	mux.HandleFunc("POST /api/runs/{id}/stop", s.handleStopRun)

	mux.HandleFunc("GET /api/envs", s.handleListEnvs)
	mux.HandleFunc("POST /api/envs", s.handleCreateEnv)
	mux.HandleFunc("PUT /api/envs/{id}", s.handleUpdateEnv)
	mux.HandleFunc("DELETE /api/envs/{id}", s.handleDeleteEnv)
	mux.HandleFunc("POST /api/envs/import", s.handleImportEnvs)

	mux.HandleFunc("GET /api/subs", s.handleListSubs)
	mux.HandleFunc("POST /api/subs", s.handleCreateSub)
	mux.HandleFunc("PUT /api/subs/{id}", s.handleUpdateSub)
	mux.HandleFunc("DELETE /api/subs/{id}", s.handleDeleteSub)
	mux.HandleFunc("POST /api/subs/{id}/sync", s.handleSyncSub)

	mux.HandleFunc("GET /api/files", s.handleListFiles)
	mux.HandleFunc("GET /api/files/content", s.handleReadFile)
	mux.HandleFunc("PUT /api/files", s.handleWriteFile)
	mux.HandleFunc("DELETE /api/files", s.handleDeleteFile)

	mux.HandleFunc("POST /api/dl/parse", s.handleDLParse)
	mux.HandleFunc("GET /api/dl/parse", s.handleDLParseGet)
	mux.HandleFunc("GET /api/dl/stream", s.handleDLStream)
	mux.HandleFunc("POST /api/dl/save", s.handleDLSave)
	mux.HandleFunc("GET /api/downloads", s.handleListDownloads)
	mux.HandleFunc("GET /api/downloads/file", s.handleServeDownload)
	mux.HandleFunc("DELETE /api/downloads/file", s.handleDeleteDownload)

	mux.HandleFunc("POST /api/tools/speed", s.handleSpeedTest)
	mux.HandleFunc("GET /api/tools/probe", s.handleProbe)

	mux.HandleFunc("GET /api/backup", s.handleBackup)
	mux.HandleFunc("POST /api/backup/restore", s.handleRestore)
	mux.HandleFunc("GET /api/backup/target", s.handleGetBackupTarget)
	mux.HandleFunc("PUT /api/backup/target", s.handlePutBackupTarget)
	mux.HandleFunc("POST /api/backup/s3/run", s.handleRunS3Backup)
	mux.HandleFunc("GET /api/tgbot", s.handleGetTGBot)
	mux.HandleFunc("PUT /api/tgbot", s.handlePutTGBot)
	mux.HandleFunc("POST /api/tgbot/test", s.handleTestTGBot)
	mux.HandleFunc("GET /api/tunnel", s.handleTunnelStatus)
	mux.HandleFunc("POST /api/tunnel/start", s.handleTunnelStart)
	mux.HandleFunc("POST /api/tunnel/stop", s.handleTunnelStop)
	mux.HandleFunc("POST /api/terminal", s.handleTerminalExec)
	mux.HandleFunc("GET /api/settings", s.handleGetSettings)
	mux.HandleFunc("PUT /api/settings", s.handleUpdateSettings)
	s.registerDropRoutes(mux)
	s.registerMonitorRoutes(mux)
	s.registerDDNSRoutes(mux)
	s.registerVaultRoutes(mux)
	s.registerDiagRoutes(mux)

	return s.middleware(mux)
}

func (s *Server) middleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Security headers
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("X-Frame-Options", "DENY")
		w.Header().Set("Referrer-Policy", "no-referrer")
		w.Header().Set("Content-Security-Policy", "default-src 'self'; script-src 'self' 'unsafe-inline'; style-src 'self' 'unsafe-inline'; img-src 'self' data: https:; media-src 'self' blob:; connect-src 'self'")

		defer func() {
			if rec := recover(); rec != nil {
				fmt.Fprintf(os.Stderr, "[nano] http panic %s %s: %v\n", r.Method, r.URL.Path, rec)
				writeErr(w, http.StatusInternalServerError, "internal server error")
			}
		}()

		p := r.URL.Path
		isPublicAPI := p == "/api/login" || p == "/api/health"
		if strings.HasPrefix(p, "/api/") && !isPublicAPI {
			c, err := r.Cookie(sessionCookie)
			if err != nil || !s.auth.validToken(c.Value, time.Now()) {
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
	ip := clientIP(r.RemoteAddr)
	if ok, retry := s.auth.allowAttempt(ip); !ok {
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
	if !s.auth.verifyPassword(in.Password) {
		writeErr(w, http.StatusUnauthorized, errBadCredentials.Error())
		return
	}
	s.auth.clearAttempts(ip)
	cookie := &http.Cookie{
		Name:     sessionCookie,
		Value:    s.auth.makeToken(time.Now()),
		Path:     "/",
		HttpOnly: true,
		Secure:   r.TLS != nil,
		SameSite: http.SameSiteLaxMode,
		MaxAge:   int(sessionTTL.Seconds()),
	}
	http.SetCookie(w, cookie)
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (s *Server) handleLogout(w http.ResponseWriter, r *http.Request) {
	http.SetCookie(w, &http.Cookie{
		Name:     sessionCookie,
		Value:    "",
		Path:     "/",
		HttpOnly: true,
		SameSite: http.SameSiteLaxMode,
		MaxAge:   -1,
	})
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

// --- Overview & metrics ---

func readSmallIntFile(path string) int64 {
	b, err := os.ReadFile(path)
	if err != nil {
		return 0
	}
	v, _ := strconv.ParseInt(strings.TrimSpace(string(b)), 10, 64)
	return v
}

func selfRSSBytes() int64 {
	b, err := os.ReadFile("/proc/self/status")
	if err != nil {
		return 0
	}
	for _, line := range strings.Split(string(b), "\n") {
		if strings.HasPrefix(line, "VmRSS:") {
			fields := strings.Fields(line)
			if len(fields) >= 2 {
				v, _ := strconv.ParseInt(fields[1], 10, 64)
				return v * 1024
			}
		}
	}
	return 0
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
	})
	cgCurrent, cgMax := runner.CgroupMemStats()
	if cgCurrent == 0 {
		cgCurrent = readSmallIntFile("/sys/fs/cgroup/memory.current")
	}
	if cgMax == 0 {
		cgMax = readSmallIntFile("/sys/fs/cgroup/memory.max")
	}
	diskFree, _ := core.DiskFree(s.store.Dir())
	diskTotal, _ := core.DiskTotal(s.store.Dir())

	writeJSON(w, http.StatusOK, map[string]any{
		"version":            core.Version,
		"codename":           core.Codename,
		"uptime_sec":         core.UptimeSec(),
		"timezone":           settings.Timezone,
		"max_parallel":       settings.MaxParallel,
		"task_count":         taskCount,
		"enabled_tasks":      enabledTasks,
		"env_count":          envCount,
		"sub_count":          subCount,
		"active_jobs":        s.sched.ActiveHandlesCount(),
		"queue_len":          s.sched.QueueLen(),
		"daemon_rss_bytes":   selfRSSBytes(),
		"cgroup_mem_current": cgCurrent,
		"cgroup_mem_max":     cgMax,
		"disk_free_bytes":    diskFree,
		"disk_total_bytes":   diskTotal,
		"load_avg":           readLoadAvg(),
		"server_time_ms":     core.NowMS(),
	})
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

func (in *taskInput) apply(t *store.Task, loc *time.Location, defSettings store.Settings) error {
	t.Kind = strings.TrimSpace(in.Kind)
	if t.Kind == "" {
		t.Kind = "shell"
	}
	t.Command = strings.TrimSpace(in.Command)
	if (t.Kind == "shell" || t.Kind == "download") && strings.TrimSpace(t.Command) == "" {
		return errors.New("命令或下载 URL 不能为空")
	}
	if t.Kind != "shell" && t.Kind != "download" && t.Kind != "sub" && t.Kind != "s3backup" {
		return fmt.Errorf("不支持的任务类型 %q", t.Kind)
	}
	t.OptionID = strings.TrimSpace(in.OptionID)
	t.SubID = strings.TrimSpace(in.SubID)
	t.Name = strings.TrimSpace(in.Name)
	if t.Name == "" {
		if t.Kind == "s3backup" {
			t.Name = "S3 备份"
		} else {
			t.Name = shortDisplay(t.Command, 28)
		}
	}
	t.Cron = strings.TrimSpace(in.Cron)
	if t.Cron != "" {
		c, err := cron.ParseIn(t.Cron, loc)
		if err != nil {
			return fmt.Errorf("Cron 表达式无效: %w", err)
		}
		if c.Next(time.Now().In(loc)).IsZero() && !c.Reboot && c.Every == 0 {
			return errors.New("Cron 表达式在未来 4 年内没有任何触发时间（请检查日期是否合法）")
		}
	}
	if in.Enabled != nil {
		t.Enabled = *in.Enabled
	}
	if in.Workdir != "" || t.Workdir == "" {
		t.Workdir = strings.TrimSpace(in.Workdir)
	}
	if in.TimeoutSec != 0 {
		t.TimeoutSec = in.TimeoutSec
	} else if t.TimeoutSec == 0 {
		t.TimeoutSec = defSettings.DefaultTimeoutSec
	}
	if t.TimeoutSec < 5 {
		t.TimeoutSec = 5
	}
	if t.TimeoutSec > 86400 {
		t.TimeoutSec = 86400
	}
	if in.MemLimitMB != 0 || t.MemLimitMB == 0 {
		t.MemLimitMB = in.MemLimitMB
	}
	if t.MemLimitMB == 0 {
		t.MemLimitMB = defSettings.DefaultMemMB
	}
	if t.MemLimitMB > 0 && t.MemLimitMB < 8 {
		t.MemLimitMB = 8
	}
	if t.MemLimitMB > 48 {
		t.MemLimitMB = 48 // never allow a single script to hog most of 64MB
	}
	if in.DiskLimitMB != 0 || t.DiskLimitMB == 0 {
		t.DiskLimitMB = in.DiskLimitMB
	}
	if t.DiskLimitMB <= 0 {
		t.DiskLimitMB = defSettings.DefaultDiskLimitMB
	}
	if in.InheritEnv != nil {
		t.InheritEnv = *in.InheritEnv
	}
	if in.EnvAllow != nil {
		t.EnvAllow = in.EnvAllow
	}
	if in.Tags != nil {
		t.Tags = in.Tags
	}
	return nil
}

func shortDisplay(s string, n int) string {
	r := []rune(s)
	if len(r) > n {
		return string(r[:n]) + "…"
	}
	return s
}

func (s *Server) loc() *time.Location {
	tz := "Asia/Shanghai"
	s.store.View(func(d *store.Data) {
		if d.Settings.Timezone != "" {
			tz = d.Settings.Timezone
		}
	})
	if l, err := time.LoadLocation(tz); err == nil {
		return l
	}
	return time.FixedZone("CST", 8*3600)
}

func (s *Server) handleListTasks(w http.ResponseWriter, r *http.Request) {
	var list []*store.Task
	s.store.View(func(d *store.Data) {
		for _, t := range d.Tasks {
			cp := *t
			list = append(list, &cp)
		}
	})
	if list == nil {
		list = []*store.Task{}
	}
	sort.Slice(list, func(i, j int) bool { return list[i].CreatedAt > list[j].CreatedAt })
	writeJSON(w, http.StatusOK, map[string]any{"tasks": list})
}

func (s *Server) handleCreateTask(w http.ResponseWriter, r *http.Request) {
	var in taskInput
	if err := decodeBody(w, r, &in, 256<<10); err != nil {
		writeErr(w, http.StatusBadRequest, "请求体无效: "+err.Error())
		return
	}
	var settings store.Settings
	s.store.View(func(d *store.Data) { settings = d.Settings })
	id := core.NewID("t")
	t := &store.Task{ID: id, Enabled: true, InheritEnv: true, CreatedAt: core.NowMS()}
	if err := in.apply(t, s.loc(), settings); err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	if err := s.store.Update(func(d *store.Data) error {
		d.Tasks[id] = t
		return nil
	}); err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	s.sched.ReloadSchedule()
	writeJSON(w, http.StatusOK, map[string]any{"task": t})
}

func (s *Server) handleUpdateTask(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	var in taskInput
	if err := decodeBody(w, r, &in, 256<<10); err != nil {
		writeErr(w, http.StatusBadRequest, "请求体无效: "+err.Error())
		return
	}
	var settings store.Settings
	s.store.View(func(d *store.Data) { settings = d.Settings })
	var updated *store.Task
	err := s.store.Update(func(d *store.Data) error {
		cur, ok := d.Tasks[id]
		if !ok {
			return errors.New("任务不存在")
		}
		cp := *cur
		// PUT treats form fields as full replacement; Enabled/InheritEnv default to current when omitted.
		if in.Enabled == nil {
			b := cur.Enabled
			in.Enabled = &b
		}
		if in.InheritEnv == nil {
			b := cur.InheritEnv
			in.InheritEnv = &b
		}
		if err := in.apply(&cp, s.loc(), settings); err != nil {
			return err
		}
		cp.ID = id
		cp.CreatedAt = cur.CreatedAt
		cp.LastRunAt = cur.LastRunAt
		cp.LastRunID = cur.LastRunID
		cp.LastStatus = cur.LastStatus
		d.Tasks[id] = &cp
		updated = &cp
		return nil
	})
	if err != nil {
		code := http.StatusInternalServerError
		if strings.Contains(err.Error(), "不存在") || strings.Contains(err.Error(), "Cron") || strings.Contains(err.Error(), "不能为空") {
			code = http.StatusBadRequest
		}
		writeErr(w, code, err.Error())
		return
	}
	s.sched.ReloadSchedule()
	writeJSON(w, http.StatusOK, map[string]any{"task": updated})
}

func (s *Server) handleDeleteTask(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	_ = s.store.Update(func(d *store.Data) error {
		delete(d.Tasks, id)
		return nil
	})
	s.sched.ReloadSchedule()
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (s *Server) handleRunTask(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	runID, err := s.sched.Trigger(id, "manual")
	if err != nil {
		writeErr(w, http.StatusConflict, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "run_id": runID})
}

func (s *Server) handleToggleTask(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	var en bool
	err := s.store.Update(func(d *store.Data) error {
		t, ok := d.Tasks[id]
		if !ok {
			return errors.New("任务不存在")
		}
		t.Enabled = !t.Enabled
		en = t.Enabled
		return nil
	})
	if err != nil {
		writeErr(w, http.StatusNotFound, err.Error())
		return
	}
	s.sched.ReloadSchedule()
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "enabled": en})
}

// --- Runs & logs ---

func (s *Server) handleListRuns(w http.ResponseWriter, r *http.Request) {
	taskFilter := r.URL.Query().Get("task_id")
	limit, _ := strconv.Atoi(r.URL.Query().Get("limit"))
	if limit <= 0 || limit > 500 {
		limit = 60
	}
	var list []*store.Run
	s.store.View(func(d *store.Data) {
		list = topRuns(d.Runs, taskFilter, limit)
	})
	writeJSON(w, http.StatusOK, map[string]any{"runs": list, "active_jobs": s.sched.ActiveHandlesCount(), "queue_len": s.sched.QueueLen()})
}

func (s *Server) handleGetRun(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	var run *store.Run
	s.store.View(func(d *store.Data) {
		if run0, ok := d.Runs[id]; ok {
			cp := *run0
			run = &cp
		}
	})
	if run == nil {
		writeErr(w, http.StatusNotFound, "运行记录不存在")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"run": run})
}

// handleRunLog supports incremental polling:
//   - Without offset param: returns last `tail` bytes (default 64 KiB, max 256 KiB), with offset=next byte position.
//   - With ?offset=N: returns bytes from byte offset N (up to 256 KiB) so UI appends deltas cleanly.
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
			off = 0 // file recreated/truncated -> resend from beginning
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
	resp := map[string]any{
		"text":         string(buf),
		"offset":       endOff,
		"size":         size,
		"status":       run.Status,
		"exit_code":    run.ExitCode,
		"peak_rss_kb":  run.PeakRSSKB,
		"start_offset": start,
		"truncated":    start > 0 && offsetParam == "",
	}
	writeJSON(w, http.StatusOK, resp)
}

func (s *Server) handleStopRun(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if err := s.sched.StopRun(id); err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

// --- Env vars ---

func (s *Server) handleListEnvs(w http.ResponseWriter, r *http.Request) {
	var list []*store.EnvVar
	s.store.View(func(d *store.Data) {
		for _, e := range d.Envs {
			cp := *e
			list = append(list, &cp)
		}
	})
	if list == nil {
		list = []*store.EnvVar{}
	}
	sort.Slice(list, func(i, j int) bool { return list[i].CreatedAt < list[j].CreatedAt })
	writeJSON(w, http.StatusOK, map[string]any{"envs": list})
}

func (s *Server) handleCreateEnv(w http.ResponseWriter, r *http.Request) {
	var e store.EnvVar
	if err := decodeBody(w, r, &e, 256<<10); err != nil {
		writeErr(w, http.StatusBadRequest, "请求格式错误")
		return
	}
	e.Name = strings.TrimSpace(e.Name)
	if !store.ValidEnvName(e.Name) {
		writeErr(w, http.StatusBadRequest, "变量名不合法（仅允许字母、数字、下划线，且不能以数字开头）")
		return
	}
	e.ID = core.NewID("e")
	e.CreatedAt = core.NowMS()
	err := s.store.Update(func(d *store.Data) error {
		for _, old := range d.Envs {
			if old.Name == e.Name {
				return fmt.Errorf("环境变量 %s 已存在（可直接编辑或批量导入覆盖）", e.Name)
			}
		}
		d.Envs[e.ID] = &e
		return nil
	})
	if err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"env": &e})
}

func (s *Server) handleUpdateEnv(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	var in store.EnvVar
	if err := decodeBody(w, r, &in, 256<<10); err != nil {
		writeErr(w, http.StatusBadRequest, "请求格式错误")
		return
	}
	in.Name = strings.TrimSpace(in.Name)
	if !store.ValidEnvName(in.Name) {
		writeErr(w, http.StatusBadRequest, "变量名不合法")
		return
	}
	err := s.store.Update(func(d *store.Data) error {
		cur, ok := d.Envs[id]
		if !ok {
			return errors.New("变量不存在")
		}
		for _, old := range d.Envs {
			if old.ID != id && old.Name == in.Name {
				return fmt.Errorf("变量名 %s 已被占用", in.Name)
			}
		}
		cur.Name = in.Name
		cur.Value = in.Value
		cur.Remark = in.Remark
		cur.Enabled = in.Enabled
		return nil
	})
	if err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (s *Server) handleDeleteEnv(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	_ = s.store.Update(func(d *store.Data) error {
		delete(d.Envs, id)
		return nil
	})
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (s *Server) handleImportEnvs(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Text    string `json:"text"`
		Remark  string `json:"remark"`
		Enabled *bool  `json:"enabled"`
	}
	if err := decodeBody(w, r, &in, 2<<20); err != nil {
		writeErr(w, http.StatusBadRequest, "请求格式错误")
		return
	}
	enabled := true
	if in.Enabled != nil {
		enabled = *in.Enabled
	}
	type kv struct{ name, val string }
	var pairs []kv
	var skipped []string
	lines := strings.Split(in.Text, "\n")
	if len(lines) > 2000 {
		lines = lines[:2000]
	}
	for _, line := range lines {
		line = strings.TrimSpace(strings.TrimSuffix(line, "\r"))
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		line = strings.TrimSpace(strings.TrimPrefix(line, "export "))
		eq := strings.IndexByte(line, '=')
		if eq <= 0 {
			skipped = append(skipped, shortDisplay(line, 40))
			continue
		}
		name := strings.TrimSpace(line[:eq])
		val := strings.TrimSpace(line[eq+1:])
		if len(val) >= 2 && ((val[0] == '\'' && val[len(val)-1] == '\'') || (val[0] == '"' && val[len(val)-1] == '"')) {
			val = val[1 : len(val)-1]
		}
		if !store.ValidEnvName(name) {
			skipped = append(skipped, name)
			continue
		}
		pairs = append(pairs, kv{name, val})
	}
	imported := 0
	_ = s.store.Update(func(d *store.Data) error {
		byName := map[string]*store.EnvVar{}
		for _, e := range d.Envs {
			byName[e.Name] = e
		}
		for _, p := range pairs {
			if old, ok := byName[p.name]; ok {
				old.Value = p.val
				old.Enabled = true
				if in.Remark != "" {
					old.Remark = in.Remark
				}
			} else {
				id := core.NewID("e")
				e := &store.EnvVar{ID: id, Name: p.name, Value: p.val, Remark: in.Remark, Enabled: enabled, CreatedAt: core.NowMS()}
				d.Envs[id] = e
				byName[p.name] = e
			}
			imported++
		}
		return nil
	})
	writeJSON(w, http.StatusOK, map[string]any{"imported": imported, "skipped": skipped})
}

// --- Subscriptions (subscription + linked cron task kept in sync atomically) ---

type subView struct {
	*store.Subscription
	TargetDir string `json:"target_dir"`
}

func subTargetDir(st *store.Store, sub *store.Subscription) string {
	return filepath.Join(st.ScriptDir(), subDirNameSafe(sub.ID))
}

func subDirNameSafe(id string) string {
	return "repo_" + strings.Map(func(r rune) rune {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '_' || r == '-' {
			return r
		}
		return -1
	}, strings.TrimPrefix(id, "sub"))
}

func (s *Server) handleListSubs(w http.ResponseWriter, r *http.Request) {
	var list []subView
	s.store.View(func(d *store.Data) {
		for _, u := range d.Subs {
			cp := *u
			list = append(list, subView{Subscription: &cp, TargetDir: subTargetDir(s.store, &cp)})
		}
	})
	if list == nil {
		list = []subView{}
	}
	sort.Slice(list, func(i, j int) bool { return list[i].Name < list[j].Name })
	writeJSON(w, http.StatusOK, map[string]any{"subs": list})
}

type subInput struct {
	Name    string `json:"name"`
	URL     string `json:"url"`
	Branch  string `json:"branch"`
	Include string `json:"include"`
	Cron    string `json:"cron"`
	Enabled *bool  `json:"enabled"`
	SyncNow *bool  `json:"sync_now"`
}

func (s *Server) upsertSubLinkedTask(d *store.Data, u *store.Subscription) {
	var t *store.Task
	for _, cand := range d.Tasks {
		if cand.Kind == "sub" && cand.SubID == u.ID {
			t = cand
			break
		}
	}
	if t == nil {
		id := core.NewID("t")
		t = &store.Task{ID: id, CreatedAt: core.NowMS(), InheritEnv: false, Kind: "sub"}
		d.Tasks[id] = t
	}
	t.Name = "[订阅] " + u.Name
	t.Kind = "sub"
	t.SubID = u.ID
	t.Command = u.URL
	t.Cron = strings.TrimSpace(u.Cron)
	t.Enabled = u.Enabled
	t.InheritEnv = false
	t.MemLimitMB = 32
	t.TimeoutSec = 300
}

func (s *Server) handleCreateSub(w http.ResponseWriter, r *http.Request) {
	var in subInput
	if err := decodeBody(w, r, &in, 64<<10); err != nil || strings.TrimSpace(in.URL) == "" {
		writeErr(w, http.StatusBadRequest, "订阅 URL 不能为空")
		return
	}
	if in.Cron != "" {
		if _, err := cron.ParseIn(in.Cron, s.loc()); err != nil {
			writeErr(w, http.StatusBadRequest, "订阅 Cron 无效: "+err.Error())
			return
		}
	}
	enabled := true
	if in.Enabled != nil {
		enabled = *in.Enabled
	}
	name := strings.TrimSpace(in.Name)
	if name == "" {
		name = "repo-" + shortDisplay(in.URL, 20)
	}
	u := &store.Subscription{
		ID:      core.NewID("sub"),
		Name:    name,
		URL:     strings.TrimSpace(in.URL),
		Branch:  strings.TrimSpace(in.Branch),
		Include: strings.TrimSpace(in.Include),
		Cron:    strings.TrimSpace(in.Cron),
		Enabled: enabled,
	}
	_ = s.store.Update(func(d *store.Data) error {
		d.Subs[u.ID] = u
		s.upsertSubLinkedTask(d, u)
		return nil
	})
	s.sched.ReloadSchedule()

	var runID string
	if in.SyncNow == nil || *in.SyncNow {
		runID, _ = s.sched.TriggerSubscriptionSync(u.ID)
	}
	writeJSON(w, http.StatusOK, map[string]any{"sub": subView{u, subTargetDir(s.store, u)}, "run_id": runID})
}

func (s *Server) handleUpdateSub(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	var in subInput
	if err := decodeBody(w, r, &in, 64<<10); err != nil || strings.TrimSpace(in.URL) == "" {
		writeErr(w, http.StatusBadRequest, "订阅 URL 不能为空")
		return
	}
	if in.Cron != "" {
		if _, err := cron.ParseIn(in.Cron, s.loc()); err != nil {
			writeErr(w, http.StatusBadRequest, "订阅 Cron 无效: "+err.Error())
			return
		}
	}
	err := s.store.Update(func(d *store.Data) error {
		u, ok := d.Subs[id]
		if !ok {
			return errors.New("订阅不存在")
		}
		u.Name = strings.TrimSpace(in.Name)
		if u.Name == "" {
			u.Name = "repo"
		}
		u.URL = strings.TrimSpace(in.URL)
		u.Branch = strings.TrimSpace(in.Branch)
		u.Include = strings.TrimSpace(in.Include)
		u.Cron = strings.TrimSpace(in.Cron)
		if in.Enabled != nil {
			u.Enabled = *in.Enabled
		}
		s.upsertSubLinkedTask(d, u)
		return nil
	})
	if err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	s.sched.ReloadSchedule()
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (s *Server) handleDeleteSub(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	_ = s.store.Update(func(d *store.Data) error {
		delete(d.Subs, id)
		for tid, t := range d.Tasks {
			if t.Kind == "sub" && t.SubID == id {
				delete(d.Tasks, tid)
			}
		}
		return nil
	})
	s.sched.ReloadSchedule()
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (s *Server) handleSyncSub(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	runID, err := s.sched.TriggerSubscriptionSync(id)
	if err != nil {
		writeErr(w, http.StatusConflict, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "run_id": runID})
}

// --- Script files (sandboxed inside ScriptDir) ---

func (s *Server) handleListFiles(w http.ResponseWriter, r *http.Request) {
	dir := r.URL.Query().Get("dir")
	full, err := s.store.SafeScriptPath(dir)
	if err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	entries, err := os.ReadDir(full)
	if err != nil {
		writeErr(w, http.StatusBadRequest, "目录不存在或不可读: "+err.Error())
		return
	}
	if len(entries) > 500 {
		entries = entries[:500]
	}
	sort.Slice(entries, func(i, j int) bool {
		if entries[i].IsDir() != entries[j].IsDir() {
			return entries[i].IsDir()
		}
		return entries[i].Name() < entries[j].Name()
	})
	type item struct {
		Name    string `json:"name"`
		Path    string `json:"path"`
		Size    int64  `json:"size"`
		IsDir   bool   `json:"is_dir"`
		ModTime int64  `json:"mod_time"`
	}
	out := []item{}
	for _, e := range entries {
		fi, err := e.Info()
		if err != nil {
			continue
		}
		rel, _ := filepath.Rel(s.store.ScriptDir(), filepath.Join(full, e.Name()))
		rel = filepath.ToSlash(rel)
		if dir != "" && rel != "." {
			// filepath.Rel already gives full relative path from ScriptDir.
		}
		out = append(out, item{Name: e.Name(), Path: rel, Size: fi.Size(), IsDir: e.IsDir(), ModTime: fi.ModTime().Unix()})
	}
	writeJSON(w, http.StatusOK, map[string]any{"files": out, "dir": dir})
}

func (s *Server) handleReadFile(w http.ResponseWriter, r *http.Request) {
	p := r.URL.Query().Get("path")
	full, err := s.store.SafeScriptPath(p)
	if err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	fi, err := os.Stat(full)
	if err != nil || fi.IsDir() {
		writeErr(w, http.StatusNotFound, "文件不存在或为目录")
		return
	}
	if fi.Size() > 2<<20 {
		writeErr(w, http.StatusBadRequest, "文件超过 2 MiB 编辑上限，请用脚本分块处理")
		return
	}
	b, err := os.ReadFile(full)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"path": p, "content": string(b), "size": len(b)})
}

func (s *Server) handleWriteFile(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Path    string `json:"path"`
		Content string `json:"content"`
	}
	if err := decodeBody(w, r, &in, 2<<20+1024); err != nil {
		writeErr(w, http.StatusBadRequest, "内容过大（上限 2 MiB）")
		return
	}
	if len(in.Content) > 2<<20 {
		writeErr(w, http.StatusBadRequest, "内容超过 2 MiB 上限")
		return
	}
	full, err := s.store.SafeScriptPath(in.Path)
	if err != nil || full == s.store.ScriptDir() {
		writeErr(w, http.StatusBadRequest, "非法文件路径")
		return
	}
	if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	mode := os.FileMode(0o644)
	if strings.HasSuffix(strings.ToLower(full), ".sh") {
		mode = 0o755
	}
	tmp := full + ".nano_tmp"
	if err := os.WriteFile(tmp, []byte(in.Content), mode); err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	_ = os.Chmod(tmp, mode)
	if err := os.Rename(tmp, full); err != nil {
		_ = os.Remove(tmp)
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (s *Server) handleDeleteFile(w http.ResponseWriter, r *http.Request) {
	p := r.URL.Query().Get("path")
	full, err := s.store.SafeScriptPath(p)
	if err != nil || full == s.store.ScriptDir() {
		writeErr(w, http.StatusBadRequest, "非法路径")
		return
	}
	if err := os.Remove(full); err != nil {
		writeErr(w, http.StatusBadRequest, "删除失败（仅支持删除文件或空目录）: "+err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

// --- Downloader ---

func (s *Server) handleDLParse(w http.ResponseWriter, r *http.Request) {
	var in struct {
		URL string `json:"url"`
	}
	if err := decodeBody(w, r, &in, 64<<10); err != nil || strings.TrimSpace(in.URL) == "" {
		writeErr(w, http.StatusBadRequest, "请提供要解析的视频或文件 URL")
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 30*time.Second)
	defer cancel()
	info, err := s.dl.Parse(ctx, in.URL)
	if err != nil {
		writeErr(w, http.StatusBadGateway, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, info)
}

func (s *Server) handleDLParseGet(w http.ResponseWriter, r *http.Request) {
	raw := r.URL.Query().Get("url")
	if raw == "" {
		writeErr(w, http.StatusBadRequest, "缺少 url 参数")
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 30*time.Second)
	defer cancel()
	info, err := s.dl.Parse(ctx, raw)
	if err != nil {
		writeErr(w, http.StatusBadGateway, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, info)
}

func (s *Server) handleDLStream(w http.ResponseWriter, r *http.Request) {
	raw := r.URL.Query().Get("url")
	optID := r.URL.Query().Get("id")
	if raw == "" {
		writeErr(w, http.StatusBadRequest, "缺少 url 参数")
		return
	}
	// Open upstream with client Range passthrough for single streams.
	ctx := r.Context()
	sp, err := s.dl.OpenStream(ctx, raw, optID, r.Header.Get("Range"))
	if err != nil {
		writeErr(w, http.StatusBadGateway, err.Error())
		return
	}
	defer sp.Close()

	if sp.ContentType != "" {
		w.Header().Set("Content-Type", sp.ContentType)
	}
	if sp.AcceptRanges != "" {
		w.Header().Set("Accept-Ranges", sp.AcceptRanges)
	}
	if sp.ContentRange != "" {
		w.Header().Set("Content-Range", sp.ContentRange)
	}
	if sp.ContentLength >= 0 {
		w.Header().Set("Content-Length", strconv.FormatInt(sp.ContentLength, 10))
	}
	// For attachment downloads, set friendly filename; inline preview omits attachment so <video> works.
	if r.URL.Query().Get("inline") != "1" {
		w.Header().Set("Content-Disposition", dl.ContentDisposition(sp.Filename))
	}
	// Strip referrer policy inheritance for cross-origin player behaviors.
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(sp.StatusCode)

	fw := dl.NewFlushingWriter(w)
	defer fw.Flush()
	if _, err := sp.Stream(ctx, fw); err != nil && !errors.Is(err, context.Canceled) {
		fmt.Fprintf(os.Stderr, "[nano] dl stream ended: %v\n", err)
	}
}

func (s *Server) handleDLSave(w http.ResponseWriter, r *http.Request) {
	var in struct {
		URL   string `json:"url"`
		OptID string `json:"opt_id"`
	}
	if err := decodeBody(w, r, &in, 64<<10); err != nil || strings.TrimSpace(in.URL) == "" {
		writeErr(w, http.StatusBadRequest, "缺少下载 URL")
		return
	}
	runID, err := s.sched.TriggerDownloadNow(in.URL, in.OptID)
	if err != nil {
		writeErr(w, http.StatusConflict, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "run_id": runID})
}

func (s *Server) downloadFilePath(name string) (string, error) {
	if name == "" || name != filepath.Base(name) || strings.Contains(name, "..") || strings.ContainsAny(name, `/\`) || name == ".nano_tmp" {
		return "", errors.New("非法文件名")
	}
	return filepath.Join(s.store.DownloadDir(), name), nil
}

func (s *Server) handleListDownloads(w http.ResponseWriter, r *http.Request) {
	entries, err := os.ReadDir(s.store.DownloadDir())
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	type item struct {
		Name    string `json:"name"`
		Size    int64  `json:"size"`
		ModTime int64  `json:"mod_time"`
		Partial bool   `json:"partial"`
	}
	out := []item{}
	for _, e := range entries {
		if e.IsDir() {
			continue
		}
		fi, err := e.Info()
		if err != nil {
			continue
		}
		out = append(out, item{Name: e.Name(), Size: fi.Size(), ModTime: fi.ModTime().Unix(), Partial: strings.HasSuffix(e.Name(), ".part")})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ModTime > out[j].ModTime })
	free, _ := core.DiskFree(s.store.DownloadDir())
	writeJSON(w, http.StatusOK, map[string]any{"files": out, "disk_free_bytes": free})
}

func (s *Server) handleServeDownload(w http.ResponseWriter, r *http.Request) {
	name := r.URL.Query().Get("name")
	full, err := s.downloadFilePath(name)
	if err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	f, err := os.Open(full)
	if err != nil {
		writeErr(w, http.StatusNotFound, "文件不存在")
		return
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil || fi.IsDir() {
		writeErr(w, http.StatusNotFound, "文件不存在")
		return
	}
	if r.URL.Query().Get("inline") != "1" {
		w.Header().Set("Content-Disposition", dl.ContentDisposition(fi.Name()))
	}
	// http.ServeContent natively handles Range/206 seeking for previewed files.
	http.ServeContent(w, r, fi.Name(), fi.ModTime(), f)
}

func (s *Server) handleDeleteDownload(w http.ResponseWriter, r *http.Request) {
	name := r.URL.Query().Get("name")
	full, err := s.downloadFilePath(name)
	if err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	if err := os.Remove(full); err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

// --- Tools ---

func (s *Server) handleSpeedTest(w http.ResponseWriter, r *http.Request) {
	if !s.speedMu.TryLock() {
		writeErr(w, http.StatusConflict, "已有测速正在进行，请稍候")
		return
	}
	defer s.speedMu.Unlock()
	var in struct {
		DurationSec int `json:"duration_sec"`
	}
	_ = decodeBody(w, r, &in, 4096)
	res, err := tools.SpeedTest(r.Context(), in.DurationSec)
	if err != nil {
		writeErr(w, http.StatusBadGateway, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, res)
}

func (s *Server) handleProbe(w http.ResponseWriter, r *http.Request) {
	target := r.URL.Query().Get("target")
	if target == "" {
		writeErr(w, http.StatusBadRequest, "缺少 target 参数")
		return
	}
	res := tools.Probe(r.Context(), target)
	writeJSON(w, http.StatusOK, res)
}

// --- Public tunnel & Web Terminal ---

func (s *Server) handleTunnelStatus(w http.ResponseWriter, r *http.Request) {
	if s.tun == nil {
		writeJSON(w, http.StatusOK, map[string]any{"enabled": false, "running": false})
		return
	}
	writeJSON(w, http.StatusOK, s.tun.Status())
}

func (s *Server) handleTunnelStart(w http.ResponseWriter, r *http.Request) {
	if s.tun == nil {
		writeErr(w, http.StatusServiceUnavailable, "tunnel manager unavailable")
		return
	}
	var in tunnel.Config
	if err := decodeBody(w, r, &in, 32<<10); err != nil {
		writeErr(w, http.StatusBadRequest, "请求格式错误")
		return
	}
	if err := s.tun.Start(in); err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, s.tun.Status())
}

func (s *Server) handleTunnelStop(w http.ResponseWriter, r *http.Request) {
	if s.tun != nil {
		s.tun.Stop()
		writeJSON(w, http.StatusOK, s.tun.Status())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"enabled": false, "running": false})
}

func (s *Server) handleTerminalExec(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Command    string `json:"command"`
		Cwd        string `json:"cwd"`
		TimeoutSec int    `json:"timeout_sec"`
	}
	if err := decodeBody(w, r, &in, 128<<10); err != nil || strings.TrimSpace(in.Command) == "" {
		writeErr(w, http.StatusBadRequest, "命令不能为空")
		return
	}
	runID, err := s.sched.RunTerminalCommand(in.Command, in.Cwd, in.TimeoutSec)
	if err != nil {
		writeErr(w, http.StatusConflict, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"run_id": runID, "cwd": in.Cwd})
}

// --- Backup & settings ---

func (s *Server) handleBackup(w http.ResponseWriter, r *http.Request) {
	b, err := s.store.SnapshotJSON()
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	fname := "nano-backup-" + time.Now().Format("20060102-150405") + ".json"
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Content-Disposition", fmt.Sprintf(`attachment; filename="%s"`, fname))
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(b)
}

func (s *Server) handleRestore(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, 16<<20)
	defer r.Body.Close()
	b, err := io.ReadAll(r.Body)
	if err != nil {
		writeErr(w, http.StatusBadRequest, "备份文件过大或读取失败")
		return
	}
	if err := s.store.RestoreJSON(b); err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	s.sched.ReloadSchedule()
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

// Settings endpoints (timezone, limits, cookies, notification webhook) piggyback on store.Update safely.
func (s *Server) handleGetBackupTarget(w http.ResponseWriter, r *http.Request) {
	tgt, err := s3.LoadTarget(s.store.Dir())
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "读取备份目标失败: "+err.Error())
		return
	}
	if tgt == nil {
		writeJSON(w, http.StatusOK, map[string]any{"configured": false, "target": nil})
		return
	}
	m := tgt.Masked()
	writeJSON(w, http.StatusOK, map[string]any{"configured": true, "target": m})
}

func (s *Server) handlePutBackupTarget(w http.ResponseWriter, r *http.Request) {
	var in s3.Target
	if err := decodeBody(w, r, &in, 64<<10); err != nil {
		writeErr(w, http.StatusBadRequest, "请求体无效: "+err.Error())
		return
	}
	// If the secret key is masked or empty, keep the previously saved one so the
	// UI can edit endpoint/bucket without retyping the secret every time.
	existing, err := s3.LoadTarget(s.store.Dir())
	if err == nil && existing != nil {
		if in.SecretKey == "" || strings.Contains(in.SecretKey, "****") {
			in.SecretKey = existing.SecretKey
		}
		if in.AccessKey == "" || strings.Contains(in.AccessKey, "****") {
			in.AccessKey = existing.AccessKey
		}
		if in.EncryptKey == "" || strings.Contains(in.EncryptKey, "****") {
			in.EncryptKey = existing.EncryptKey
		}
	}
	if err := s3.SaveTarget(s.store.Dir(), &in); err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	m := in.Masked()
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "target": m})
}

// handleRunS3Backup triggers an immediate off-site backup. It reuses (or creates)
// a single dedicated built-in `s3backup` task so the run gets full Cron/queue/log
// history/sandbox/notifications integration without duplicating any machinery.
func (s *Server) handleRunS3Backup(w http.ResponseWriter, r *http.Request) {
	if tgt, err := s3.LoadTarget(s.store.Dir()); err != nil || tgt == nil {
		writeErr(w, http.StatusBadRequest, "请先配置 S3 备份目标（PUT /api/backup/target）")
		return
	}
	taskID := ""
	s.store.View(func(d *store.Data) {
		for id, t := range d.Tasks {
			if t.Kind == "s3backup" {
				taskID = id
				break
			}
		}
	})
	if taskID == "" {
		taskID = core.NewID("t")
		t := &store.Task{
			ID: taskID, Name: "S3 对象存储备份", Kind: "s3backup",
			Enabled: true, InheritEnv: false, CreatedAt: core.NowMS(),
		}
		if err := s.store.Update(func(d *store.Data) error {
			d.Tasks[taskID] = t
			return nil
		}); err != nil {
			writeErr(w, http.StatusInternalServerError, err.Error())
			return
		}
		s.sched.ReloadSchedule()
	}
	runID, err := s.sched.Trigger(taskID, "manual")
	if err != nil {
		writeErr(w, http.StatusConflict, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "run_id": runID, "task_id": taskID})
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
	_ = s.store.Update(func(d *store.Data) error {
		cur := d.Settings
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
		cur.DownloadProxy = strings.TrimSpace(in.DownloadProxy)
		d.Settings = cur
		return nil
	})
	s.sched.ReloadSchedule()
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}
