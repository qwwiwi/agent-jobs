//go:build darwin

package jobs

import (
	"os"
	"os/exec"
	"path/filepath"
	"testing"
)

// On macOS a process table entry is read through sysctl: this process's own entry names its parent
// and its test binary, and a process that is gone is an error.
func TestDarwinAgentProcReadsSelf(t *testing.T) {
	p, err := platformAgentProc(os.Getpid())
	if err != nil || p.ppid != os.Getppid() || len(p.names) == 0 || p.names[0] == "" || len(p.argv) == 0 {
		t.Fatalf("%+v %v", p, err)
	}
	if exe, err := os.Executable(); err == nil && (len(p.names) < 2 || filepath.Base(p.names[1]) != filepath.Base(exe)) {
		t.Fatalf("executable %q not in %q", exe, p.names)
	}
	if p, err := platformAgentProc(1 << 30); err == nil {
		t.Fatalf("a process that is not there: %+v", p)
	}
}

// A real process tree on macOS: a child of a process named claude (a copy of sleep under that name)
// is found inside its session by the sysctl walk, with no marker in the environment; a child of a
// plain process is not.
func TestDarwinAgentSessionFromRealProcess(t *testing.T) {
	sleep, err := exec.LookPath("sleep")
	if err != nil {
		t.Skip("no sleep")
	}
	body, err := os.ReadFile(sleep)
	if err != nil {
		t.Skip("sleep cannot be copied: " + err.Error())
	}
	claude := filepath.Join(t.TempDir(), "claude")
	if err := os.WriteFile(claude, body, 0o755); err != nil {
		t.Fatal(err)
	}
	c := exec.Command(claude, "30")
	c.Env = []string{"PATH=" + os.Getenv("PATH")}
	if err := c.Start(); err != nil {
		t.Skip("the copy does not start here (code signing): " + err.Error())
	}
	t.Cleanup(func() { _ = c.Process.Kill(); _ = c.Wait() })
	s, ok := agentSessionFrom(c.Process.Pid)
	if !ok || s.Runtime != "claude" || s.PID != c.Process.Pid || s.Via != "process ancestry" {
		t.Fatalf("a process named claude: %+v %v", s, ok)
	}
	plain := liveChild(t)
	if s, ok := agentSessionFrom(plain.Process.Pid); ok && s.PID == plain.Process.Pid {
		t.Fatalf("a plain process counted as a runtime: %+v", s)
	}
}
