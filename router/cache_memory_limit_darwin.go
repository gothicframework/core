//go:build darwin

package helpers

import (
	"encoding/binary"
	"strconv"
	"strings"
	"syscall"
)

// detectMemoryLimitBytes returns total physical RAM from sysctl hw.memsize, or
// 0 when it cannot be read.
func detectMemoryLimitBytes() int64 {
	raw, err := syscall.Sysctl("hw.memsize")
	if err != nil {
		return 0
	}
	if len(raw) == 8 {
		if value := int64(binary.LittleEndian.Uint64([]byte(raw))); value > 0 {
			return value
		}
	}
	if value, err := strconv.ParseInt(strings.TrimSpace(raw), 10, 64); err == nil && value > 0 {
		return value
	}
	return 0
}
