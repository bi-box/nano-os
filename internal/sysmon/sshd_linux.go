//go:build linux

package sysmon

import (
	"context"
	"fmt"
	"net"
	"os"
	"os/exec"
	"syscall"
	"time"
)

// StartSSHDGuard revives sshd if it was killed by an external OOM or manual crash.
// Why: on 64 MiB NAT containers, an OOM that kills sshd leaves OpenRC's "running" container
// completely unreachable over SSH (OpenRC does not supervise non-supervise-daemon services).
// Set NANO_SSHD_GUARD=0 to opt out.
func StartSSHDGuard(ctx context.Context) {
	if os.Getenv("NANO_SSHD_GUARD") == "0" {
		return
	}
	sshdPath := "/usr/sbin/sshd"
	if _, err := os.Stat(sshdPath); err != nil || os.Geteuid() != 0 {
		return
	}
	check := func() bool {
		c, err := net.DialTimeout("tcp", "127.0.0.1:22", 700*time.Millisecond)
		if err == nil {
			c.Close()
			return true
		}
		return false
	}
	heal := func() error {
		cmd := exec.Command(sshdPath)
		cmd.Stdout = nil
		cmd.Stderr = nil
		// Detach into its own session; do NOT set Pdeathsig (sshd must survive nano restarts).
		cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
		cmd.Env = []string{"PATH=/usr/sbin:/usr/bin:/sbin:/bin", "HOME=/root"}
		return cmd.Run()
	}
	logf := func(format string, a ...any) {
		fmt.Fprintf(os.Stderr, format+"\n", a...)
	}
	// Delay first check by 12s so normal boot ordering starts sshd first.
	select {
	case <-time.After(12 * time.Second):
	case <-ctx.Done():
		return
	}
	go runPortGuardLoop(ctx, 5*time.Second, 20*time.Second, check, heal, logf)
}
