package sysmon

import (
	"context"
	"time"
)

// runPortGuardLoop checks a local TCP port periodically and calls heal when it is down,
// with a minimum cooldown between heal attempts. Pure coordination logic (unit-testable).
func runPortGuardLoop(ctx context.Context, interval, cooldown time.Duration, check func() bool, heal func() error, logf func(string, ...any)) {
	t := time.NewTicker(interval)
	defer t.Stop()
	var lastHeal time.Time
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			if check() {
				continue
			}
			if time.Since(lastHeal) < cooldown {
				continue
			}
			lastHeal = time.Now()
			if err := heal(); err != nil {
				logf("[nano-sshd-guard] heal failed: %v", err)
			} else {
				logf("[nano-sshd-guard] local sshd port closed; sshd restart attempted")
			}
		}
	}
}
