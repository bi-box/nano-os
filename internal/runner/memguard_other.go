//go:build !linux

package runner

func registerHandle(h *Handle)   {}
func unregisterHandle(h *Handle) {}
func SetGuardSuspended(v bool)   {}
func CgroupMemStats() (int64, int64) {
	return 0, 0
}
