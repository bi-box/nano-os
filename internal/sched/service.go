package sched

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"nano/internal/core"
	"nano/internal/cron"
	"nano/internal/notify"
	"nano/internal/runner"
	"nano/internal/store"
)

type Service struct {
	store *store.Store

	wgMu       sync.Mutex // serializes wg.Add against Shutdown's wg.Wait (WaitGroup contract)
	closing    bool
	mu         sync.Mutex
	queue      []string
	active     int
	handles    map[string]*runner.Handle
	taskActive map[string]int
	nextFire   map[string]time.Time
	specCache  map[string]*cron.Spec
	notifyLast map[string]time.Time
	rebootDone bool

	wakeCh   chan struct{}
	stopCh   chan struct{}
	stopOnce sync.Once
	wg       sync.WaitGroup
}

func New(st *store.Store, _ any) *Service {
	return &Service{
		store:      st,
		handles:    map[string]*runner.Handle{},
		taskActive: map[string]int{},
		nextFire:   map[string]time.Time{},
		specCache:  map[string]*cron.Spec{},
		notifyLast: map[string]time.Time{},
		wakeCh:     make(chan struct{}, 1),
		stopCh:     make(chan struct{}),
	}
}

// startTracked registers a new goroutine with s.wg, but only if Shutdown has not
// started. Per the sync.WaitGroup contract, positive Add calls from counter 0 must
// never race with Wait; serializing on wgMu guarantees that.
func (s *Service) startTracked(fn func()) bool {
	s.wgMu.Lock()
	defer s.wgMu.Unlock()
	if s.closing {
		return false
	}
	s.wg.Add(1)
	go func() {
		defer s.wg.Done()
		fn()
	}()
	return true
}

func (s *Service) Start() {
	s.ReloadSchedule()
	s.startTracked(s.loop)

	// Fire @reboot tasks once shortly after startup.
	s.startTracked(func() {
		select {
		case <-time.After(1500 * time.Millisecond):
		case <-s.stopCh:
			return
		}
		var ids []string
		s.store.View(func(d *store.Data) {
			for _, t := range d.Tasks {
				if t.Enabled && strings.TrimSpace(t.Cron) == "@reboot" {
					ids = append(ids, t.ID)
				}
			}
		})
		for _, id := range ids {
			if _, err := s.Trigger(id, "reboot"); err != nil {
				fmt.Fprintf(os.Stderr, "[nano] @reboot trigger %s: %v\n", id, err)
			}
		}
	})
}

func (s *Service) Shutdown() {
	s.stopOnce.Do(func() { close(s.stopCh) })
	// Stop accepting new tracked goroutines BEFORE waiting on the WaitGroup.
	s.wgMu.Lock()
	s.closing = true
	s.wgMu.Unlock()
	s.mu.Lock()
	handles := make([]*runner.Handle, 0, len(s.handles))
	for _, h := range s.handles {
		handles = append(handles, h)
	}
	s.mu.Unlock()
	for _, h := range handles {
		h.Stop()
	}
	done := make(chan struct{})
	go func() { s.wg.Wait(); close(done) }()
	select {
	case <-done:
	case <-time.After(6 * time.Second):
	}
}

func (s *Service) location() *time.Location {
	tz := "Asia/Shanghai"
	s.store.View(func(d *store.Data) {
		if d.Settings.Timezone != "" {
			tz = d.Settings.Timezone
		}
	})
	loc, err := time.LoadLocation(tz)
	if err != nil {
		return time.FixedZone("CST", 8*3600)
	}
	return loc
}

func (s *Service) getSpec(expr string) (*cron.Spec, error) {
	tz := "Asia/Shanghai"
	s.store.View(func(d *store.Data) {
		if d.Settings.Timezone != "" {
			tz = d.Settings.Timezone
		}
	})
	key := tz + "|" + expr
	s.mu.Lock()
	defer s.mu.Unlock()
	if c, ok := s.specCache[key]; ok {
		return c, nil
	}
	c, err := cron.ParseIn(expr, s.location())
	if err != nil {
		return nil, err
	}
	s.specCache[key] = c
	return c, nil
}

