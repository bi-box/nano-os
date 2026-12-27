//go:build windows

package core

import (
	"path/filepath"
	"syscall"
	"unsafe"
)

var (
	modKernel32Win        = syscall.NewLazyDLL("kernel32.dll")
	procGetDiskFreeSpaceW = modKernel32Win.NewProc("GetDiskFreeSpaceExW")
)

func getDiskSpaceWin(dir string) (freeBytes, totalBytes uint64, err error) {
	abs, err := filepath.Abs(dir)
	if err != nil {
		abs = dir
	}
	ptr, err := syscall.UTF16PtrFromString(abs)
	if err != nil {
		return 0, 0, err
	}
	var avail, total, free uint64
	r1, _, callErr := procGetDiskFreeSpaceW.Call(
		uintptr(unsafe.Pointer(ptr)),
		uintptr(unsafe.Pointer(&avail)),
		uintptr(unsafe.Pointer(&total)),
		uintptr(unsafe.Pointer(&free)),
	)
	if r1 == 0 {
		if callErr != nil && callErr != syscall.Errno(0) {
			return 0, 0, callErr
		}
		return 0, 0, syscall.EINVAL
	}
	return avail, total, nil
}

func DiskFree(dir string) (uint64, error) {
	avail, _, err := getDiskSpaceWin(dir)
	return avail, err
}

func DiskTotal(dir string) (uint64, error) {
	_, total, err := getDiskSpaceWin(dir)
	return total, err
}
