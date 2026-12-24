package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/qwwiwi/agent-jobs/internal/jobs"
	"github.com/qwwiwi/agent-jobs/internal/store"
)

// The plugin's hooks (hooks/hooks.json) call the same subcommands with --source plugin. These tests
// cover that form; the hooks registered by hand in settings.json keep the tests they had.

func pluginArgs(sub string) []string { return []string{sub, "--source", "plugin", "--agent", "test"} }

// hookRun runs one hook subcommand and returns its exit code, stdout and stderr.
func hookRun(args []string, stdin string) (int, string, string) {
	var out, errb bytes.Buffer
	code := runHook(args, strings.NewReader(stdin), &out, &errb, open)
	return code, out.String(), errb.String()
}

// plainAgent is an agent as `agent-jobs init` leaves it on a machine without tmux: no notify target, no
// orchestrator_dir, no $TMUX_PANE.
func plainAgent(t *testing.T) *jobs.Manager {
	t.Helper()
	t.Setenv("AGENT_JOBS_HOME", t.TempDir())
	t.Setenv("TMUX_PANE", "")
	m, err := jobs.Open("test")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = m.Close() })
	return m
}

// ownerJob leaves one finished owner-waits job whose line was delivered: the Stop hook has a reason to block.
func ownerJob(t *testing.T, m *jobs.Manager) string {
	t.Helper()
	j, err := m.Enqueue(jobs.StartRequest{Title: "owner job", Kind: "general", Brief: "b", Model: "sonnet", OwnerWaits: true})
	if err != nil {
		t.Fatal(err)
	}
	if err := m.Store.MarkNotified(j.ID, time.Now()); err != nil {
		t.Fatal(err)
	}
	return j.ID
}

// pendingOutcome leaves one finished job without an outcome: the reminder hooks have a block to print.
func pendingOutcome(t *testing.T, m *jobs.Manager, id string) {
	t.Helper()
	at := time.Now().Add(-time.Hour)
	if err := m.Store.Insert(&store.Job{ID: id, Agent: "test", Title: "finished " + id, Kind: "fix", Brief: "b",
		Status: store.StatusSucceeded, Model: "sonnet", CreatedAt: at, FinishedAt: &at}); err != nil {
		t.Fatal(err)
	}
}

func stopEventOf(session string) string {
	return `{"session_id":"` + session + `","hook_event_name":"Stop","stop_hook_active":false}`
}

func promptEventOf(session, cwd string) string {
	b, _ := json.Marshal(map[string]string{"session_id": session, "hook_event_name": "UserPromptSubmit", "cwd": cwd, "prompt": "hello"})
	return string(b)
}

func sessionEndEventOf(session string) string {
	return `{"session_id":"` + session + `","hook_event_name":"SessionEnd","reason":"other"}`
}

// On a machine without tmux the plugin's SessionStart hook binds the session silently, and its Stop
// hook then holds that session while an owner reply is pending. The same `hook bind` from settings.json
// is refused there with the words it always had.
func TestPluginHookSessionStartBindsWithoutTmux(t *testing.T) {
	m := plainAgent(t)
	id := ownerJob(t, m)
	cwd := t.TempDir()

	if code, out, errs := hookRun([]string{"bind", "--agent", "test"}, bindEvent("s1", cwd)); code != 1 || out != "" ||
		errs != "agent-jobs hook bind: bind refused: no notify_tmux_target configured (the Stop hook never blocks) (no session bound)\n" {
		t.Fatalf("settings bind without tmux changed: %d %q %q", code, out, errs)
	}
	if code, out, _ := hookRun(pluginArgs("stop"), stopEventOf("s1")); code != 0 || out != "" {
		t.Fatalf("stop before any bind: %d %q", code, out)
	}

	if code, out, errs := hookRun(pluginArgs("bind"), bindEvent("s1", cwd)); code != 0 || out != "" || errs != "" {
		t.Fatalf("plugin bind without tmux: %d stdout %q stderr %q", code, out, errs)
	}
	code, out, errs := hookRun(pluginArgs("stop"), stopEventOf("s1"))
	var dec jobs.StopHookOutput
	if code != 0 || errs != "" || json.Unmarshal([]byte(out), &dec) != nil || dec.Decision != "block" ||
		!strings.Contains(dec.Reason, "job "+id) {
		t.Fatalf("stop of the bound session: %d %q %q", code, out, errs)
	}
	if code, out, _ := hookRun(pluginArgs("stop"), stopEventOf("another")); code != 0 || out != "" {
		t.Fatalf("stop of a session that never started: %d %q", code, out)
	}
}

// A subagent ends with SubagentStop, and a turn that already continues after a block has
// stop_hook_active: neither is held, so there is no loop and a subagent is never blocked.
func TestPluginHookSubagentStopIsNotHeld(t *testing.T) {
	m := plainAgent(t)
	ownerJob(t, m)
	if code, _, errs := hookRun(pluginArgs("bind"), bindEvent("s1", t.TempDir())); code != 0 {
		t.Fatalf("bind: %d %q", code, errs)
	}
	for name, in := range map[string]string{
		"subagent stop":    `{"session_id":"s1","hook_event_name":"SubagentStop","stop_hook_active":false,"agent_id":"a1"}`,
		"stop hook active": `{"session_id":"s1","hook_event_name":"Stop","stop_hook_active":true}`,
	} {
		if code, out, errs := hookRun(pluginArgs("stop"), in); code != 0 || out != "" || errs != "" {
			t.Errorf("%s: %d %q %q", name, code, out, errs)
		}
	}
}

