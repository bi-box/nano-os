//go:build linux

package runner

import (
	"bufio"
	"fmt"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
)

func TestParseProcStatBytes(t *testing.T) {
	// comm contains spaces and parentheses; rss is field 21 after "): ".
	line := []byte("1234 (my (weird) prog) S 100 200 0 0 -1 4194304 100 0 0 0 1 2 0 0 20 0 1 0 12345 1000000 777 18446744073709551615 0 0 0 0 0 0 0 0 0 0 0 0 17 3 0 0 0 0 0 0 0 0 0 0 0 0 0\n")
	ppid, pgrp, rssKB, ok := parseProcStatBytes(line, 4)
	if !ok {
		t.Fatal("parse failed")
	}
	if ppid != 100 || pgrp != 200 || rssKB != 777*4 {
		t.Fatalf("got ppid=%d pgrp=%d rssKB=%d, want 100/200/%d", ppid, pgrp, rssKB, 777*4)
	}
	if _, _, _, ok := parseProcStatBytes([]byte("garbage"), 4); ok {
		t.Fatal("garbage should not parse")
	}
	if _, _, _, ok := parseProcStatBytes([]byte("1 (x) S 1"), 4); ok {
		t.Fatal("truncated line should not parse")
	}
}

// Legacy full-copy two-pass implementation kept for before/after measurement.
func sampleTreeRSSLegacy(rootPID, pgid int) (uint64, []int) {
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
	var sum uint64
	pids := make([]int, 0, 16)
	for pid, ps := range pstats {
		if selected[pid] || (pgid > 0 && ps.pgrp == pgid) {
			sum += legacyProcRSS(pid)
			pids = append(pids, pid)
		}
	}
	return sum, pids
}

func legacyProcRSS(pid int) uint64 {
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

// Measure actual RSS agreement on a live child tree (sh + sleep).
func TestSampleTreeRSSAgreesWithLegacy(t *testing.T) {
	if os.Getenv("NANO_RSS_HELPER") == "1" {
		buf := make([]byte, 6<<20)
		for i := range buf {
			buf[i] = byte(i)
		}
		_ = buf
		// Spawn a grandchild so tree traversal depth > 1 is exercised too.
		ch := exec.Command("sleep", "30")
		_ = ch.Start()
		time.Sleep(15 * time.Second)
		os.Exit(0)
	}
	cmd := exec.Command(os.Args[0], "-test.run=TestSampleTreeRSSAgreesWithLegacy")
	cmd.Env = append(os.Environ(), "NANO_RSS_HELPER=1")
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := cmd.Start(); err != nil {
		t.Skip("cannot spawn test child:", err)
	}
	defer func() {
		_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
	}()
	// Put child in its own process group to mimic sandbox behavior.
	pid := cmd.Process.Pid
	matched := false
	for i := 0; i < 10; i++ {
		time.Sleep(200 * time.Millisecond)
		newSum, newPids := sampleTreeRSS(pid, pid)
		oldSum, oldPids := sampleTreeRSSLegacy(pid, pid)
		t.Logf("iter %d: new sum=%d KiB (%d pids), legacy sum=%d KiB (%d pids)", i, newSum, len(newPids), oldSum, len(oldPids))
		if len(newPids) == len(oldPids) && len(newPids) >= 2 && newSum >= 5*1024 {
			diff := int64(newSum) - int64(oldSum)
			if diff < 0 {
				diff = -diff
			}
			if diff*100 < int64(oldSum)*3 {
				matched = true
				break
			}
		}
	}
	if !matched {
		t.Fatalf("RSS/PID sets did not converge between new and legacy sampling")
	}
}

// Concurrent callers must coalesce without deadlock or corruption.
func TestSampleTreeRSSConcurrentCoalescing(t *testing.T) {
	var wg sync.WaitGroup
	errs := make(chan string, 8)
	for g := 0; g < 8; g++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			prev := uint64(0)
			for i := 0; i < 200; i++ {
				sum, pids := sampleTreeRSS(1, 1)
				if sum == 0 || len(pids) == 0 {
					errs <- fmt.Sprintf("empty result sum=%d pids=%d", sum, len(pids))
					return
				}
				// RSS can only fluctuate modestly across 200 quick iterations.
				if prev != 0 && sum > prev*2+64*1024 {
					errs <- fmt.Sprintf("implausible jump %d -> %d", prev, sum)
					return
				}
				prev = sum
			}
		}()
	}
	wg.Wait()
	close(errs)
	for e := range errs {
		t.Fatal(e)
	}
}

func BenchmarkSampleTreeRSSNew(b *testing.B) {
	b.ReportAllocs()
	for i := 0; i < b.N; i++ {
		_, _ = sampleTreeRSS(1, 1)
	}
}

func BenchmarkSampleTreeRSSLegacy(b *testing.B) {
	b.ReportAllocs()
	for i := 0; i < b.N; i++ {
		_, _ = sampleTreeRSSLegacy(1, 1)
	}
}

func BenchmarkSampleTreeRSSNewParallel8(b *testing.B) {
	b.ReportAllocs()
	b.ResetTimer()
	b.RunParallel(func(pb *testing.PB) {
		for pb.Next() {
			_, _ = sampleTreeRSS(1, 1)
		}
	})
}

func BenchmarkSampleTreeRSSLegacyParallel8(b *testing.B) {
	b.ReportAllocs()
	b.ResetTimer()
	b.RunParallel(func(pb *testing.PB) {
		for pb.Next() {
			_, _ = sampleTreeRSSLegacy(1, 1)
		}
	})
}
