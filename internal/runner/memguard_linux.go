//go:build linux

package runner

import (
	"fmt"
	"os"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
)

// memGuard is a userspace `memory.high` controller for containers where the kernel refuses
// cgroup delegation (root cgroup non-empty, subtree_control empty, CAP_SYS_RESOURCE absent).
//
// Why it exists:
//   - Per-process VmRSS ignores page cache and tmpfs. A `dd` or file write into tmpfs/page cache
//     can push cgroup memory.current into the 64 MiB memory.max wall in milliseconds, triggering
//     group OOM (which can kill PID 1 / sshd and stop the whole container).
//   - This guard polls cgroup memory.current every 50ms (a ~20-byte file read, microseconds of work):
//       * >= warnPct (70%): SIGSTOP active job process groups and call async syscall.Sync() to
//         flush dirty page cache. Once usage drops below resumePct (62%), SIGCONT resumes jobs.
//       * >= killPct (80%): immediately SIGKILL all managed job groups and call sync().
//       * If a job stays paused > 4s above warnPct (typical of tmpfs where sync cannot free pages),
//         kill that job so the container never stalls against the wall.

// How this guard works on cgroup-restricted 64 MiB containers:
//   - Per-process VmRSS ignores page cache and tmpfs. A `dd` or file write into tmpfs/page cache
//     can push cgroup memory.current into the 64 MiB memory.max wall in milliseconds, triggering
//     group OOM (which can kill PID 1 / sshd and stop the whole container).
//   - This guard polls cgroup memory.current every 50ms (~20-byte read, microseconds of work).
var (
	guardRegMu   sync.Mutex
	guardHandles = map[*Handle]struct{}{}
	guardRunning bool
)

func registerHandle(h *Handle) {
	guardRegMu.Lock()
	guardHandles[h] = struct{}{}
	shouldStart := !guardRunning
	guardRunning = true
	guardRegMu.Unlock()
	if shouldStart {
		go runMemGuardLoop()
	}
}

func unregisterHandle(h *Handle) {
	guardRegMu.Lock()
	delete(guardHandles, h)
	guardRegMu.Unlock()
}

func snapshotGuardHandles() []*Handle {
	guardRegMu.Lock()
	defer guardRegMu.Unlock()
	out := make([]*Handle, 0, len(guardHandles))
	for h := range guardHandles {
		out = append(out, h)
	}
	return out
}

// cgroupMemStats returns (currentBytes, maxBytes, ok) for the tightest ancestor cgroup
// of this process that has a finite memory.max.
func cgroupMemStats() (int64, int64, bool) {
	return cgroupMemStatsFrom("/proc/self/cgroup", "/sys/fs/cgroup")
}

func cgroupMemStatsFrom(procCgroupPath, sysRoot string) (int64, int64, bool) {
	b, err := os.ReadFile(procCgroupPath)
	if err != nil {
		return 0, 0, false
	}
	rel := "/"
	for _, line := range strings.Split(string(b), "\n") {
		if strings.HasPrefix(line, "0::") {
			rel = strings.TrimSpace(line[3:])
			break
		}
	}
	if rel == "" || !strings.HasPrefix(rel, "/") {
		rel = "/"
	}
	type cm struct {
		cur int64
		max int64
	}
	var best *cm
	p := rel
	for depth := 0; depth < 32; depth++ {
		dir := sysRoot + strings.TrimSuffix(p, "/")
		if p == "/" {
			dir = sysRoot
		}
		maxB, err1 := os.ReadFile(dir + "/memory.max")
		curB, err2 := os.ReadFile(dir + "/memory.current")
		if err1 == nil && err2 == nil {
			ms := strings.TrimSpace(string(maxB))
			cs := strings.TrimSpace(string(curB))
			if ms != "max" && ms != "" {
				mv, e1 := strconv.ParseInt(ms, 10, 64)
				cv, e2 := strconv.ParseInt(cs, 10, 64)
				if e1 == nil && e2 == nil && mv > 0 {
					if best == nil || (mv-cv) < (best.max-best.cur) {
						c := cm{cur: cv, max: mv}
						best = &c
					}
				}
			}
		}
		if p == "/" || p == "." || p == "" {
			break
		}
		i := strings.LastIndexByte(strings.TrimRight(p, "/"), '/')
		if i <= 0 {
			p = "/"
		} else {
			p = p[:i]
		}
	}
	if best == nil {
		return 0, 0, false
	}
	return best.cur, best.max, true
}

