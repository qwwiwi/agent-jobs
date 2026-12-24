package jobs

import "golang.org/x/sys/unix"

// systemHostLoad reads the load average through sysctl vm.loadavg. macOS has no memory check: its
// available memory is not readable without cgo (host_statistics64), and the free page count alone would
// hold jobs back on a healthy host, so MemOK stays false and never blocks a start.
func systemHostLoad() HostLoad {
	var h HostLoad
	if b, err := unix.SysctlRaw("vm.loadavg"); err == nil {
		h.Load1, h.LoadOK = parseDarwinLoadavg(b)
	}
	return h
}
