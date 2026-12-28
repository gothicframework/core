//go:build linux

package helpers

import (
	"os"
	"path/filepath"
	"testing"
)

func withMemoryDetectionPaths(t *testing.T, v2, v1, meminfo string) {
	t.Helper()
	prevV2, prevV1, prevMeminfo := cgroupV2MemoryMaxPath, cgroupV1MemoryMaxPath, procMeminfoPath
	cgroupV2MemoryMaxPath = v2
	cgroupV1MemoryMaxPath = v1
	procMeminfoPath = meminfo
	t.Cleanup(func() {
		cgroupV2MemoryMaxPath = prevV2
		cgroupV1MemoryMaxPath = prevV1
		procMeminfoPath = prevMeminfo
	})
}

func writeDetectionFixture(t *testing.T, dir, name, content string) string {
	t.Helper()
	path := filepath.Join(dir, name)
	if err := os.WriteFile(path, []byte(content), 0644); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestDetectMemoryLimitBytesUsesSmallerOfCgroupAndPhysical(t *testing.T) {
	dir := t.TempDir()
	v2 := writeDetectionFixture(t, dir, "memory.max", "1073741824\n") // 1 GiB
	v1 := writeDetectionFixture(t, dir, "limit_in_bytes", "9223372036854771712\n")
	meminfo := writeDetectionFixture(t, dir, "meminfo", "MemTotal:       4194304 kB\n") // 4 GiB
	withMemoryDetectionPaths(t, v2, v1, meminfo)

	if got, want := detectMemoryLimitBytes(), int64(1)<<30; got != want {
		t.Errorf("detectMemoryLimitBytes = %d, want %d", got, want)
	}
}

func TestDetectMemoryLimitBytesIgnoresV2MaxAndV1Unlimited(t *testing.T) {
	dir := t.TempDir()
	v2 := writeDetectionFixture(t, dir, "memory.max", "max\n")
	v1 := writeDetectionFixture(t, dir, "limit_in_bytes", "9223372036854771712\n")
	meminfo := writeDetectionFixture(t, dir, "meminfo", "MemTotal:       1048576 kB\n") // 1 GiB
	withMemoryDetectionPaths(t, v2, v1, meminfo)

	if got, want := detectMemoryLimitBytes(), int64(1)<<30; got != want {
		t.Errorf("detectMemoryLimitBytes = %d, want %d", got, want)
	}
}

func TestDetectMemoryLimitBytesUsesCgroupV1Limit(t *testing.T) {
	dir := t.TempDir()
	v2 := filepath.Join(dir, "missing-v2")
	v1 := writeDetectionFixture(t, dir, "limit_in_bytes", "536870912\n") // 512 MiB
	meminfo := writeDetectionFixture(t, dir, "meminfo", "MemTotal:       4194304 kB\n")
	withMemoryDetectionPaths(t, v2, v1, meminfo)

	if got, want := detectMemoryLimitBytes(), int64(512)<<20; got != want {
		t.Errorf("detectMemoryLimitBytes = %d, want %d", got, want)
	}
}

func TestDetectMemoryLimitBytesUnknownReturnsZero(t *testing.T) {
	dir := t.TempDir()
	withMemoryDetectionPaths(t,
		filepath.Join(dir, "missing-v2"),
		filepath.Join(dir, "missing-v1"),
		filepath.Join(dir, "missing-meminfo"),
	)
	if got := detectMemoryLimitBytes(); got != 0 {
		t.Errorf("detectMemoryLimitBytes = %d, want 0 when no source is readable", got)
	}
}

func TestReadNumericLimit(t *testing.T) {
	dir := t.TempDir()
	cases := []struct {
		name    string
		content string
		want    int64
	}{
		{"positive value", "12345\n", 12345},
		{"max keyword", "max\n", 0},
		{"empty", " \n", 0},
		{"non-numeric", "abc\n", 0},
		{"zero", "0\n", 0},
		{"negative", "-5\n", 0},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			path := writeDetectionFixture(t, dir, tc.name, tc.content)
			if got := readNumericLimit(path); got != tc.want {
				t.Errorf("readNumericLimit(%q) = %d, want %d", tc.content, got, tc.want)
			}
		})
	}
	if got := readNumericLimit(filepath.Join(dir, "missing")); got != 0 {
		t.Errorf("readNumericLimit(missing) = %d, want 0", got)
	}
}

func TestDetectDiskAvailableBytesMissingPathReturnsZero(t *testing.T) {
	if got := detectDiskAvailableBytes(filepath.Join(t.TempDir(), "missing")); got != 0 {
		t.Errorf("detectDiskAvailableBytes(missing) = %d, want 0", got)
	}
}