func runMemGuardLoop() {
	ticker := time.NewTicker(50 * time.Millisecond)
	defer ticker.Stop()

	pausedAt := map[*Handle]time.Time{}
	idleTicks := 0
	lastLog := time.Now()

	for range ticker.C {
		handles := snapshotGuardHandles()
		if len(handles) == 0 {
			// Resume anyone still paused just in case handle list raced, then exit when idle for >2s.
			for h, ts := range pausedAt {
				resumeHandle(h)
				delete(pausedAt, h)
				_ = ts
			}
			idleTicks++
			if idleTicks > 40 {
				guardRegMu.Lock()
				if len(guardHandles) == 0 {
					guardRunning = false
					guardRegMu.Unlock()
					return
				}
				guardRunning = false
				guardRegMu.Unlock()
				return
			}
			continue
		}
		idleTicks = 0

		// Prune pausedAt entries for handles that already exited.
		alive := make(map[*Handle]bool, len(handles))
		for _, h := range handles {
			alive[h] = true
		}
		for h := range pausedAt {
			if !alive[h] {
				delete(pausedAt, h)
			}
		}

		cur, max, ok := cgroupMemStats()
		if !ok || max <= 0 {
			continue
		}
		// Only engage cgroup-percent throttling on small memory ceilings (<= 512 MiB);
		// per-process RSS limits still apply everywhere.
		if max > 512<<20 {
			for h := range pausedAt {
				resumeHandle(h)
				delete(pausedAt, h)
			}
			continue
		}

		if cur >= max*killPct/100 {
			for _, h := range handles {
				reason := fmt.Sprintf("cgroup memory guard EMERGENCY: memory.current %s exceeded %.0f%% of %s ceiling; killed all active jobs to protect daemon/SSH", fmtBytes(uint64(cur)), float64(killPct), fmtBytes(uint64(max)))
				h.oomKilled.Store(true)
				h.oomReason.Store(&reason)
				signalHandleKill(h)
				delete(pausedAt, h)
			}
			syscall.Sync()
			if time.Since(lastLog) > 2*time.Second {
				lastLog = time.Now()
				fmt.Fprintf(os.Stderr, "[nano-memguard] EMERGENCY cgroup memory.current=%s max=%s killed all jobs\n", fmtBytes(uint64(cur)), fmtBytes(uint64(max)))
			}
			continue
		}

		needSync := false
		for _, h := range handles {
			ts, isP := pausedAt[h]
			act := decideGuardAction(cur, max, isP, time.Since(ts))
			switch act {
			case actionPauseAndSync:
				pauseHandle(h)
				pausedAt[h] = time.Now()
				needSync = true
			case actionHoldPause:
				needSync = true
			case actionResume:
				resumeHandle(h)
				delete(pausedAt, h)
			case actionKillJob:
				reason := fmt.Sprintf("cgroup memory guard: job remained unflushable for >4s while cgroup memory at %s / %s (tmpfs or dirty-cache pressure)", fmtBytes(uint64(cur)), fmtBytes(uint64(max)))
				h.oomKilled.Store(true)
				h.oomReason.Store(&reason)
				signalHandleKill(h)
				delete(pausedAt, h)
			}
		}
		if needSync {
			syscall.Sync()
		}
		if cur >= max*warnPct/100 && time.Since(lastLog) > 2*time.Second {
			lastLog = time.Now()
			fmt.Fprintf(os.Stderr, "[nano-memguard] cgroup memory.current=%s max=%s (%d%%) throttling\n", fmtBytes(uint64(cur)), fmtBytes(uint64(max)), cur*100/max)
		}
	}
}

func pauseHandle(h *Handle) {
	if h.pgid > 0 {
		_ = syscall.Kill(-h.pgid, syscall.SIGSTOP)
	}
	_ = syscall.Kill(h.pid, syscall.SIGSTOP)
}

func resumeHandle(h *Handle) {
	if h.pgid > 0 {
		_ = syscall.Kill(-h.pgid, syscall.SIGCONT)
	}
	_ = syscall.Kill(h.pid, syscall.SIGCONT)
}

func signalHandleKill(h *Handle) {
	if h.pgid > 0 {
		_ = syscall.Kill(-h.pgid, syscall.SIGKILL)
	}
	_ = syscall.Kill(h.pid, syscall.SIGKILL)
}

// CgroupMemStats exposes tightest cgroup memory usage for web overview.
func CgroupMemStats() (int64, int64) {
	c, m, ok := cgroupMemStats()
	if !ok {
		return 0, 0
	}
	return c, m
}
