//go:build !linux && !darwin

package helpers

// detectDiskAvailableBytes returns 0 when disk detection is unavailable; the
// cache then falls back to DefaultCacheFallbackBytes.
func detectDiskAvailableBytes(basePath string) int64 { return 0 }
