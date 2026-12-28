package helpers

// Automatic cache byte-budget resolution.
//
// The IN_MEMORY and LOCAL_FILES stores resolve CacheConfig.MaxBytes to an
// effective byte limit: a positive value is an explicit limit, a negative value
// disables the byte bound (represented internally as 0), and zero selects
// DefaultCacheBudgetPercent of the environment's available resource.

const maxInt64Value = int64(1<<63 - 1)

// memoryLimitBytesFunc and diskAvailableBytesFunc are seams for automatic
// budget detection. Tests replace them to pin the resolved budgets.
var (
	memoryLimitBytesFunc   = detectMemoryLimitBytes
	diskAvailableBytesFunc = detectDiskAvailableBytes
)

// resolveMemoryMaxBytes resolves the IN_MEMORY byte budget. A returned value
// of 0 means the byte bound is disabled.
func resolveMemoryMaxBytes(cacheConfig *CacheConfig) int64 {
	if cacheConfig != nil {
		if cacheConfig.MaxBytes > 0 {
			return cacheConfig.MaxBytes
		}
		if cacheConfig.MaxBytes < 0 {
			return 0
		}
	}
	return budgetFromAvailable(memoryLimitBytesFunc())
}

// resolveDiskMaxBytes resolves the LOCAL_FILES byte budget for basePath. A
// returned value of 0 means the byte bound is disabled.
func resolveDiskMaxBytes(cacheConfig *CacheConfig, basePath string) int64 {
	if cacheConfig != nil {
		if cacheConfig.MaxBytes > 0 {
			return cacheConfig.MaxBytes
		}
		if cacheConfig.MaxBytes < 0 {
			return 0
		}
	}
	return budgetFromAvailable(diskAvailableBytesFunc(basePath))
}

// budgetFromAvailable applies DefaultCacheBudgetPercent to available bytes.
// Unknown or non-positive availability selects DefaultCacheFallbackBytes. A
// positive availability always yields at least a one-byte budget, so a tiny
// detected resource never turns into an unbounded cache.
func budgetFromAvailable(available int64) int64 {
	if available <= 0 {
		return DefaultCacheFallbackBytes
	}
	percent := int64(DefaultCacheBudgetPercent)
	budget := available/100*percent + (available%100)*percent/100
	if budget <= 0 {
		return 1
	}
	return budget
}

// minPositiveInt64 returns the smaller positive value of a and b, or the
// positive one when only one is positive, or 0 when neither is.
func minPositiveInt64(a, b int64) int64 {
	switch {
	case a > 0 && b > 0:
		if a < b {
			return a
		}
		return b
	case a > 0:
		return a
	case b > 0:
		return b
	default:
		return 0
	}
}