// ReloadSchedule recomputes in-memory next fire times and persists Task.NextRunAt in one write.
func (s *Service) ReloadSchedule() {
	loc := s.location()
	now := time.Now().In(loc)
	next := map[string]time.Time{}
	errs := map[string]string{}

	s.store.View(func(d *store.Data) {
		for id, t := range d.Tasks {
			expr := strings.TrimSpace(t.Cron)
			if !t.Enabled || expr == "" || strings.EqualFold(expr, "@reboot") {
				continue
			}
			c, err := s.getSpec(expr)
			if err != nil {
				errs[id] = err.Error()
				continue
			}
			nf := c.Next(now)
			if !nf.IsZero() {
				next[id] = nf
			}
		}
	})

	s.mu.Lock()
	s.nextFire = next
	s.mu.Unlock()

	_ = s.store.Update(func(d *store.Data) error {
		for id, t := range d.Tasks {
			if nf, ok := next[id]; ok && t.Enabled {
				t.NextRunAt = nf.Unix()
			} else {
				t.NextRunAt = 0
			}
		}
		return nil
	})
}

func (s *Service) loop() {
	t := time.NewTicker(500 * time.Millisecond)
	defer t.Stop()
	for {
		select {
		case now := <-t.C:
			s.tickCron(now)
			s.kick()
		case <-s.wakeCh:
			s.kick()
		case <-s.stopCh:
			return
		}
	}
}

func (s *Service) tickCron(now time.Time) {
	nowLoc := now.In(s.location())
	type dueTask struct{ id string }
	var due []dueTask

	s.mu.Lock()
	s.store.View(func(d *store.Data) {
		for id, t := range d.Tasks {
			expr := strings.TrimSpace(t.Cron)
			if !t.Enabled || expr == "" || strings.EqualFold(expr, "@reboot") {
				delete(s.nextFire, id)
				continue
			}
			nf, ok := s.nextFire[id]
			if !ok {
				c, err := s.getSpec(expr)
				if err != nil {
					continue
				}
				nf = c.Next(nowLoc)
				if nf.IsZero() {
					continue
				}
				s.nextFire[id] = nf
				continue
			}
			if nowLoc.Before(nf) {
				continue
			}
			// Advance to next occurrence first so a slow queue never double-fires the same minute.
			c, err := s.getSpec(expr)
			if err != nil {
				continue
			}
			nxt := c.Next(nowLoc)
			if nxt.IsZero() {
				delete(s.nextFire, id)
			} else {
				s.nextFire[id] = nxt
			}
			due = append(due, dueTask{id: id})
		}
	})
	s.mu.Unlock()

	for _, d := range due {
		if _, err := s.Trigger(d.id, "cron"); err != nil {
			// Duplicate active task is expected and skipped quietly on tiny boxes.
			fmt.Fprintf(os.Stderr, "[nano] cron skip task %s: %v\n", d.id, err)
		}
	}
}

// FindTask resolves by ID first, then exact name (convenient for CLI/API).
func (s *Service) FindTask(idOrName string) (*store.Task, bool) {
	var found *store.Task
	s.store.View(func(d *store.Data) {
		if t, ok := d.Tasks[idOrName]; ok {
			cp := *t
			found = &cp
			return
		}
		for _, t := range d.Tasks {
			if t.Name == idOrName {
				cp := *t
				found = &cp
			}
		}
	})
	return found, found != nil
}