// Two sessions in one project are both served, each with its own reminders; SessionEnd releases one
// without touching the other; a resume (SessionStart with the same session_id) takes it back.
func TestPluginHookTwoSessionsAndSessionEnd(t *testing.T) {
	m := plainAgent(t)
	ownerJob(t, m)
	pendingOutcome(t, m, "j1")
	cwd := t.TempDir()
	blocks := func(session string) bool {
		t.Helper()
		code, out, errs := hookRun(pluginArgs("stop"), stopEventOf(session))
		if code != 0 || errs != "" {
			t.Fatalf("stop %s: %d %q", session, code, errs)
		}
		return strings.Contains(out, `"decision":"block"`)
	}
	reminded := func(session string) bool {
		t.Helper()
		code, out, errs := hookRun(pluginArgs("brief-reminder"), promptEventOf(session, cwd))
		if code != 0 || errs != "" {
			t.Fatalf("prompt %s: %d %q", session, code, errs)
		}
		return strings.Contains(out, "j1")
	}
	for _, s := range []string{"s1", "s2"} {
		code, out, errs := hookRun(pluginArgs("bind"), bindEvent(s, cwd))
		if code != 0 || errs != "" || !strings.Contains(out, "j1") {
			t.Fatalf("bind %s: %d %q %q", s, code, out, errs)
		}
	}
	if !blocks("s1") || !blocks("s2") {
		t.Fatal("both sessions must be held")
	}
	if reminded("s1") || reminded("s2") || reminded("s1") {
		t.Fatal("an unchanged block was printed again")
	}

	if code, out, errs := hookRun(pluginArgs("session-end"), sessionEndEventOf("s1")); code != 0 || out != "" || errs != "" {
		t.Fatalf("session-end: %d %q %q", code, out, errs)
	}
	if blocks("s1") || !blocks("s2") {
		t.Fatal("after SessionEnd of s1 only s2 is held")
	}
	if code, out, _ := hookRun(pluginArgs("bind"), bindEvent("s1", cwd)); code != 0 || !strings.Contains(out, "j1") {
		t.Fatalf("resume of s1: %d %q", code, out)
	}
	if !blocks("s1") {
		t.Fatal("a resumed session is held again")
	}
}

// The same hooks in settings.json and in the plugin: in a session the plugin bound, the settings hooks
// stay quiet, so no block and no reminder comes twice. Whichever SessionStart hook runs first, the
// pending-outcome block is printed once.
func TestPluginHookSettingsHooksStayQuiet(t *testing.T) {
	legacy := func(sub string) []string { return []string{sub, "--agent", "test"} }
	setup := func(t *testing.T) (*jobs.Manager, string) {
		orch := bindableAgent(t, "test")
		m, err := jobs.Open("test")
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = m.Close() })
		ownerJob(t, m)
		pendingOutcome(t, m, "j1")
		return m, orch
	}
	both := func(t *testing.T, first, second []string, orch, event string) (string, string) {
		t.Helper()
		code1, out1, errs1 := hookRun(first, event)
		code2, out2, errs2 := hookRun(second, event)
		if code1 != 0 || code2 != 0 || errs1 != "" || errs2 != "" {
			t.Fatalf("exit %d/%d, stderr %q / %q", code1, code2, errs1, errs2)
		}
		return out1, out2
	}
	once := func(t *testing.T, what, a, b, want string) {
		t.Helper()
		if n := strings.Count(a+b, want); n != 1 {
			t.Errorf("%s: %q printed %d times, want once (first %q, second %q)", what, want, n, a, b)
		}
	}
	t.Run("plugin first", func(t *testing.T) {
		_, orch := setup(t)
		a, b := both(t, pluginArgs("bind"), legacy("bind"), orch, bindEvent("s1", orch))
		once(t, "SessionStart", a, b, "[jobs:pending-outcome]")
		if b != "" {
			t.Errorf("the settings hook spoke in a session the plugin bound: %q", b)
		}
		a, b = both(t, pluginArgs("stop"), legacy("stop"), orch, stopEventOf("s1"))
		once(t, "Stop", a, b, `"decision":"block"`)
		if b != "" {
			t.Errorf("the settings Stop hook spoke: %q", b)
		}
	})
	t.Run("settings first", func(t *testing.T) {
		_, orch := setup(t)
		a, b := both(t, legacy("bind"), pluginArgs("bind"), orch, bindEvent("s1", orch))
		once(t, "SessionStart", a, b, "[jobs:pending-outcome]")
		a, b = both(t, legacy("stop"), pluginArgs("stop"), orch, stopEventOf("s1"))
		once(t, "Stop", a, b, `"decision":"block"`)
		a, b = both(t, legacy("brief-reminder"), pluginArgs("brief-reminder"), orch, promptEventOf("s1", draftRepo(t)))
		once(t, "UserPromptSubmit", a, b, jobs.BriefReminderPrefix+"Checklist: ")
	})
	t.Run("settings alone are untouched", func(t *testing.T) {
		_, orch := setup(t)
		if code, out, _ := hookRun(legacy("bind"), bindEvent("s1", orch)); code != 0 || !strings.Contains(out, "j1") {
			t.Fatalf("bind: %d %q", code, out)
		}
		if _, out, _ := hookRun(legacy("stop"), stopEventOf("s1")); !strings.Contains(out, `"decision":"block"`) {
			t.Fatalf("stop: %q", out)
		}
		// The plugin's hooks serve only sessions the plugin bound.
		if code, out, errs := hookRun(pluginArgs("stop"), stopEventOf("s1")); code != 0 || out != "" || errs != "" {
			t.Fatalf("plugin stop in a session it did not bind: %d %q %q", code, out, errs)
		}
	})
	t.Run("the plugin is gone later", func(t *testing.T) {
		// A session the plugin bound long ago starts again with only the settings hooks left.
		m, orch := setup(t)
		if err := m.Store.RecordHookSession("s1", store.HookTransportTmux, orch, time.Now().Add(-time.Hour)); err != nil {
			t.Fatal(err)
		}
		if code, out, errs := hookRun(legacy("bind"), bindEvent("s1", orch)); code != 0 || !strings.Contains(out, "j1") {
			t.Fatalf("bind: %d %q %q", code, out, errs)
		}
		if _, out, _ := hookRun(legacy("stop"), stopEventOf("s1")); !strings.Contains(out, `"decision":"block"`) {
			t.Fatalf("the settings Stop hook stays quiet without the plugin: %q", out)
		}
	})
}

