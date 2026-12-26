package core

import (
	"os"
	"path/filepath"
	"testing"
)

func writeTestFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatalf("mkdir %s: %v", path, err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatalf("write %s: %v", path, err)
	}
}

func TestReadMemOverview_CgroupV2Root(t *testing.T) {
	dir := t.TempDir()
	procCg := filepath.Join(dir, "cgroup")
	sysRoot := filepath.Join(dir, "sys")
	procSt := filepath.Join(dir, "status")
	writeTestFile(t, procCg, "0::/\n")
	writeTestFile(t, filepath.Join(sysRoot, "memory.current"), "12582912\n")
	writeTestFile(t, filepath.Join(sysRoot, "memory.max"), "67108864\n")
	writeTestFile(t, filepath.Join(sysRoot, "memory.high"), "52428800\n")
	writeTestFile(t, filepath.Join(sysRoot, "memory.stat"), "anon 1024\n")
	writeTestFile(t, procSt, "Name:\tnano-full\nVmRSS:\t    7516 kB\n")

	mo := ReadMemOverviewFrom(procCg, sysRoot, filepath.Join(dir, "missing"), procSt)
	if mo.Scope != "cgroup" || mo.Current != 12582912 || mo.Max != 67108864 || mo.High != 52428800 || mo.SelfRSS != 7516*1024 {
		t.Fatalf("unexpected overview: %+v", mo)
	}
}

func TestReadMemOverview_SystemdSliceWalk(t *testing.T) {
	dir := t.TempDir()
	procCg := filepath.Join(dir, "cgroup")
	sysRoot := filepath.Join(dir, "sys")
	writeTestFile(t, procCg, "0::/system.slice/nano.service\n")
	writeTestFile(t, filepath.Join(sysRoot, "memory.max"), "max\n")
	writeTestFile(t, filepath.Join(sysRoot, "memory.current"), "500000000\n")
	writeTestFile(t, filepath.Join(sysRoot, "system.slice", "memory.max"), "268435456\n")
	writeTestFile(t, filepath.Join(sysRoot, "system.slice", "memory.current"), "100000000\n")
	writeTestFile(t, filepath.Join(sysRoot, "system.slice", "nano.service", "memory.max"), "max\n")
	writeTestFile(t, filepath.Join(sysRoot, "system.slice", "nano.service", "memory.current"), "8388608\n")
	writeTestFile(t, filepath.Join(sysRoot, "system.slice", "nano.service", "memory.stat"), "file 4096\n")

	cgDir, ok := ResolveCgroupV2DirFrom(procCg, sysRoot)
	wantDir := filepath.Join(sysRoot, "system.slice", "nano.service")
	if !ok || filepath.Clean(cgDir) != filepath.Clean(wantDir) {
		t.Fatalf("ResolveCgroupV2DirFrom = (%q, %v), want %q", cgDir, ok, wantDir)
	}

	// Walk hits finite parent slice (256 MiB)
	mo := ReadMemOverviewFrom(procCg, sysRoot, filepath.Join(dir, "missing"), filepath.Join(dir, "nostatus"))
	if mo.Scope != "cgroup" || mo.Max != 268435456 || mo.Current != 100000000 {
		t.Fatalf("expected parent slice limit, got %+v", mo)
	}

	// Setting finite limit on nano.service itself (128 MiB, tighter free space) must win.
	writeTestFile(t, filepath.Join(sysRoot, "system.slice", "nano.service", "memory.max"), "134217728\n")
	mo2 := ReadMemOverviewFrom(procCg, sysRoot, filepath.Join(dir, "missing"), filepath.Join(dir, "nostatus"))
	if mo2.Scope != "cgroup" || mo2.Max != 134217728 || mo2.Current != 8388608 {
		t.Fatalf("expected service slice limit, got %+v", mo2)
	}
}

