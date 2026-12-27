//go:build linux

package runner

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"strconv"
	"sync"
	"sync/atomic"
	"syscall"

	"nano/internal/core"
)

func useSelfSandbox() bool { return !core.IsAndroid() }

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
// The whole /proc scan and selection run under one mutex, and callers that arrive
// while a scan is in flight coalesce onto that scan's snapshot (ticket check), so
// concurrent watchdogs trigger a single /proc scan instead of one each. Maps,
// slices and buffers are reused and /proc is read via raw syscalls with byte
// parsing, so a scan allocates only tiny path strings and the returned PID slice.
func sampleTreeRSS(rootPID, pgid int) (uint64, []int) {
	c := treeRSSCache
	ticket := atomic.AddUint64(&c.arrivals, 1)
	c.Lock()
	defer c.Unlock()
	if c.lastScanAt >= ticket {
		// A scan completed while we were waiting for the lock; its snapshot is
		// fresh enough for this caller.
		return c.selectLocked(rootPID, pgid)
	}
	c.runScan()
	c.lastScanAt = atomic.LoadUint64(&c.arrivals)
	return c.selectLocked(rootPID, pgid)
}

type procStatInfo struct {
	ppid, pgrp int
	rssKB      uint64
	mark       uint64 // visited-generation tag, avoids allocating a visited map
}

var treeRSSCache = &treeRSSCacheStruct{
	pstats:   map[int]procStatInfo{},
	children: map[int][]int{},
	pidsBuf:  make([]int, 0, 32),
	queue:    make([]int, 0, 64),
}

type treeRSSCacheStruct struct {
	sync.Mutex
	arrivals   uint64 // atomic; incremented on entry before acquiring the lock
	lastScanAt uint64 // arrivals value covered by the last completed scan
	gen        uint64
	pageKB     uint64
	pstats     map[int]procStatInfo
	children   map[int][]int
	pidsBuf    []int
	queue      []int
	statBuf    [512]byte
	dirBuf     []byte
}

// runScan populates pstats/children. Caller must hold the cache mutex.
func (c *treeRSSCacheStruct) runScan() {
	if c.pageKB == 0 {
		c.pageKB = uint64(os.Getpagesize() / 1024)
	}
	clear(c.pstats)
	for k := range c.children {
		c.children[k] = c.children[k][:0]
	}
	fd, err := syscall.Open("/proc", syscall.O_RDONLY|syscall.O_DIRECTORY|syscall.O_CLOEXEC, 0)
	if err != nil {
		return
	}
	defer syscall.Close(fd)
	if c.dirBuf == nil {
		c.dirBuf = make([]byte, 8192)
	}
	for {
		n, rerr := syscall.ReadDirent(fd, c.dirBuf)
		if n <= 0 || rerr != nil {
			break
		}
		buf := c.dirBuf[:n]
		// struct linux_dirent64 (64-bit Linux, little endian):
		// d_ino u64 @0, d_off i64 @8, d_reclen u16 @16, d_type u8 @18, d_name @19.
		for off := 0; off+19 <= n; {
			reclen := int(binary.LittleEndian.Uint16(buf[off+16 : off+18]))
			if reclen < 19 || off+reclen > n {
				break
			}
			name := buf[off+19 : off+reclen]
			off += reclen
			if i := bytes.IndexByte(name, 0); i >= 0 {
				name = name[:i]
			}
			if len(name) == 0 || name[0] < '0' || name[0] > '9' {
				continue
			}
			pid64, ok := parseUintBytes(name)
			if !ok || pid64 == 0 || pid64 > 1<<31 {
				continue
			}
			pid := int(pid64)
			ppid, pgrp, rssKB, ok := c.readProcStat(pid)
			if !ok {
				continue
			}
			c.pstats[pid] = procStatInfo{ppid: ppid, pgrp: pgrp, rssKB: rssKB}
			c.children[ppid] = append(c.children[ppid], pid)
		}
	}
}

