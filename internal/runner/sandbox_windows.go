//go:build windows

package runner

import (
	"os"
	"os/exec"
	"strconv"
	"syscall"
)

func useSelfSandbox() bool { return false }

func applyProcAttr(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{HideWindow: true}
}

func getPGID(pid int) (int, error) { return pid, nil }

func killTreeWin(pid int) {
	if pid <= 0 {
		return
	}
	tk := exec.Command("taskkill", "/T", "/F", "/PID", strconv.Itoa(pid))
	tk.SysProcAttr = &syscall.SysProcAttr{HideWindow: true}
	if err := tk.Run(); err != nil {
		if p, perr := os.FindProcess(pid); perr == nil {
			_ = p.Kill()
		}
	}
}

func signalGroupTerm(pgid, pid int) {
	killTreeWin(pid)
}

func killGroupAndPIDs(pgid int, pids []int) {
	seen := map[int]bool{}
	for _, p := range pids {
		if p > 0 && !seen[p] {
			seen[p] = true
			killTreeWin(p)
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