func TestReadMemOverview_UnlimitedFallsBackToMeminfo(t *testing.T) {
	dir := t.TempDir()
	procCg := filepath.Join(dir, "cgroup")
	sysRoot := filepath.Join(dir, "sys")
	meminfo := filepath.Join(dir, "meminfo")
	procSt := filepath.Join(dir, "status")
	writeTestFile(t, procCg, "0::/system.slice/nano.service\n")
	writeTestFile(t, filepath.Join(sysRoot, "memory.max"), "max\n")
	writeTestFile(t, filepath.Join(sysRoot, "memory.current"), "900000000\n")
	writeTestFile(t, filepath.Join(sysRoot, "system.slice", "nano.service", "memory.max"), "max\n")
	writeTestFile(t, filepath.Join(sysRoot, "system.slice", "nano.service", "memory.current"), "7696384\n")
	writeTestFile(t, meminfo, "MemTotal:       4000000 kB\nMemFree:        1000000 kB\nMemAvailable:   3100000 kB\n")
	writeTestFile(t, procSt, "VmRSS:\t7516 kB\n")

	mo := ReadMemOverviewFrom(procCg, sysRoot, meminfo, procSt)
	if mo.Scope != "system" || mo.Max != 4000000*1024 || mo.Current != 900000*1024 || mo.SelfRSS != 7516*1024 {
		t.Fatalf("expected meminfo fallback, got %+v", mo)
	}

	// Missing MemAvailable falls back to MemFree + Buffers + Cached.
	writeTestFile(t, meminfo, "MemTotal: 4000000 kB\nMemFree: 1000000 kB\nBuffers: 200000 kB\nCached: 800000 kB\n")
	mo2 := ReadMemOverviewFrom(procCg, sysRoot, meminfo, procSt)
	if mo2.Scope != "system" || mo2.Max != 4000000*1024 || mo2.Current != 2000000*1024 {
		t.Fatalf("expected MemFree+Buffers+Cached fallback, got %+v", mo2)
	}
}

func TestReadMemOverview_CgroupV1(t *testing.T) {
	dir := t.TempDir()
	procCg := filepath.Join(dir, "cgroup")
	sysRoot := filepath.Join(dir, "sys")
	meminfo := filepath.Join(dir, "meminfo")
	writeTestFile(t, procCg, "1:memory:/docker/abc\n")
	writeTestFile(t, filepath.Join(sysRoot, "memory", "memory.usage_in_bytes"), "20971520\n")
	writeTestFile(t, filepath.Join(sysRoot, "memory", "memory.limit_in_bytes"), "134217728\n")
	writeTestFile(t, meminfo, "MemTotal: 4000000 kB\nMemAvailable: 3000000 kB\n")

	mo := ReadMemOverviewFrom(procCg, sysRoot, meminfo, filepath.Join(dir, "nostatus"))
	if mo.Scope != "cgroup" || mo.Current != 20971520 || mo.Max != 134217728 {
		t.Fatalf("expected cgroup v1, got %+v", mo)
	}

	// Unlimited v1 sentinel falls back to meminfo.
	writeTestFile(t, filepath.Join(sysRoot, "memory", "memory.limit_in_bytes"), "9223372036854771712\n")
	mo2 := ReadMemOverviewFrom(procCg, sysRoot, meminfo, filepath.Join(dir, "nostatus"))
	if mo2.Scope != "system" || mo2.Current != 1000000*1024 || mo2.Max != 4000000*1024 {
		t.Fatalf("expected meminfo fallback on unlimited v1, got %+v", mo2)
	}
}

func TestParseMemLimitMBAndSoftHeap(t *testing.T) {
	if ParseMemLimitMB("") != 0 || ParseMemLimitMB("abc") != 0 || ParseMemLimitMB("-5") != 0 {
		t.Fatal("invalid values should return 0")
	}
	if ParseMemLimitMB("128") != 128 || ParseMemLimitMB("256m") != 256 || ParseMemLimitMB("512MB") != 512 {
		t.Fatal("valid values failed to parse")
	}
	if RecommendedGoSoftMemBytes(0) != 2<<20 || RecommendedGoSoftMemBytes(64) != 2<<20 {
		t.Fatal("<=64M should keep 2 MiB soft heap limit")
	}
	if RecommendedGoSoftMemBytes(128) != 16<<20 || RecommendedGoSoftMemBytes(1024) != 32<<20 {
		t.Fatal(">64M soft heap scaling mismatch")
	}
}
