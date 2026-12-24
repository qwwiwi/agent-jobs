package main

import (
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/qwwiwi/agent-jobs/internal/jobs"
)

// The hooks of the Claude Code plugin (hooks/hooks.json through scripts/plugin-hook.sh) are the hook
// subcommands with --source plugin:
//
//	hook bind --source plugin            SessionStart: records the session by its session_id, with or
//	                                     without tmux (jobs.BindPluginSession), and reminds it of
//	                                     finished jobs without outcomes
//	hook brief-reminder --source plugin  UserPromptSubmit: the reminders, in a session the plugin serves
//	hook stop --source plugin            Stop: the owner-waits block, in a session the plugin serves
//	hook session-end --source plugin     SessionEnd: the session is no longer served
//	hook wait --source plugin            Stop with asyncRewake: wakes the session when one of its jobs
//	                                     ends (sessionwait.go); the only one whose exit code speaks
//	hook merge-gate --source plugin      PreToolUse on Bash: the merge gate
//	hook skills-picker --source plugin   PreToolUse on milestone_create and job_start
//
// They differ from the hooks registered by hand in one rule: every one of them fails open. A missing
// agent, a broken config, a store that does not answer, bad input: exit 0 and no decision on stdout, so
// no prompt, stop or tool call is ever blocked by a fault. The one exception is a refusal the merge gate
// makes on purpose, and even that is a deny decision on stdout with exit 0 (pluginMergeGate), never an
// exit code. A merge the gate could not check is the one fault that prints: a warning, and the merge
// runs. Inside a job they are silent (silentInsideJob).

const pluginSource = "plugin"

// pluginHookDeadline bounds a plugin hook that opens the store for writing (bind, stop, session-end):
// past it the hook ends with exit 0 and whatever it would have printed is dropped. A variable so that a
// test can shorten it.
var pluginHookDeadline = 3 * time.Second

// pluginSessionEndDeadline is the deadline of session-end: Claude Code gives all SessionEnd hooks 1.5 s
// together, so this one gives up on its own before that.
var pluginSessionEndDeadline = time.Second

// fromPlugin reports whether the hook arguments carry --source plugin.
func fromPlugin(args []string) bool {
	for i, a := range args {
		switch a {
		case "--source=" + pluginSource, "-source=" + pluginSource:
			return true
		case "--source", "-source":
			if i+1 < len(args) && args[i+1] == pluginSource {
				return true
			}
		}
	}
	return false
}

// withoutSource returns args without the --source plugin flag.
func withoutSource(args []string) []string {
	out := make([]string, 0, len(args))
	for i := 0; i < len(args); i++ {
		switch a := args[i]; {
		case a == "--source="+pluginSource || a == "-source="+pluginSource:
		case (a == "--source" || a == "-source") && i+1 < len(args) && args[i+1] == pluginSource:
			i++
		default:
			out = append(out, a)
		}
	}
	return out
}

// pluginHook runs one hook of the plugin; args are the subcommand's without --source. It always returns 0.
func pluginHook(sub string, args []string, stdin io.Reader, stdout, stderr io.Writer, opener func(string) (*jobs.Manager, error)) int {
	switch sub {
	case "brief-reminder":
		briefReminderHook(args, stdin, stdout, stderr, true)
	case "merge-gate":
		pluginMergeGate(args, stdin, stdout, stderr)
	case "skills-picker":
		skillsPickerHook(args, stdin, stdout, stderr)
	case "wait":
		// The one plugin hook with an exit code that means something: 2 wakes the session.
		return hookWait(args, stdin, stderr, opener)
	case "bind", "stop", "session-end":
		deadline := pluginHookDeadline
		if sub == "session-end" {
			deadline = min(deadline, pluginSessionEndDeadline)
		}
		withPluginDeadline(deadline, stdout, stderr, func(stdout, stderr io.Writer) {
			if err := pluginSessionHook(sub, args, stdin, stdout, stderr, opener); err != nil && !errors.Is(err, jobs.ErrInJobSession) {
				fmt.Fprintln(stderr, "agent-jobs hook "+sub+":", jobs.Printable(err.Error(), 300), "(plugin hook: nothing done)")
			}
		})
	}
	return 0
}

// errPluginDeadline is what a write gets after the hook's deadline passed.
var errPluginDeadline = errors.New("the hook's deadline passed")

// deadlineWriter passes writes on until it is closed; a write that started before the close finishes
// first, so the output is never cut in the middle of a block.
type deadlineWriter struct {
	mu     sync.Mutex
	w      io.Writer
	closed bool
}

func (d *deadlineWriter) Write(p []byte) (int, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.closed {
		return 0, errPluginDeadline
	}
	return d.w.Write(p)
}

func (d *deadlineWriter) close() {
	d.mu.Lock()
	d.closed = true
	d.mu.Unlock()
}

// withPluginDeadline runs fn and returns when it is done or the deadline has passed, whichever
// is first. After the deadline fn's writes fail, so a block it could not deliver is not recorded as
// delivered and comes again with the next hook.
func withPluginDeadline(deadline time.Duration, stdout, stderr io.Writer, fn func(stdout, stderr io.Writer)) {
	out, errw := &deadlineWriter{w: stdout}, &deadlineWriter{w: stderr}
	done := make(chan struct{})
	go func() {
		defer close(done)
		fn(out, errw)
	}()
	select {
	case <-done:
	case <-time.After(deadline):
		out.close()
		errw.close()
	}
}

