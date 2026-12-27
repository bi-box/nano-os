//go:build !linux && !windows

package core

// DiskFree on non-Linux dev machines returns a deterministic 2 GiB for quota tests.
func DiskFree(dir string) (uint64, error) {
	return 2 << 30, nil
}

func DiskTotal(dir string) (uint64, error) {
	return 4 << 30, nil
}
