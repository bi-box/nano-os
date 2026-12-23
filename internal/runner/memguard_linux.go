//go:build linux

package runner

import (
	"fmt"
	"os"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
)

// memGuard is a userspace `memory.high` controller for containers where the kernel refuses
// cgroup delegation (root cgroup non-empty, subtree_control empty, CAP_SYS_RESOURCE absent).
//
// Key accounting insight:
//   - cgroup v2 `memory.current` includes CLEAN file page cache, which the kernel can reclaim
//     instantly on demand. Using raw `memory.current` for throttling causes false alarms: sync()
//     turns dirty pages clean but does not remove them from memory.current, so jobs get killed
//     even when only reclaimable cache is present.
//   - Instead we compute "effective pressure" from memory.stat:
//       anon + file_dirty + file_writeback + shmem + slab_unreclaimable + kernel_stack + pagetables + sock
//     Clean file cache is excluded because the kernel reclaims it automatically (memory.events "max"
//     increments, no OOM).
//   - Per-job anonymous RSS is policed by the per-handle VmRSS watchdog (MemLimitMB). memguard only
//     pauses for non-anon pressure (dirty pages / tmpfs / slab) in the warning band, and treats the
//     emergency band as a last-resort wall: pause first (SIGSTOP stops new allocations), give kernel
//     writeback a grace window, then kill only if unflushable pressure persists.

var (
	guardRegMu     sync.Mutex
	guardHandles   = map[*Handle]struct{}{}
	guardRunning   bool
	guardSuspended atomic.Bool
)

func SetGuardSuspended(v bool) { guardSuspended.Store(v) }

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

func cgroupMemStats() (int64, int64, bool) {
	s, ok := sampleCgroupMem("/proc/self/cgroup", "/sys/fs/cgroup")
	if !ok {
		return 0, 0, false
	}
	return s.Current, s.Max, true
}