// Trigger enqueues a run for taskID (or exact task name). Manual triggers are allowed on disabled tasks;
// `enabled` only controls cron scheduling.
func (s *Service) Trigger(idOrName, triggerBy string) (string, error) {
	t, ok := s.FindTask(idOrName)
	if !ok {
		return "", fmt.Errorf("task %q not found", idOrName)
	}
	kind := t.Kind
	if kind == "" {
		kind = "shell"
	}

	// Resolve sub task details from linked subscription when applicable.
	subID := t.SubID
	command := t.Command
	optID := t.OptionID
	if kind == "sub" && subID != "" {
		s.store.View(func(d *store.Data) {
			if sub, ok := d.Subs[subID]; ok {
				command = sub.URL
			}
		})
	}
	if strings.TrimSpace(command) == "" && kind != "sub" && kind != "s3backup" {
		return "", errors.New("task command is empty")
	}

	// Disk safety floors.
	free, err := core.DiskFree(s.store.Dir())
	if err == nil {
		if free < 16<<20 {
			return "", fmt.Errorf("critical disk free (%s < 16 MiB): refusing new jobs to protect panel state", core.FormatBytes(free))
		}
		var minFree int
		s.store.View(func(d *store.Data) { minFree = d.Settings.MinFreeDiskMB })
		if kind == "download" || kind == "sub" {
			if free < uint64(minFree)<<20 {
				return "", fmt.Errorf("disk free %s below %d MiB watermark for %s tasks", core.FormatBytes(free), minFree, kind)
			}
		}
	}

	// Prevent concurrent duplicate runs of the same task from stacking RAM on a 64MB box.
	s.mu.Lock()
	if s.taskActive[t.ID] > 0 {
		s.mu.Unlock()
		return "", errors.New("该任务正在运行或排队中（64MB 内存保护：禁止同一任务并发叠加）")
	}
	s.mu.Unlock()

	runID := core.NewID("r")
	taskID := t.ID
	tName := t.Name

	_ = s.store.Update(func(d *store.Data) error {
		d.Runs[runID] = &store.Run{
			ID:         runID,
			TaskID:     taskID,
			TaskName:   tName,
			Kind:       kind,
			OptionID:   optID,
			SubID:      subID,
			Workdir:    t.Workdir,
			TimeoutSec: t.TimeoutSec,
			Command:    command,
			Trigger:    triggerBy,
			Status:     "queued",
			StartedAt:  core.NowMS(),
			ExitCode:   -1,
		}
		if tLive, ok := d.Tasks[taskID]; ok {
			// NextRunAt refresh on cron fire
			s.mu.Lock()
			if nf, ok2 := s.nextFire[taskID]; ok2 {
				tLive.NextRunAt = nf.Unix()
			}
			s.mu.Unlock()
		}
		return nil
	})

	s.mu.Lock()
	s.queue = append(s.queue, runID)
	s.taskActive[taskID]++
	s.mu.Unlock()

	select {
	case s.wakeCh <- struct{}{}:
	default:
	}
	return runID, nil
}

// TriggerSubscriptionSync creates a one-off run for a subscription (independent of cron enabled state).
func (s *Service) TriggerSubscriptionSync(subID string) (string, error) {
	var sub *store.Subscription
	s.store.View(func(d *store.Data) {
		if u, ok := d.Subs[subID]; ok {
			cp := *u
			sub = &cp
		}
	})
	if sub == nil {
		return "", errors.New("subscription not found")
	}
	return s.triggerAdhoc("sub:"+sub.ID, "[订阅] "+sub.Name, "sub", sub.URL, "", sub.ID, "manual", "", 0)
}

func (s *Service) triggerAdhoc(taskKey, taskName, kind, command, optID, subID, triggerBy string, workdir string, timeoutSec int) (string, error) {
	s.mu.Lock()
	if s.taskActive[taskKey] > 0 {
		s.mu.Unlock()
		return "", errors.New("同一任务/订阅正在运行或排队中")
	}
	s.mu.Unlock()

	runID := core.NewID("r")
	_ = s.store.Update(func(d *store.Data) error {
		d.Runs[runID] = &store.Run{
			ID:         runID,
			TaskID:     taskKey,
			TaskName:   taskName,
			Kind:       kind,
			OptionID:   optID,
			SubID:      subID,
			Workdir:    workdir,
			TimeoutSec: timeoutSec,
			Command:    command,
			Trigger:    triggerBy,
			Status:     "queued",
			StartedAt:  core.NowMS(),
			ExitCode:   -1,
		}
		return nil
	})
	s.mu.Lock()
	s.queue = append(s.queue, runID)
	s.taskActive[taskKey]++
	s.mu.Unlock()
	select {
	case s.wakeCh <- struct{}{}:
	default:
	}
	return runID, nil
}

