package store

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"hash/fnv"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"

	"nano/internal/core"
)

type Task struct {
	ID          string   `json:"id"`
	Name        string   `json:"name"`
	Kind        string   `json:"kind,omitempty"` // shell (default), download, sub
	Command     string   `json:"command"`        // shell command, or download URL
	OptionID    string   `json:"option_id,omitempty"`
	SubID       string   `json:"sub_id,omitempty"`
	Cron        string   `json:"cron"` // empty = manual only
	Enabled     bool     `json:"enabled"`
	Workdir     string   `json:"workdir,omitempty"`
	TimeoutSec  int      `json:"timeout_sec"`
	MemLimitMB  int      `json:"mem_limit_mb"`
	DiskLimitMB int      `json:"disk_limit_mb"`
	InheritEnv  bool     `json:"inherit_env"`
	EnvAllow    []string `json:"env_allow,omitempty"`
	Tags        []string `json:"tags,omitempty"`
	LastRunAt   int64    `json:"last_run_at,omitempty"`
	NextRunAt   int64    `json:"next_run_at,omitempty"`
	LastStatus  string   `json:"last_status,omitempty"`
	LastRunID   string   `json:"last_run_id,omitempty"`
	CreatedAt   int64    `json:"created_at"`
}

type EnvVar struct {
	ID        string `json:"id"`
	Name      string `json:"name"`
	Value     string `json:"value"`
	Remark    string `json:"remark,omitempty"`
	Enabled   bool   `json:"enabled"`
	CreatedAt int64  `json:"created_at"`
}

type Run struct {
	ID            string `json:"id"`
	TaskID        string `json:"task_id"`
	TaskName      string `json:"task_name"`
	Kind          string `json:"kind,omitempty"`
	OptionID      string `json:"option_id,omitempty"`
	SubID         string `json:"sub_id,omitempty"`
	Workdir       string `json:"workdir,omitempty"`
	TimeoutSec    int    `json:"timeout_sec,omitempty"`
	Command       string `json:"command"`
	Trigger       string `json:"trigger"`    // manual, cron, api, sub, task
	Status        string `json:"status"`     // queued, running, success, failed, stopped, oom_killed, timeout, interrupted
	StartedAt     int64  `json:"started_at"` // creation time for queue tracking
	StartedExecAt int64  `json:"started_exec_at,omitempty"`
	EndedAt       int64  `json:"ended_at,omitempty"`
	ExitCode      int    `json:"exit_code"`
	DurationMS    int64  `json:"duration_ms,omitempty"`
	PeakRSSKB     uint64 `json:"peak_rss_kb,omitempty"`
	LogSize       int64  `json:"log_size"`
	Message       string `json:"message,omitempty"`
}

type Subscription struct {
	ID          string `json:"id"`
	Name        string `json:"name"`
	URL         string `json:"url"`
	Branch      string `json:"branch,omitempty"`
	Include     string `json:"include,omitempty"` // regex of relative file path
	Cron        string `json:"cron,omitempty"`
	Enabled     bool   `json:"enabled"`
	LastSyncAt  int64  `json:"last_sync_at,omitempty"`
	LastStatus  string `json:"last_status,omitempty"`
	LastMessage string `json:"last_message,omitempty"`
}

type Settings struct {
	Lang               string `json:"lang,omitempty"` // "", "zh", or "en"
	Timezone           string `json:"timezone"`
	MaxParallel        int    `json:"max_parallel"`
	DefaultMemMB       int    `json:"default_mem_mb"`
	DefaultTimeoutSec  int    `json:"default_timeout_sec"`
	DefaultDiskLimitMB int    `json:"default_disk_limit_mb"`
	MaxLogKB           int    `json:"max_log_kb"`
	KeepRunsPerTask    int    `json:"keep_runs_per_task"`
	MinFreeDiskMB      int    `json:"min_free_disk_mb"` // for downloads/subscriptions; shell jobs use 32MB hard floor
	NotifyURL          string `json:"notify_url,omitempty"`
	NotifyOnFailure    bool   `json:"notify_on_failure"`
	NotifyOnSuccess    bool   `json:"notify_on_success"`
	BilibiliCookie     string `json:"bilibili_cookie,omitempty"`
	YouTubeCookie      string `json:"youtube_cookie,omitempty"`
	YouTubePoToken     string `json:"youtube_potoken,omitempty"`
	InstagramCookie    string `json:"instagram_cookie,omitempty"`
	TwitterCookie      string `json:"twitter_cookie,omitempty"`
	DouyinCookie       string `json:"douyin_cookie,omitempty"`
	DownloadProxy      string `json:"download_proxy,omitempty"`
}

