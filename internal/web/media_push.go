//go:build !panel_tasks && !panel_tools && !panel_vault && !panel_ops && !panel_studio

package web

import (
	"context"
	"fmt"
	"net/http"
	"sort"
	"strings"
	"sync"
	"time"

	"nano/internal/core"
	"nano/internal/dl"
	"nano/internal/i18n"
	"nano/internal/s3"
)

type pushJob struct {
	ID         string `json:"id"`
	URL        string `json:"url"`
	OptID      string `json:"opt_id"`
	TargetKind string `json:"target_kind"` // webdav | s3
	Target     string `json:"target,omitempty"`
	Filename   string `json:"filename,omitempty"`
	Status     string `json:"status"` // running | success | failed
	Bytes      int64  `json:"bytes"`
	Elapsed    string `json:"elapsed,omitempty"`
	Error      string `json:"error,omitempty"`
	StartedAt  int64  `json:"started_at"`
}

var pushJobsState struct {
	mu   sync.Mutex
	jobs map[string]*pushJob
}

func (s *Server) registerMediaPushRoutes(mux *http.ServeMux) {
	mux.HandleFunc("GET /api/dl/webdav", s.handleGetWebDAV)
	mux.HandleFunc("PUT /api/dl/webdav", s.handlePutWebDAV)
	mux.HandleFunc("POST /api/dl/push", s.handleDLPush)
	mux.HandleFunc("GET /api/dl/push/jobs", s.handleListPushJobs)
}

func (s *Server) handleGetWebDAV(w http.ResponseWriter, r *http.Request) {
	cfg, err := dl.LoadWebDAVConfig(s.store.Dir())
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	if cfg == nil {
		writeJSON(w, http.StatusOK, map[string]any{"configured": false, "config": nil})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"configured": true, "config": cfg.Masked()})
}

func (s *Server) handlePutWebDAV(w http.ResponseWriter, r *http.Request) {
	var in dl.WebDAVConfig
	if err := decodeBody(w, r, &in, 32<<10); err != nil {
		writeErr(w, http.StatusBadRequest, "请求格式错误")
		return
	}
	if existing, err := dl.LoadWebDAVConfig(s.store.Dir()); err == nil && existing != nil {
		if in.Password == "" || strings.Contains(in.Password, "****") {
			in.Password = existing.Password
		}
	}
	if err := dl.SaveWebDAVConfig(s.store.Dir(), &in); err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "config": in.Masked()})
}

func (s *Server) handleDLPush(w http.ResponseWriter, r *http.Request) {
	d := s.downloader()
	if d == nil {
		writeErr(w, http.StatusServiceUnavailable, "媒体服务未初始化")
		return
	}
	var in struct {
		URL      string `json:"url"`
		OptID    string `json:"opt_id"`
		Target   string `json:"target"` // webdav | s3
		Filename string `json:"filename"`
	}
	if err := decodeBody(w, r, &in, 64<<10); err != nil || strings.TrimSpace(in.URL) == "" {
		writeErr(w, http.StatusBadRequest, "缺少下载 URL")
		return
	}
	if in.Target == "" {
		in.Target = "webdav"
	}
	if in.Target != "webdav" && in.Target != "s3" {
		writeErr(w, http.StatusBadRequest, "target 仅支持 webdav 或 s3")
		return
	}

	var davCfg *dl.WebDAVConfig
	var s3Tgt *s3.Target
	var err error
	if in.Target == "webdav" {
		davCfg, err = dl.LoadWebDAVConfig(s.store.Dir())
		if err != nil || davCfg == nil {
			writeErr(w, http.StatusBadRequest, "请先配置 WebDAV 目标地址（PUT /api/dl/webdav）")
			return
		}
	} else {
		s3Tgt, err = s3.LoadTarget(s.store.Dir())
		if err != nil || s3Tgt == nil {
			writeErr(w, http.StatusBadRequest, "请先配置 S3/R2/B2 目标（PUT /api/backup/target）")
			return
		}
	}

	pushJobsState.mu.Lock()
	if pushJobsState.jobs == nil {
		pushJobsState.jobs = map[string]*pushJob{}
	}
	running := 0
	for _, j := range pushJobsState.jobs {
		if j.Status == "running" {
			running++
		}
	}
	if running >= 2 {
		pushJobsState.mu.Unlock()
		writeErr(w, http.StatusConflict, "同时最多运行 2 个零盘搬运任务（64 MiB 内存保护）")
		return
	}
	// Prune old completed jobs beyond 16.
	if len(pushJobsState.jobs) >= 16 {
		var oldestID string
		var oldestTS int64
		for id, j := range pushJobsState.jobs {
			if j.Status != "running" && (oldestID == "" || j.StartedAt < oldestTS) {
				oldestID, oldestTS = id, j.StartedAt
			}
		}
		if oldestID != "" {
			delete(pushJobsState.jobs, oldestID)
		}
	}
	job := &pushJob{
		ID:         core.NewID("push"),
		URL:        strings.TrimSpace(in.URL),
		OptID:      strings.TrimSpace(in.OptID),
		TargetKind: in.Target,
		Filename:   strings.TrimSpace(in.Filename),
		Status:     "running",
		StartedAt:  time.Now().Unix(),
	}
	pushJobsState.jobs[job.ID] = job
	pushJobsState.mu.Unlock()

	go func(j *pushJob) {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Minute)
		defer cancel()
		var res *dl.PushResult
		var perr error
		if j.TargetKind == "webdav" {
			res, perr = d.PushWebDAV(ctx, j.URL, j.OptID, *davCfg, j.Filename, nil)
		} else {
			res, perr = d.PushS3(ctx, j.URL, j.OptID, *s3Tgt, j.Filename, 0, nil)
		}
		pushJobsState.mu.Lock()
		defer pushJobsState.mu.Unlock()
		if perr != nil {
			j.Status = "failed"
			j.Error = fmt.Sprintf("%v", perr)
			return
		}
		j.Status = "success"
		j.Target = res.Target
		j.Filename = res.Filename
		j.Bytes = res.Bytes
		j.Elapsed = res.Elapsed
	}(job)

	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "job": job})
}

func (s *Server) handleListPushJobs(w http.ResponseWriter, r *http.Request) {
	lang := s.reqLang(r)
	pushJobsState.mu.Lock()
	out := make([]pushJob, 0, len(pushJobsState.jobs))
	for _, j := range pushJobsState.jobs {
		cp := *j
		if i18n.IsEN(lang) && cp.Error != "" {
			cp.Error = i18n.Translate(lang, cp.Error)
		}
		out = append(out, cp)
	}
	pushJobsState.mu.Unlock()
	sort.Slice(out, func(i, j int) bool { return out[i].StartedAt > out[j].StartedAt })
	writeJSON(w, http.StatusOK, map[string]any{"jobs": out})
}
