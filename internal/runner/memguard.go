package runner

import (
	"time"
)

// Userspace `memory.high` thresholds for small-memory containers where the kernel refuses cgroup delegation.
//   - >= warnPct (70%): pause job process groups (SIGSTOP) + async sync() to flush dirty page cache.
//   - < resumePct (62%): resume paused jobs (SIGCONT); hysteresis band avoids oscillation.
//   - >= killPct (80%): emergency. Newly crossing jobs are SIGSTOPped first (never killed instantly):
//     once all jobs are paused no further memory can be allocated, giving kernel writeback a grace window
//     (emergencyGrace, default 3s) to flush dirty pages. If usage drops back, jobs resume; if it stays
//     above the emergency line after the grace period (e.g. tmpfs where sync cannot free pages), kill all.
//   - If a job remains paused above warnPct for > maxPauseBeforeKill (6s), kill that job.
const (
	warnPct            = 70
	resumePct          = 62
	killPct            = 80
	maxPauseBeforeKill = 6 * time.Second
	emergencyGrace     = 3 * time.Second
	// emergencyHardWallPct: at/above this share of memory.current/memory.max there is no
	// headroom left for writeback to drain before the kernel invokes its own OOM killer,
	// so emergency kills immediately instead of waiting emergencyGrace.
	emergencyHardWallPct = 92
	// emergencyShmemKillBytes: tmpfs/shmem pages cannot be reclaimed by sync(), so an
	// emergency driven by shmem must kill the writer immediately.
	emergencyShmemKillBytes = 4 << 20
)

type guardAction int

const (
	actionNone guardAction = iota
	actionHoldPause
	actionPauseAndSync
	actionResume
	actionKillJob
	actionKillAllEmergency
)

type emergencyAction int

const (
	emergencyPauseHold emergencyAction = iota
	emergencyKillAll
)

// decideEmergency decides what to do once cgroup usage is at/above killPct.
// It never returns emergencyKillAll until all jobs are paused and the grace window has elapsed.
func decideEmergency(allPaused bool, emergencyFor time.Duration) emergencyAction {
	if !allPaused || emergencyFor < emergencyGrace {
		return emergencyPauseHold
	}
	return emergencyKillAll
}

// emergencyNeedsImmediateKill reports whether waiting the emergency grace window is
// pointless or dangerous: shmem/tmpfs cannot be flushed by sync, and when memory.current
// is already at the hard wall the kernel OOM killer can fire at any moment (and on this
// container it targets the daemon, whose anonymous RSS is the largest).
func emergencyNeedsImmediateKill(s memSample) bool {
	if s.Max <= 0 {
		return false
	}
	if s.Current >= hardWallBytes(s.Max) {
		return true
	}
	return s.Shmem >= emergencyShmemKillBytes
}

// hardWallBytes returns the memory.current level at which waiting for writeback is no
// longer safe because the kernel OOM killer may fire immediately.
func hardWallBytes(max int64) int64 {
	if max <= 0 {
		return 0
	}
	return (max*emergencyHardWallPct + 99) / 100
}

// adjustPausedAction shortens the 6s pause grace for an already-paused job when its
// unflushable shmem pressure sits at the hard wall: holding it longer gains nothing and
// keeps the kernel OOM killer one allocation away from killing the daemon.
func adjustPausedAction(act guardAction, isPaused bool, s memSample) guardAction {
	if isPaused && act == actionHoldPause && s.Shmem >= emergencyShmemKillBytes && s.Current >= hardWallBytes(s.Max) {
		return actionKillJob
	}
	return act
}

// kernelHighTargetBytes computes the kernel-native cgroup v2 memory.high value to apply
// on this cgroup root: 68% of memory.max (≈43.5 MiB on a 64 MiB box), leaving ~20 MiB
// headroom below memory.max for anonymous bursts by panel/sshd. Unlike userspace 5ms
// SIGSTOP polling — which cannot catch a 2 GB/s dd writer that jumps 15 MiB in one tick —
// kernel memory.high throttles page allocations directly inside the kernel.
func kernelHighTargetBytes(max int64) int64 {
	if max <= 0 {
		return 0
	}
	h := max * 68 / 100
	if h < 16<<20 {
		h = 16 << 20 // don't set absurdly tiny high on very small cgroups
	}
	if h >= max {
		h = max * 80 / 100
	}
	return h
}