// TriggerDownloadNow queues an ad-hoc background download of a URL without creating a saved task.
func (s *Service) TriggerDownloadNow(rawURL, optID string) (string, error) {
	free, _ := core.DiskFree(s.store.DownloadDir())
	var minFree int
	s.store.View(func(d *store.Data) { minFree = d.Settings.MinFreeDiskMB })
	if free < uint64(minFree)<<20 {
		return "", fmt.Errorf("disk free %s below %d MiB watermark", core.FormatBytes(free), minFree)
	}
	return s.triggerAdhoc("dl:"+rawURL+"|"+optID, "下载: "+shortStr(rawURL, 60), "download", rawURL, optID, "", "manual", "", 0)
}

// RunTerminalCommand runs an ad-hoc shell command from the Web Terminal, tracking working directory.
func (s *Service) RunTerminalCommand(command, cwd string, timeoutSec int) (string, error) {
	command = strings.TrimSpace(command)
	if command == "" {
		return "", errors.New("command is empty")
	}
	if timeoutSec <= 0 {
		timeoutSec = 30
	}
	if timeoutSec < 5 {
		timeoutSec = 5
	}
	if timeoutSec > 180 {
		timeoutSec = 180
	}
	workdir := strings.TrimSpace(cwd)
	if workdir == "" {
		workdir = s.store.ScriptDir()
	}
	wrapped := wrapTerminalShell(command, workdir)
	taskKey := fmt.Sprintf("terminal:%d", time.Now().UnixNano())
	return s.triggerAdhoc(taskKey, "网页终端: "+shortStr(command, 50), "shell", wrapped, "", "", "web", workdir, timeoutSec)
}

func shellSingleQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", "'\\''") + "'"
}

func shortStr(s string, n int) string {
	r := []rune(s)
	if len(r) > n {
		return string(r[:n]) + "…"
	}
	return s
}

func (s *Service) kick() {
	for {
		s.mu.Lock()
		maxParallel := 1
		s.store.View(func(d *store.Data) { maxParallel = d.Settings.MaxParallel })
		if maxParallel < 1 {
			maxParallel = 1
		}
		if s.active >= maxParallel || len(s.queue) == 0 {
			s.mu.Unlock()
			return
		}
		runID := s.queue[0]
		s.queue = s.queue[1:]
		s.active++
		s.mu.Unlock()

		id := runID
		if !s.startTracked(func() { s.execute(id) }) {
			// Shutting down concurrently: release both concurrency slot and
			// per-task active counter (normally done by execute's defer releaseSlot)
			// and mark the run interrupted so state stays consistent.
			var taskID string
			s.store.View(func(d *store.Data) {
				if r, ok := d.Runs[id]; ok {
					taskID = r.TaskID
				}
			})
			s.releaseSlot(taskID)
			_ = s.store.Update(func(d *store.Data) error {
				if r, ok := d.Runs[id]; ok && r.Status == "queued" {
					r.Status = "interrupted"
					r.Message = "daemon shutting down"
					r.EndedAt = core.NowMS()
				}
				return nil
			})
			return
		}
	}
}

func (s *Service) releaseSlot(taskID string) {
	s.mu.Lock()
	if s.active > 0 {
		s.active--
	}
	if s.taskActive[taskID] > 0 {
		s.taskActive[taskID]--
		if s.taskActive[taskID] == 0 {
			delete(s.taskActive, taskID)
		}
	}
	s.mu.Unlock()
	select {
	case s.wakeCh <- struct{}{}:
	default:
	}
}