func (c *treeRSSCacheStruct) selectLocked(rootPID, pgid int) (uint64, []int) {
	c.gen++
	gen := c.gen
	c.queue = c.queue[:0]
	c.queue = append(c.queue, rootPID)
	if ri, ok := c.pstats[rootPID]; ok {
		ri.mark = gen
		c.pstats[rootPID] = ri
	}
	for qi := 0; qi < len(c.queue); qi++ {
		cur := c.queue[qi]
		for _, ch := range c.children[cur] {
			if pi, exists := c.pstats[ch]; exists && pi.mark != gen {
				pi.mark = gen
				c.pstats[ch] = pi
				c.queue = append(c.queue, ch)
			}
		}
	}
	sum := uint64(0)
	pidsTmp := c.pidsBuf[:0]
	for pid, ps := range c.pstats {
		if ps.mark == gen || (pgid > 0 && ps.pgrp == pgid) {
			sum += ps.rssKB
			pidsTmp = append(pidsTmp, pid)
		}
	}
	c.pidsBuf = pidsTmp
	out := make([]int, len(pidsTmp))
	copy(out, pidsTmp)
	return sum, out
}

// readProcStat reads ppid, pgrp and rss (KiB) from a single /proc/<pid>/stat read.
// /proc/<pid>/stat rss is in pages and equals VmRSS (same mm counters), so we no
// longer need a second open of /proc/<pid>/status + 4 KiB bufio.Scanner per PID.
func (c *treeRSSCacheStruct) readProcStat(pid int) (ppid, pgrp int, rssKB uint64, ok bool) {
	var path [32]byte
	p := append(path[:0], "/proc/"...)
	p = strconv.AppendInt(p, int64(pid), 10)
	p = append(p, "/stat"...)
	fd, err := syscall.Open(string(p), syscall.O_RDONLY|syscall.O_CLOEXEC, 0)
	if err != nil {
		return 0, 0, 0, false
	}
	n, rerr := syscall.Read(fd, c.statBuf[:])
	_ = syscall.Close(fd)
	if rerr != nil || n <= 0 {
		return 0, 0, 0, false
	}
	return parseProcStatBytes(c.statBuf[:n], c.pageKB)
}

// parseProcStatBytes parses /proc/<pid>/stat. Fields after "): " are
// [0]=state [1]=ppid [2]=pgrp ... [21]=rss(pages). comm may contain spaces and
// parentheses, hence the last ')' split.
func parseProcStatBytes(b []byte, pageKB uint64) (ppid, pgrp int, rssKB uint64, ok bool) {
	rp := bytes.LastIndexByte(b, ')')
	if rp < 0 || rp+2 >= len(b) {
		return 0, 0, 0, false
	}
	rest := b[rp+2:]
	pos := 0
	for idx := 0; idx <= 21; idx++ {
		for pos < len(rest) && rest[pos] == ' ' {
			pos++
		}
		if pos >= len(rest) {
			return 0, 0, 0, false
		}
		start := pos
		for pos < len(rest) && rest[pos] != ' ' && rest[pos] != '\n' {
			pos++
		}
		tok := rest[start:pos]
		switch idx {
		case 1:
			v, ok2 := parseSignedBytes(tok)
			if !ok2 {
				return 0, 0, 0, false
			}
			ppid = v
		case 2:
			v, ok2 := parseSignedBytes(tok)
			if !ok2 {
				return 0, 0, 0, false
			}
			pgrp = v
		case 21:
			v, ok2 := parseUintBytes(tok)
			if !ok2 {
				return 0, 0, 0, false
			}
			return ppid, pgrp, v * pageKB, true
		}
	}
	return 0, 0, 0, false
}

func parseUintBytes(b []byte) (uint64, bool) {
	if len(b) == 0 {
		return 0, false
	}
	var v uint64
	for _, ch := range b {
		if ch < '0' || ch > '9' {
			return 0, false
		}
		v = v*10 + uint64(ch-'0')
	}
	return v, true
}

func parseSignedBytes(b []byte) (int, bool) {
	neg := false
	if len(b) > 0 && b[0] == '-' {
		neg = true
		b = b[1:]
	}
	v, ok := parseUintBytes(b)
	if !ok {
		return 0, false
	}
	if neg {
		return -int(v), true
	}
	return int(v), true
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
