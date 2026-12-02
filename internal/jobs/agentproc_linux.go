//go:build linux

package jobs

import (
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

// platformAgentProc reads process pid from /proc: the parent from stat, the kernel name from comm, the
// executable from the exe link, argv from cmdline, the working directory from the cwd link. Only the
// parent is required; the rest is whatever can be read (another user's process shows no exe or cwd).
func platformAgentProc(pid int) (agentProc, error) {
	ppid, err := procParent(pid)
	if err != nil {
		return agentProc{}, err
	}
	p := agentProc{ppid: ppid}
	dir := filepath.Join(procRoot, strconv.Itoa(pid))
	if b, err := os.ReadFile(filepath.Join(dir, "comm")); err == nil {
		p.names = append(p.names, strings.TrimSpace(string(b)))
	}
	if exe, err := os.Readlink(filepath.Join(dir, "exe")); err == nil {
		p.names = append(p.names, strings.TrimSuffix(exe, " (deleted)"))
	}
	if argv, err := procCmdline(pid); err == nil {
		p.argv = argv
	}
	if cwd, err := os.Readlink(filepath.Join(dir, "cwd")); err == nil {
		p.cwd = cwd
	}
	return p, nil
}
