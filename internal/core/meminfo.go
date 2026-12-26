package core

import (
	"os"
	"strconv"
	"strings"
)

const finiteCgroupMaxCap int64 = 1 << 46 // 64 TiB; larger values are kernel "unlimited" sentinels

// MemOverview describes the effective memory usage and limit for dashboard display.
// Scope is "cgroup" when a finite cgroup v1/v2 limit constrains the process, or "system"
// when falling back to host /proc/meminfo.
type MemOverview struct {
	Current int64
	Max     int64
	High    int64
	SelfRSS int64
	Scope   string
}

// ParseMemLimitMB parses NANO_MEM_LIMIT_MB (optional "M"/"MB" suffix). Returns 0 if invalid or unset.
func ParseMemLimitMB(raw string) int64 {
	s := strings.TrimSpace(raw)
	s = strings.TrimSuffix(strings.TrimSuffix(strings.ToUpper(s), "MB"), "M")
	s = strings.TrimSpace(s)
	if s == "" {
		return 0
	}
	v, err := strconv.ParseInt(s, 10, 64)
	if err != nil || v <= 0 {
		return 0
	}
	return v
}

// RecommendedGoSoftMemBytes returns Go's soft heap limit based on NANO_MEM_LIMIT_MB.
// Keeps 2 MiB on <=64 MiB boxes and scales smoothly up to 32 MiB on larger hosts.
func RecommendedGoSoftMemBytes(limitMB int64) int64 {
	if limitMB <= 64 {
		return 2 << 20
	}
	target := (limitMB << 20) / 8
	if target < (2 << 20) {
		return 2 << 20
	}
	if target > (32 << 20) {
		return 32 << 20
	}
	return target
}

func parseProcCgroupV2Rel(procCgroupPath string) string {
	b, err := os.ReadFile(procCgroupPath)
	if err != nil {
		return "/"
	}
	for _, line := range strings.Split(string(b), "\n") {
		if strings.HasPrefix(line, "0::") {
			rel := strings.TrimSpace(line[3:])
			if strings.HasPrefix(rel, "/") {
				return rel
			}
		}
	}
	return "/"
}

func joinCgroupPath(sysRoot, rel string) string {
	root := strings.TrimRight(sysRoot, "/")
	if rel == "" || rel == "/" {
		return root
	}
	return root + "/" + strings.Trim(rel, "/")
}

func readPositiveInt64(path string) (int64, bool) {
	b, err := os.ReadFile(path)
	if err != nil {
		return 0, false
	}
	s := strings.TrimSpace(string(b))
	if s == "" || s == "max" {
		return 0, false
	}
	v, err := strconv.ParseInt(s, 10, 64)
	if err != nil || v < 0 {
		return 0, false
	}
	return v, true
}

func fileExists(path string) bool {
	_, err := os.Stat(path)
	return err == nil
}

// ResolveCgroupV2DirFrom resolves the process's own cgroup v2 directory (e.g.
// /sys/fs/cgroup/system.slice/nano.service on systemd) or falls back to sysRoot.
func ResolveCgroupV2DirFrom(procCgroupPath, sysRoot string) (string, bool) {
	rel := parseProcCgroupV2Rel(procCgroupPath)
	selfDir := joinCgroupPath(sysRoot, rel)
	if fileExists(selfDir + "/memory.stat") {
		return selfDir, true
	}
	root := strings.TrimRight(sysRoot, "/")
	if root != selfDir && fileExists(root+"/memory.stat") {
		return root, true
	}
	return "", false
}

func parseMeminfoKB(buf, key string) (int64, bool) {
	prefix := key + ":"
	for _, line := range strings.Split(buf, "\n") {
		if strings.HasPrefix(line, prefix) {
			fields := strings.Fields(line[len(prefix):])
			if len(fields) == 0 {
				return 0, false
			}
			v, err := strconv.ParseInt(fields[0], 10, 64)
			if err != nil || v < 0 {
				return 0, false
			}
			return v * 1024, true
		}
	}
	return 0, false
}

