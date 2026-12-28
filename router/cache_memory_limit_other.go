//go:build !linux && !darwin

package helpers

// detectMemoryLimitBytes returns 0 when memory detection is unavailable; the
// cache then falls back to DefaultCacheFallbackBytes.
func detectMemoryLimitBytes() int64 { return 0 }
