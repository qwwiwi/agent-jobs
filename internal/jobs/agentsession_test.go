package jobs

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// fakeProcTree writes a /proc of the processes given as pid -> {ppid, comm, argv…} and points procRoot at it.
func fakeProcTree(t *testing.T, procs map[int][]string) {
	t.Helper()
	root := t.TempDir()
	for pid, p := range procs {
		dir := filepath.Join(root, fmt.Sprint(pid))
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		writeFile(t, filepath.Join(dir, "stat"), []byte(fmt.Sprintf("%d (%s) S %s %d %d 0 -1", pid, p[1], p[0], pid, pid)), 0o644)
		writeFile(t, filepath.Join(dir, "comm"), []byte(p[1]+"\n"), 0o644)
		writeFile(t, filepath.Join(dir, "cmdline"), []byte(strings.Join(p[2:], "\x00")+"\x00"), 0o644)
		if err := os.Symlink("/work/of/"+fmt.Sprint(pid), filepath.Join(dir, "cwd")); err != nil {
			t.Fatal(err)
		}
	}
	old := procRoot
	procRoot = root
	t.Cleanup(func() { procRoot = old })
}

// An agent session is found in the process ancestry: the nearest ancestor that is an agent runtime
// (Claude Code or Codex, by the process name, its argv[0] or a script it interprets), through shells
// and wrappers in between; a tree without one has none, and a runtime named as outer (the session that
// runs this test suite) is not counted.
func TestAgentSessionFromAncestry(t *testing.T) {
	fakeProcTree(t, map[int][]string{
		10: {"1", "systemd", "/usr/lib/systemd/systemd", "--user"},
		20: {"10", "tmux: server", "tmux"},
		30: {"20", "bash", "-bash"},
		40: {"30", "claude", "claude", "--resume"},
		50: {"40", "bash", "/bin/bash", "-c", "agent-jobs gate retire /r"},
		60: {"50", "env", "env", "-S", "agent-jobs gate retire /r"},
		70: {"30", "node", "node", "/usr/lib/node_modules/@openai/codex/bin/codex.js"},
		80: {"70", "sh", "sh", "-c", "x"},
		90: {"30", "MainThread", "/opt/x/codex", "exec"},
		95: {"90", "bash", "bash"},
		96: {"30", "vim", "vim", "/home/u/claude"},
		97: {"96", "bash", "bash"},
	})
	for pid, want := range map[int]string{60: "claude:40", 50: "claude:40", 40: "claude:40", 80: "codex:70", 95: "codex:90"} {
		s, ok := agentSessionFrom(pid)
		if got := fmt.Sprintf("%s:%d", s.Runtime, s.PID); !ok || got != want || s.Via != "process ancestry" {
			t.Errorf("pid %d: %+v %v, want %s", pid, s, ok, want)
		}
	}
	if s, _ := agentSessionFrom(60); s.Cwd != "/work/of/40" {
		t.Errorf("cwd of the session: %+v", s)
	}
	for _, pid := range []int{30, 20, 10, 97, 12345} {
		if s, ok := agentSessionFrom(pid); ok {
			t.Errorf("pid %d: a session where there is none: %+v", pid, s)
		}
	}
	outerAgentSessions = append(outerAgentSessions, 40)
	t.Cleanup(func() { outerAgentSessions = outerAgentSessions[:len(outerAgentSessions)-1] })
	if s, ok := agentSessionFrom(60); ok {
		t.Errorf("an outer session counted: %+v", s)
	}
	if got := agentRuntimeAncestors(60); len(got) != 1 || got[0] != 40 {
		t.Errorf("ancestors: %v", got)
	}
}

// The environment of an agent session names it too: a process that left the session's process tree
// (re-parented, another session id) but kept its environment is still inside it. The session id the
// environment states is recorded only in a sane form.
func TestDetectAgentSessionByEnvironment(t *testing.T) {
	if s, ok := DetectAgentSession(); ok {
		t.Fatalf("a session without a marker or an agent ancestor (TestMain clears both): %+v", s)
	}
	for _, name := range []string{"CLAUDECODE", "CLAUDE_CODE_ENTRYPOINT", "CLAUDE_CODE_SESSION_ID", "AI_AGENT"} {
		t.Run(name, func(t *testing.T) {
			t.Setenv(name, "1")
			s, ok := DetectAgentSession()
			if !ok || s.Via != "environment "+name || s.Runtime == "" {
				t.Fatalf("%+v %v", s, ok)
			}
		})
	}
	t.Setenv("CLAUDECODE", "1")
	t.Setenv("CLAUDE_CODE_SESSION_ID", "0f9e4c1a-1111-2222-3333-444455556666")
	s, ok := DetectAgentSession()
	if !ok || s.ID != "0f9e4c1a-1111-2222-3333-444455556666" || s.Runtime != "claude" {
		t.Fatalf("%+v %v", s, ok)
	}
	if got := s.Record(); !strings.Contains(got, "claude") || !strings.Contains(got, "session 0f9e4c1a-1111-2222-3333-444455556666") ||
		!strings.Contains(got, "environment CLAUDECODE") {
		t.Fatalf("record: %q", got)
	}
	t.Setenv("CLAUDE_CODE_SESSION_ID", "x\n; rm -rf /")
	if s, ok := DetectAgentSession(); !ok || s.ID != "" {
		t.Fatalf("a session id that is no id was recorded: %+v %v", s, ok)
	}
}

// The audit line of a session names the runtime, its process and directory and how it was found.
func TestAgentSessionRecord(t *testing.T) {
	s := AgentSession{Runtime: "claude", PID: 40, Cwd: "/srv/orc", Via: "process ancestry"}
	if got := s.Record(); got != "claude pid 40 cwd /srv/orc (process ancestry)" {
		t.Fatalf("record: %q", got)
	}
	if got := (AgentSession{}).Record(); got != "" {
		t.Fatalf("no session: %q", got)
	}
}
