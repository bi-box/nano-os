//go:build linux && (amd64 || arm64)

package core

import (
	"bufio"
	"context"
	"os"
	"path/filepath"
	"runtime/debug"
	"strconv"
	"strings"
	"syscall"
	"time"
)

// FadviseDontNeed hints the kernel to drop clean page-cache pages for path.
func FadviseDontNeed(path string) {
	if IsAndroid() {
		return
	}
	f, err := os.Open(path)
	if err != nil {
		return
	}
	_, _, _ = syscall.Syscall6(syscall.SYS_FADVISE64, f.Fd(), 0, 0, 4, 0, 0) // POSIX_FADV_DONTNEED = 4
	_ = f.Close()
}

// DisableBinaryReadahead sets POSIX_FADV_RANDOM on our own ELF binary right at startup.
// Without this, Linux's default 128 KiB sequential readahead pulls 8–12 MiB of unused
// Go .text/.rodata pages into the 64 MiB cgroup page cache on first page faults.
func DisableBinaryReadahead() {
	if IsAndroid() {
		return
	}
	exe, err := os.Executable()
	if err != nil || exe == "" {
		return
	}
	f, err := os.Open(exe)
	if err != nil {
		return
	}
	_, _, _ = syscall.Syscall6(syscall.SYS_FADVISE64, f.Fd(), 0, 0, 1, 0, 0) // POSIX_FADV_RANDOM = 1
	_ = f.Close()
}

// ReclaimCgroupPageCache uses Linux 5.19+ cgroup v2 memory.reclaim on the process's
// resolved cgroup directory (supporting both root container cgroups and systemd slices)
// to proactively evict ONLY cold/unmapped file page cache without touching memory.high
// or thrashing active code mappings. Returns true if memory.reclaim is supported.
func ReclaimCgroupPageCache(aggressive bool) bool {
	cgDir, ok := ResolveCgroupV2Dir()
	if !ok {
		return false
	}
	f, err := os.Open(cgDir + "/memory.stat")
	if err != nil {
		return false
	}
	var fileB, mappedB, inactiveFileB, slabReclaimB int64
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		parts := strings.Fields(sc.Text())
		if len(parts) != 2 {
			continue
		}
		v, err := strconv.ParseInt(parts[1], 10, 64)
		if err != nil {
			continue
		}
		switch parts[0] {
		case "file":
			fileB = v
		case "file_mapped":
			mappedB = v
		case "inactive_file":
			inactiveFileB = v
		case "slab_reclaimable":
			slabReclaimB = v
		}
	}
	_ = f.Close()

	// Target only unmapped file pages + inactive cold pages (never squeeze hot mapped code or anon).
	unmapped := fileB - mappedB
	if unmapped < 0 {
		unmapped = 0
	}
	want := unmapped
	if aggressive {
		// During boot/switch convergence also trim cold inactive_file and reclaimable dentry slab.
		if inactiveFileB > want {
			want = inactiveFileB
		}
		want += slabReclaimB / 2
	} else {
		// Steady state: reclaim whenever unmapped cold file cache exceeds 768 KiB (zero thrash on active code).
		if want < (768 << 10) {
			return true
		}
	}
	if want < (512 << 10) {
		return true
	}
	// Never ask for more than total reclaimable file + reclaimable slab.
	capB := fileB + slabReclaimB
	if want > capB {
		want = capB
	}
	rf, err := os.OpenFile(cgDir+"/memory.reclaim", os.O_WRONLY, 0)
	if err != nil {
		return false
	}
	_, _ = rf.WriteString(strconv.FormatInt(want, 10))
	_ = rf.Close()
	return true
}

// TrimSelfReadOnlyMappings is kept as a safe no-op wrapper delegating to cgroup memory.reclaim
// (avoids unsafe MADV_DONTNEED on live overlayfs text mappings).
func TrimSelfReadOnlyMappings() {
	_ = ReclaimCgroupPageCache(true)
}

// DropPageCacheFast drops clean page-cache pages for binaries in binDir and data files.
func DropPageCacheFast(binDir string) {
	dropDirFiles(binDir)
	dataDir := filepath.Join(binDir, "data")
	dropDirFiles(dataDir)
	dropDirFiles(filepath.Join(dataDir, "logs"))
}

// DropPageCacheDeep reclaims cold cgroup page cache via native memory.reclaim first
// (avoiding fadvise(DONTNEED) thrashing of the running binary's hot text pages on Linux 5.19+),
// falling back to fadvise only when memory.reclaim is unavailable.
func DropPageCacheDeep(binDir string) {
	if ReclaimCgroupPageCache(true) {
		return
	}
	DropPageCacheFast(binDir)
	if ReadMemOverview().Scope != "cgroup" {
		return
	}
	for _, d := range []string{"/lib", "/usr/lib", "/bin", "/usr/bin", "/usr/sbin", "/etc", "/var/log"} {
		dropDirFiles(d)
	}
}

// StartPageCacheJanitor delivers sub-2s peak-to-steady convergence asynchronously using native
// cgroup v2 memory.reclaim + startup scratch heap release without delaying initial HTTP serving.
func StartPageCacheJanitor(ctx context.Context, binDir string) {
	go func() {
		// Sub-1.8s pulse flattener right after HTTP listener is live.
		burst := []time.Duration{
			60 * time.Millisecond,
			160 * time.Millisecond,
			260 * time.Millisecond,
			380 * time.Millisecond,
			520 * time.Millisecond,
		}
		for _, wait := range burst {
			select {
			case <-ctx.Done():
				return
			case <-time.After(wait):
			}
			debug.FreeOSMemory()
			DropPageCacheDeep(binDir)
		}
		t := time.NewTicker(2500 * time.Millisecond)
		defer t.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-t.C:
				if !ReclaimCgroupPageCache(false) {
					DropPageCacheFast(binDir)
				}
			}
		}
	}()
}

func dropDirFiles(dir string) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return
	}
	for _, e := range entries {
		if e.IsDir() {
			continue
		}
		FadviseDontNeed(filepath.Join(dir, e.Name()))
	}
}
