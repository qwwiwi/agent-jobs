//go:build linux

package jobs

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"
)

// On Linux a process table entry is read from /proc/<pid>: the parent from stat, the kernel name from
// comm, the executable from the exe link (without the mark of a replaced binary), argv from cmdline and
// the working directory from the cwd link. A process that is gone is an error.
func TestLinuxAgentProcReadsProc(t *testing.T) {
	root := t.TempDir()
	dir := filepath.Join(root, "40")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	writeFile(t, filepath.Join(dir, "stat"), []byte("40 (Main (x) Thread) S 30 40 40 0 -1"), 0o644)
	writeFile(t, filepath.Join(dir, "comm"), []byte("Main (x) Thread\n"), 0o644)
	writeFile(t, filepath.Join(dir, "cmdline"), []byte("node\x00/opt/x/codex.js\x00"), 0o644)
	for link, target := range map[string]string{"exe": "/opt/x/claude (deleted)", "cwd": "/srv/orc"} {
		if err := os.Symlink(target, filepath.Join(dir, link)); err != nil {
			t.Fatal(err)
		}
	}
	old := procRoot
	procRoot = root
	t.Cleanup(func() { procRoot = old })
	p, err := platformAgentProc(40)
	if err != nil || p.ppid != 30 || fmt.Sprint(p.names) != "[Main (x) Thread /opt/x/claude]" ||
		fmt.Sprint(p.argv) != "[node /opt/x/codex.js]" || p.cwd != "/srv/orc" {
		t.Fatalf("%+v %v", p, err)
	}
	if got := agentRuntimeIn(p); got != "claude" {
		t.Fatalf("runtime %q", got)
	}
	if p, err := platformAgentProc(41); err == nil {
		t.Fatalf("a process that is not there: %+v", p)
	}
}