// Every plugin hook fails open: bad input, an agent that does not exist, a broken config, a store that
// does not answer in time. Exit 0, nothing on stdout, so no prompt, stop or tool call is ever blocked.
func TestPluginHookFailsOpen(t *testing.T) {
	plainAgent(t)
	subs := []string{"bind", "brief-reminder", "stop", "session-end", "merge-gate", "skills-picker"}
	events := map[string]string{
		"bind":           bindEvent("s1", t.TempDir()),
		"brief-reminder": promptEventOf("s1", t.TempDir()),
		"stop":           stopEventOf("s1"),
		"session-end":    sessionEndEventOf("s1"),
		"merge-gate":     bashEvent(t.TempDir(), "gh pr merge 5"),
		"skills-picker":  `{"session_id":"s1","hook_event_name":"PreToolUse","tool_name":"mcp__plugin_agent-jobs_agent-jobs__job_start","tool_input":{"skills":[]}}`,
	}
	check := func(t *testing.T, sub string, args []string, stdin string) {
		t.Helper()
		start := time.Now()
		code, out, _ := hookRun(args, stdin)
		// A merge the gate could not check runs with a warning; nothing else may reach stdout.
		warned := sub == "merge-gate" && strings.Contains(out, `"additionalContext":"`+jobs.MergeGateWarnPrefix) && !strings.Contains(out, "permissionDecision")
		if code != 0 || (out != "" && !warned) {
			t.Errorf("%s: exit %d, stdout %q", sub, code, out)
		}
		if d := time.Since(start); d > 4*time.Second {
			t.Errorf("%s: took %s", sub, d)
		}
	}
	t.Run("bad input", func(t *testing.T) {
		for _, sub := range subs {
			for _, in := range []string{"", "{", "null", "{}", `{"hook_event_name":"Other"}`} {
				check(t, sub, pluginArgs(sub), in)
			}
		}
	})
	t.Run("unknown agent", func(t *testing.T) {
		for _, sub := range subs {
			check(t, sub, []string{sub, "--source", "plugin", "--agent", "nobody"}, events[sub])
			check(t, sub, []string{sub, "--source", "plugin"}, events[sub])
		}
		// A hook never creates the state of an agent that was not set up (a mistyped AGENT_JOBS_AGENT).
		dir, err := jobs.StateDir("nobody")
		if err != nil {
			t.Fatal(err)
		}
		if _, err := os.Stat(dir); !os.IsNotExist(err) {
			t.Errorf("a plugin hook created the state of an unknown agent: %v", err)
		}
	})
	t.Run("bad flags", func(t *testing.T) {
		for _, sub := range subs {
			check(t, sub, append(pluginArgs(sub), "extra"), events[sub])
			check(t, sub, []string{sub, "--source", "plugin", "--nope"}, events[sub])
		}
	})
	t.Run("broken config", func(t *testing.T) {
		dir, err := jobs.StateDir("test")
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "config.json"), []byte("{broken"), 0o600); err != nil {
			t.Fatal(err)
		}
		for _, sub := range subs {
			check(t, sub, pluginArgs(sub), events[sub])
		}
	})
	t.Run("store does not answer", func(t *testing.T) {
		old := pluginHookDeadline
		pluginHookDeadline = 50 * time.Millisecond
		t.Cleanup(func() { pluginHookDeadline = old })
		release := make(chan struct{})
		t.Cleanup(func() { close(release) })
		stuck := func(string) (*jobs.Manager, error) {
			<-release
			return nil, errors.New("released")
		}
		for _, sub := range []string{"bind", "stop", "session-end"} {
			var out, errb bytes.Buffer
			start := time.Now()
			code := runHook(pluginArgs(sub), strings.NewReader(events[sub]), &out, &errb, stuck)
			if code != 0 || out.Len() != 0 || time.Since(start) > 2*time.Second {
				t.Errorf("%s: exit %d, stdout %q, after %s", sub, code, out.String(), time.Since(start))
			}
		}
	})
}

// The one exception to «fail open» is a refusal the merge gate makes on purpose. From the plugin it is
// a PreToolUse deny decision (JSON on stdout, exit 0), so no exit code of the hook process can block a
// call by accident. A merge the gate passes prints nothing.
func TestPluginHookMergeGateDeniesOnPurpose(t *testing.T) {
	t.Setenv("AGENT_JOBS_HOME", t.TempDir())
	t.Setenv("GH_REPO", "")
	repo, head := gatedRepo(t)
	other := strings.Repeat("b", 40)

	if code, out, errs := hookRun(pluginArgs("merge-gate"), bashEvent(repo, "gh pr merge 5 --squash --match-head-commit "+head)); code != 0 || out != "" || errs != "" {
		t.Fatalf("passed sha: %d %q %q", code, out, errs)
	}
	code, out, errs := hookRun(pluginArgs("merge-gate"), bashEvent(repo, "gh pr merge 5 --squash --match-head-commit "+other))
	var dec struct {
		HookSpecificOutput struct {
			HookEventName            string `json:"hookEventName"`
			PermissionDecision       string `json:"permissionDecision"`
			PermissionDecisionReason string `json:"permissionDecisionReason"`
		} `json:"hookSpecificOutput"`
	}
	if code != 0 || errs != "" || json.Unmarshal([]byte(out), &dec) != nil {
		t.Fatalf("other sha: %d %q %q", code, out, errs)
	}
	if h := dec.HookSpecificOutput; h.HookEventName != "PreToolUse" || h.PermissionDecision != "deny" ||
		!strings.HasPrefix(h.PermissionDecisionReason, jobs.MergeGatePrefix) ||
		!strings.Contains(h.PermissionDecisionReason, "release_check has not passed on "+other) {
		t.Fatalf("not a deny decision with the gate's reason: %q", out)
	}
	// A gate that cannot check does not deny: the merge runs, and the session is told why it was not checked.
	code, out, errs = hookRun([]string{"merge-gate", "--source", "plugin", "--agent", "nobody"}, bashEvent(repo, "gh pr merge 5"))
	if code != 0 || errs != "" || strings.Contains(out, "permissionDecision") ||
		!strings.Contains(out, `"additionalContext":"`+jobs.MergeGateWarnPrefix+"the merge gate could not check this command, so it runs unchecked: ") {
		t.Fatalf("unknown agent: %d %q %q", code, out, errs)
	}
}

