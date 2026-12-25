//go:build windows

package downloader

import (
	"syscall"
	"unsafe"
)

var (
	modKernel32Disk        = syscall.NewLazyDLL("kernel32.dll")
	procGetDiskFreeSpaceEx = modKernel32Disk.NewProc("GetDiskFreeSpaceExW")
)

// GetDiskFreeBytes 返回目标路径所在磁盘的可用字节数
func GetDiskFreeBytes(path string) (uint64, error) {
	ptr, err := syscall.UTF16PtrFromString(path)
	if err != nil {
		return 0, err
	}
	var freeBytesAvail, totalBytes, totalFreeBytes uint64
	r, _, callErr := procGetDiskFreeSpaceEx.Call(
		uintptr(unsafe.Pointer(ptr)),
		uintptr(unsafe.Pointer(&freeBytesAvail)),
		uintptr(unsafe.Pointer(&totalBytes)),
		uintptr(unsafe.Pointer(&totalFreeBytes)),
	)
	if r == 0 {
		return 0, callErr
	}
	return freeBytesAvail, nil
}
