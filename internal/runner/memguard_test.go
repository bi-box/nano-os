package runner

import (
	"testing"
	"time"
)

func TestDecideGuardAction(t *testing.T) {
	max := int64(64 << 20) // 64 MiB
	warnAt := max * 70 / 100
	resumeAt := max * 62 / 100
	killAt := max * 80 / 100

	cases := []struct {
		name     string
		cur      int64
		paused   bool
		pauseDur time.Duration
		want     guardAction
	}{
		{"normal low usage unpaused", max / 2, false, 0, actionNone},
		{"normal low usage paused -> resume", max / 2, true, time.Second, actionResume},
		{"warn band fresh unpaused -> pause+sync", warnAt + 100, false, 0, actionPauseAndSync},
		{"warn band already paused <6s -> hold", warnAt + 100, true, 2 * time.Second, actionHoldPause},
		{"warn band already paused >6s (tmpfs unflushable) -> kill", warnAt + 100, true, 7 * time.Second, actionKillJob},
		{"emergency >=80% unpaused -> kill all", killAt + 1, false, 0, actionKillAllEmergency},
		{"emergency >=80% paused -> kill all", killAt + 1, true, 100 * time.Millisecond, actionKillAllEmergency},
		{"hysteresis band paused -> hold paused", (resumeAt + warnAt) / 2, true, time.Second, actionHoldPause},
		{"hysteresis band unpaused -> stay unpaused", (resumeAt + warnAt) / 2, false, 0, actionNone},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := decideGuardAction(tc.cur, max, tc.paused, tc.pauseDur)
			if got != tc.want {
				t.Fatalf("cur=%d paused=%v dur=%v -> action %d, want %d", tc.cur, tc.paused, tc.pauseDur, got, tc.want)
			}
		})
	}
}

func TestDecideEmergencyNeverKillsBeforePauseAndGrace(t *testing.T) {
	if got := decideEmergency(false, 0); got != emergencyPauseHold {
		t.Fatal("must pause unpaused jobs first, never kill immediately")
	}
	if got := decideEmergency(true, 0); got != emergencyPauseHold {
		t.Fatal("must hold during grace window")
	}
	if got := decideEmergency(true, emergencyGrace-10*time.Millisecond); got != emergencyPauseHold {
		t.Fatal("must hold just before grace expires")
	}
	if got := decideEmergency(true, emergencyGrace); got != emergencyKillAll {
		t.Fatal("must kill after grace when unflushable")
	}
}

func TestEmergencyNeedsImmediateKill(t *testing.T) {
	max := int64(64 << 20)
	cases := []struct {
		name string
		s    memSample
		want bool
	}{
		{"dirty pages with headroom -> grace", memSample{Current: 40 << 20, Max: max, Effective: 54 << 20, Dirty: 40 << 20}, false},
		{"near hard wall -> immediate", memSample{Current: 60 << 20, Max: max, Effective: 52 << 20, Dirty: 40 << 20}, true},
		{"exact 92% wall -> immediate", memSample{Current: (max*emergencyHardWallPct + 99) / 100, Max: max, Effective: 52 << 20}, true},
		{"just below wall -> grace", memSample{Current: (max*emergencyHardWallPct+99)/100 - 1, Max: max, Effective: 52 << 20, Dirty: 40 << 20}, false},
		{"tmpfs shmem -> immediate", memSample{Current: 40 << 20, Max: max, Effective: 52 << 20, Shmem: emergencyShmemKillBytes}, true},
		{"small shmem -> grace", memSample{Current: 40 << 20, Max: max, Effective: 52 << 20, Shmem: emergencyShmemKillBytes - 1, Dirty: 40 << 20}, false},
		{"invalid max -> no kill", memSample{Current: 60 << 20, Max: 0}, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := emergencyNeedsImmediateKill(tc.s); got != tc.want {
				t.Fatalf("got %v want %v for %+v", got, tc.want, tc.s)
			}
		})
	}
}

func TestAdjustPausedActionShortensGraceAtHardWall(t *testing.T) {
	max := int64(64 << 20)
	atWall := memSample{Current: hardWallBytes(max), Max: max, Effective: 50 << 20, Shmem: 40 << 20}
	if got := adjustPausedAction(actionHoldPause, true, atWall, time.Second); got != actionKillJob {
		t.Fatalf("paused unflushable job at hard wall should be killed, got %v", got)
	}
	headroom := memSample{Current: 45 << 20, Max: max, Effective: 50 << 20, Shmem: 40 << 20}
	if got := adjustPausedAction(actionHoldPause, true, headroom, time.Second); got != actionHoldPause {
		t.Fatalf("paused job with headroom should keep grace, got %v", got)
	}
	dirtyOnly := memSample{Current: hardWallBytes(max), Max: max, Effective: 50 << 20, Dirty: 40 << 20}
	if got := adjustPausedAction(actionHoldPause, true, dirtyOnly, time.Second); got != actionHoldPause {
		t.Fatalf("dirty-only pressure should keep writeback grace, got %v", got)
	}
	if got := adjustPausedAction(actionPauseAndSync, false, atWall, 0); got != actionPauseAndSync {
		t.Fatalf("unpaused job should still be paused first, got %v", got)
	}
}

