//go:build !windows

package downloader

import "syscall"

// GetDiskFreeBytes 返回目标路径所在磁盘的可用字节数
func GetDiskFreeBytes(path string) (uint64, error) {
	var st syscall.Statfs_t
	if err := syscall.Statfs(path, &st); err != nil {
		return 0, err
	}
	return st.Bavail * uint64(st.Bsize), nil
}
