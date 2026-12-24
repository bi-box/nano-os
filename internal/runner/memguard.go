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
	// shmemCurrentKillPct: for a PAUSED job with unflushable shmem present, once total
	// cgroup memory.current (which ALSO counts file page cache!) reaches this share of
	// max we must kill immediately. Waiting longer leaves too little headroom for an
	// incoming SSH session (sshd-session+sh+rm) to unlink the tmpfs file without tripping
	// the kernel cgroup OOM killer at 100%.
	shmemCurrentKillPct = 86
	// currentPausePct: when TRUE cgroup memory.current (incl. dirty/clean page cache left
	// by prior jobs) reaches 85% of max, SIGSTOP all active job groups and kick sync()
	// immediately. Stopped jobs cannot allocate another byte, freezing Current so kernel
	// OOM cannot fire; writeback/eviction then drains dirty/clean cache during grace.
	currentPausePct = 85
	// currentResumePct: hysteresis exit — once Current drops below 72% after cache flush,
	// SIGCONT all handles cleanly so innocent jobs (e.g. a sleep after a previous dd job's
	// leftover dirty pages) are never falsely OOM-killed.
	currentResumePct = 72
	// currentGraceFlush / currentGraceShmem: sync() flushes dirty disk pages in a few hundred
	// ms, but can NEVER free tmpfs shmem — so shmem-polluted pressure gets only 200ms grace.
	currentGraceFlush = 800 * time.Millisecond
	currentGraceShmem = 200 * time.Millisecond
	// currentKillNowPct: emergency bypass — at 93% Current SIGKILL immediately even inside grace.
	currentKillNowPct = 93
	// maxShmemPauseBeforeKill: sync() can flush dirty disk pages but NEVER tmpfs shmem.
	// Holding a paused shmem writer for the full 6s dirty-page grace gains nothing and
	// keeps memory.current hovering near the hard wall; kill after 1.2s instead.
	maxShmemPauseBeforeKill = 1200 * time.Millisecond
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
type currentBandDecision int

const (
	curBandNormal currentBandDecision = iota // below pause band: let normal eff logic run
	curBandHold                              // >=85% Current: SIGSTOP handles + sync, keep holding within grace
	curBandResume                            // dropped below 72% Current: SIGCONT all paused handles
	curBandKill                              // grace expired unflushed or >=93% Current: SIGKILL handles
)

// decideCurrentBand implements memory.high-like hysteresis on REAL memory.current.
// holdStart tracks when the CURRENT episode first entered >=85% (pass zero duration on
// first tick). Separating Resume from Normal lets the caller reset holdStart cleanly.
func decideCurrentBand(s memSample, heldFor time.Duration) currentBandDecision {
	if s.Max <= 0 {
		return curBandNormal
	}
	pauseAt := s.Max * currentPausePct / 100
	resumeAt := s.Max * currentResumePct / 100
	killNowAt := s.Max * currentKillNowPct / 100
	if s.Current < pauseAt {
		if s.Current < resumeAt {
			return curBandResume
		}
		// Between 72% and 85%: keep holding paused jobs until fully drained below 72%.
		return curBandHold
	}
	if s.Current >= killNowAt {
		return curBandKill
	}
	grace := currentGraceFlush
	if s.Shmem >= emergencyShmemKillBytes {
		grace = currentGraceShmem
	}
	if heldFor >= grace {
		return curBandKill
	}
	return curBandHold
}

func hardWallBytes(max int64) int64 {
	if max <= 0 {
		return 0
	}
	return (max*emergencyHardWallPct + 99) / 100
}

// adjustPausedAction shortens the 6s dirty-page pause grace for an already-paused job
// when it is holding unflushable tmpfs/shmem (>= emergencyShmemKillBytes; idle cgroups
// have only ~12 KB shmem). Holding such a writer never reclaims tmpfs pages via sync():
// kill it when memory.current approaches 86% (leaving headroom for cleanup processes),
// or after maxShmemPauseBeforeKill (1.2s), whichever comes first.
func adjustPausedAction(act guardAction, isPaused bool, s memSample, pauseDur time.Duration) guardAction {
	if !isPaused || act != actionHoldPause || s.Shmem < emergencyShmemKillBytes || s.Max <= 0 {
		return act
	}
	if s.Current >= hardWallBytes(s.Max) ||
		s.Current >= s.Max*shmemCurrentKillPct/100 ||
		pauseDur >= maxShmemPauseBeforeKill {
		return actionKillJob
	}
	return act
}

// shouldManageWarnBand reports whether the guard should run per-handle pause/sync/kill
// decisions this tick. Besides the normal effective-pressure warning band, it ALSO
// enters when (a) shmemCurrentKillPct total-current pressure is reached (shmemHigh), or
// (b) already-paused jobs coexist with unflushable shmem above resumePct — otherwise
// a paused shmem writer settling at 62%-70% eff would sit in the hysteresis `else`
// branch and bypass maxShmemPauseBeforeKill until eff flickered above warnPct >6s.
func shouldManageWarnBand(eff, max, nonAnon int64, shmemHigh bool, shmem int64, numPaused int) bool {
	if max <= 0 || nonAnon < 4<<20 {
		return false
	}
	if shmemHigh && shmem >= emergencyShmemKillBytes {
		return true
	}
	if eff >= max*warnPct/100 {
		return true
	}
	// Hysteresis band (resumePct..warnPct): keep managing already-paused shmem holders.
	return numPaused > 0 && shmem >= emergencyShmemKillBytes && eff >= max*resumePct/100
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
