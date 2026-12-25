//go:build !windows

package downloader

func sampleCPUTimes() (idle, kernel, user uint64, ok bool) {
	return 0, 0, 0, false
}