// shouldKillShmemJob identifies tmpfs/shmem-heavy jobs to terminate promptly (tmpfs
// cannot be flushed by sync(), and the smoke contract expects abusive tmpfs bombs to
// be reported as oom_killed rather than slowly written). Requires >=4 MiB shmem (idle
// baseline on target is ~12 KB shmem) AND meaningful total pressure.
func shouldKillShmemJob(s memSample) bool {
	if s.Max <= 0 || s.Shmem < emergencyShmemKillBytes {
		return false
	}
	return s.Current >= s.Max*60/100 || s.Effective >= s.Max*warnPct/100
}

type memSample struct {
	Current   int64 // memory.current (includes reclaimable clean cache)
	Max       int64 // memory.max of tightest finite ancestor
	Effective int64 // anon + dirty + writeback + shmem + unreclaimable kernel
	Anon      int64
	NonAnon   int64 // effective - anon (dirty/writeback/shmem/slab/...)
	Dirty     int64
	Writeback int64
	Shmem     int64
	HasStat   bool
}

// parseMemStat computes effective memory pressure from cgroup v2 memory.stat, excluding
// reclaimable clean file page cache which the kernel evicts on demand.
// Byte-level parsing avoids per-tick string/slice allocations (the guard samples every 5ms).
func parseMemStat(b []byte, s *memSample) {
	var anon, dirty, wb, shmem, slabUnreclaim, kstack, ptables, sock, slab, slabReclaim int64
	found := false
	for i := 0; i < len(b); {
		ks := i
		for i < len(b) && b[i] != ' ' && b[i] != '\n' {
			i++
		}
		key := b[ks:i]
		for i < len(b) && b[i] == ' ' {
			i++
		}
		var v int64
		valid := false
		for i < len(b) && b[i] >= '0' && b[i] <= '9' {
			v = v*10 + int64(b[i]-'0')
			valid = true
			i++
		}
		for i < len(b) && b[i] != '\n' {
			i++
		}
		if i < len(b) {
			i++ // skip '\n'
		}
		if !valid {
			continue
		}
		switch string(key) {
		case "anon":
			anon = v
			found = true
		case "file_dirty":
			dirty = v
		case "file_writeback":
			wb = v
		case "shmem":
			shmem = v
		case "slab_unreclaimable":
			slabUnreclaim = v
		case "slab":
			slab = v
		case "slab_reclaimable":
			slabReclaim = v
		case "kernel_stack":
			kstack = v
		case "pagetables":
			ptables = v
		case "sock":
			sock = v
		}
	}
	if !found {
		return
	}
	if slabUnreclaim == 0 && slab > slabReclaim {
		slabUnreclaim = slab - slabReclaim
	}
	s.Anon = anon
	s.Dirty = dirty
	s.Writeback = wb
	s.Shmem = shmem
	s.NonAnon = dirty + wb + shmem + slabUnreclaim + kstack + ptables + sock
	s.Effective = anon + s.NonAnon
	s.HasStat = true
}

func decideGuardAction(cur, max int64, isPaused bool, pausedDur time.Duration) guardAction {
	if max <= 0 {
		return actionNone
	}
	warnAt := max * warnPct / 100
	resumeAt := max * resumePct / 100
	killAt := max * killPct / 100

	if cur >= killAt {
		return actionKillAllEmergency
	}
	if cur >= warnAt {
		if isPaused {
			if pausedDur >= maxPauseBeforeKill {
				return actionKillJob
			}
			return actionHoldPause
		}
		return actionPauseAndSync
	}
	if cur < resumeAt {
		if isPaused {
			return actionResume
		}
		return actionNone
	}
	if isPaused {
		return actionHoldPause
	}
	return actionNone
}