// A job never gets these hooks: inside a job every plugin hook ends silently with exit 0 before any
// state is opened. The hooks from settings.json keep their old answers there.
func TestPluginHookInsideJobIsSilent(t *testing.T) {
	for _, sub := range []string{"bind", "brief-reminder", "stop", "session-end", "merge-gate", "skills-picker"} {
		if !silentInsideJob("hook", pluginArgs(sub)) {
			t.Errorf("hook %s --source plugin is not silent inside a job", sub)
		}
	}
	if silentInsideJob("hook", []string{"bind", "--agent", "test"}) || silentInsideJob("hook", []string{"stop", "--agent", "test"}) {
		t.Error("the settings hooks bind and stop changed inside a job")
	}
	if silentInsideJob("start", []string{"--source", "plugin"}) {
		t.Error("--source plugin silenced a command that is not a hook")
	}
}

// SessionEnd hooks share a budget of 1.5 s in Claude Code: the plugin's ends on its own before that.
func TestPluginHookSessionEndDeadline(t *testing.T) {
	if pluginSessionEndDeadline > time.Second {
		t.Fatalf("session-end may run %s, Claude Code gives SessionEnd hooks 1.5 s together", pluginSessionEndDeadline)
	}
	plainAgent(t)
	release := make(chan struct{})
	t.Cleanup(func() { close(release) })
	stuck := func(string) (*jobs.Manager, error) {
		<-release
		return nil, errors.New("released")
	}
	var out, errb bytes.Buffer
	start := time.Now()
	code := runHook(pluginArgs("session-end"), strings.NewReader(sessionEndEventOf("s1")), &out, &errb, stuck)
	if d := time.Since(start); code != 0 || out.Len() != 0 || d > pluginSessionEndDeadline+500*time.Millisecond {
		t.Errorf("exit %d, stdout %q, after %s", code, out.String(), d)
	}
}

// --- the hook launcher script (scripts/plugin-hook.sh) and hooks/hooks.json ---

const pluginRoot = "../.."

// pluginScript runs scripts/plugin-hook.sh from root with a private HOME and returns stdout, stderr and the exit code.
func pluginScript(t *testing.T, root, home, event, stdin string, env ...string) (string, string, int) {
	t.Helper()
	cmd := exec.Command("sh", filepath.Join(root, "scripts", "plugin-hook.sh"), event)
	cmd.Env = append([]string{"PATH=" + os.Getenv("PATH"), "HOME=" + home}, env...)
	cmd.Stdin = strings.NewReader(stdin)
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	code := 0
	if err := cmd.Run(); err != nil {
		var ee *exec.ExitError
		if !errors.As(err, &ee) {
			t.Fatal(err)
		}
		code = ee.ExitCode()
	}
	return stdout.String(), stderr.String(), code
}

func writeExec(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o755); err != nil {
		t.Fatal(err)
	}
}

// recordingLauncher puts a stand-in for the binary at the stable launcher path. It appends its
// arguments and stdin to calls.log, prints "ran", and exits with exitCode.
func recordingLauncher(t *testing.T, home, exitCode string) string {
	t.Helper()
	log := filepath.Join(home, "calls.log")
	writeExec(t, filepath.Join(home, ".agent-jobs/bin/agent-jobs"),
		"#!/bin/sh\necho \"args=$* stdin=$(cat)\" >> \""+log+"\"\necho ran\nexit "+exitCode+"\n")
	writeExec(t, filepath.Join(home, ".agent-jobs/solo/orchestrator.md"), "duties\n")
	return log
}

func readLog(t *testing.T, path string) string {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil && !os.IsNotExist(err) {
		t.Fatal(err)
	}
	return string(b)
}

var pluginEvents = []string{"session-start", "prompt", "stop", "session-end", "merge-gate", "skills-picker"}

// Each event of hooks.json reaches the binary as its hook subcommand with --source plugin and the
// agent, with the hook JSON on stdin.
func TestPluginHookScriptRunsBinary(t *testing.T) {
	want := map[string]string{
		"session-start": "hook bind", "prompt": "hook brief-reminder", "stop": "hook stop",
		"session-end": "hook session-end", "merge-gate": "hook merge-gate", "skills-picker": "hook skills-picker",
	}
	for _, event := range pluginEvents {
		home := t.TempDir()
		log := recordingLauncher(t, home, "0")
		stdout, stderr, code := pluginScript(t, pluginRoot, home, event, `{"x":1}`)
		if code != 0 || stdout != "ran\n" || stderr != "" {
			t.Errorf("%s: exit %d stdout %q stderr %q", event, code, stdout, stderr)
		}
		if got, wantLine := readLog(t, log), "args="+want[event]+" --source plugin --agent solo stdin={\"x\":1}\n"; got != wantLine {
			t.Errorf("%s: the binary got %q, want %q", event, got, wantLine)
		}
	}
	// AGENT_JOBS_AGENT names the agent when there are several, as for the plugin's MCP server.
	home := t.TempDir()
	log := recordingLauncher(t, home, "0")
	writeExec(t, filepath.Join(home, ".agent-jobs/second/orchestrator.md"), "duties\n")
	if stdout, _, code := pluginScript(t, pluginRoot, home, "stop", "{}"); code != 0 || stdout != "" || readLog(t, log) != "" {
		t.Errorf("two agents and no AGENT_JOBS_AGENT: exit %d stdout %q log %q", code, stdout, readLog(t, log))
	}
	if _, _, code := pluginScript(t, pluginRoot, home, "stop", "{}", "AGENT_JOBS_AGENT=second"); code != 0 ||
		!strings.Contains(readLog(t, log), "--agent second ") {
		t.Errorf("AGENT_JOBS_AGENT: exit %d log %q", code, readLog(t, log))
	}
}

