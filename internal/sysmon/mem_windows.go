//go:build windows

package sysmon

import (
	"unsafe"

	"golang.org/x/sys/windows"
)

var (
	kernel32DLL              = windows.NewLazySystemDLL("kernel32.dll")
	procGlobalMemoryStatusEx = kernel32DLL.NewProc("GlobalMemoryStatusEx")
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

func collectWindows(m *Metrics) {
	var mem memoryStatusEx
	mem.Length = uint32(unsafe.Sizeof(mem))
	ret, _, _ := procGlobalMemoryStatusEx.Call(uintptr(unsafe.Pointer(&mem)))
	if ret == 0 || mem.TotalPhys == 0 {
		return
	}
	const gib = 1024.0 * 1024.0 * 1024.0
	m.TotalRAMGB = float64(mem.TotalPhys) / gib
	var used uint64
	if mem.AvailPhys <= mem.TotalPhys {
		used = mem.TotalPhys - mem.AvailPhys
	}
	m.UsedRAMGB = float64(used) / gib
	m.RAMPercent = (float64(used) / float64(mem.TotalPhys)) * 100.0
}
