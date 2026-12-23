package sysmon

import (
	"context"
	"sync/atomic"
	"testing"
	"time"
)

func TestPortGuardHealsOnlyWhenClosedAndRespectsCooldown(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 700*time.Millisecond)
	defer cancel()
	var portOpen atomic.Bool
	portOpen.Store(false)
	var heals atomic.Int32

	runPortGuardLoop(ctx, 40*time.Millisecond, 150*time.Millisecond,
		func() bool { return portOpen.Load() },
		func() error { heals.Add(1); return nil },
		func(string, ...any) {},
	)

	got := heals.Load()
	// Over 700ms with port permanently closed and 150ms cooldown, expect ~3-4 heals, never 17 heals (no cooldown).
	if got < 2 || got > 8 {
		t.Fatalf("unexpected heal count %d", got)
	}

	// When port open, no heals at all.
	heals.Store(0)
	portOpen.Store(true)
	ctx2, cancel2 := context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer cancel2()
	runPortGuardLoop(ctx2, 40*time.Millisecond, 50*time.Millisecond,
		func() bool { return portOpen.Load() },
		func() error { heals.Add(1); return nil },
		func(string, ...any) {},
	)
	if heals.Load() != 0 {
		t.Fatalf("heal called on healthy port: %d", heals.Load())
	}
}