// No exit code of the binary can block a prompt, a stop or a tool call: the launcher always ends with
// exit 0 (a Go panic exits 2, which Claude Code would read as «block»).
func TestPluginHookScriptNeverBlocks(t *testing.T) {
	for _, exit := range []string{"1", "2", "137"} {
		for _, event := range pluginEvents {
			home := t.TempDir()
			recordingLauncher(t, home, exit)
			if _, _, code := pluginScript(t, pluginRoot, home, event, "{}"); code != 0 {
				t.Errorf("%s with a binary that exits %s: exit %d", event, exit, code)
			}
		}
	}
	// A file at the launcher path that cannot run at all.
	home := t.TempDir()
	recordingLauncher(t, home, "0")
	writeExec(t, filepath.Join(home, ".agent-jobs/bin/agent-jobs"), "\x7fELF broken")
	for _, event := range pluginEvents {
		if stdout, _, code := pluginScript(t, pluginRoot, home, event, "{}"); code != 0 || stdout != "" {
			t.Errorf("%s with a broken binary: exit %d stdout %q", event, code, stdout)
		}
	}
	// An unknown or missing event name.
	for _, event := range []string{"", "nope"} {
		if stdout, stderr, code := pluginScript(t, pluginRoot, home, event, "{}"); code != 0 || stdout != "" || stderr != "" {
			t.Errorf("event %q: exit %d stdout %q stderr %q", event, code, stdout, stderr)
		}
	}
}

// Without the binary, or before /agent-jobs:setup made an agent, every hook is a silent no-op. Only
// SessionStart speaks, once per install: one line that says what to do, for the user (systemMessage)
// and for the model (additionalContext).
func TestPluginHookScriptWithoutBinary(t *testing.T) {
	for name, prepare := range map[string]func(t *testing.T, home string){
		"no binary": func(*testing.T, string) {},
		"binary but no agent": func(t *testing.T, home string) {
			writeExec(t, filepath.Join(home, ".agent-jobs/bin/agent-jobs"), "#!/bin/sh\necho ran\n")
		},
	} {
		t.Run(name, func(t *testing.T) {
			home, data := t.TempDir(), t.TempDir()
			prepare(t, home)
			for _, event := range pluginEvents[1:] {
				if stdout, stderr, code := pluginScript(t, pluginRoot, home, event, "{}", "CLAUDE_PLUGIN_DATA="+data); code != 0 || stdout != "" || stderr != "" {
					t.Errorf("%s: exit %d stdout %q stderr %q", event, code, stdout, stderr)
				}
			}
			stdout, stderr, code := pluginScript(t, pluginRoot, home, "session-start", "{}", "CLAUDE_PLUGIN_DATA="+data)
			var msg struct {
				SystemMessage      string `json:"systemMessage"`
				HookSpecificOutput struct {
					HookEventName     string `json:"hookEventName"`
					AdditionalContext string `json:"additionalContext"`
				} `json:"hookSpecificOutput"`
			}
			if code != 0 || stderr != "" || strings.Count(stdout, "\n") != 1 || json.Unmarshal([]byte(stdout), &msg) != nil {
				t.Fatalf("first session: exit %d stdout %q stderr %q", code, stdout, stderr)
			}
			if !strings.Contains(msg.SystemMessage, "/agent-jobs:setup") || strings.Contains(msg.SystemMessage, "\n") ||
				msg.HookSpecificOutput.HookEventName != "SessionStart" || msg.HookSpecificOutput.AdditionalContext != msg.SystemMessage {
				t.Errorf("not the one line that says what to do: %q", stdout)
			}
			if stdout, _, code := pluginScript(t, pluginRoot, home, "session-start", "{}", "CLAUDE_PLUGIN_DATA="+data); code != 0 || stdout != "" {
				t.Errorf("second session repeats the line: exit %d stdout %q", code, stdout)
			}
		})
	}
}

// A switched-off hook does nothing and costs nothing: the binary is not started. Each switch arrives
// as CLAUDE_PLUGIN_OPTION_<KEY>; unset, empty or unreadable values mean the default, on.
func TestPluginHookSwitches(t *testing.T) {
	switches := map[string]string{
		"session-start": "HOOK_BIND", "session-end": "HOOK_BIND", "prompt": "HOOK_REMINDERS", "stop": "HOOK_OWNER_WAITS",
		"merge-gate": "HOOK_MERGE_GATE", "skills-picker": "HOOK_SKILLS_PICKER",
	}
	for _, event := range pluginEvents {
		key := switches[event]
		for _, off := range []string{"false", "0", "off", "no", "False", "OFF"} {
			for _, name := range []string{key, strings.ToLower(key)} {
				home := t.TempDir()
				log := recordingLauncher(t, home, "0")
				stdout, stderr, code := pluginScript(t, pluginRoot, home, event, "{}", "CLAUDE_PLUGIN_OPTION_"+name+"="+off)
				if code != 0 || stdout != "" || stderr != "" || readLog(t, log) != "" {
					t.Errorf("%s with %s=%s: exit %d stdout %q stderr %q calls %q", event, name, off, code, stdout, stderr, readLog(t, log))
				}
			}
		}
		for _, on := range []string{"", "true", "1", "garbage"} {
			home := t.TempDir()
			log := recordingLauncher(t, home, "0")
			if _, _, code := pluginScript(t, pluginRoot, home, event, "{}", "CLAUDE_PLUGIN_OPTION_"+key+"="+on); code != 0 || readLog(t, log) == "" {
				t.Errorf("%s with %s=%q: exit %d, the binary was not started", event, key, on, code)
			}
		}
		// Another hook's switch does not reach this one.
		home := t.TempDir()
		log := recordingLauncher(t, home, "0")
		otherKey := "HOOK_MERGE_GATE"
		if key == otherKey {
			otherKey = "HOOK_BIND"
		}
		if pluginScript(t, pluginRoot, home, event, "{}", "CLAUDE_PLUGIN_OPTION_"+otherKey+"=false"); readLog(t, log) == "" {
			t.Errorf("%s was switched off by %s", event, otherKey)
		}
	}
}