func DefaultSettings() Settings {
	return Settings{
		Timezone:           "Asia/Shanghai",
		MaxParallel:        1,
		DefaultMemMB:       24,
		DefaultTimeoutSec:  600,
		DefaultDiskLimitMB: 512,
		MaxLogKB:           2048,
		KeepRunsPerTask:    30,
		MinFreeDiskMB:      128,
		NotifyOnFailure:    true,
	}
}

type Data struct {
	Tasks    map[string]*Task         `json:"tasks"`
	Envs     map[string]*EnvVar       `json:"envs"`
	Runs     map[string]*Run          `json:"runs"`
	Subs     map[string]*Subscription `json:"subs"`
	Settings Settings                 `json:"settings"`
}

type Store struct {
	mu         sync.RWMutex
	dir        string
	path       string
	data       Data
	envHash    uint64    // content hash of the last-written env.sh; avoids redundant disk writes/dirty pages
	envWritten bool      // distinguishes "never written" from a legitimate zero hash
	countsPool sync.Pool // reusable task->count maps for pruneRunsLocked (steady-state zero allocs)
}

var safeIDRe = regexp.MustCompile(`^[A-Za-z0-9_-]+$`)

func Open(dir string) (*Store, error) {
	abs, err := filepath.Abs(dir)
	if err != nil {
		return nil, err
	}
	for _, sub := range []string{"", "logs", "scripts", "tmp", "downloads"} {
		if err := os.MkdirAll(filepath.Join(abs, sub), 0o700); err != nil {
			return nil, fmt.Errorf("mkdir data dir: %w", err)
		}
	}
	s := &Store{dir: abs, path: filepath.Join(abs, "state.json")}
	b, err := os.ReadFile(s.path)
	switch {
	case err == nil:
		if err := json.Unmarshal(b, &s.data); err != nil {
			// Keep corrupt file aside for forensics; never lose it silently.
			_ = os.Rename(s.path, s.path+".corrupt."+fmt.Sprint(time.Now().Unix()))
			s.data = defaultData()
		}
	case errors.Is(err, os.ErrNotExist):
		s.data = defaultData()
	default:
		return nil, err
	}
	s.normalizeLocked()
	// Recover interrupted runs BEFORE pruning: pruneRuns skips status running/queued,
	// so crash leftovers must be marked interrupted first or nothing gets pruned.
	changed := s.recoverInterruptedLocked()
	pruned := s.pruneRunsLocked()
	for _, p := range pruned {
		_ = os.Remove(p)
	}
	if len(pruned) > 0 {
		changed = true
	}
	// Clean dedicated tmp dir on boot (crash leftovers). Everything inside s.dir/tmp belongs to nano.
	if entries, err := os.ReadDir(s.TmpDir()); err == nil {
		for _, e := range entries {
			_ = os.RemoveAll(filepath.Join(s.TmpDir(), e.Name()))
		}
	}
	s.cleanupOrphanLogsLocked()
	if changed || len(b) == 0 {
		if err := s.saveLocked(); err != nil {
			return nil, err
		}
	}
	core.FadviseDontNeed(s.path)
	return s, nil
}

func defaultData() Data {
	d := Data{
		Tasks:    map[string]*Task{},
		Envs:     map[string]*EnvVar{},
		Runs:     map[string]*Run{},
		Subs:     map[string]*Subscription{},
		Settings: DefaultSettings(),
	}
	return d
}

