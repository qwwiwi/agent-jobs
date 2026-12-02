package jobs

import (
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strconv"
	"strings"

	"golang.org/x/sys/unix"
)

// Which agent session a process runs in, told from what the process cannot choose: its ancestry. A
// command an agent runs (its Bash tool, a script, a hook) descends from the agent runtime's process, however
// the command line was put together (an alias, `env -S`, quoting, a script file): the words of a command
// can hide from a reader of its text, the process tree cannot. `agent-jobs gate retire` uses it to tell
// the owner's terminal from an agent session (cmd/agent-jobs, cmdGateRetire).
//
// Layers, the first that answers wins:
//  1. an ancestor process is an agent runtime (Linux /proc);
//  2. the session leader is one (a child re-parented away keeps its session id);
//  3. the environment carries a marker the runtime sets on everything it starts.
//
// What it cannot see: a process that left the tree AND dropped the markers (setsid or a double fork with a
// cleaned environment, a unit started through systemd-run, cron or at, a command typed into another tmux
// pane), and any runtime not listed in agentRuntimes. Outside Linux only layer 3 applies.

// AgentSession is the agent session a process runs in.
type AgentSession struct {
	// Runtime is the agent runtime: "claude", "codex", or "agent" when only a generic marker names one.
	Runtime string
	// PID is the runtime's process (0 when only the environment tells).
	PID int
	// Cwd is the working directory of the runtime's process ("" when unknown).
	Cwd string
	// ID is the session id the environment states (CLAUDE_CODE_SESSION_ID), "" when none or not an id. It is
	// what the session says about itself, not a checked fact.
	ID string
	// Via is how the session was found: "process ancestry", "session leader" or "environment NAME".
	Via string
}

// Record is the session as one line for the audit log ("" for no session).
func (s AgentSession) Record() string {
	if s.Runtime == "" {
		return ""
	}
	out := s.Runtime
	if s.ID != "" {
		out += " session " + s.ID
	}
	if s.PID > 0 {
		out += " pid " + strconv.Itoa(s.PID)
	}
	if s.Cwd != "" {
		out += " cwd " + Printable(s.Cwd, 200)
	}
	return out + " (" + s.Via + ")"
}

// agentRuntimes are the agent runtimes told by process name.
var agentRuntimes = []string{"claude", "codex"}

// scriptRunners are the interpreters a runtime may run under (`node …/codex.js`).
var scriptRunners = []string{"node", "nodejs", "bun", "deno"}

// agentSessionEnv are the environment markers of an agent session and the runtime each names. Claude
// Code sets all four on the commands it starts (seen in a Claude Code 2.1 session); AI_AGENT is its
// generic "an agent runs this" marker.
var agentSessionEnv = []struct{ name, runtime string }{
	{"CLAUDECODE", "claude"},
	{"CLAUDE_CODE_ENTRYPOINT", "claude"},
	{"CLAUDE_CODE_SESSION_ID", "claude"},
	{"AI_AGENT", "agent"},
}

// AgentSessionEnvNames are the names of the environment markers of an agent session.
func AgentSessionEnvNames() []string {
	var out []string
	for _, e := range agentSessionEnv {
		out = append(out, e.name)
	}
	return out
}

