package jobs

import (
	"fmt"
	"os"
	"strconv"
	"strings"
	"testing"

	"golang.org/x/sys/unix"
)

// fakeProcTable makes procs the process table the session detection reads (readAgentProc), on any OS.
func fakeProcTable(t *testing.T, procs map[int]agentProc) {
	t.Helper()
	old := readAgentProc
	readAgentProc = func(pid int) (agentProc, error) {
		p, ok := procs[pid]
		if !ok {
			return agentProc{}, fmt.Errorf("pid %d: no such process", pid)
		}
		return p, nil
	}
	t.Cleanup(func() { readAgentProc = old })
}

// fakeProcTree is fakeProcTable of processes given as pid -> {ppid, kernel name, argv…}, each with the
// working directory /work/of/<pid>.
func fakeProcTree(t *testing.T, procs map[int][]string) {
	t.Helper()
	table := map[int]agentProc{}
	for pid, p := range procs {
		ppid, err := strconv.Atoi(p[0])
		if err != nil {
			t.Fatal(err)
		}
		table[pid] = agentProc{ppid: ppid, names: []string{p[1]}, argv: p[2:], cwd: "/work/of/" + fmt.Sprint(pid)}
	}
	fakeProcTable(t, table)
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
	if got := agentRuntimeAncestors(60); len(got) != 1 || got[0].pid != 40 {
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

// The walk reads what any platform's process table gives, also the little macOS gives: a kernel name
// that is not the runtime's (a versioned binary) beside an executable path that is, a process whose
// arguments cannot be read (another user's, a zombie) and is known by its kernel name alone, and an
// ancestor that cannot be read at all, where the walk ends. A table that loops does not hang it.
func TestAgentSessionFromSparseProcessTable(t *testing.T) {
	fakeProcTable(t, map[int]agentProc{
		20:  {ppid: 1, names: []string{"login"}},
		30:  {ppid: 20, names: []string{"2.1.30", "/Users/u/.local/bin/claude"}, argv: []string{"claude"}},
		40:  {ppid: 30, names: []string{"zsh"}, argv: []string{"/bin/zsh", "-c", "agent-jobs gate retire /r"}},
		50:  {ppid: 20, names: []string{"codex"}},
		60:  {ppid: 50, names: []string{"zsh"}},
		70:  {ppid: 20, names: []string{"node", "/opt/homebrew/bin/node"}, argv: []string{"node", "/opt/homebrew/lib/node_modules/@openai/codex/bin/codex.js"}},
		80:  {ppid: 70, names: []string{"sh"}},
		90:  {ppid: 20, names: []string{"zsh"}, argv: []string{"-zsh"}},
		95:  {ppid: 12345, names: []string{"zsh"}},
		100: {ppid: 101, names: []string{"a"}},
		101: {ppid: 100, names: []string{"b"}},
	})
	for pid, want := range map[int]string{40: "claude:30", 60: "codex:50", 80: "codex:70"} {
		s, ok := agentSessionFrom(pid)
		if got := fmt.Sprintf("%s:%d", s.Runtime, s.PID); !ok || got != want || s.Via != "process ancestry" || s.Cwd != "" {
			t.Errorf("pid %d: %+v %v, want %s", pid, s, ok, want)
		}
	}
	for _, pid := range []int{90, 95, 100, 20} {
		if s, ok := agentSessionFrom(pid); ok {
			t.Errorf("pid %d: a session where there is none: %+v", pid, s)
		}
	}
}

// DetectAgentSession reads the process table on every platform that has one (not Linux alone): a
// process below an agent runtime whose environment carries no marker is inside its session, by its
// ancestry or, re-parented away, by its session leader.
func TestDetectAgentSessionByProcessTableWithoutMarker(t *testing.T) {
	for _, name := range AgentSessionEnvNames() {
		if os.Getenv(name) != "" {
			t.Fatalf("%s is set (TestMain clears the markers)", name)
		}
	}
	ppid := os.Getppid()
	fakeProcTable(t, map[int]agentProc{
		ppid: {ppid: 4001, names: []string{"zsh"}},
		4001: {ppid: 4000, names: []string{"env"}},
		4000: {ppid: 1, names: []string{"claude"}, cwd: "/Users/u/proj"},
	})
	s, ok := DetectAgentSession()
	if !ok || s.Runtime != "claude" || s.PID != 4000 || s.Via != "process ancestry" || s.Cwd != "/Users/u/proj" {
		t.Fatalf("below a runtime, no marker: %+v %v", s, ok)
	}
	sid, err := unix.Getsid(0)
	if err != nil || sid <= 1 || sid == os.Getpid() || sid == ppid {
		t.Skipf("the session leader case needs a leader that is neither this process nor its parent (sid %d, %v)", sid, err)
	}
	fakeProcTable(t, map[int]agentProc{
		ppid: {ppid: 1, names: []string{"zsh"}},
		sid:  {ppid: 1, names: []string{"codex"}},
	})
	if s, ok := DetectAgentSession(); !ok || s.Runtime != "codex" || s.PID != sid || s.Via != "session leader" {
		t.Fatalf("re-parented, the leader is a runtime: %+v %v", s, ok)
	}
	fakeProcTable(t, map[int]agentProc{ppid: {ppid: 1, names: []string{"zsh"}}, sid: {ppid: 1, names: []string{"zsh"}}})
	if s, ok := DetectAgentSession(); ok {
		t.Fatalf("no runtime in the table, no marker: %+v", s)
	}
}

// What sysctl tells of a macOS process becomes a process table entry: the kernel name, the executable
// path and argv of kern.procargs2; a buffer that cannot be read (another user's process) leaves the
// kernel name and the parent.
func TestSysctlAgentProc(t *testing.T) {
	buf := []byte{2, 0, 0, 0}
	buf = append(buf, "/Users/u/.local/bin/claude\x00\x00\x00\x00claude\x00--resume\x00HOME=/Users/u\x00\x00"...)
	p := sysctlAgentProc(77, "2.1.30", buf)
	if p.ppid != 77 || fmt.Sprint(p.names) != "[2.1.30 /Users/u/.local/bin/claude]" || fmt.Sprint(p.argv) != "[claude --resume]" || p.cwd != "" {
		t.Fatalf("%+v", p)
	}
	if got := agentRuntimeIn(p); got != "claude" {
		t.Fatalf("runtime %q", got)
	}
	for _, bad := range [][]byte{nil, {1, 0}, {9, 0, 0, 0, 'x'}} {
		if p := sysctlAgentProc(77, "codex", bad); p.ppid != 77 || fmt.Sprint(p.names) != "[codex]" || len(p.argv) != 0 {
			t.Fatalf("%q: %+v", bad, p)
		}
	}
}

// The refusal of a session known by its environment alone says the terminal may be the owner's own
// that inherited the marker, and names the way out; a session found in the process table gets no such
// hint.
func TestAgentSessionRefusalNamesInheritedMarker(t *testing.T) {
	env := AgentSessionRefusal(AgentSession{Runtime: "claude", Via: "environment CLAUDECODE"}, "the plain form is the owner's.").Error()
	for _, want := range []string{"environment CLAUDECODE", "the plain form is the owner's.", "inherited the marker", "tmux", "fresh login"} {
		if !strings.Contains(env, want) {
			t.Errorf("no %q in %q", want, env)
		}
	}
	tree := AgentSessionRefusal(AgentSession{Runtime: "claude", PID: 40, Via: "process ancestry"}, "x").Error()
	if strings.Contains(tree, "inherited") {
		t.Errorf("a session found in the process table: %q", tree)
	}
}