func (s *Store) normalizeLocked() {
	d := &s.data
	if d.Tasks == nil {
		d.Tasks = map[string]*Task{}
	}
	if d.Envs == nil {
		d.Envs = map[string]*EnvVar{}
	}
	if d.Runs == nil {
		d.Runs = map[string]*Run{}
	}
	if d.Subs == nil {
		d.Subs = map[string]*Subscription{}
	}
	def := DefaultSettings()
	if d.Settings.Timezone == "" {
		d.Settings.Timezone = def.Timezone
	}
	if d.Settings.MaxParallel <= 0 {
		d.Settings.MaxParallel = def.MaxParallel
	}
	if d.Settings.MaxParallel > 8 {
		d.Settings.MaxParallel = 8
	}
	if d.Settings.DefaultMemMB <= 0 {
		d.Settings.DefaultMemMB = def.DefaultMemMB
	}
	if d.Settings.DefaultTimeoutSec <= 0 {
		d.Settings.DefaultTimeoutSec = def.DefaultTimeoutSec
	}
	if d.Settings.DefaultDiskLimitMB <= 0 {
		d.Settings.DefaultDiskLimitMB = def.DefaultDiskLimitMB
	}
	if d.Settings.MaxLogKB <= 0 {
		d.Settings.MaxLogKB = def.MaxLogKB
	}
	if d.Settings.KeepRunsPerTask <= 0 {
		d.Settings.KeepRunsPerTask = def.KeepRunsPerTask
	}
	if d.Settings.MinFreeDiskMB <= 0 {
		d.Settings.MinFreeDiskMB = def.MinFreeDiskMB
	}
}

func (s *Store) recoverInterruptedLocked() bool {
	changed := false
	now := time.Now().UnixMilli()
	for _, r := range s.data.Runs {
		if r.Status == "running" || r.Status == "queued" {
			r.Status = "interrupted"
			r.EndedAt = now
			r.ExitCode = -1
			r.Message = "daemon restarted; unfinished run marked interrupted"
			changed = true
		}
	}
	return changed
}

func (s *Store) cleanupOrphanLogsLocked() {
	valid := map[string]bool{}
	for id := range s.data.Runs {
		valid[id+".log"] = true
	}
	if entries, err := os.ReadDir(s.LogDir()); err == nil {
		for _, e := range entries {
			if e.IsDir() {
				continue
			}
			if strings.HasSuffix(e.Name(), ".log") && !valid[e.Name()] {
				_ = os.Remove(filepath.Join(s.LogDir(), e.Name()))
			}
		}
	}
}

func (s *Store) Dir() string           { return s.dir }
func (s *Store) LogDir() string        { return filepath.Join(s.dir, "logs") }
func (s *Store) ScriptDir() string     { return filepath.Join(s.dir, "scripts") }
func (s *Store) TmpDir() string        { return filepath.Join(s.dir, "tmp") }
func (s *Store) DownloadDir() string   { return filepath.Join(s.dir, "downloads") }
func (s *Store) EnvScriptPath() string { return filepath.Join(s.dir, "env.sh") }

func (s *Store) LogPath(runID string) string {
	if !safeIDRe.MatchString(runID) {
		return filepath.Join(s.LogDir(), "invalid.log")
	}
	return filepath.Join(s.LogDir(), runID+".log")
}

// View runs fn under a read lock. fn must not mutate d.
func (s *Store) View(fn func(*Data)) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	fn(&s.data)
}

// Update runs fn under exclusive lock and atomically persists the result on success.
func (s *Store) Update(fn func(*Data) error) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	var removedLogs []string
	if err := fn(&s.data); err != nil {
		return err
	}
	s.normalizeLocked()
	removedLogs = s.pruneRunsLocked()
	if err := s.saveLocked(); err != nil {
		return err
	}
	for _, p := range removedLogs {
		_ = os.Remove(p)
	}
	_ = s.WriteEnvScriptLocked()
	return nil
}

// saveLocked streams the JSON snapshot through a bounded buffer straight to disk.
// On a 64 MiB box this avoids allocating a full state-sized []byte on every update,
// keeping the transient heap peak O(buffer) instead of O(state.json) as Runs grow.
func (s *Store) saveLocked() error {
	tmp := s.path + ".tmp"
	f, err := os.OpenFile(tmp, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		return err
	}
	bw := bufio.NewWriterSize(f, 32*1024)
	encErr := json.NewEncoder(bw).Encode(&s.data)
	var werr error
	if encErr == nil {
		werr = bw.Flush()
	}
	if werr == nil {
		werr = f.Sync()
	}
	cerr := f.Close()
	_ = os.Chmod(tmp, 0o600)
	if encErr != nil {
		_ = os.Remove(tmp)
		return encErr
	}
	if werr != nil {
		_ = os.Remove(tmp)
		return werr
	}
	if cerr != nil {
		_ = os.Remove(tmp)
		return cerr
	}
	if err := os.Rename(tmp, s.path); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	return nil
}

