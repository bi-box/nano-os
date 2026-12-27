//go:build !linux && !windows

package runner

import (
	"os"
	"os/exec"
)

func useSelfSandbox() bool { return false }

func applyProcAttr(cmd *exec.Cmd) {}

func getPGID(pid int) (int, error) { return pid, nil }

func signalGroupTerm(pgid, pid int) {
	if p, err := os.FindProcess(pid); err == nil {
		_ = p.Kill()
	}
}

func killGroupAndPIDs(pgid int, pids []int) {
	for _, p := range pids {
		pproc, err := os.FindProcess(p)
		if err == nil {
			_ = pproc.Kill()
		}
	}
}

func sampleTreeRSS(rootPID, pgid int) (uint64, []int) {
	return 0, []int{rootPID}
}

func cleanupLeftoverProcesses(rootPID, pgid int) {}

func SandboxExec(argv []string, fsizeMB, cpuSec, nofile int) error {
	if len(argv) == 0 {
		return os.ErrInvalid
	}
	c := exec.Command(argv[0], argv[1:]...)
	c.Stdin, c.Stdout, c.Stderr = os.Stdin, os.Stdout, os.Stderr
	return c.Run()
}
