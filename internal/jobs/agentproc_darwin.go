//go:build darwin

package jobs

import (
	"fmt"

	"golang.org/x/sys/unix"
)

// platformAgentProc reads process pid through sysctl: the parent and the kernel name from
// kern.proc.pid, the executable path and argv from kern.procargs2. Only kern.proc.pid is required:
// kern.procargs2 is refused for another user's process and empty for a zombie, and such a process is
// known by its parent and kernel name alone. The working directory is not read (sysctl does not tell it).
func platformAgentProc(pid int) (agentProc, error) {
	before, err := unix.SysctlKinfoProc("kern.proc.pid", pid)
	if err != nil {
		return agentProc{}, err
	}
	if int(before.Proc.P_pid) != pid {
		return agentProc{}, fmt.Errorf("pid %d: no such process", pid)
	}
	var raw []byte
	if before.Proc.P_stat != sZomb {
		if raw, err = unix.SysctlRaw("kern.procargs2", pid); err != nil {
			raw = nil
		}
	}
	// Read again: the same start time shows the arguments were read of the same process.
	after, err := unix.SysctlKinfoProc("kern.proc.pid", pid)
	if err != nil || int(after.Proc.P_pid) != pid || after.Proc.P_starttime != before.Proc.P_starttime {
		return agentProc{}, fmt.Errorf("pid %d changed while it was read", pid)
	}
	return sysctlAgentProc(int(after.Eproc.Ppid), unix.ByteSliceToString(after.Proc.P_comm[:]), raw), nil
}
