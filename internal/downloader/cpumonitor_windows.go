//go:build windows

package downloader

import (
	"syscall"
	"unsafe"
)

var (
	modKernel32CPU     = syscall.NewLazyDLL("kernel32.dll")
	procGetSystemTimes = modKernel32CPU.NewProc("GetSystemTimes")
)

type fileTime struct {
	low  uint32
	high uint32
}

func (ft fileTime) toUint64() uint64 {
	return uint64(ft.high)<<32 | uint64(ft.low)
}

func sampleCPUTimes() (idle, kernel, user uint64, ok bool) {
	var ftIdle, ftKernel, ftUser fileTime
	r, _, _ := procGetSystemTimes.Call(
		uintptr(unsafe.Pointer(&ftIdle)),
		uintptr(unsafe.Pointer(&ftKernel)),
		uintptr(unsafe.Pointer(&ftUser)),
	)
	if r == 0 {
		return 0, 0, 0, false
	}
	return ftIdle.toUint64(), ftKernel.toUint64(), ftUser.toUint64(), true
}