// pluginSessionHook is bind, stop and session-end of the plugin. An error is a fault the caller reports
// on stderr; a session the plugin does not serve is not one.
func pluginSessionHook(sub string, args []string, stdin io.Reader, stdout, stderr io.Writer, opener func(string) (*jobs.Manager, error)) error {
	fs := flag.NewFlagSet("hook "+sub, flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	agent := agentFlag(fs)
	pos, err := parse(fs, args)
	if err != nil {
		return err
	}
	if len(pos) > 0 {
		return errors.New("no positional arguments")
	}
	if err := agentIsSetUp(*agent); err != nil {
		return err
	}
	switch sub {
	case "bind":
		in, err := jobs.ParseSessionStartInput(stdin)
		if err != nil {
			return err
		}
		// What only the hook's environment knows: the project directory, and the process hooks.json
		// names as the session's host (recorded only when it is certain).
		in.ProjectDir = os.Getenv("CLAUDE_PROJECT_DIR")
		in.HostPID, _ = strconv.Atoi(os.Getenv(jobs.HostPIDEnvVar))
		m, err := opener(*agent)
		if err != nil {
			return err
		}
		defer m.Close()
		transport, err := m.BindPluginSession(in, os.Getenv("TMUX_PANE"))
		if err != nil || transport == "" {
			return err
		}
		// SessionStart stdout becomes context, including after a restart or compaction.
		em, err := m.PendingOutcomeReminder(in.SessionID)
		writeBindReminder(m, stdout, stderr, jobs.InjectPendingOutcome, em, err)
		em, err = m.WatcherPromptReminder(in.SessionID, in.Cwd, nil)
		writeBindReminder(m, stdout, stderr, jobs.InjectWatcher, em, err)
		// A daemon that still runs an older binary wakes nobody: said at every session start until it
		// was restarted.
		if msg := m.DaemonRestartNeeded(); msg != "" {
			fmt.Fprintln(stdout, jobs.DaemonRestartPrefix+msg)
		}
		// The job-done lines no waiter delivered: this session's own, and after a /clear or a resume
		// under a new id those of the session that is gone, by project directory.
		writeSessionLines(m, in.SessionID, jobs.ViaSessionStart, stdout, stderr)
		return nil
	case "stop":
		in, err := jobs.ParseStopHookInput(stdin)
		if err != nil || jobs.StopHookSkips(in) {
			return err
		}
		m, err := opener(*agent)
		if err != nil {
			return err
		}
		defer m.Close()
		if serves, err := m.PluginServes(in.SessionID); err != nil || !serves {
			return err
		}
		return stopDecision(m, in, stdout)
	default:
		sessionID, reason, err := jobs.ParseSessionEndInput(stdin)
		if err != nil {
			return err
		}
		m, err := opener(*agent)
		if err != nil {
			return err
		}
		defer m.Close()
		return m.EndPluginSessionWith(sessionID, reason)
	}
}

// agentIsSetUp refuses an agent without state. These hooks open the store for writing, which would
// create it: a hook must never set up an agent (a mistyped AGENT_JOBS_AGENT would leave a new one behind).
func agentIsSetUp(agent string) error {
	if agent == "" {
		return errors.New("--agent is required")
	}
	dir, err := jobs.StateDir(agent)
	if err != nil {
		return err
	}
	if _, err := os.Stat(filepath.Join(dir, "jobs.db")); err != nil {
		return fmt.Errorf("agent %s is not set up", jobs.Printable(agent, 64))
	}
	return nil
}

// preToolUseDeny is the PreToolUse hook JSON of a deny decision.
type preToolUseDeny struct {
	HookSpecificOutput preToolUseDenySpecific `json:"hookSpecificOutput"`
}

type preToolUseDenySpecific struct {
	HookEventName            string `json:"hookEventName"`
	PermissionDecision       string `json:"permissionDecision"`
	PermissionDecisionReason string `json:"permissionDecisionReason"`
}

// pluginMergeGate is the merge gate as a plugin hook. A refusal the gate makes on purpose is a deny
// decision on stdout. A gate that could not check (no agent, a broken config, a timeout) does not
// block: the merge runs, with a warning that it was not checked. Input it cannot read at all says
// nothing about the call, so it only goes to stderr.
func pluginMergeGate(args []string, stdin io.Reader, stdout, stderr io.Writer) {
	r := mergeGateDecide(args, stdin, openReadOnly)
	switch {
	case r.refusal != "":
		out := preToolUseDeny{preToolUseDenySpecific{"PreToolUse", "deny", r.refusal}}
		if err := json.NewEncoder(stdout).Encode(out); err != nil {
			fmt.Fprintln(stderr, "agent-jobs hook merge-gate:", err)
		}
	case r.unreadable:
		fmt.Fprintln(stderr, r.failure)
	case r.failure != "":
		warning := jobs.MergeGateWarnPrefix + "the merge gate could not check this command, so it runs unchecked: " +
			strings.TrimPrefix(r.failure, jobs.MergeGatePrefix)
		if err := json.NewEncoder(stdout).Encode(mergeGateWarningJSON(warning)); err != nil {
			fmt.Fprintln(stderr, warning)
		}
	case r.warning != "":
		mergeGateWarn(r.agent, r.warning, stdout, stderr)
	}
}