func sampleCgroupMem(procCgroupPath, sysRoot string) (memSample, bool) {
	b, err := os.ReadFile(procCgroupPath)
	if err != nil {
		return memSample{}, false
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
	var best *memSample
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
					if best == nil || (mv-cv) < (best.Max-best.Current) {
						s := memSample{Current: cv, Max: mv, Effective: cv}
						if statB, err := os.ReadFile(dir + "/memory.stat"); err == nil {
							parseMemStat(statB, &s)
						}
						cp := s
						best = &cp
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
		return memSample{}, false
	}
	return *best, true
}

func runMemGuardLoop() {
	ticker := time.NewTicker(25 * time.Millisecond)
	defer ticker.Stop()

	pausedAt := map[*Handle]time.Time{}
	var emergencySince time.Time
	lastLog := time.Now()
	idleTicks := 0
	lastSync := time.Time{}

	doSync := func(now time.Time) {
		if now.Sub(lastSync) >= 100*time.Millisecond {
			lastSync = now
			syscall.Sync()
		}
	}

	for range ticker.C {
		handles := snapshotGuardHandles()
		if len(handles) == 0 {
			for h := range pausedAt {
				resumeHandle(h)
				delete(pausedAt, h)
			}
			emergencySince = time.Time{}
			idleTicks++
			if idleTicks > 80 { // ~2s idle
				guardRegMu.Lock()
				if len(guardHandles) == 0 {
					guardRunning = false
					guardRegMu.Unlock()
					return
				}
				guardRegMu.Unlock()
			}
			continue
		}
		idleTicks = 0

		alive := make(map[*Handle]bool, len(handles))
		for _, h := range handles {
			alive[h] = true
		}
		for h := range pausedAt {
			if !alive[h] {
				delete(pausedAt, h)
			}
		}

		if guardSuspended.Load() {
			for h := range pausedAt {
				resumeHandle(h)
				delete(pausedAt, h)
			}
			emergencySince = time.Time{}
			continue
		}

		s, ok := sampleCgroupMem("/proc/self/cgroup", "/sys/fs/cgroup")
		if !ok || s.Max <= 0 || s.Max > 512<<20 {
			for h := range pausedAt {
				resumeHandle(h)
				delete(pausedAt, h)
			}
			emergencySince = time.Time{}
			continue
		}
		now := time.Now()
		eff := s.Effective
		killAt := s.Max * killPct / 100
		warnAt := s.Max * warnPct / 100

		// Emergency band on effective pressure: pause first, then grace for writeback before kill.
		if eff >= killAt {
			newlyPaused := false
			for _, h := range handles {
				if _, isP := pausedAt[h]; !isP {
					pauseHandle(h)
					pausedAt[h] = now
					newlyPaused = true
				}
			}
			if emergencySince.IsZero() || newlyPaused {
				emergencySince = now
			}
			act := decideEmergency(true, now.Sub(emergencySince))
			if act == emergencyKillAll {
				for _, h := range handles {
					reason := fmt.Sprintf("cgroup memory guard: effective pressure %s stayed >=%.0f%% of %s ceiling after %.0fs pause+sync grace; killed all active jobs (tmpfs or unflushable cache)", fmtBytes(uint64(eff)), float64(killPct), fmtBytes(uint64(s.Max)), emergencyGrace.Seconds())
					h.oomKilled.Store(true)
					h.oomReason.Store(&reason)
					signalHandleKill(h)
					delete(pausedAt, h)
				}
				syscall.Sync()
				emergencySince = time.Time{}
				if time.Since(lastLog) > 2*time.Second {
					lastLog = time.Now()
					fmt.Fprintf(os.Stderr, "[nano-memguard] EMERGENCY kill after grace: eff=%s current=%s max=%s\n", fmtBytes(uint64(eff)), fmtBytes(uint64(s.Current)), fmtBytes(uint64(s.Max)))
				}
			} else {
				doSync(now)
				if time.Since(lastLog) > 2*time.Second {
					lastLog = time.Now()
					fmt.Fprintf(os.Stderr, "[nano-memguard] emergency pause+sync grace: eff=%s current=%s max=%s\n", fmtBytes(uint64(eff)), fmtBytes(uint64(s.Current)), fmtBytes(uint64(s.Max)))
				}
			}
			continue
		}
		emergencySince = time.Time{}

		// Warning band: only throttle when there is real non-anon pressure (dirty pages, tmpfs,
		// unreclaimable slab). Pure anonymous RSS growth is handled by the per-handle RSS watchdog
		// against each job's own MemLimitMB so it reports accurate "RSS watchdog" reasons.
		needSync := false
		if eff >= warnAt && s.NonAnon >= 4<<20 {
			for _, h := range handles {
				ts, isP := pausedAt[h]
				act := decideGuardAction(eff, s.Max, isP, now.Sub(ts))
				switch act {
				case actionPauseAndSync:
					pauseHandle(h)
					pausedAt[h] = now
					needSync = true
				case actionHoldPause:
					needSync = true
				case actionResume:
					resumeHandle(h)
					delete(pausedAt, h)
				case actionKillJob:
					reason := fmt.Sprintf("cgroup memory guard: job remained unflushable for >%s while effective pressure at %s / %s (tmpfs or dirty-cache pressure)", maxPauseBeforeKill, fmtBytes(uint64(eff)), fmtBytes(uint64(s.Max)))
					h.oomKilled.Store(true)
					h.oomReason.Store(&reason)
					signalHandleKill(h)
					delete(pausedAt, h)
				}
			}
		} else {
			// No non-anon pressure: resume anything paused once effective pressure is below resumeAt.
			if eff < s.Max*resumePct/100 {
				for h := range pausedAt {
					resumeHandle(h)
					delete(pausedAt, h)
				}
			}
		}
		if needSync {
			doSync(now)
		}
		if eff >= warnAt && time.Since(lastLog) > 2*time.Second {
			lastLog = time.Now()
			fmt.Fprintf(os.Stderr, "[nano-memguard] throttling: eff=%s (anon=%s dirty=%s shmem=%s) current=%s max=%s\n",
				fmtBytes(uint64(eff)), fmtBytes(uint64(s.Anon)), fmtBytes(uint64(s.Dirty)), fmtBytes(uint64(s.Shmem)), fmtBytes(uint64(s.Current)), fmtBytes(uint64(s.Max)))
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

// CgroupMemStats exposes tightest cgroup current/max for web overview.
func CgroupMemStats() (int64, int64) {
	c, m, ok := cgroupMemStats()
	if !ok {
		return 0, 0
	}
	return c, m
}
