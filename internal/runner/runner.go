package runner

import (
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

type Options struct {
	Command     string // shell command string (used when Args is empty)
	Args        []string
	Workdir     string
	Env         []string
	Timeout     time.Duration // <=0 disables timeout
	MemLimitMB  int           // process-tree RSS ceiling; <0 disables; 0 defaults to 24
	DiskLimitMB int           // per-file RLIMIT_FSIZE in MiB; 0 defaults to 512
	CPULimitSec int           // RLIMIT_CPU soft seconds; 0 defaults to max(60, timeoutSec)
	MaxLogBytes int64         // per-log byte cap; 0 defaults to 2 MiB
	LogWriter   io.Writer     // receives combined stdout/stderr
}

type Result struct {
	ExitCode  int
	Status    string // success, failed, stopped, oom_killed, timeout
	PeakRSSKB uint64
	LogBytes  int64
	Message   string
}

type Handle struct {
	id        string
	opts      Options
	pid       int
	pgid      int
	stopCh    chan struct{}
	stopOnce  sync.Once
	done      chan struct{}
	mu        sync.RWMutex
	res       Result
	logBytes  atomic.Int64
	peakRSSKB atomic.Uint64
	oomKilled atomic.Bool
	oomReason atomic.Pointer[string]
}

func Start(opts Options) (*Handle, error) {
	if len(opts.Args) == 0 && strings.TrimSpace(opts.Command) == "" {
		return nil, errors.New("empty command")
	}
	if opts.MaxLogBytes <= 0 {
		opts.MaxLogBytes = 2 << 20
	}
	if opts.DiskLimitMB == 0 {
		opts.DiskLimitMB = 512
	}
	if opts.Timeout == 0 {
		opts.Timeout = 10 * time.Minute
	}
	if opts.CPULimitSec == 0 {
		cpu := int(opts.Timeout.Seconds()) + 10
		if cpu < 60 {
			cpu = 60
		}
		opts.CPULimitSec = cpu
	}
	if opts.MemLimitMB == 0 {
		opts.MemLimitMB = 24
	}
	if opts.LogWriter == nil {
		opts.LogWriter = io.Discard
	}
	if opts.Env == nil {
		opts.Env = os.Environ()
	}

	var targetArgs []string
	if len(opts.Args) > 0 {
		targetArgs = opts.Args
	} else if runtime.GOOS == "windows" {
		targetArgs = []string{"cmd.exe", "/C", opts.Command}
	} else {
		sh := findUnixShell()
		targetArgs = []string{sh, "-c", opts.Command}
	}

	execPath, execArgs := targetArgs[0], targetArgs[1:]
	if useSelfSandbox() {
		// Never re-exec a `go test` binary (*.test) with `__run`, because test binaries do not
		// dispatch `__run` to RunSandboxCLI and would recursively invoke tests instead.
		if self, err := os.Executable(); err == nil && !strings.HasSuffix(self, ".test") && !strings.HasSuffix(self, ".test.exe") {
			execPath = self
			execArgs = []string{
				"__run",
				"--fsize-mb", strconv.Itoa(opts.DiskLimitMB),
				"--cpu-sec", strconv.Itoa(opts.CPULimitSec),
				"--nofile", "1024",
				"--",
			}
			execArgs = append(execArgs, targetArgs...)
		}
	}

	cmd := exec.Command(execPath, execArgs...)
	if opts.Workdir != "" {
		if fi, err := os.Stat(opts.Workdir); err == nil && fi.IsDir() {
			cmd.Dir = opts.Workdir
		}
	}
	cmd.Env = opts.Env
	applyProcAttr(cmd)

	rOut, wOut, err := os.Pipe()
	if err != nil {
		return nil, err
	}
	cmd.Stdout = wOut
	cmd.Stderr = wOut

	if err := cmd.Start(); err != nil {
		rOut.Close()
		wOut.Close()
		return nil, fmt.Errorf("start process: %w", err)
	}
	// Parent must drop write end so EOF reaches reader once all child fds close.
	wOut.Close()

	h := &Handle{
		id:     fmt.Sprint(cmd.Process.Pid),
		opts:   opts,
		pid:    cmd.Process.Pid,
		stopCh: make(chan struct{}),
		done:   make(chan struct{}),
	}
	if pgid, err := getPGID(cmd.Process.Pid); err == nil {
		h.pgid = pgid
	} else {
		h.pgid = h.pid
	}
	registerHandle(h)
	go h.run(cmd, rOut)
	return h, nil
}

func (h *Handle) PID() int { return h.pid }

func (h *Handle) PeakRSSKB() uint64 { return h.peakRSSKB.Load() }

func (h *Handle) Stop() {
	h.stopOnce.Do(func() { close(h.stopCh) })
}

func (h *Handle) Done() <-chan struct{} { return h.done }

func (h *Handle) Wait() Result {
	<-h.done
	h.mu.RLock()
	defer h.mu.RUnlock()
	return h.res
}

func (h *Handle) run(cmd *exec.Cmd, rOut *os.File) {
	defer close(h.done)
	defer unregisterHandle(h)

	lw := &limitWriter{w: h.opts.LogWriter, max: h.opts.MaxLogBytes, counter: &h.logBytes}
	pumpDone := make(chan struct{})
	go func() {
		buf := make([]byte, 32*1024)
		_, _ = io.CopyBuffer(lw, rOut, buf)
		close(pumpDone)
	}()

	waitCh := make(chan error, 1)
	go func() { waitCh <- cmd.Wait() }()

	ticker := time.NewTicker(250 * time.Millisecond)
	defer ticker.Stop()

	start := time.Now()
	var stoppingAt time.Time
	timeoutHit := false

	var cmdErr error
	exited := false
	for !exited {
		select {
		case cmdErr = <-waitCh:
			exited = true
		case <-h.stopCh:
			if stoppingAt.IsZero() {
				stoppingAt = time.Now()
				signalGroupTerm(h.pgid, h.pid)
			}
		case now := <-ticker.C:
			rssKB, pids := sampleTreeRSS(h.pid, h.pgid)
			for {
				cur := h.peakRSSKB.Load()
				if rssKB <= cur || h.peakRSSKB.CompareAndSwap(cur, rssKB) {
					break
				}
			}
			if h.opts.MemLimitMB > 0 && rssKB > uint64(h.opts.MemLimitMB)*1024 {
				reason := fmt.Sprintf("killed by RSS watchdog: tree RSS exceeded %d MiB (peak %s)", h.opts.MemLimitMB, fmtBytes(uint64(rssKB)*1024))
				h.oomKilled.Store(true)
				h.oomReason.Store(&reason)
				killGroupAndPIDs(h.pgid, pids)
			}
			if h.opts.Timeout > 0 && now.Sub(start) > h.opts.Timeout {
				timeoutHit = true
				killGroupAndPIDs(h.pgid, pids)
			}
			if !stoppingAt.IsZero() && now.Sub(stoppingAt) > 3*time.Second {
				killGroupAndPIDs(h.pgid, pids)
			}
		}
	}

	// Allow in-flight pipe bytes to drain; if a grandchild kept stdout open, close pipe after grace.
	select {
	case <-pumpDone:
	case <-time.After(1500 * time.Millisecond):
		rOut.Close()
		<-pumpDone
	}
	rOut.Close()
	cleanupLeftoverProcesses(h.pid, h.pgid)

	res := Result{
		PeakRSSKB: h.peakRSSKB.Load(),
		LogBytes:  h.logBytes.Load(),
	}
	if ps := cmd.ProcessState; ps != nil {
		res.ExitCode = ps.ExitCode()
	} else {
		res.ExitCode = -1
	}
	switch {
	case h.oomKilled.Load():
		res.Status = "oom_killed"
		if r := h.oomReason.Load(); r != nil {
			res.Message = *r
		} else {
			res.Message = fmt.Sprintf("killed by memory guard (peak RSS %s)", fmtBytes(uint64(res.PeakRSSKB)*1024))
		}
	case timeoutHit:
		res.Status = "timeout"
		res.Message = fmt.Sprintf("killed after exceeding timeout %s", h.opts.Timeout)
	case !stoppingAt.IsZero():
		res.Status = "stopped"
		res.Message = "stopped by user"
		res.ExitCode = 0
		if cmdErr != nil {
			res.ExitCode = cmdExitCode(cmdErr)
		}
	case res.ExitCode == 0:
		res.Status = "success"
	default:
		res.Status = "failed"
		if cmdErr != nil {
			res.Message = firstLine(cmdErr.Error(), 200)
		}
	}
	h.mu.Lock()
	h.res = res
	h.mu.Unlock()
}

func cmdExitCode(err error) int {
	var ee *exec.ExitError
	if errors.As(err, &ee) {
		return ee.ExitCode()
	}
	return -1
}

func firstLine(s string, max int) string {
	if i := strings.IndexByte(s, '\n'); i >= 0 {
		s = s[:i]
	}
	r := []rune(s)
	if len(r) > max {
		s = string(r[:max])
	}
	return s
}

func fmtBytes(b uint64) string {
	if b >= 1<<20 {
		return fmt.Sprintf("%.1f MiB", float64(b)/(1<<20))
	}
	return fmt.Sprintf("%d KiB", b/1024)
}

type limitWriter struct {
	w        io.Writer
	max      int64
	written  int64
	truncMsg bool
	counter  *atomic.Int64
}

func (l *limitWriter) Write(p []byte) (int, error) {
	n := len(p)
	if l.written < l.max {
		rem := l.max - l.written
		chunk := p
		if int64(len(chunk)) > rem {
			chunk = chunk[:rem]
		}
		wn, err := l.w.Write(chunk)
		l.written += int64(wn)
		l.counter.Add(int64(wn))
		if err != nil {
			return n, err
		}
	}
	if l.written >= l.max && !l.truncMsg {
		l.truncMsg = true
		msg := fmt.Sprintf("\n\n...[nano: output truncated at %d bytes]...\n", l.max)
		wn, _ := l.w.Write([]byte(msg))
		l.counter.Add(int64(wn))
	}
	return n, nil
}

func findUnixShell() string {
	if sh, err := exec.LookPath("sh"); err == nil && sh != "" {
		return sh
	}
	candidates := []string{}
	if pref := strings.TrimSpace(os.Getenv("PREFIX")); pref != "" {
		candidates = append(candidates, pref+"/bin/sh")
	}
	candidates = append(candidates, "/bin/sh", "/system/bin/sh", "/data/data/com.termux/files/usr/bin/sh")
	for _, p := range candidates {
		if fi, err := os.Stat(p); err == nil && !fi.IsDir() {
			return p
		}
	}
	return "/bin/sh"
}
