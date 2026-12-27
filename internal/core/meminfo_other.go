//go:build !linux && !windows

package core

func ResolveCgroupV2Dir() (string, bool) {
	return "", false
}

func ReadMemOverview() MemOverview {
	return MemOverview{Scope: "system"}
}