// A job never gets these hooks: with the job marker in the environment the launcher ends before it
// looks for the binary.
func TestPluginHookScriptInsideJob(t *testing.T) {
	for _, event := range append([]string{"bootstrap"}, pluginEvents...) {
		home := t.TempDir()
		log := recordingLauncher(t, home, "0")
		stdout, stderr, code := pluginScript(t, pluginRoot, home, event, "{}", jobs.JobEnvVar+"=some-job")
		if code != 0 || stdout != "" || stderr != "" || readLog(t, log) != "" {
			t.Errorf("%s inside a job: exit %d stdout %q stderr %q calls %q", event, code, stdout, stderr, readLog(t, log))
		}
	}
}

// The bootstrap event runs scripts/plugin-bootstrap.sh of the plugin when it is there and is a silent
// no-op when it is not (it ships in another change). Its failure never fails the hook, and its switch
// turns it off.
func TestPluginHookBootstrap(t *testing.T) {
	home := t.TempDir()
	if _, err := os.Stat(filepath.Join(pluginRoot, "scripts", "plugin-bootstrap.sh")); err == nil {
		t.Skip("plugin-bootstrap.sh is in this tree: the missing-script case cannot be shown here")
	}
	if stdout, stderr, code := pluginScript(t, pluginRoot, home, "bootstrap", "{}"); code != 0 || stdout != "" || stderr != "" {
		t.Fatalf("no bootstrap script: exit %d stdout %q stderr %q", code, stdout, stderr)
	}

	// A copy of the plugin that has one.
	root := t.TempDir()
	src, err := os.ReadFile(filepath.Join(pluginRoot, "scripts", "plugin-hook.sh"))
	if err != nil {
		t.Fatal(err)
	}
	writeExec(t, filepath.Join(root, "scripts", "plugin-hook.sh"), string(src))
	marker := filepath.Join(home, "bootstrapped")
	writeExec(t, filepath.Join(root, "scripts", "plugin-bootstrap.sh"), "#!/bin/sh\necho x >> \""+marker+"\"\necho fetched\nexit 3\n")
	stdout, _, code := pluginScript(t, root, home, "bootstrap", "{}")
	if code != 0 || stdout != "fetched\n" || readLog(t, marker) != "x\n" {
		t.Fatalf("bootstrap: exit %d stdout %q marker %q", code, stdout, readLog(t, marker))
	}
	for _, name := range []string{"HOOK_BOOTSTRAP", "hook_bootstrap"} {
		if stdout, _, code := pluginScript(t, root, home, "bootstrap", "{}", "CLAUDE_PLUGIN_OPTION_"+name+"=false"); code != 0 || stdout != "" || readLog(t, marker) != "x\n" {
			t.Errorf("%s=false: exit %d stdout %q marker %q", name, code, stdout, readLog(t, marker))
		}
	}
}

type hooksFileEntry struct {
	Type        string `json:"type"`
	Command     string `json:"command"`
	Timeout     int    `json:"timeout"`
	Async       bool   `json:"async"`
	AsyncRewake bool   `json:"asyncRewake"`
}

type hooksFileGroup struct {
	Matcher string           `json:"matcher"`
	Hooks   []hooksFileEntry `json:"hooks"`
}

