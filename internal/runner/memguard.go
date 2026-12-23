package runner

import "time"

// Userspace `memory.high` thresholds for small-memory containers where the kernel refuses cgroup delegation.
//   - >= warnPct (70%): pause job process groups (SIGSTOP) + async sync() to flush dirty page cache.
//   - < resumePct (62%): resume paused jobs (SIGCONT); hysteresis band avoids oscillation.
//   - >= killPct (80%): immediately SIGKILL all managed jobs to protect daemon and sshd.
//   - If a job remains paused above warnPct for > 4s (typical of tmpfs where sync cannot flush pages),
//     kill that job rather than waiting against memory.max.
const (
	warnPct            = 70
	resumePct          = 62
	killPct            = 80
	maxPauseBeforeKill = 4 * time.Second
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
