//go:build linux

package helpers

import "syscall"

// detectDiskAvailableBytes returns the bytes available to unprivileged users
// on the filesystem holding basePath, or 0 when it cannot be determined.
func detectDiskAvailableBytes(basePath string) int64 {
	var stat syscall.Statfs_t
	if err := syscall.Statfs(basePath, &stat); err != nil {
		return 0
	}
	if stat.Bsize <= 0 || stat.Bavail == 0 {
		return 0
	}
	if uint64(stat.Bavail) > uint64(maxInt64Value)/uint64(stat.Bsize) {
		return maxInt64Value
	}
	return int64(stat.Bavail) * stat.Bsize
}
