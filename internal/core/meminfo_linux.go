//go:build linux

package core

func ResolveCgroupV2Dir() (string, bool) {
	return ResolveCgroupV2DirFrom("/proc/self/cgroup", "/sys/fs/cgroup")
}

func ReadMemOverview() MemOverview {
	return ReadMemOverviewFrom("/proc/self/cgroup", "/sys/fs/cgroup", "/proc/meminfo", "/proc/self/status")
}
