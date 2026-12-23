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