// hooks/hooks.json registers exactly the events of this slice, every command through the launcher
// script. The binary download runs asynchronously, so it cannot hold a session start; only the waiter
// uses asyncRewake.
func TestPluginHookManifest(t *testing.T) {
	b, err := os.ReadFile(filepath.Join(pluginRoot, "hooks", "hooks.json"))
	if err != nil {
		t.Fatal(err)
	}
	var file struct {
		Hooks map[string][]hooksFileGroup `json:"hooks"`
	}
	if err := json.Unmarshal(b, &file); err != nil {
		t.Fatal(err)
	}
	// `|| true`: a launcher that is gone (the plugin's directory was replaced under an open session) makes
	// sh exit 2, which Claude Code would read as «block».
	cmdRE := regexp.MustCompile(`^sh "\$\{CLAUDE_PLUGIN_ROOT\}/scripts/plugin-hook\.sh" ([a-z-]+) \|\| true$`)
	// The waiter is the one hook whose exit code Claude Code must see (2 wakes the session), so it has no
	// `|| true`: a launcher that is gone ends it with exit 0 before sh could fail, and exec leaves no
	// shell between Claude Code and the waiter.
	const waitCmd = `test -f "${CLAUDE_PLUGIN_ROOT}/scripts/plugin-hook.sh" || exit 0; exec sh "${CLAUDE_PLUGIN_ROOT}/scripts/plugin-hook.sh" wait`
	got := map[string][]string{}
	for event, groups := range file.Hooks {
		for _, g := range groups {
			for _, h := range g.Hooks {
				if h.Command == waitCmd {
					got[event] = append(got[event], "wait")
					if event != "Stop" || h.Type != "command" || !h.AsyncRewake || h.Async || g.Matcher != "" {
						t.Errorf("%s: the waiter must be a Stop command hook with asyncRewake: %+v", event, h)
					}
					if limit := time.Duration(h.Timeout) * time.Second; limit != 2*time.Hour || hookWaitMax >= limit || hookWaitMax < limit-10*time.Minute {
						t.Errorf("the waiter's hook timeout is %s and its own limit %s: the hook must end itself shortly before Claude Code ends it", limit, hookWaitMax)
					}
					continue
				}
				// The session-start hook is told which process started its shell: the session's host
				// (jobs.HostPIDEnvVar). No other hook carries it.
				command, hosted := strings.CutPrefix(h.Command, jobs.HostPIDEnvVar+"=$PPID ")
				m := cmdRE.FindStringSubmatch(command)
				if m != nil && hosted != (m[1] == "session-start") {
					t.Errorf("%s: %s=$PPID belongs to the session-start hook and to no other: %q", event, jobs.HostPIDEnvVar, h.Command)
				}
				if h.Type != "command" || m == nil {
					t.Errorf("%s: unexpected hook %+v", event, h)
					continue
				}
				got[event] = append(got[event], m[1])
				if h.AsyncRewake {
					t.Errorf("%s %s uses asyncRewake", event, m[1])
				}
				if h.Timeout <= 0 {
					t.Errorf("%s %s has no timeout", event, m[1])
				}
				if (m[1] == "bootstrap") != h.Async {
					t.Errorf("%s %s: async is %v", event, m[1], h.Async)
				}
				if m[1] == "bootstrap" && h.Timeout < 150 {
					t.Errorf("the download may take 120 s, the bootstrap hook has %d s", h.Timeout)
				}
				if m[1] == "session-end" && time.Duration(h.Timeout)*time.Second < pluginSessionEndDeadline {
					t.Errorf("session-end may run %s, hooks.json ends it after %d s", pluginSessionEndDeadline, h.Timeout)
				}
				if m[1] != "bootstrap" && h.Timeout > 10 {
					t.Errorf("%s %s may hold the session for %d s", event, m[1], h.Timeout)
				}
				switch {
				case m[1] == "merge-gate" && g.Matcher != "Bash":
					t.Errorf("merge-gate matcher %q", g.Matcher)
				case m[1] == "skills-picker" && g.Matcher != "mcp__plugin_agent-jobs_agent-jobs__milestone_create|mcp__plugin_agent-jobs_agent-jobs__job_start":
					t.Errorf("skills-picker matcher %q", g.Matcher)
				}
			}
		}
	}
	for _, list := range got {
		sort.Strings(list)
	}
	want := map[string][]string{
		"SessionStart": {"bootstrap", "session-start"}, "UserPromptSubmit": {"prompt"}, "Stop": {"stop", "wait"},
		"SessionEnd": {"session-end"}, "PreToolUse": {"merge-gate", "skills-picker"},
	}
	gotJSON, _ := json.Marshal(got)
	wantJSON, _ := json.Marshal(want)
	if string(gotJSON) != string(wantJSON) {
		t.Errorf("hooks.json registers %s, want %s", gotJSON, wantJSON)
	}

	// Every switch the launcher reads is declared in plugin.json with the default «on».
	pb, err := os.ReadFile(filepath.Join(pluginRoot, ".claude-plugin", "plugin.json"))
	if err != nil {
		t.Fatal(err)
	}
	var manifest struct {
		UserConfig map[string]struct {
			Type        string `json:"type"`
			Title       string `json:"title"`
			Description string `json:"description"`
			Default     *bool  `json:"default"`
		} `json:"userConfig"`
	}
	if err := json.Unmarshal(pb, &manifest); err != nil {
		t.Fatal(err)
	}
	script, err := os.ReadFile(filepath.Join(pluginRoot, "scripts", "plugin-hook.sh"))
	if err != nil {
		t.Fatal(err)
	}
	read := map[string]bool{}
	for _, m := range regexp.MustCompile(`CLAUDE_PLUGIN_OPTION_([a-z_]+)`).FindAllStringSubmatch(string(script), -1) {
		read[m[1]] = true
	}
	if len(read) != 7 {
		t.Errorf("the launcher reads %d switches, want 7: %v", len(read), read)
	}
	for key := range read {
		c, ok := manifest.UserConfig[key]
		if !ok || c.Type != "boolean" || c.Title == "" || c.Description == "" || c.Default == nil || !*c.Default {
			t.Errorf("switch %s is not declared in plugin.json as a boolean that defaults to true: %+v", key, c)
		}
	}
	for key := range manifest.UserConfig {
		if !read[key] {
			t.Errorf("plugin.json declares %s, which the launcher never reads", key)
		}
	}
}

// F3: with several agents and no AGENT_JOBS_AGENT the merge gate does not go quiet. The script still
// starts the binary for merge-gate, without an agent, so the gate decides what it can without one and
// warns for a merge it cannot check. The other hooks stay silent no-ops.
func TestPluginHookScriptSeveralAgentsMergeGate(t *testing.T) {
	home := t.TempDir()
	log := recordingLauncher(t, home, "0")
	writeExec(t, filepath.Join(home, ".agent-jobs/second/orchestrator.md"), "duties\n")
	for _, event := range []string{"prompt", "stop", "session-end", "skills-picker"} {
		if stdout, stderr, code := pluginScript(t, pluginRoot, home, event, "{}"); code != 0 || stdout != "" || stderr != "" || readLog(t, log) != "" {
			t.Errorf("%s: exit %d stdout %q stderr %q log %q", event, code, stdout, stderr, readLog(t, log))
		}
	}
	stdout, stderr, code := pluginScript(t, pluginRoot, home, "merge-gate", `{"x":1}`)
	if code != 0 || stdout != "ran\n" || stderr != "" {
		t.Fatalf("merge-gate: exit %d stdout %q stderr %q", code, stdout, stderr)
	}
	if got, want := readLog(t, log), "args=hook merge-gate --source plugin stdin={\"x\":1}\n"; got != want {
		t.Fatalf("the binary got %q, want %q", got, want)
	}
	// The switch still ends the hook before anything is started.
	if stdout, _, _ := pluginScript(t, pluginRoot, home, "merge-gate", "{}", "CLAUDE_PLUGIN_OPTION_HOOK_MERGE_GATE=false"); stdout != "" {
		t.Fatalf("switched off: stdout %q", stdout)
	}
}

