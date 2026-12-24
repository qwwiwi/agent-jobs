package jobs

import (
	"os"
	"path/filepath"
)

// systemHostLoad reads /proc/meminfo, /proc/loadavg and the cgroup v2 memory limit; what cannot be read
// stays not OK.
func systemHostLoad() HostLoad {
	var h HostLoad
	if b, err := os.ReadFile(filepath.Join(procRoot, "meminfo")); err == nil {
		h.MemAvailableMB, h.MemOK = parseMeminfo(string(b))
		h.MemTotalMB, _ = parseMeminfoTotal(string(b))
	}
	// In a container /proc/meminfo is the host's: the container's own memory limit counts too.
	h = h.withCgroupMemory(cgroupRoot)
	if b, err := os.ReadFile(filepath.Join(procRoot, "loadavg")); err == nil {
		h.Load1, h.LoadOK = parseLoadavg(string(b))
	}
	return h
}
