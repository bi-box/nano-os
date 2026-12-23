//go:build linux

package tunnel

import (
	"os/exec"
	"syscall"
)

func setTunnelProcAttr(cmd *exec.Cmd) {
	// Pdeathsig ensures tunnel ssh client dies immediately if nano daemon exits (no orphan tunnels).
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true, Pdeathsig: syscall.SIGKILL}
}