// F3: the gate without an agent. A command that is no merge needs no agent and is allowed in silence;
// a merge cannot be checked without one, so it runs with the «runs unchecked» warning, which names the
// cause and the fix.
func TestPluginHookMergeGateWithoutAgent(t *testing.T) {
	t.Setenv("AGENT_JOBS_HOME", t.TempDir())
	t.Setenv("AGENT_JOBS_AGENT", "")
	t.Setenv("GH_REPO", "")
	repo, _ := gatedRepo(t)
	args := []string{"merge-gate", "--source", "plugin"}
	if code, out, errs := hookRun(args, bashEvent(repo, "git status")); code != 0 || out != "" || errs != "" {
		t.Fatalf("not a merge: %d %q %q", code, out, errs)
	}
	code, out, errs := hookRun(args, bashEvent(repo, "gh pr merge 5 --squash"))
	if code != 0 || errs != "" || strings.Contains(out, "permissionDecision") ||
		!strings.Contains(out, `"additionalContext":"`+jobs.MergeGateWarnPrefix+"the merge gate could not check this command, so it runs unchecked: ") ||
		!strings.Contains(out, "AGENT_JOBS_AGENT") || !strings.Contains(out, "several agents") {
		t.Fatalf("merge without an agent: %d %q %q", code, out, errs)
	}
}

// F3: with several agents session-start names the true cause (several agents, set AGENT_JOBS_AGENT),
// once per session and in every new session, also when the once-per-install setup line is used up.
func TestPluginHookSeveralAgentsSessionStart(t *testing.T) {
	home, data := t.TempDir(), t.TempDir()
	log := recordingLauncher(t, home, "0")
	writeExec(t, filepath.Join(home, ".agent-jobs/second/orchestrator.md"), "duties\n")
	writeExec(t, filepath.Join(data, "setup-hint-shown"), "")
	start := func(session string) string {
		t.Helper()
		stdout, stderr, code := pluginScript(t, pluginRoot, home, "session-start",
			`{"session_id":"`+session+`","hook_event_name":"SessionStart","source":"startup"}`, "CLAUDE_PLUGIN_DATA="+data)
		if code != 0 || stderr != "" || readLog(t, log) != "" {
			t.Fatalf("session %s: exit %d stderr %q log %q", session, code, stderr, readLog(t, log))
		}
		return stdout
	}
	first := start("11111111-aaaa")
	var msg struct {
		SystemMessage      string `json:"systemMessage"`
		HookSpecificOutput struct {
			HookEventName     string `json:"hookEventName"`
			AdditionalContext string `json:"additionalContext"`
		} `json:"hookSpecificOutput"`
	}
	if strings.Count(first, "\n") != 1 || json.Unmarshal([]byte(first), &msg) != nil {
		t.Fatalf("first start of a session: %q", first)
	}
	if m := msg.SystemMessage; !strings.Contains(m, "2 agents") || !strings.Contains(m, "AGENT_JOBS_AGENT") || !strings.Contains(m, "unchecked") ||
		strings.Contains(m, "not set up") || msg.HookSpecificOutput.HookEventName != "SessionStart" || msg.HookSpecificOutput.AdditionalContext != m {
		t.Fatalf("not the line that names the cause: %q", first)
	}
	if again := start("11111111-aaaa"); again != "" {
		t.Fatalf("the same session (resume, compaction) repeats the line: %q", again)
	}
	if next := start("22222222-bbbb"); next != first {
		t.Fatalf("a new session: %q, want the line again", next)
	}
	if again := start("11111111-aaaa"); again != "" {
		t.Fatalf("the first session after another one started: %q", again)
	}
	// With the agent named there is nothing to say: the binary runs.
	if stdout, _, _ := pluginScript(t, pluginRoot, home, "session-start", `{"session_id":"s3"}`, "CLAUDE_PLUGIN_DATA="+data, "AGENT_JOBS_AGENT=second"); stdout != "ran\n" {
		t.Fatalf("AGENT_JOBS_AGENT set: %q", stdout)
	}
}

// F3 end to end: the shipped script with the real program and two agents. A merge is not let through
// in silence (the session gets the «runs unchecked» warning with the cause), and a command that is no
// merge costs nothing but the start of the program.
func TestPluginHookSeveralAgentsEndToEnd(t *testing.T) {
	if testing.Short() {
		t.Skip("builds the program")
	}
	if err := jobs.CheckNotInJob(); err != nil {
		t.Skip("inside a job the program's hooks are silent on purpose, so there is nothing to see here:", err)
	}
	home := t.TempDir()
	bin := filepath.Join(home, ".agent-jobs/bin/agent-jobs")
	if err := os.MkdirAll(filepath.Dir(bin), 0o755); err != nil {
		t.Fatal(err)
	}
	if out, err := exec.Command("go", "build", "-o", bin, ".").CombinedOutput(); err != nil {
		t.Fatalf("go build: %v\n%s", err, out)
	}
	for _, agent := range []string{"one", "two"} {
		writeExec(t, filepath.Join(home, ".agent-jobs", agent, "orchestrator.md"), "duties\n")
	}
	if stdout, stderr, code := pluginScript(t, pluginRoot, home, "merge-gate", bashEvent(home, "git status")); code != 0 || stdout != "" || stderr != "" {
		t.Fatalf("not a merge: exit %d stdout %q stderr %q", code, stdout, stderr)
	}
	stdout, stderr, code := pluginScript(t, pluginRoot, home, "merge-gate", bashEvent(home, "gh pr merge 5 --squash"))
	if code != 0 || stderr != "" || strings.Contains(stdout, "permissionDecision") ||
		!strings.Contains(stdout, "so it runs unchecked") || !strings.Contains(stdout, "AGENT_JOBS_AGENT") {
		t.Fatalf("merge: exit %d stdout %q stderr %q", code, stdout, stderr)
	}
}
