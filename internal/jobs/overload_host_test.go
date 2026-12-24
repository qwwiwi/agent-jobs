package jobs

import (
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

// The default of start_min_free_mb is the smaller of 1024 MB and a quarter of the total memory, so an
// idle small server starts its jobs; an explicit value in the config wins.
func TestStartMinFreeDefaultScalesWithTotalMemory(t *testing.T) {
	host := func(avail, total int64) HostLoad {
		return HostLoad{MemAvailableMB: avail, MemTotalMB: total, MemOK: true, Load1: 0.1, LoadOK: true, Cores: 2}
	}
	var c Config
	if r := c.startGateReason(host(700, 2000)); r != "" {
		t.Fatalf("an idle 2 GB server with 700 MB available is held: %q", r)
	}
	if r := c.startGateReason(host(200, 1000)); !strings.Contains(r, "available memory 200 MB") || !strings.Contains(r, "start_min_free_mb 250") {
		t.Fatalf("a 1 GB server with 200 MB available: %q, want the limit 250", r)
	}
	if r := c.startGateReason(host(1000, 8000)); !strings.Contains(r, "start_min_free_mb 1024") {
		t.Fatalf("an 8 GB server with 1000 MB available: %q, want the limit 1024", r)
	}
	if r := c.startGateReason(host(1000, 0)); !strings.Contains(r, "start_min_free_mb 1024") {
		t.Fatalf("an unknown total: %q, want the limit 1024", r)
	}
	c.StartMinFreeMB = 1024
	if r := c.startGateReason(host(700, 2000)); !strings.Contains(r, "start_min_free_mb 1024") {
		t.Fatalf("an explicit start_min_free_mb 1024 on a 2 GB server: %q, want it to hold", r)
	}
	c.StartMinFreeMB = 100
	if r := c.startGateReason(host(200, 1000)); r != "" {
		t.Fatalf("an explicit start_min_free_mb 100 with 200 MB available: %q", r)
	}
	if mb, ok := parseMeminfoTotal("MemTotal:        2048000 kB\nMemFree: 1 kB\nMemAvailable:   716800 kB\n"); !ok || mb != 2000 {
		t.Fatalf("MemTotal: %d %v", mb, ok)
	}
	if _, ok := parseMeminfoTotal("MemFree: 1 kB\n"); ok {
		t.Fatal("a meminfo without MemTotal gave a total")
	}
}

// In a container the cgroup v2 memory limit counts when it leaves less than the host has available:
// what the limit leaves (less the reclaimable file cache) is the available memory, the limit the total.
func TestStartGateRespectsCgroupMemoryLimit(t *testing.T) {
	write := func(dir string, files map[string]string) {
		t.Helper()
		for name, content := range files {
			if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0o600); err != nil {
				t.Fatal(err)
			}
		}
	}
	mb := func(n int64) string { return strconv.FormatInt(n*1024*1024, 10) }
	host := HostLoad{MemAvailableMB: 8000, MemTotalMB: 16000, MemOK: true}

	limited := t.TempDir()
	write(limited, map[string]string{"memory.max": mb(2048) + "\n", "memory.current": mb(1900) + "\n",
		"memory.stat": "anon " + mb(1000) + "\ninactive_file " + mb(400) + "\nactive_file " + mb(500) + "\n"})
	h := host.withCgroupMemory(limited)
	if h.MemAvailableMB != 548 || h.MemTotalMB != 2048 || !h.MemOK {
		t.Fatalf("limited container: available %d total %d, want 548 (2048 - 1900 + 400) and 2048", h.MemAvailableMB, h.MemTotalMB)
	}
	var c Config
	// The host has less than the limit leaves: the host's value stays, the default follows the limit.
	if r := c.startGateReason(HostLoad{MemAvailableMB: 300, MemTotalMB: 16000, MemOK: true}.withCgroupMemory(limited)); !strings.Contains(r, "available memory 300 MB") || !strings.Contains(r, "start_min_free_mb 512") {
		t.Fatalf("the host's lower value did not win, or the default did not follow the limit: %q", r)
	}
	if r := c.startGateReason(h); r != "" {
		t.Fatalf("548 MB available of a 2048 MB limit is held: %q", r)
	}

	unlimited := t.TempDir()
	write(unlimited, map[string]string{"memory.max": "max\n", "memory.current": mb(1900) + "\n"})
	for name, root := range map[string]string{"no limit": unlimited, "no cgroup v2 files": t.TempDir(), "no dir": filepath.Join(t.TempDir(), "none")} {
		if got := host.withCgroupMemory(root); got != host {
			t.Errorf("%s: the host values changed: %+v", name, got)
		}
	}
	roomy := t.TempDir()
	write(roomy, map[string]string{"memory.max": mb(32000) + "\n", "memory.current": mb(100) + "\n"})
	if got := host.withCgroupMemory(roomy); got != host {
		t.Errorf("a limit above the host's memory changed the host values: %+v", got)
	}
}