func TestAdjustPausedActionShmemCurrentWallAndShortGrace(t *testing.T) {
	max := int64(64 << 20)
	at86 := memSample{Current: max * 86 / 100, Max: max, Effective: 46 << 20, Shmem: 30 << 20}
	// Below the old 92% hardWall (86% < 92%), unflushable shmem must STILL trigger kill.
	if got := adjustPausedAction(actionHoldPause, true, at86, 100*time.Millisecond); got != actionKillJob {
		t.Fatalf("paused shmem job at 86%% current should be killed, got %v", got)
	}
	// Below 86% current but held >=1.2s (shmem cannot be flushed by sync) -> kill.
	at80 := memSample{Current: max * 80 / 100, Max: max, Effective: 46 << 20, Shmem: 25 << 20}
	if got := adjustPausedAction(actionHoldPause, true, at80, maxShmemPauseBeforeKill); got != actionKillJob {
		t.Fatalf("paused shmem job held past 1.2s should be killed, got %v", got)
	}
	// Same pause duration (1.2s) for dirty-page-only pressure (shmem < 4MiB) keeps grace.
	dirtyOnly := memSample{Current: max * 75 / 100, Max: max, Effective: 46 << 20, Shmem: 1 << 20, Dirty: 20 << 20}
	if got := adjustPausedAction(actionHoldPause, true, dirtyOnly, maxShmemPauseBeforeKill); got != actionHoldPause {
		t.Fatalf("dirty-page job must keep 6s sync grace, got %v", got)
	}
	// Never override resume: if pressure dropped below resumePct, resume the job.
	if got := adjustPausedAction(actionResume, true, at86, 5*time.Second); got != actionResume {
		t.Fatalf("must not override actionResume, got %v", got)
	}
}

func TestShouldManageWarnBandHysteresisShmem(t *testing.T) {
	max := int64(64 << 20)
	resumeAt := max * resumePct / 100
	warnAt := max * warnPct / 100
	mid := (resumeAt + warnAt) / 2 // e.g. 44.25 MiB (69%)
	// Paused shmem job settling in hysteresis band MUST still be managed (for 1.2s kill).
	if !shouldManageWarnBand(mid, max, 30<<20, false, 25<<20, 1) {
		t.Fatal("paused shmem job in hysteresis band must stay under management")
	}
	// Same hysteresis pressure with NO paused jobs and no shmemHigh -> not managed.
	if shouldManageWarnBand(mid, max, 30<<20, false, 0, 0) {
		t.Fatal("hysteresis band with nothing paused should not enter management")
	}
	// Paused shmem job below resumePct -> let resume logic handle it (not managed here).
	if shouldManageWarnBand(resumeAt-1, max, 30<<20, false, 25<<20, 1) {
		t.Fatal("below resumePct should go to resume branch")
	}
	// Pure anon pressure (<4MiB nonAnon) never managed by non-anon guard.
	if shouldManageWarnBand(warnAt+1<<20, max, 1<<20, false, 0, 0) {
		t.Fatal("pure anonymous RSS pressure must be left to RSS watchdog")
	}
}

func TestDecideCurrentBandHysteresisAndGrace(t *testing.T) {
	max := int64(64 << 20)
	mk := func(curPct int64, shmem int64) memSample {
		return memSample{Current: max * curPct / 100, Max: max, Shmem: shmem}
	}
	// Fresh entry at 86% (<93% wall, held 0ms) -> hold (SIGSTOP + sync).
	if got := decideCurrentBand(mk(86, 0), 0); got != curBandHold {
		t.Fatalf("86%% first tick want hold, got %v", got)
	}
	// Dirty cache still above 85% after 900ms grace -> kill.
	if got := decideCurrentBand(mk(87, 0), currentGraceFlush); got != curBandKill {
		t.Fatalf("held past 800ms unflushed want kill, got %v", got)
	}
	// Shmem present: after 200ms grace -> kill even though 800ms flush grace not reached.
	if got := decideCurrentBand(mk(86, 10<<20), currentGraceShmem); got != curBandKill {
		t.Fatalf("shmem held past 200ms want kill, got %v", got)
	}
	// Shmem at 100ms (<200ms) still in hold (gives chance to stop cleanly).
	if got := decideCurrentBand(mk(86, 10<<20), 100*time.Millisecond); got != curBandHold {
		t.Fatalf("shmem 100ms want hold, got %v", got)
	}
	// Dropped into 72%-85% middle zone while holding -> still hold (don't release half-flushed).
	if got := decideCurrentBand(mk(78, 0), time.Second); got != curBandHold {
		t.Fatalf("78%% middle zone want hold, got %v", got)
	}
	// Dropped below 72% -> resume (innocent jobs survive once dirty cache flushed).
	if got := decideCurrentBand(mk(60, 0), time.Second); got != curBandResume {
		t.Fatalf("60%% want resume, got %v", got)
	}
	// Instant 94% Current bypasses grace -> immediate kill.
	if got := decideCurrentBand(mk(94, 0), 0); got != curBandKill {
		t.Fatalf("94%% want immediate kill, got %v", got)
	}
	// Invalid max -> normal.
	if got := decideCurrentBand(memSample{}, time.Hour); got != curBandNormal {
		t.Fatalf("invalid max want normal, got %v", got)
	}
}