// pruneRunsLocked removes run records beyond KeepRunsPerTask per task and the
// global ceiling. Most Update calls have nothing to prune, so it does a cheap
// counting pass first and allocates zero slices/maps for items in the common case.
// pruneTaskKey groups ad-hoc web terminal runs under one pseudo task ID: each
// terminal command gets a unique timestamp TaskID, which would otherwise defeat
// per-task pruning and accumulate thousands of runs in memory and state.json.
func pruneTaskKey(tid string) string {
	if strings.HasPrefix(tid, "terminal:") {
		return "__terminal__"
	}
	return tid
}

func (s *Store) pruneRunsLocked() []string {
	const globalCap = 200
	keepPerTask := s.data.Settings.KeepRunsPerTask
	if keepPerTask <= 0 {
		keepPerTask = 30
	}
	// Pigeonhole: if total runs fit within one task's allowance, no task can exceed it.
	if len(s.data.Runs) <= keepPerTask && len(s.data.Runs) <= globalCap {
		return nil
	}

	counts, ok := s.countsPool.Get().(map[string]int)
	if !ok || counts == nil {
		counts = make(map[string]int, 128)
	}
	defer func() {
		clear(counts)
		s.countsPool.Put(counts)
	}()
	var overTasks map[string]bool
	overGlobal := len(s.data.Runs) > globalCap
	for _, r := range s.data.Runs {
		key := pruneTaskKey(r.TaskID)
		n := counts[key] + 1
		counts[key] = n
		if n > keepPerTask {
			if overTasks == nil {
				overTasks = make(map[string]bool, 8)
			}
			overTasks[key] = true
		}
	}
	if len(overTasks) == 0 && !overGlobal {
		return nil
	}

	type item struct {
		id string
		st int64
	}
	var removed map[string]bool
	removeRun := func(id string) {
		r := s.data.Runs[id]
		if r == nil || r.Status == "running" || r.Status == "queued" {
			return
		}
		delete(s.data.Runs, id)
		if removed == nil {
			removed = make(map[string]bool)
		}
		removed[id] = true
	}

	// Only materialize slices for tasks that actually exceed keepPerTask.
	byTask := map[string][]item{}
	var all []item
	if overGlobal {
		all = make([]item, 0, len(s.data.Runs))
	}
	for id, r := range s.data.Runs {
		key := pruneTaskKey(r.TaskID)
		if overTasks[key] {
			byTask[key] = append(byTask[key], item{id, r.StartedAt})
		}
		if overGlobal {
			all = append(all, item{id, r.StartedAt})
		}
	}
	for _, list := range byTask {
		sort.Slice(list, func(i, j int) bool { return list[i].st > list[j].st })
		for _, it := range list[keepPerTask:] {
			removeRun(it.id)
		}
	}
	if overGlobal {
		sort.Slice(all, func(i, j int) bool { return all[i].st > all[j].st })
		for _, it := range all[globalCap:] {
			removeRun(it.id)
		}
	}
	if len(removed) == 0 {
		return nil
	}
	toRemove := make([]string, 0, len(removed))
	for id := range removed {
		toRemove = append(toRemove, s.LogPath(id))
	}
	return toRemove
}

// envScriptHashLocked computes an order-independent content hash of what env.sh would contain.
// A sum of per-entry FNV hashes is commutative, so Go's randomized map iteration cannot cause false misses.
func (s *Store) envScriptHashLocked() uint64 {
	var sum uint64
	for _, e := range s.data.Envs {
		if !e.Enabled || !ValidEnvName(e.Name) {
			continue
		}
		esc := strings.ReplaceAll(e.Value, "'", "'\\''")
		h := fnv.New64a()
		_, _ = h.Write([]byte(e.Name))
		_, _ = h.Write([]byte{0})
		_, _ = h.Write([]byte(esc))
		sum += h.Sum64()
	}
	return sum
}

