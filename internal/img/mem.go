package img

import (
	"fmt"
	"os"
	"runtime"
	"runtime/debug"
	"strconv"
	"strings"
	"time"
)

// MemLimitMB is the default process memory budget for `nano img` (MiB). It is
// deliberately below the kernel memory.high watermark (78% of 64 MiB ≈ 49.9
// MiB) minus the always-on baseline (hub ~3.5 MiB + sshd ~11 MiB), so a single
// image job can never push the 64 MiB container into the OOM killer.
const MemLimitMB = 36

// StartMemGuard installs a soft Go heap limit and a hard RSS self-watchdog for
// the duration of one image job. The watchdog polls /proc/self/statm every
// 50 ms and terminates the process with exit code 3 if RSS exceeds
// limitMB+8 MiB. This is the last line of defence on the 64 MiB machine: a
// subprocess that dies is reclaimed by the OS, while the panel/sshd stay alive.
// The returned stop function must be called when the job finishes.
func StartMemGuard(limitMB int) (stop func()) {
	if limitMB <= 0 {
		limitMB = MemLimitMB
	}
	if limitMB < 12 {
		limitMB = 12
	}
	soft := int64(limitMB-8) << 20
	if soft < 8<<20 {
		soft = 8 << 20
	}
	debug.SetMemoryLimit(soft)
	if runtime.GOOS != "linux" {
		return func() {}
	}
	hard := int64(limitMB+8) << 20
	done := make(chan struct{})
	go func() {
		t := time.NewTicker(50 * time.Millisecond)
		defer t.Stop()
		for {
			select {
			case <-done:
				return
			case <-t.C:
				if rss := currentRSSBytes(); rss > hard {
					removeActiveTmp()
					fmt.Fprintf(os.Stderr, "nano img: 内存自保护触发（RSS %d MiB > 硬上限 %d MiB），已中止以保护面板与 SSH\n",
						rss>>20, limitMB+8)
					os.Exit(3)
				}
			}
		}
	}()
	return func() { close(done) }
}

// currentRSSBytes reads the resident set size from /proc/self/statm on Linux.
// Returns 0 when unavailable.
func currentRSSBytes() int64 {
	b, err := os.ReadFile("/proc/self/statm")
	if err != nil {
		return 0
	}
	fields := strings.Fields(string(b))
	if len(fields) < 2 {
		return 0
	}
	pages, err := strconv.ParseInt(fields[1], 10, 64)
	if err != nil || pages < 0 {
		return 0
	}
	return pages * int64(os.Getpagesize())
}

// PeakRSSKB returns this process's high-water-mark RSS in KiB from
// /proc/self/status (VmHWM) on Linux, or 0 elsewhere.
func PeakRSSKB() int64 {
	b, err := os.ReadFile("/proc/self/status")
	if err != nil {
		return 0
	}
	const key = "VmHWM:"
	for _, line := range strings.Split(string(b), "\n") {
		if strings.HasPrefix(line, key) {
			rest := strings.TrimSpace(line[len(key):])
			rest = strings.TrimSuffix(rest, " kB")
			v, err := strconv.ParseInt(strings.TrimSpace(rest), 10, 64)
			if err == nil {
				return v
			}
			return 0
		}
	}
	return 0
}
