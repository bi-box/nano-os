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
	if got := adjustPausedAction(actionHoldPause, true, atWall); got != actionKillJob {
		t.Fatalf("paused unflushable job at hard wall should be killed, got %v", got)
	}
	headroom := memSample{Current: 45 << 20, Max: max, Effective: 50 << 20, Shmem: 40 << 20}
	if got := adjustPausedAction(actionHoldPause, true, headroom); got != actionHoldPause {
		t.Fatalf("paused job with headroom should keep grace, got %v", got)
	}
	dirtyOnly := memSample{Current: hardWallBytes(max), Max: max, Effective: 50 << 20, Dirty: 40 << 20}
	if got := adjustPausedAction(actionHoldPause, true, dirtyOnly); got != actionHoldPause {
		t.Fatalf("dirty-only pressure should keep writeback grace, got %v", got)
	}
	if got := adjustPausedAction(actionPauseAndSync, false, atWall); got != actionPauseAndSync {
		t.Fatalf("unpaused job should still be paused first, got %v", got)
	}
}

func TestKernelHighTargetBytesAndShmemKill(t *testing.T) {
	max := int64(64 << 20)
	h := kernelHighTargetBytes(max)
	if h != max*78/100 {
		t.Fatalf("unexpected high target %d", h)
	}
	// Leaves ~14 MiB headroom below 64 MiB max and sits well above normal working set
	// (~25-35 MiB) so sshd/panel never sit in memory.high penalty sleeps in steady state.
	if max-h < 13<<20 {
		t.Fatalf("headroom too small: %d bytes", max-h)
	}
	if kernelHighTargetBytes(0) != 0 {
		t.Fatal("zero max must yield 0")
	}

	// Small shmem (idle baseline) never triggers kill.
	if shouldKillShmemJob(memSample{Current: 40 << 20, Max: max, Shmem: 64 << 10}) {
		t.Fatal("small shmem must not trigger kill")
	}
	// High shmem + Current >= 60% triggers kill.
	if !shouldKillShmemJob(memSample{Current: 33 << 20, Max: max, Shmem: 8 << 20}) {
		t.Fatal("8MiB shmem at 40MiB current should trigger kill")
	}
	// High shmem but very low total pressure (Current 20MiB, eff 25MiB) does not kill.
	if shouldKillShmemJob(memSample{Current: 20 << 20, Max: max, Effective: 25 << 20, Shmem: 8 << 20}) {
		t.Fatal("low total pressure with moderate shmem should not prematurely kill")
	}
}