func parseSelfRSS(procStatusPath string) int64 {
	b, err := os.ReadFile(procStatusPath)
	if err != nil {
		return 0
	}
	for _, line := range strings.Split(string(b), "\n") {
		if strings.HasPrefix(line, "VmRSS:") {
			fields := strings.Fields(line[len("VmRSS:"):])
			if len(fields) == 0 {
				return 0
			}
			v, err := strconv.ParseInt(fields[0], 10, 64)
			if err == nil && v >= 0 {
				return v * 1024
			}
			return 0
		}
	}
	return 0
}

// ReadMemOverviewFrom collects memory overview across:
//  1. cgroup v2 self -> ancestor walk for tightest finite memory.max
//  2. cgroup v2 root (if finite)
//  3. cgroup v1 memory.{usage,limit}_in_bytes (if finite)
//  4. /proc/meminfo (MemTotal - MemAvailable, fallback MemFree + Buffers + Cached)
func ReadMemOverviewFrom(procCgroupPath, sysRoot, meminfoPath, procStatusPath string) MemOverview {
	out := MemOverview{
		SelfRSS: parseSelfRSS(procStatusPath),
		Scope:   "system",
	}

	// 1) Walk cgroup v2 self path upward to find the tightest finite memory.max.
	rel := parseProcCgroupV2Rel(procCgroupPath)
	p := rel
	var bestFree int64 = 1 << 62
	found := false
	for depth := 0; depth < 32; depth++ {
		dir := joinCgroupPath(sysRoot, p)
		mv, okMax := readPositiveInt64(dir + "/memory.max")
		cv, okCur := readPositiveInt64(dir + "/memory.current")
		if okMax && okCur && mv > 0 && mv < finiteCgroupMaxCap {
			free := mv - cv
			if !found || free < bestFree {
				bestFree = free
				out.Current = cv
				out.Max = mv
				if hv, okH := readPositiveInt64(dir + "/memory.high"); okH && hv < finiteCgroupMaxCap {
					out.High = hv
				} else {
					out.High = 0
				}
				out.Scope = "cgroup"
				found = true
			}
		}
		if p == "/" || p == "." || p == "" {
			break
		}
		i := strings.LastIndexByte(strings.TrimRight(p, "/"), '/')
		if i <= 0 {
			p = "/"
		} else {
			p = p[:i]
		}
	}
	if found {
		return out
	}

	// 2) Explicit root check in case /proc/self/cgroup was unavailable.
	root := strings.TrimRight(sysRoot, "/")
	if mv, okMax := readPositiveInt64(root + "/memory.max"); okMax && mv > 0 && mv < finiteCgroupMaxCap {
		if cv, okCur := readPositiveInt64(root + "/memory.current"); okCur {
			out.Current = cv
			out.Max = mv
			if hv, okH := readPositiveInt64(root + "/memory.high"); okH && hv < finiteCgroupMaxCap {
				out.High = hv
			}
			out.Scope = "cgroup"
			return out
		}
	}

	// 3) cgroup v1 fallback.
	if mv, okMax := readPositiveInt64(root + "/memory/memory.limit_in_bytes"); okMax && mv > 0 && mv < finiteCgroupMaxCap {
		if cv, okCur := readPositiveInt64(root + "/memory/memory.usage_in_bytes"); okCur {
			out.Current = cv
			out.Max = mv
			out.Scope = "cgroup"
			return out
		}
	}

	// 4) Host /proc/meminfo fallback (standard Debian/Ubuntu VMs with unlimited cgroup).
	if b, err := os.ReadFile(meminfoPath); err == nil {
		txt := string(b)
		if total, ok := parseMeminfoKB(txt, "MemTotal"); ok && total > 0 {
			avail, okAvail := parseMeminfoKB(txt, "MemAvailable")
			if !okAvail {
				mf, _ := parseMeminfoKB(txt, "MemFree")
				buf, _ := parseMeminfoKB(txt, "Buffers")
				cached, _ := parseMeminfoKB(txt, "Cached")
				avail = mf + buf + cached
			}
			if avail < 0 {
				avail = 0
			}
			if avail > total {
				avail = total
			}
			out.Current = total - avail
			out.Max = total
			out.Scope = "system"
		}
	}
	return out
}
