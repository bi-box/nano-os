//go:build !linux && !windows

package tunnel

import "os/exec"

func setTunnelProcAttr(cmd *exec.Cmd) {}