func (s *Service) execute(runID string) {
	defer func() {
		if r := recover(); r != nil {
			fmt.Fprintf(os.Stderr, "[nano] panic executing run %s: %v\n", runID, r)
			_ = s.store.Update(func(d *store.Data) error {
				if rrec, ok := d.Runs[runID]; ok {
					rrec.Status = "failed"
					rrec.Message = fmt.Sprintf("internal panic: %v", r)
					rrec.EndedAt = core.NowMS()
				}
				return nil
			})
		}
	}()

	var run store.Run
	s.store.View(func(d *store.Data) {
		if r, ok := d.Runs[runID]; ok {
			run = *r
		}
	})
	if run.ID == "" {
		// Nothing loaded; release active slot without taskActive decrement mismatch:
		s.mu.Lock()
		if s.active > 0 {
			s.active--
		}
		s.mu.Unlock()
		return
	}
	defer s.releaseSlot(run.TaskID)

	// Validate download/sub URL safety & clean cwd.
	settings := store.DefaultSettings()
	s.store.View(func(d *store.Data) { settings = d.Settings })
	if kindDefault(run.Kind) == "download" && strings.TrimSpace(run.Command) == "" {
		_ = s.store.Update(func(d *store.Data) error {
			if r := d.Runs[runID]; r != nil {
				r.Status = "failed"
				r.Message = "empty download URL"
				r.EndedAt = core.NowMS()
			}
			return nil
		})
		return
	}

	_ = s.store.Update(func(d *store.Data) error {
		if r, ok := d.Runs[runID]; ok {
			if r.Status != "queued" {
				return errors.New("run no longer queued")
			}
			r.Status = "running"
			r.StartedExecAt = core.NowMS()
		}
		if t, ok := d.Tasks[run.TaskID]; ok {
			t.LastRunID = runID
			t.LastRunAt = core.NowMS()
		}
		return nil
	})

	logPath := s.store.LogPath(runID)
	f, err := os.OpenFile(logPath, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		_ = s.store.Update(func(d *store.Data) error {
			if r := d.Runs[runID]; r != nil {
				r.Status = "failed"
				r.Message = "cannot open log file: " + err.Error()
				r.EndedAt = core.NowMS()
			}
			return nil
		})
		return
	}
	defer f.Close()

	started := time.Now()
	fmt.Fprintf(f, "=== NanoEngine Run %s ===\nTask: %s (%s)\nKind: %s  Trigger: %s\nStart: %s (tz %s)\n$ %s\n\n",
		run.ID, run.TaskName, run.TaskID, kindDefault(run.Kind), run.Trigger, started.In(s.location()).Format("2006-01-02 15:04:05"), settings.Timezone, run.Command)
	f.Sync()

	// Build clean child env (NEVER leak NANO_ADMIN_PASSWORD or daemon internal secrets).
	env := s.buildChildEnv(&run, settings)

	ro := runner.Options{
		LogWriter:   f,
		MaxLogBytes: int64(settings.MaxLogKB) * 1024,
		Env:         env,
		DiskLimitMB: settings.DefaultDiskLimitMB,
	}
	timeoutSec := settings.DefaultTimeoutSec
	memMB := settings.DefaultMemMB

	// Pull per-task overrides when this is a saved task.
	s.store.View(func(d *store.Data) {
		if t, ok := d.Tasks[run.TaskID]; ok {
			if t.TimeoutSec > 0 {
				timeoutSec = t.TimeoutSec
			}
			if t.MemLimitMB != 0 {
				memMB = t.MemLimitMB
			}
			if t.DiskLimitMB != 0 {
				ro.DiskLimitMB = t.DiskLimitMB
			}
			if t.Workdir != "" {
				ro.Workdir = t.Workdir
			}
		}
	})

	selfExe := resolveCLIExe()
	switch kindDefault(run.Kind) {
	case "download":
		if memMB <= 0 {
			memMB = 48
		}
		args := []string{selfExe, "dl", run.Command, "--save-dir", s.store.DownloadDir(), "--min-free-mb", fmt.Sprint(settings.MinFreeDiskMB)}
		if run.OptionID != "" {
			args = append(args, "--opt", run.OptionID)
		}
		ro.Args = args
		ro.Timeout = time.Duration(timeoutSec) * time.Second
		ro.MemLimitMB = memMB
	case "sub":
		if memMB <= 0 {
			memMB = 32
		}
		urlStr := run.Command
		branch, include := "", ""
		var destDir string
		s.store.View(func(d *store.Data) {
			if sub, ok := d.Subs[run.SubID]; ok {
				urlStr = sub.URL
				branch = sub.Branch
				include = sub.Include
			}
		})
		destDir = filepath.Join(s.store.ScriptDir(), subDirName(run.SubID, urlStr))
		args := []string{selfExe, "sub-sync", "--url", urlStr, "--dest", destDir, "--min-free-mb", fmt.Sprint(settings.MinFreeDiskMB)}
		if branch != "" {
			args = append(args, "--branch", branch)
		}
		if include != "" {
			args = append(args, "--include", include)
		}
		ro.Args = args
		ro.Workdir = s.store.ScriptDir()
		ro.Timeout = time.Duration(timeoutSec) * time.Second
		ro.MemLimitMB = memMB
	case "s3backup":
		if memMB <= 0 {
			memMB = 32
		}
		args := []string{selfExe, "backup", "--data", s.store.Dir()}
		if tgt := loadS3BackupTarget(s.store.Dir()); tgt != nil {
			args = append(args, "--endpoint", tgt.Endpoint, "--bucket", tgt.Bucket)
			if strings.TrimSpace(run.Command) != "" {
				args = append(args, "--key", strings.TrimSpace(run.Command))
			} else {
				suffix := ".tar.gz"
				if tgt.EncryptKey != "" {
					suffix = ".tar.gz.enc"
				}
				prefix := strings.Trim(tgt.Prefix, "/")
				if prefix == "" {
					prefix = "nano"
				}
				args = append(args, "--key", prefix+"/backup"+suffix)
			}
		}
		ro.Args = args
		ro.Workdir = s.store.ScriptDir()
		ro.Timeout = time.Duration(timeoutSec) * time.Second
		ro.MemLimitMB = memMB
	default:
		ro.Command = run.Command
		ro.Timeout = time.Duration(timeoutSec) * time.Second
		ro.MemLimitMB = memMB
	}
	if run.Workdir != "" {
		if st, err := os.Stat(run.Workdir); err == nil && st.IsDir() {
			ro.Workdir = run.Workdir
		}
	}
	if run.TimeoutSec > 0 {
		ro.Timeout = time.Duration(run.TimeoutSec) * time.Second
	}
	if ro.Workdir == "" {
		ro.Workdir = s.store.ScriptDir()
	}

	h, err := runner.Start(ro)
	if err != nil {
		_ = s.store.Update(func(d *store.Data) error {
			if r := d.Runs[runID]; r != nil {
				r.Status = "failed"
				r.Message = "spawn failed: " + err.Error()
				r.EndedAt = core.NowMS()
				r.ExitCode = -1
			}
			return nil
		})
		return
	}

	s.mu.Lock()
	s.handles[runID] = h
	s.mu.Unlock()

	res := h.Wait()

	s.mu.Lock()
	delete(s.handles, runID)
	s.mu.Unlock()

	ended := core.NowMS()
	_ = s.store.Update(func(d *store.Data) error {
		if r, ok := d.Runs[runID]; ok {
			r.Status = res.Status
			r.EndedAt = ended
			r.DurationMS = ended - r.StartedExecAt
			r.ExitCode = res.ExitCode
			r.PeakRSSKB = res.PeakRSSKB
			r.LogSize = res.LogBytes + 512 // approximate including header
			r.Message = res.Message
		}
		if t, ok := d.Tasks[run.TaskID]; ok {
			t.LastStatus = res.Status
			t.LastRunID = runID
		}
		if run.SubID != "" {
			if sub, ok := d.Subs[run.SubID]; ok {
				sub.LastSyncAt = ended
				sub.LastStatus = res.Status
				sub.LastMessage = res.Message
			}
		}
		return nil
	})

	// Asynchronous notifications with 5-min per-task failure cooldown.
	durMS := ended - run.StartedExecAt
	s.maybeNotify(&run, settings, res, durMS)
}

