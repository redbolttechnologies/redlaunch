package metrics

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestCollectPrefersCgroupCPUUsage(t *testing.T) {
	for _, tc := range []struct {
		name, max string
		want      float64
	}{
		{"no quota", "max 100000", 25},
		{"half a CPU", "50000 100000", 50},
		{"quota above the visible CPU", "400000 100000", 25},
		{"root cgroup without cpu.max", "", 25},
	} {
		t.Run(tc.name, func(t *testing.T) {
			proc, cgroup := t.TempDir(), t.TempDir()
			write := func(dir, name, contents string) {
				t.Helper()
				if err := os.WriteFile(filepath.Join(dir, name), []byte(contents), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			// procfs reports a fully busy host.
			write(proc, "stat", "cpu 100 0 0 0\ncpu0 100 0 0 0\n")
			write(proc, "meminfo", "MemTotal: 1000 kB\nMemAvailable: 500 kB\n")
			write(cgroup, "cpu.stat", "usage_usec 1000000\nuser_usec 1\n")
			if tc.max != "" {
				write(cgroup, "cpu.max", tc.max+"\n")
			}

			now := time.Unix(1000, 0)
			c := NewWithConfig(Config{ProcRoot: proc, CgroupRoot: cgroup})
			c.now = func() time.Time { return now }
			c.statfs = func(string) (filesystemStats, error) {
				return filesystemStats{blocks: 10, freeBlocks: 5, availableBlocks: 5, blockSize: 1}, nil
			}
			c.wait = func(context.Context, time.Duration) error {
				now = now.Add(time.Second)
				write(proc, "stat", "cpu 200 0 0 0\ncpu0 200 0 0 0\n")
				write(cgroup, "cpu.stat", "usage_usec 1250000\nuser_usec 1\n")
				return nil
			}
			snapshot, err := c.Collect(t.Context())
			if err != nil {
				t.Fatal(err)
			}
			if snapshot.CPUUsagePercent != tc.want {
				t.Fatalf("CPU usage = %v, want %v", snapshot.CPUUsagePercent, tc.want)
			}
		})
	}
}

func TestCgroupUsageFallsBackWithoutCounters(t *testing.T) {
	c := NewWithConfig(Config{CgroupRoot: t.TempDir()})
	if _, ok := cgroupUsagePercent(c.readCgroupCPU(), c.readCgroupCPU(), 1); ok {
		t.Fatal("missing counters must fall back to procfs")
	}
	if _, ok := parseCgroupUsage([]byte("usage_usec invalid\n")); ok {
		t.Fatal("invalid counters must be rejected")
	}
}
