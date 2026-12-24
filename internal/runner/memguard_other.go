//go:build !linux

package runner

func registerHandle(h *Handle)   {}
func unregisterHandle(h *Handle) {}
func SetGuardSuspended(v bool)   {}
func CgroupMemStats() (int64, int64) {
	return 0, 0
}

// EnsureKernelMemHigh is a no-op on non-Linux platforms (cgroup v2 is Linux-only).
func EnsureKernelMemHigh() {}