func kindDefault(k string) string {
	if k == "" {
		return "shell"
	}
	return k
}

func (s *Service) buildChildEnv(run *store.Run, settings store.Settings) []string {
	// Whitelist base environment; never inherit daemon process secrets.
	base := []string{
		"PATH=/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin:/opt/nano",
		"HOME=/root",
		"USER=root",
		"LANG=C.UTF-8",
		"LC_ALL=C.UTF-8",
		"TZ=" + settings.Timezone,
		"TMPDIR=" + s.store.TmpDir(),
		"TMP=" + s.store.TmpDir(),
		"TEMP=" + s.store.TmpDir(),
		"NANO_TASK_ID=" + run.TaskID,
		"NANO_RUN_ID=" + run.ID,
		"NANO_TASK_NAME=" + run.TaskName,
		"NANO_DATA_DIR=" + s.store.Dir(),
	}

	// Allow-list filter for global env vars when task is saved and has InheritEnv=false.
	var inherit bool = true
	allowSet := map[string]bool{}
	s.store.View(func(d *store.Data) {
		if t, ok := d.Tasks[run.TaskID]; ok {
			inherit = t.InheritEnv
			for _, n := range t.EnvAllow {
				allowSet[n] = true
			}
		}
	})

	add := func(k, v string) {
		if !store.ValidEnvName(k) || strings.HasPrefix(k, "NANO_ADMIN") {
			return
		}
		base = append(base, k+"="+v)
	}

	if inherit {
		s.store.View(func(d *store.Data) {
			for _, e := range d.Envs {
				if e.Enabled {
					add(e.Name, e.Value)
				}
			}
		})
	} else if len(allowSet) > 0 {
		s.store.View(func(d *store.Data) {
			for _, e := range d.Envs {
				if e.Enabled && allowSet[e.Name] {
					add(e.Name, e.Value)
				}
			}
		})
	}

	// Downloader-specific credentials for child `nano dl` processes only (passed via env, never argv).
	if kindDefault(run.Kind) == "download" {
		if settings.BilibiliCookie != "" {
			base = append(base, "NANO_BILIBILI_COOKIE="+settings.BilibiliCookie)
		}
		if settings.YouTubeCookie != "" {
			base = append(base, "NANO_YOUTUBE_COOKIE="+settings.YouTubeCookie)
		}
		if settings.YouTubePoToken != "" {
			base = append(base, "NANO_YOUTUBE_POTOKEN="+settings.YouTubePoToken)
		}
		if settings.DownloadProxy != "" {
			base = append(base, "NANO_DOWNLOAD_PROXY="+settings.DownloadProxy)
		}
	}
	// S3 backup credentials only for `s3backup` tasks (passed via env, never argv).
	// Read backup_target.json directly so internal/sched does not link internal/s3 (and tar/xml).
	if kindDefault(run.Kind) == "s3backup" {
		if tgt := loadS3BackupTarget(s.store.Dir()); tgt != nil {
			base = append(base, "NANO_S3_ACCESS_KEY="+tgt.AccessKey, "NANO_S3_SECRET_KEY="+tgt.SecretKey)
			if tgt.Region != "" {
				base = append(base, "NANO_S3_REGION="+tgt.Region)
			}
			if tgt.EncryptKey != "" {
				base = append(base, "NANO_S3_ENCRYPT_KEY="+tgt.EncryptKey)
			}
		}
	}
	return base
}