// WriteEnvScriptLocked writes data/env.sh with shell-escaped values for convenient `source`.
// It skips the write (and its dirty page) when the rendered content is unchanged, since Update
// calls this on every state mutation including high-frequency run status transitions.
func (s *Store) WriteEnvScriptLocked() error {
	h := s.envScriptHashLocked()
	if s.envWritten && h == s.envHash {
		return nil
	}
	var b strings.Builder
	b.WriteString("#!/bin/sh\n# Generated by NanoEngine. Do not edit manually.\n")
	for _, e := range s.data.Envs {
		if !e.Enabled || !ValidEnvName(e.Name) {
			continue
		}
		esc := strings.ReplaceAll(e.Value, "'", "'\\''")
		b.WriteString("export ")
		b.WriteString(e.Name)
		b.WriteString("='")
		b.WriteString(esc)
		b.WriteString("'\n")
	}
	tmp := s.EnvScriptPath() + ".tmp"
	if err := os.WriteFile(tmp, []byte(b.String()), 0o600); err != nil {
		return err
	}
	_ = os.Chmod(tmp, 0o600)
	if err := os.Rename(tmp, s.EnvScriptPath()); err != nil {
		return err
	}
	s.envHash = h
	s.envWritten = true
	return nil
}

var envNameRe = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)

func ValidEnvName(n string) bool { return envNameRe.MatchString(n) }

func (s *Store) SnapshotJSON() ([]byte, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return json.MarshalIndent(&s.data, "", "  ")
}

// RestoreJSON replaces state atomically with a validated snapshot (used by backup restore).
func (s *Store) RestoreJSON(b []byte) error {
	var nd Data
	if err := json.Unmarshal(b, &nd); err != nil {
		return fmt.Errorf("invalid backup JSON: %w", err)
	}
	if len(nd.Tasks) > 50000 || len(nd.Envs) > 50000 || len(nd.Subs) > 10000 {
		return errors.New("backup contains too many entries")
	}
	for k, t := range nd.Tasks {
		if k == "" || t == nil || strings.TrimSpace(t.Command) == "" {
			return errors.New("backup contains invalid task entry")
		}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.data = nd
	s.normalizeLocked()
	removed := s.pruneRunsLocked()
	s.cleanupOrphanLogsLocked()
	if err := s.saveLocked(); err != nil {
		return err
	}
	for _, p := range removed {
		_ = os.Remove(p)
	}
	return s.WriteEnvScriptLocked()
}

// SafeScriptPath resolves a relative script path safely inside ScriptDir(), blocking traversal and symlink escape.
func (s *Store) SafeScriptPath(rel string) (string, error) {
	rel = strings.TrimSpace(strings.ReplaceAll(rel, "\\", "/"))
	if rel == "" {
		return s.ScriptDir(), nil
	}
	if strings.HasPrefix(rel, "/") || filepath.VolumeName(rel) != "" || strings.ContainsRune(rel, 0) {
		return "", errors.New("absolute paths not allowed")
	}
	clean := filepath.Clean(filepath.FromSlash(rel))
	if clean == ".." || strings.HasPrefix(clean, ".."+string(filepath.Separator)) {
		return "", errors.New("path traversal not allowed")
	}
	base := s.ScriptDir()
	full := filepath.Join(base, clean)
	relCheck, err := filepath.Rel(base, full)
	if err != nil || relCheck == ".." || strings.HasPrefix(relCheck, ".."+string(filepath.Separator)) {
		return "", errors.New("path escapes script root")
	}
	// Symlink check on the deepest existing ancestor
	probe := full
	for {
		if _, err := os.Lstat(probe); err == nil {
			break
		}
		parent := filepath.Dir(probe)
		if parent == probe || filepath.Dir(probe) == base && probe == base {
			break
		}
		if filepath.Clean(probe) == filepath.Clean(base) {
			break
		}
		probe = parent
	}
	if resolvedBase, err := filepath.EvalSymlinks(base); err == nil {
		if resolvedProbe, err := filepath.EvalSymlinks(probe); err == nil {
			rc, err := filepath.Rel(resolvedBase, resolvedProbe)
			if err != nil || rc == ".." || strings.HasPrefix(rc, ".."+string(filepath.Separator)) {
				return "", errors.New("symlink escapes script root")
			}
		}
	}
	if fi, err := os.Lstat(full); err == nil && fi.Mode()&os.ModeSymlink != 0 {
		return "", errors.New("refusing to operate on symlink target")
	}
	return full, nil
}