// sessionIDForm is a session id worth recording (a UUID fits).
var sessionIDForm = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_-]{0,63}$`)

// outerAgentSessions are runtime processes the detection does not count: the session that runs this
// repository's own test suite (an agent working on agent-jobs). Always empty in a release build: only
// test code sets it, in process (TestMain) or, in a binary built with -tags agentjobs_testhooks, from
// AGENT_JOBS_TEST_OUTER_SESSION (outer_testhooks.go).
var outerAgentSessions []int

// runtimeName returns the agent runtime a program word names ("" = none): its base name without an
// .exe, .js, .mjs or .cjs ending.
func runtimeName(word string) string {
	base := strings.ToLower(filepath.Base(word))
	for _, ext := range []string{".exe", ".js", ".mjs", ".cjs"} {
		base = strings.TrimSuffix(base, ext)
	}
	if slices.Contains(agentRuntimes, base) {
		return base
	}
	return ""
}

// agentRuntimeOf returns the agent runtime process pid is ("" = it is none, or it cannot be read): by
// its kernel name (comm), its executable, its argv[0], or the script an interpreter runs as argv[1].
func agentRuntimeOf(pid int) string {
	dir := filepath.Join(procRoot, strconv.Itoa(pid))
	if b, err := os.ReadFile(filepath.Join(dir, "comm")); err == nil {
		if name := runtimeName(strings.TrimSpace(string(b))); name != "" {
			return name
		}
	}
	if exe, err := os.Readlink(filepath.Join(dir, "exe")); err == nil {
		if name := runtimeName(strings.TrimSuffix(exe, " (deleted)")); name != "" {
			return name
		}
	}
	argv, err := procCmdline(pid)
	if err != nil || len(argv) == 0 {
		return ""
	}
	if name := runtimeName(argv[0]); name != "" {
		return name
	}
	if len(argv) > 1 && slices.Contains(scriptRunners, strings.TrimSuffix(strings.ToLower(filepath.Base(argv[0])), ".exe")) {
		return runtimeName(argv[1])
	}
	return ""
}

// agentRuntimeAncestors lists the agent runtime processes among pid and its ancestors, nearest first,
// outer ones included.
func agentRuntimeAncestors(pid int) []int {
	var out []int
	for n := 0; n < maxAncestry && pid > 1; n++ {
		if agentRuntimeOf(pid) != "" {
			out = append(out, pid)
		}
		next, err := procParent(pid)
		if err != nil {
			break
		}
		pid = next
	}
	return out
}

// agentSessionFrom finds the agent session of pid: pid itself or its nearest ancestor that is an agent
// runtime and not an outer one.
func agentSessionFrom(pid int) (AgentSession, bool) {
	for _, p := range agentRuntimeAncestors(pid) {
		if !slices.Contains(outerAgentSessions, p) {
			return runtimeSession(p, "process ancestry"), true
		}
	}
	return AgentSession{}, false
}

// runtimeSession describes the session of runtime process pid.
func runtimeSession(pid int, via string) AgentSession {
	s := AgentSession{Runtime: agentRuntimeOf(pid), PID: pid, Via: via}
	if cwd, err := os.Readlink(filepath.Join(procRoot, strconv.Itoa(pid), "cwd")); err == nil {
		s.Cwd = cwd
	}
	return s
}

// AgentRuntimeAncestors lists the agent runtime processes this process descends from or whose session it
// is in. For the tests that run the hooked binary inside an agent session (AGENT_JOBS_TEST_OUTER_SESSION).
func AgentRuntimeAncestors() []int {
	if runtime.GOOS != "linux" {
		return nil
	}
	out := agentRuntimeAncestors(os.Getppid())
	if sid, err := unix.Getsid(0); err == nil && sid > 1 && agentRuntimeOf(sid) != "" && !slices.Contains(out, sid) {
		out = append(out, sid)
	}
	return out
}

// DetectAgentSession reports the agent session this process runs in; ok is false when no layer finds
// one (see the limits above).
func DetectAgentSession() (s AgentSession, ok bool) {
	if runtime.GOOS == "linux" {
		if s, ok = agentSessionFrom(os.Getppid()); !ok {
			if sid, err := unix.Getsid(0); err == nil && sid > 1 && sid != os.Getpid() && agentRuntimeOf(sid) != "" &&
				!slices.Contains(outerAgentSessions, sid) {
				s, ok = runtimeSession(sid, "session leader"), true
			}
		}
	}
	if !ok {
		for _, e := range agentSessionEnv {
			if os.Getenv(e.name) != "" {
				s, ok = AgentSession{Runtime: e.runtime, Via: "environment " + e.name}, true
				break
			}
		}
	}
	if !ok {
		return AgentSession{}, false
	}
	if id := os.Getenv("CLAUDE_CODE_SESSION_ID"); sessionIDForm.MatchString(id) {
		s.ID = id
	}
	return s, true
}

// AgentSessionRefusal is the refusal for something only the owner does, in a terminal of his own.
func AgentSessionRefusal(s AgentSession, what string) error {
	return fmt.Errorf("refused: running inside an agent session (%s); %s", s.Record(), what)
}
