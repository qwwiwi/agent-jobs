package jobs

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
)

// Process identity where there is no /proc (macOS): sysctl kern.proc.pid gives a process's group and
// state, kern.procargs2 its argv and environment, kern.proc.pgrp the members of a process group. The
// calls live in procargs_darwin.go; elsewhere they fail (procargs_other.go), so nothing is signalled.

// sysctlInfo is what sysctl tells about one process.
type sysctlInfo struct {
	pgid   int
	zombie bool
	argv   []string
	env    []string
}

// errNoSysctlIdentity means this OS reads no process identity through sysctl.
var errNoSysctlIdentity = errors.New("no process identity check on this OS")

// parseProcArgs2 parses a kern.procargs2 buffer: a 32-bit argc (little-endian on every macOS
// architecture), the executable path NUL-terminated and NUL-padded, argc NUL-terminated arguments, then
// the environment up to the first empty string (Apple's own strings follow it).
func parseProcArgs2(b []byte) (argv, env []string, err error) {
	if len(b) < 4 {
		return nil, nil, fmt.Errorf("procargs2: %d bytes", len(b))
	}
	argc := int(binary.LittleEndian.Uint32(b))
	rest := b[4:]
	next := func() (string, bool) {
		i := bytes.IndexByte(rest, 0)
		if i < 0 {
			return "", false
		}
		s := string(rest[:i])
		rest = rest[i+1:]
		return s, true
	}
	if _, ok := next(); !ok {
		return nil, nil, errors.New("procargs2: no executable path")
	}
	for len(rest) > 0 && rest[0] == 0 {
		rest = rest[1:]
	}
	if argc < 0 || argc > len(rest) {
		return nil, nil, fmt.Errorf("procargs2: argc %d out of range", argc)
	}
	for range argc {
		s, ok := next()
		if !ok {
			return nil, nil, errors.New("procargs2: truncated argv")
		}
		argv = append(argv, s)
	}
	for {
		s, ok := next()
		if !ok || s == "" {
			return argv, env, nil
		}
		env = append(env, s)
	}
}

// procArgs2Exe returns the executable path a kern.procargs2 buffer starts with ("" when there is none).
func procArgs2Exe(b []byte) string {
	if len(b) < 4 {
		return ""
	}
	i := bytes.IndexByte(b[4:], 0)
	if i < 0 {
		return ""
	}
	return string(b[4 : 4+i])
}

// sysctlAgentProc is the process table entry (agentProc) of a process whose parent is ppid, whose
// kernel name is comm (p_comm, at most 16 bytes) and whose kern.procargs2 buffer is procargs2. A buffer
// that is empty or cannot be parsed (another user's process, a zombie) leaves the parent and the kernel
// name.
func sysctlAgentProc(ppid int, comm string, procargs2 []byte) agentProc {
	p := agentProc{ppid: ppid, names: []string{comm}}
	argv, _, err := parseProcArgs2(procargs2)
	if err != nil {
		return p
	}
	if exe := procArgs2Exe(procargs2); exe != "" {
		p.names = append(p.names, exe)
	}
	p.argv = argv
	return p
}