type s3TargetLite struct {
	Endpoint   string `json:"endpoint"`
	Bucket     string `json:"bucket"`
	Region     string `json:"region"`
	AccessKey  string `json:"access_key"`
	SecretKey  string `json:"secret_key"`
	Prefix     string `json:"prefix"`
	EncryptKey string `json:"encrypt_key"`
}

func loadS3BackupTarget(dataDir string) *s3TargetLite {
	b, err := os.ReadFile(filepath.Join(dataDir, "backup_target.json"))
	if err != nil {
		return nil
	}
	var t s3TargetLite
	if json.Unmarshal(b, &t) != nil {
		return nil
	}
	t.Endpoint = strings.TrimSpace(t.Endpoint)
	t.Bucket = strings.TrimSpace(t.Bucket)
	t.Region = strings.TrimSpace(t.Region)
	t.AccessKey = strings.TrimSpace(t.AccessKey)
	t.SecretKey = strings.TrimSpace(t.SecretKey)
	t.Prefix = strings.TrimSpace(t.Prefix)
	t.EncryptKey = strings.TrimSpace(t.EncryptKey)
	if t.Endpoint == "" && t.AccessKey == "" {
		return nil
	}
	return &t
}

func resolveCLIExe() string {
	exe, _ := os.Executable()
	if strings.HasPrefix(filepath.Base(exe), "nano-mod-") {
		cand := filepath.Join(filepath.Dir(exe), "nano-full")
		if fi, err := os.Stat(cand); err == nil && !fi.IsDir() {
			return cand
		}
	}
	return exe
}

