//go:build linux

package helpers

import (
	"os"
	"strconv"
	"strings"
)

const (
	// cgroup v1 reports an effectively unlimited memory limit as a huge value
	// close to the int64 maximum; values at or above 2^62 are treated as
	// unbounded.
	cgroupV1UnlimitedThreshold = int64(1) << 62
)

// Detection source paths are variables so tests can point them at fixtures.
var (
	cgroupV2MemoryMaxPath = "/sys/fs/cgroup/memory.max"
	cgroupV1MemoryMaxPath = "/sys/fs/cgroup/memory/memory.limit_in_bytes"
	procMeminfoPath       = "/proc/meminfo"
)

// detectMemoryLimitBytes returns the memory available to the process: the
// smaller positive value among the cgroup memory limit (v2 or v1) and total
// physical RAM. It returns 0 when neither source yields a limit.
func detectMemoryLimitBytes() int64 {
	return minPositiveInt64(cgroupMemoryLimitBytes(), physicalMemoryBytes())
}

func cgroupMemoryLimitBytes() int64 {
	v2 := readNumericLimit(cgroupV2MemoryMaxPath)
	v1 := readNumericLimit(cgroupV1MemoryMaxPath)
	if v1 >= cgroupV1UnlimitedThreshold {
		v1 = 0
	}
	return minPositiveInt64(v2, v1)
}

// readNumericLimit reads a single positive integer from path. Missing files,
// the cgroup v2 "max" keyword, and unparsable values yield 0.
func readNumericLimit(path string) int64 {
	data, err := os.ReadFile(path)
	if err != nil {
		return 0
	}
	raw := strings.TrimSpace(string(data))
	if raw == "" || raw == "max" {
		return 0
	}
	value, err := strconv.ParseInt(raw, 10, 64)
	if err != nil || value <= 0 {
		return 0
	}
	return value
}

// physicalMemoryBytes reads MemTotal from /proc/meminfo, which is reported in
// kibibytes.
func physicalMemoryBytes() int64 {
	data, err := os.ReadFile(procMeminfoPath)
	if err != nil {
		return 0
	}
	for _, line := range strings.Split(string(data), "\n") {
		if !strings.HasPrefix(line, "MemTotal:") {
			continue
		}
		fields := strings.Fields(line)
		if len(fields) < 2 {
			return 0
		}
		kib, err := strconv.ParseInt(fields[1], 10, 64)
		if err != nil || kib <= 0 || kib > maxInt64Value/1024 {
			return 0
		}
		return kib * 1024
	}
	return 0
}
