package runner

import (
	"strconv"
	"strings"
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
func parseMemStat(b []byte, s *memSample) {
	var anon, dirty, wb, shmem, slabUnreclaim, kstack, ptables, sock, slab, slabReclaim int64
	found := false
	for _, line := range strings.Split(string(b), "\n") {
		fields := strings.Fields(line)
		if len(fields) != 2 {
			continue
		}
		v, err := strconv.ParseInt(fields[1], 10, 64)
		if err != nil {
			continue
		}
		switch fields[0] {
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
