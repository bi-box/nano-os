//go:build !linux

package core

func ResolveCgroupV2Dir() (string, bool) {
	return "", false
}

func ReadMemOverview() MemOverview {
	return MemOverview{Scope: "system"}
}
