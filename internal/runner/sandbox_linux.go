//go:build linux

package runner

import (
	"bufio"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"syscall"
)

func useSelfSandbox() bool { return true }

func applyProcAttr(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{
		Setpgid:   true,
		Pdeathsig: syscall.SIGKILL,
	}
}

func getPGID(pid int) (int, error) { return syscall.Getpgid(pid) }

func killGroupAndPIDs(pgid int, pids []int) {
	if pgid > 0 {
		_ = syscall.Kill(-pgid, syscall.SIGKILL)
	}
	for _, p := range pids {
		_ = syscall.Kill(p, syscall.SIGKILL)
	}
}

func signalGroupTerm(pgid, pid int) {
	if pgid > 0 {
		_ = syscall.Kill(-pgid, syscall.SIGTERM)
	}
	_ = syscall.Kill(pid, syscall.SIGTERM)
}

// SandboxExec runs inside `nano __run` before execve. It applies RLIMITs then replaces itself.
func SandboxExec(argv []string, fsizeMB, cpuSec, nofile int) error {
	if len(argv) == 0 {
		return errors.New("__run requires command after --")
	}
	if fsizeMB > 0 {
		lim := uint64(fsizeMB) << 20
		_ = syscall.Setrlimit(syscall.RLIMIT_FSIZE, &syscall.Rlimit{Cur: lim, Max: lim})
	}
	if cpuSec > 0 {
		_ = syscall.Setrlimit(syscall.RLIMIT_CPU, &syscall.Rlimit{Cur: uint64(cpuSec), Max: uint64(cpuSec + 5)})
	}
	_ = syscall.Setrlimit(syscall.RLIMIT_CORE, &syscall.Rlimit{Cur: 0, Max: 0})
	if nofile > 0 {
		var cur syscall.Rlimit
		max := uint64(nofile)
		if syscall.Getrlimit(syscall.RLIMIT_NOFILE, &cur) == nil && cur.Max < max {
			max = cur.Max
		}
		_ = syscall.Setrlimit(syscall.RLIMIT_NOFILE, &syscall.Rlimit{Cur: max, Max: max})
	}
	bin, err := exec.LookPath(argv[0])
	if err != nil {
		return fmt.Errorf("exec %q not found: %w", argv[0], err)
	}
	return syscall.Exec(bin, argv, os.Environ())
}

// sampleTreeRSS sums RSS of all processes in pgid plus all descendants of rootPID.
// Returns total RSS in KiB and the collected PID list.
func sampleTreeRSS(rootPID, pgid int) (uint64, []int) {
	entries, err := os.ReadDir("/proc")
	if err != nil {
		return 0, nil
	}
	type pstat struct{ ppid, pgrp int }
	pstats := make(map[int]pstat, len(entries))
	children := make(map[int][]int, len(entries))
	for _, e := range entries {
		if !e.IsDir() || e.Name()[0] < '0' || e.Name()[0] > '9' {
			continue
		}
		pid, err := strconv.Atoi(e.Name())
		if err != nil {
			continue
		}
		b, err := os.ReadFile(fmt.Sprintf("/proc/%d/stat", pid))
		if err != nil {
			continue
		}
		s := string(b)
		rp := strings.LastIndexByte(s, ')')
		if rp < 0 || rp+2 >= len(s) {
			continue
		}
		fields := strings.Fields(s[rp+2:])
		if len(fields) < 3 {
			continue
		}
		ppid, err1 := strconv.Atoi(fields[1])
		pgrp, err2 := strconv.Atoi(fields[2])
		if err1 != nil || err2 != nil {
			continue
		}
		pstats[pid] = pstat{ppid: ppid, pgrp: pgrp}
		children[ppid] = append(children[ppid], pid)
	}
	selected := make(map[int]bool)
	queue := []int{rootPID}
	visited := map[int]bool{rootPID: true}
	for len(queue) > 0 {
		cur := queue[0]
		queue = queue[1:]
		selected[cur] = true
		for _, ch := range children[cur] {
			if !visited[ch] {
				visited[ch] = true
				queue = append(queue, ch)
			}
		}
	}
	// Pass 2: only read VmRSS status for selected PIDs.
	var sum uint64
	pids := make([]int, 0, 16)
	for pid, ps := range pstats {
		if selected[pid] || (pgid > 0 && ps.pgrp == pgid) {
			sum += readProcRSS(pid)
			pids = append(pids, pid)
		}
	}
	return sum, pids
}

func readProcRSS(pid int) uint64 {
	f, err := os.Open(fmt.Sprintf("/proc/%d/status", pid))
	if err != nil {
		return 0
	}
	defer f.Close()
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		line := sc.Text()
		if strings.HasPrefix(line, "VmRSS:") {
			parts := strings.Fields(line)
			if len(parts) >= 2 {
				v, _ := strconv.ParseUint(parts[1], 10, 64)
				return v
			}
		}
	}
	return 0
}

func cleanupLeftoverProcesses(rootPID, pgid int) {
	// Brief moment for children to exit naturally, then reap stray group members so a
	// finished script never leaks background processes into a 64MB RAM pool.
	if pgid <= 0 {
		return
	}
	_, pids := sampleTreeRSS(rootPID+1<<30, pgid) // match by pgid (rootPID already reaped)
	if len(pids) == 0 {
		return
	}
	_ = syscall.Kill(-pgid, syscall.SIGKILL)
	for _, p := range pids {
		_ = syscall.Kill(p, syscall.SIGKILL)
	}
}
