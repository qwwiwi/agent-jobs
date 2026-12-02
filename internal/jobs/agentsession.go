package jobs

import (
	"fmt"
	"os"
	"path/filepath"
	"regexp"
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
//  1. an ancestor process is an agent runtime;
//  2. the session leader is one (a child re-parented away keeps its session id);
//  3. the environment carries a marker the runtime sets on everything it starts.
//
// The walk and the telling of a runtime are shared by every platform; a platform supplies only how one
// process is read from its process table (readAgentProc: /proc on Linux, sysctl on macOS; elsewhere
// there is none and only layer 3 applies).
//
// What it cannot see: a process that left the tree AND dropped the markers (setsid or a double fork with a
// cleaned environment, a unit started through systemd-run, launchd, cron or at, a command typed into
// another tmux pane), and any runtime not listed in agentRuntimes.
//
// What it sees too much of: a marker outlives the session that set it. A tmux server started from inside
// an agent session keeps that session's environment, so every pane it opens later, the owner's own
// included, carries the marker and counts as the session (layer 3). That is the safe side and stays so;
// the refusal names the way out (AgentSessionRefusal).

// agentProc is one process as the platform's process table tells it.
type agentProc struct {
	// ppid is the parent process.
	ppid int
	// names are the process's kernel name and its executable path, whichever the platform gives.
	names []string
	// argv is the command line (nil when it cannot be read).
	argv []string
	// cwd is the working directory ("" when the platform does not tell it).
	cwd string
}

// readAgentProc reads process pid from the platform's process table (platformAgentProc); an error when
// the process is gone or the platform has no table. A variable so tests supply a table.
var readAgentProc = platformAgentProc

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

// agentRuntimeIn returns the agent runtime process p is ("" = none): by its kernel name, its
// executable, its argv[0], or the script an interpreter runs as argv[1].
func agentRuntimeIn(p agentProc) string {
	for _, n := range p.names {
		if name := runtimeName(n); name != "" {
			return name
		}
	}
	if len(p.argv) == 0 {
		return ""
	}
	if name := runtimeName(p.argv[0]); name != "" {
		return name
	}
	if len(p.argv) > 1 && slices.Contains(scriptRunners, strings.TrimSuffix(strings.ToLower(filepath.Base(p.argv[0])), ".exe")) {
		return runtimeName(p.argv[1])
	}
	return ""
}

// agentRuntimeProc is one agent runtime process found in the process table.
type agentRuntimeProc struct {
	pid     int
	runtime string
	cwd     string
}

// session describes the session of the runtime process.
func (r agentRuntimeProc) session(via string) AgentSession {
	return AgentSession{Runtime: r.runtime, PID: r.pid, Cwd: r.cwd, Via: via}
}

// agentRuntimeAt returns process pid when it is an agent runtime (ok false = it is none, or it cannot
// be read).
func agentRuntimeAt(pid int) (agentRuntimeProc, bool) {
	p, err := readAgentProc(pid)
	if err != nil {
		return agentRuntimeProc{}, false
	}
	name := agentRuntimeIn(p)
	return agentRuntimeProc{pid: pid, runtime: name, cwd: p.cwd}, name != ""
}

// agentRuntimeAncestors lists the agent runtime processes among pid and its ancestors, nearest first,
// outer ones included. The walk ends at init, at a process that cannot be read, and after maxAncestry
// steps (a table that loops must not hang it).
func agentRuntimeAncestors(pid int) []agentRuntimeProc {
	var out []agentRuntimeProc
	for n := 0; n < maxAncestry && pid > 1; n++ {
		p, err := readAgentProc(pid)
		if err != nil {
			break
		}
		if name := agentRuntimeIn(p); name != "" {
			out = append(out, agentRuntimeProc{pid: pid, runtime: name, cwd: p.cwd})
		}
		pid = p.ppid
	}
	return out
}

// agentSessionFrom finds the agent session of pid: pid itself or its nearest ancestor that is an agent
// runtime and not an outer one.
func agentSessionFrom(pid int) (AgentSession, bool) {
	for _, r := range agentRuntimeAncestors(pid) {
		if !slices.Contains(outerAgentSessions, r.pid) {
			return r.session("process ancestry"), true
		}
	}
	return AgentSession{}, false
}

// AgentRuntimeAncestors lists the agent runtime processes this process descends from or whose session it
// is in. For the tests that run the hooked binary inside an agent session (AGENT_JOBS_TEST_OUTER_SESSION).
func AgentRuntimeAncestors() []int {
	var out []int
	for _, r := range agentRuntimeAncestors(os.Getppid()) {
		out = append(out, r.pid)
	}
	if sid, err := unix.Getsid(0); err == nil && sid > 1 && !slices.Contains(out, sid) {
		if _, ok := agentRuntimeAt(sid); ok {
			out = append(out, sid)
		}
	}
	return out
}

// DetectAgentSession reports the agent session this process runs in; ok is false when no layer finds
// one (see the limits above).
func DetectAgentSession() (s AgentSession, ok bool) {
	if s, ok = agentSessionFrom(os.Getppid()); !ok {
		if sid, err := unix.Getsid(0); err == nil && sid > 1 && sid != os.Getpid() && !slices.Contains(outerAgentSessions, sid) {
			if r, is := agentRuntimeAt(sid); is {
				s, ok = r.session("session leader"), true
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

// AgentSessionRefusal is the refusal for something only the owner does, in a terminal of his own. A
// session known by its environment alone may be the owner's own terminal that inherited the marker (a
// tmux pane of a server an agent started): the refusal says so and names the way out.
func AgentSessionRefusal(s AgentSession, what string) error {
	hint := ""
	if s.PID == 0 {
		hint = " If this is your own terminal, it inherited the marker (a tmux server an agent started gives it to " +
			"every pane): run it from a fresh login, a new terminal window or ssh session outside that tmux server."
	}
	return fmt.Errorf("refused: running inside an agent session (%s); %s%s", s.Record(), what, hint)
}
