//go:build !panel_tasks && !panel_media && !panel_vault && !panel_studio

package web

import (
	"fmt"
	"io"
	"nano/internal/core"
	"nano/internal/ddns"
	"nano/internal/i18n"
	"nano/internal/monitor"
	"nano/internal/s3"
	"nano/internal/store"
	"nano/internal/tools"
	"nano/internal/tunnel"
	"net/http"
	"strings"
	"sync"
	"time"
)

type toolsState struct {
	monMu  sync.Mutex
	mon    *monitor.Manager
	ddnsMu sync.Mutex
	ddns   *ddns.Manager
}

func (s *Server) ts() *toolsState {
	s.toolsMu.Lock()
	defer s.toolsMu.Unlock()
	if s.toolsHold == nil {
		s.toolsHold = &toolsState{}
	}
	return s.toolsHold.(*toolsState)
}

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

func localizeTunnelStatus(lang string, st tunnel.Status) tunnel.Status {
	if i18n.IsEN(lang) && st.LastError != "" {
		st.LastError = i18n.Translate(lang, st.LastError)
	}
	return st
}

func (s *Server) handleTunnelStatus(w http.ResponseWriter, r *http.Request) {
	if s.tun == nil {
		writeJSON(w, http.StatusOK, map[string]any{"enabled": false, "running": false})
		return
	}
	writeJSON(w, http.StatusOK, localizeTunnelStatus(s.reqLang(r), s.tun.Status()))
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
	writeJSON(w, http.StatusOK, localizeTunnelStatus(s.reqLang(r), s.tun.Status()))
}

func (s *Server) handleTunnelStop(w http.ResponseWriter, r *http.Request) {
	if s.tun != nil {
		s.tun.Stop()
		writeJSON(w, http.StatusOK, localizeTunnelStatus(s.reqLang(r), s.tun.Status()))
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
	sc := s.scheduler()
	if sc == nil {
		writeErr(w, http.StatusServiceUnavailable, "当前为独立工具面板，网页终端需要切到「全功能面板」运行")
		return
	}
	runID, err := sc.RunTerminalCommand(in.Command, in.Cwd, in.TimeoutSec)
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
	if sc := s.scheduler(); sc != nil {
		sc.ReloadSchedule()
	}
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
		if sc := s.scheduler(); sc != nil {
			sc.ReloadSchedule()
		}
	}
	sc := s.scheduler()
	if sc == nil {
		writeErr(w, http.StatusServiceUnavailable, "当前为独立工具面板，立即触发 S3 备份任务需要切到「全功能面板」")
		return
	}
	runID, err := sc.Trigger(taskID, "manual")
	if err != nil {
		writeErr(w, http.StatusConflict, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "run_id": runID, "task_id": taskID})
}

func (s *Server) registerOpsSuiteRoutes(mux *http.ServeMux) {
	mux.HandleFunc("GET /api/tunnel", s.handleTunnelStatus)
	mux.HandleFunc("POST /api/tunnel/start", s.handleTunnelStart)
	mux.HandleFunc("POST /api/tunnel/stop", s.handleTunnelStop)
	mux.HandleFunc("POST /api/terminal", s.handleTerminalExec)
	_ = s.ts()
	mux.HandleFunc("POST /api/tools/speed", s.handleSpeedTest)
	mux.HandleFunc("GET /api/tools/probe", s.handleProbe)
	mux.HandleFunc("GET /api/backup", s.handleBackup)
	mux.HandleFunc("POST /api/backup/restore", s.handleRestore)
	mux.HandleFunc("GET /api/backup/target", s.handleGetBackupTarget)
	mux.HandleFunc("PUT /api/backup/target", s.handlePutBackupTarget)
	mux.HandleFunc("POST /api/backup/s3/run", s.handleRunS3Backup)
	s.registerMonitorRoutes(mux)
	s.registerDDNSRoutes(mux)
	s.registerDiagRoutes(mux)
	s.registerOpsExtrasRoutes(mux)
}
