//go:build windows

package core

import (
	"syscall"
	"unsafe"
)

var (
	procGlobalMemoryStatusEx   = modKernel32Win.NewProc("GlobalMemoryStatusEx")
	procK32GetProcessMemoryInf = modKernel32Win.NewProc("K32GetProcessMemoryInfo")
)

type memoryStatusEx struct {
	Length               uint32
	MemoryLoad           uint32
	TotalPhys            uint64
	AvailPhys            uint64
	TotalPageFile        uint64
	AvailPageFile        uint64
	TotalVirtual         uint64
	AvailVirtual         uint64
	AvailExtendedVirtual uint64
}

type processMemoryCounters struct {
	CB                         uint32
	PageFaultCount             uint32
	PeakWorkingSetSize         uintptr
	WorkingSetSize             uintptr
	QuotaPeakPagedPoolUsage    uintptr
	QuotaPagedPoolUsage        uintptr
	QuotaPeakNonPagedPoolUsage uintptr
	QuotaNonPagedPoolUsage     uintptr
	PagefileUsage              uintptr
	PeakPagefileUsage          uintptr
}

func ResolveCgroupV2Dir() (string, bool) {
	return "", false
}

func ReadMemOverview() MemOverview {
	mo := MemOverview{Scope: "system"}

	var ms memoryStatusEx
	ms.Length = uint32(unsafe.Sizeof(ms))
	if r1, _, _ := procGlobalMemoryStatusEx.Call(uintptr(unsafe.Pointer(&ms))); r1 != 0 {
		mo.Max = int64(ms.TotalPhys)
		if ms.TotalPhys >= ms.AvailPhys {
			mo.Current = int64(ms.TotalPhys - ms.AvailPhys)
		}
	}

	if hProc, err := syscall.GetCurrentProcess(); err == nil {
		var pmc processMemoryCounters
		pmc.CB = uint32(unsafe.Sizeof(pmc))
		if r1, _, _ := procK32GetProcessMemoryInf.Call(
			uintptr(hProc),
			uintptr(unsafe.Pointer(&pmc)),
			uintptr(pmc.CB),
		); r1 != 0 {
			mo.SelfRSS = int64(pmc.WorkingSetSize)
		}
	}
	return mo
}
