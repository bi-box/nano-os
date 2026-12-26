//go:build !panel_media && !panel_tools && !panel_vault && !panel_ops && !panel_studio

package web

import (
	"errors"
	"fmt"
	"nano/internal/core"
	"nano/internal/cron"
	"nano/internal/store"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"
)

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
	s.scheduler().ReloadSchedule()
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
	s.scheduler().ReloadSchedule()
	writeJSON(w, http.StatusOK, map[string]any{"task": updated})
}

func (s *Server) handleDeleteTask(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	_ = s.store.Update(func(d *store.Data) error {
		delete(d.Tasks, id)
		return nil
	})
	s.scheduler().ReloadSchedule()
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (s *Server) handleRunTask(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	runID, err := s.scheduler().Trigger(id, "manual")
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
	s.scheduler().ReloadSchedule()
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
	writeJSON(w, http.StatusOK, map[string]any{"runs": list, "active_jobs": s.scheduler().ActiveHandlesCount(), "queue_len": s.scheduler().QueueLen()})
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
func (s *Server) handleStopRun(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if err := s.scheduler().StopRun(id); err != nil {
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
	s.scheduler().ReloadSchedule()

	var runID string
	if in.SyncNow == nil || *in.SyncNow {
		runID, _ = s.scheduler().TriggerSubscriptionSync(u.ID)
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
	s.scheduler().ReloadSchedule()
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
	s.scheduler().ReloadSchedule()
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (s *Server) handleSyncSub(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	runID, err := s.scheduler().TriggerSubscriptionSync(id)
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

func (s *Server) registerTasksRoutes(mux *http.ServeMux) {
	mux.HandleFunc("GET /api/tasks", s.handleListTasks)
	mux.HandleFunc("POST /api/tasks", s.handleCreateTask)
	mux.HandleFunc("PUT /api/tasks/{id}", s.handleUpdateTask)
	mux.HandleFunc("DELETE /api/tasks/{id}", s.handleDeleteTask)
	mux.HandleFunc("POST /api/tasks/{id}/run", s.handleRunTask)
	mux.HandleFunc("POST /api/tasks/{id}/toggle", s.handleToggleTask)
	mux.HandleFunc("GET /api/runs", s.handleListRuns)
	mux.HandleFunc("GET /api/runs/{id}", s.handleGetRun)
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
}