func subDirName(subID, urlStr string) string {
	if subID != "" {
		clean := strings.Map(func(r rune) rune {
			if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '_' || r == '-' {
				return r
			}
			return -1
		}, strings.TrimPrefix(subID, "sub"))
		if clean != "" {
			return "repo_" + clean
		}
	}
	return "repo_misc"
}

func (s *Service) maybeNotify(run *store.Run, settings store.Settings, res runner.Result, durMS int64) {
	notifyOnFail := settings.NotifyOnFailure && res.Status != "success"
	notifyOnOK := settings.NotifyOnSuccess && res.Status == "success"
	if settings.NotifyURL == "" || (!notifyOnFail && !notifyOnOK) {
		return
	}
	key := run.TaskID
	now := time.Now()
	s.mu.Lock()
	last := s.notifyLast[key]
	if now.Sub(last) < 5*time.Minute {
		s.mu.Unlock()
		return
	}
	s.notifyLast[key] = now
	s.mu.Unlock()

	title := fmt.Sprintf("[Nano] %s: %s", res.Status, run.TaskName)
	body := fmt.Sprintf("状态: %s (exit=%d)\n耗时: %d ms  峰值RSS: %d MiB\n触发方式: %s\n%s", res.Status, res.ExitCode, durMS, res.PeakRSSKB/1024, run.Trigger, res.Message)
	target := settings.NotifyURL
	s.startTracked(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 12*time.Second)
		defer cancel()
		if err := notify.Send(ctx, target, title, body); err != nil {
			fmt.Fprintf(os.Stderr, "[nano] notify failed: %v\n", err)
		}
	})
}

func (s *Service) StopRun(runID string) error {
	s.mu.Lock()
	if h, ok := s.handles[runID]; ok {
		s.mu.Unlock()
		h.Stop()
		return nil
	}
	// Remove from queue if still waiting.
	var removedTaskID string
	removed := false
	for i, id := range s.queue {
		if id == runID {
			s.queue = append(s.queue[:i], s.queue[i+1:]...)
			removed = true
			break
		}
	}
	s.mu.Unlock()

	if removed {
		_ = s.store.Update(func(d *store.Data) error {
			if r, ok := d.Runs[runID]; ok {
				removedTaskID = r.TaskID
				r.Status = "stopped"
				r.EndedAt = core.NowMS()
				r.Message = "canceled while queued"
			}
			return nil
		})
		s.mu.Lock()
		if s.taskActive[removedTaskID] > 0 {
			s.taskActive[removedTaskID]--
			if s.taskActive[removedTaskID] == 0 {
				delete(s.taskActive, removedTaskID)
			}
		}
		s.mu.Unlock()
		return nil
	}

	// Check if between pop and runner registration.
	s.store.View(func(d *store.Data) {
		if r, ok := d.Runs[runID]; ok && r.Status == "running" {
			// Brief race window: retry handle lookup after small sleep outside lock.
		}
	})
	time.Sleep(100 * time.Millisecond)
	s.mu.Lock()
	h, ok := s.handles[runID]
	s.mu.Unlock()
	if ok {
		h.Stop()
		return nil
	}
	return errors.New("该运行不在运行中或排队中")
}

func (s *Service) ActiveHandlesCount() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.handles)
}

func (s *Service) QueueLen() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.queue)
}
