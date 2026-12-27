//go:build windows

package tunnel

import (
	"os/exec"
	"syscall"
)

func setTunnelProcAttr(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{HideWindow: true}
}
