package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/qwwiwi/agent-jobs/internal/jobs"
	"github.com/qwwiwi/agent-jobs/internal/store"
)

// `hook wait --source plugin` is the plugin's Stop hook with asyncRewake: it waits while the session
// has unfinished jobs and wakes it (exit 2, the job-done line on stderr) when one ends. `agent-jobs
// wait` is the same wait as a background command, and the prompt and SessionStart hooks show whatever
// neither of them delivered.

type hookResult struct {
	code     int
	out, err string
}

// fastWait makes the waiter check often, so that a test does not wait for seconds.
func fastWait(t *testing.T) {
	t.Helper()
	tick, recheck, max := waitTick, waitRecheck, hookWaitMax
	waitTick, waitRecheck = 10*time.Millisecond, 50*time.Millisecond
	t.Cleanup(func() { waitTick, waitRecheck, hookWaitMax = tick, recheck, max })
}

// longWait gives the hook a limit no test reaches: a hook that ends did not end because of it.
func longWait(t *testing.T) {
	t.Helper()
	max := hookWaitMax
	hookWaitMax = time.Hour
	t.Cleanup(func() { hookWaitMax = max })
}

func stopEventActive(session string) string {
	return `{"session_id":"` + session + `","hook_event_name":"Stop","stop_hook_active":true}`
}

// waiting starts the wait hook of session and returns the channel its result arrives on.
func waiting(session string) chan hookResult {
	ch := make(chan hookResult, 1)
	go func() {
		code, out, errs := hookRun(pluginArgs("wait"), stopEventOf(session))
		ch <- hookResult{code, out, errs}
	}()
	return ch
}

func result(t *testing.T, ch chan hookResult) hookResult {
	t.Helper()
	select {
	case r := <-ch:
		return r
	case <-time.After(10 * time.Second):
		t.Fatal("the waiter did not end")
		return hookResult{}
	}
}

func stillWaiting(t *testing.T, ch chan hookResult) {
	t.Helper()
	select {
	case r := <-ch:
		t.Fatalf("the waiter ended early: %+v", r)
	case <-time.After(150 * time.Millisecond):
	}
}

// bound records session as a plugin session of cwd.
func bound(t *testing.T, session, cwd string) {
	t.Helper()
	if code, _, errs := hookRun(pluginArgs("bind"), bindEvent(session, cwd)); code != 0 || errs != "" {
		t.Fatalf("bind %s: %d %q", session, code, errs)
	}
}

// jobOf enqueues a job started by session from cwd.
func jobOf(t *testing.T, m *jobs.Manager, session, cwd, title string, ownerWaits bool) string {
	t.Helper()
	j, err := m.Enqueue(jobs.StartRequest{Title: title, Kind: "general", Brief: "b", Model: "sonnet", OwnerWaits: ownerWaits})
	if err != nil {
		t.Fatal(err)
	}
	if err := m.RecordJobOrigin(j.ID, session, cwd); err != nil {
		t.Fatal(err)
	}
	return j.ID
}

// endJob ends the job and runs the daemon's tick, and returns its job-done line.
func endJob(t *testing.T, m *jobs.Manager, id string) string {
	t.Helper()
	if err := m.Cancel(id); err != nil {
		t.Fatal(err)
	}
	if err := m.Tick(); err != nil {
		t.Fatal(err)
	}
	j, err := m.Store.Get(id)
	if err != nil {
		t.Fatal(err)
	}
	if j.NotifiedAt == nil {
		t.Fatalf("job %s was not notified by the tick", id)
	}
	return m.DoneLineFor(j)
}

// With nothing running the hook ends at once with exit 0 and no output: an idle session holds no process.
func TestHookWaitNothingRunningEndsAtOnce(t *testing.T) {
	m := plainAgent(t)
	cwd := t.TempDir()
	bound(t, "s1", cwd)
	longWait(t) // it must not need the limit to end
	if code, out, errs := hookRun(pluginArgs("wait"), stopEventOf("s1")); code != 0 || out != "" || errs != "" {
		t.Fatalf("no jobs: %d %q %q", code, out, errs)
	}
	// A job another session started is not this session's business.
	bound(t, "s2", cwd)
	jobOf(t, m, "s2", cwd, "theirs", false)
	if code, out, errs := hookRun(pluginArgs("wait"), stopEventOf("s1")); code != 0 || out != "" || errs != "" {
		t.Fatalf("only another session's job runs: %d %q %q", code, out, errs)
	}
}

// The hook waits while the session's job runs and wakes the session when it ends: exit 2 and, on
// stderr, exactly the job-done line tmux delivery would type. The line is then delivered: neither the
// next Stop nor the next prompt repeats it.
func TestHookWaitWakesWithTheLine(t *testing.T) {
	fastWait(t)
	m := plainAgent(t)
	cwd := t.TempDir()
	bound(t, "s1", cwd)
	id := jobOf(t, m, "s1", cwd, "the job", false)

	ch := waiting("s1")
	stillWaiting(t, ch)
	line := endJob(t, m, id)
	r := result(t, ch)
	if r.code != 2 || r.out != "" || r.err != line+"\n" {
		t.Fatalf("wake:\n got %d stdout %q stderr %q\nwant 2 and %q", r.code, r.out, r.err, line)
	}
	if code, out, errs := hookRun(pluginArgs("wait"), stopEventOf("s1")); code != 0 || out != "" || errs != "" {
		t.Fatalf("the Stop after the wake: %d %q %q", code, out, errs)
	}
	if _, out, _ := hookRun(pluginArgs("brief-reminder"), promptEventOf("s1", cwd)); strings.Contains(out, line) {
		t.Fatalf("the prompt hook repeated a delivered line: %q", out)
	}
}

// A job that ended between job_start and the Stop of that turn: the hook wakes at once.
func TestHookWaitJobEndedBeforeStop(t *testing.T) {
	m := plainAgent(t)
	cwd := t.TempDir()
	bound(t, "s1", cwd)
	line := endJob(t, m, jobOf(t, m, "s1", cwd, "quick", false))
	longWait(t)
	if code, _, errs := hookRun(pluginArgs("wait"), stopEventOf("s1")); code != 2 || errs != line+"\n" {
		t.Fatalf("got %d %q, want 2 and the line", code, errs)
	}
}

// Two chained jobs: the wake for the first starts a turn that starts the second; the Stop of that
// turn (stop_hook_active or not) waits again and wakes for the second. Several jobs that end together
// arrive in one wake, one line each. An owner-waits job's line carries its marker.
func TestHookWaitChainedJobs(t *testing.T) {
	fastWait(t)
	m := plainAgent(t)
	cwd := t.TempDir()
	bound(t, "s1", cwd)
	first := jobOf(t, m, "s1", cwd, "first", false)
	ch := waiting("s1")
	stillWaiting(t, ch)
	line1 := endJob(t, m, first)
	if r := result(t, ch); r.code != 2 || r.err != line1+"\n" {
		t.Fatalf("first wake: %+v", r)
	}

	second := jobOf(t, m, "s1", cwd, "second", false)
	third := jobOf(t, m, "s1", cwd, "third", true)
	ch = make(chan hookResult, 1)
	go func() {
		code, out, errs := hookRun(pluginArgs("wait"), stopEventActive("s1"))
		ch <- hookResult{code, out, errs}
	}()
	stillWaiting(t, ch)
	if err := m.Cancel(second); err != nil {
		t.Fatal(err)
	}
	line3 := endJob(t, m, third)
	j, err := m.Store.Get(second)
	if err != nil {
		t.Fatal(err)
	}
	line2 := m.DoneLineFor(j)
	r := result(t, ch)
	if r.code != 2 || !strings.Contains(r.err, line2+"\n") || !strings.Contains(r.err, line3+"\n") || strings.Count(r.err, "\n") != 2 {
		t.Fatalf("second wake: %d %q\nwant the lines %q and %q", r.code, r.err, line2, line3)
	}
	if !strings.HasSuffix(line3, jobs.OwnerWaitsMarker) {
		t.Fatalf("the owner-waits line lost its marker: %q", line3)
	}
}

// The hook ends at once, silently, where it has nothing to do: a session tmux delivers to, a session
// the plugin does not serve, input that is not a Stop event, an agent that is not set up.
func TestHookWaitEndsAtOnceWhereItDoesNotApply(t *testing.T) {
	m := plainAgent(t)
	cwd := t.TempDir()
	longWait(t)
	if err := m.Store.RecordHookSession("tmux-session", store.HookTransportTmux, cwd, time.Now()); err != nil {
		t.Fatal(err)
	}
	// The hooks read the config from the file: a notify target makes that session's delivery tmux's.
	if err := os.WriteFile(filepath.Join(m.StateDir, "config.json"), []byte(`{"notify_tmux_target":"main:0"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	jobOf(t, m, "tmux-session", cwd, "tmux job", false)
	jobOf(t, m, "never-bound", cwd, "unbound", false)
	bound(t, "s1", cwd)
	jobOf(t, m, "s1", cwd, "running", false)
	for name, tc := range map[string]struct {
		args []string
		in   string
	}{
		"tmux delivers to this session": {pluginArgs("wait"), stopEventOf("tmux-session")},
		"session not served":            {pluginArgs("wait"), stopEventOf("never-bound")},
		"subagent stop":                 {pluginArgs("wait"), `{"session_id":"s1","hook_event_name":"SubagentStop","stop_hook_active":false}`},
		"bad input":                     {pluginArgs("wait"), `{nope`},
		"unknown agent":                 {[]string{"wait", "--source", "plugin", "--agent", "nobody"}, stopEventOf("s1")},
	} {
		done := make(chan hookResult, 1)
		go func() {
			code, out, errs := hookRun(tc.args, tc.in)
			done <- hookResult{code, out, errs}
		}()
		select {
		case r := <-done:
			if r.code != 0 || r.out != "" {
				t.Errorf("%s: exit %d stdout %q stderr %q", name, r.code, r.out, r.err)
			}
		case <-time.After(5 * time.Second):
			t.Fatalf("%s: the hook waits", name)
		}
	}
	// Inside a job the hook is ended by main before anything is opened.
	if !silentInsideJob("hook", pluginArgs("wait")) {
		t.Error("hook wait is not silent inside a job")
	}
	// Without --source plugin there is no such hook: settings.json never registered one.
	if code, _, errs := hookRun([]string{"wait", "--agent", "test"}, stopEventOf("s1")); code != 1 || !strings.Contains(errs, "usage") {
		t.Errorf("hook wait without --source plugin: %d %q", code, errs)
	}
}

// The waiter ends when its session ends, when the process that started it is gone, and when the
// job it waited for is stopped or handed to nobody: it never outlives its reason to wait.
func TestHookWaitEndsWithTheSession(t *testing.T) {
	fastWait(t)
	m := plainAgent(t)
	cwd := t.TempDir()
	bound(t, "s1", cwd)
	id := jobOf(t, m, "s1", cwd, "long", false)

	ch := waiting("s1")
	stillWaiting(t, ch)
	if code, _, errs := hookRun(pluginArgs("session-end"), sessionEndEventOf("s1")); code != 0 || errs != "" {
		t.Fatalf("session-end: %d %q", code, errs)
	}
	if r := result(t, ch); r.code != 0 || r.err != "" {
		t.Fatalf("after SessionEnd: %+v", r)
	}

	bound(t, "s1", cwd)
	gone := false
	old := waitParentGone
	waitParentGone = func() bool { return gone }
	t.Cleanup(func() { waitParentGone = old })
	ch = waiting("s1")
	stillWaiting(t, ch)
	gone = true
	if r := result(t, ch); r.code != 0 || r.err != "" {
		t.Fatalf("after the parent process went away: %+v", r)
	}
	gone = false

	ch = waiting("s1")
	stillWaiting(t, ch)
	if _, err := m.Stop(id, "test"); err != nil {
		t.Fatal(err)
	}
	if r := result(t, ch); r.code != 0 || r.err != "" {
		t.Fatalf("after the job was stopped (a stopped job has no line): %+v", r)
	}
}

// The hook's own limit, just under the hook timeout of hooks.json: while a job still runs the session
// is woken once with a line that says so, and the Stop of that turn waits again. An overnight job is
// therefore covered in slices of about two hours.
func TestHookWaitTimeoutSaysStillRunning(t *testing.T) {
	fastWait(t)
	m := plainAgent(t)
	cwd := t.TempDir()
	bound(t, "s1", cwd)
	id := jobOf(t, m, "s1", cwd, "overnight", false)
	hookWaitMax = 200 * time.Millisecond
	r := result(t, waiting("s1"))
	if r.code != 2 || !strings.HasPrefix(r.err, "[jobs:still-running] ") || !strings.Contains(r.err, id) || strings.Count(r.err, "\n") != 1 {
		t.Fatalf("at the limit: %d %q", r.code, r.err)
	}
	// Nothing was delivered by that: the job's line still comes when it ends.
	ch := waiting("s1")
	line := endJob(t, m, id)
	if r := result(t, ch); r.code != 2 || r.err != line+"\n" {
		t.Fatalf("after the limit: %+v, want the line", r)
	}
}

// Two waiting hooks of one session (the user typed while the first waited, and the turn ended again):
// the older one ends silently, the newer one delivers. Exactly one line arrives.
func TestHookWaitNewerWaiterTakesOver(t *testing.T) {
	fastWait(t)
	m := plainAgent(t)
	cwd := t.TempDir()
	bound(t, "s1", cwd)
	id := jobOf(t, m, "s1", cwd, "job", false)
	older := waiting("s1")
	stillWaiting(t, older)
	newer := waiting("s1")
	if r := result(t, older); r.code != 0 || r.err != "" {
		t.Fatalf("the older waiter: %+v, want a silent exit 0", r)
	}
	stillWaiting(t, newer)
	line := endJob(t, m, id)
	if r := result(t, newer); r.code != 2 || r.err != line+"\n" {
		t.Fatalf("the newer waiter: %+v", r)
	}
}

func waitCmd(args ...string) chan hookResult {
	ch := make(chan hookResult, 1)
	go func() {
		var out, errb bytes.Buffer
		code := runWait(append([]string{"--agent", "test"}, args...), &out, &errb)
		ch <- hookResult{code, out.String(), errb.String()}
	}()
	return ch
}

// `agent-jobs wait` is the same wait as a background command: it prints the line on stdout and exits
// 0, which wakes the session. It shares the record with the hook, so both together deliver once; and a
// session has one waiter, so the one that loses does not wake the session with nothing to say.
func TestHookWaitBackgroundWaitDeliversOnce(t *testing.T) {
	fastWait(t)
	m := plainAgent(t)
	cwd := t.TempDir()
	bound(t, "s1", cwd)
	t.Setenv(jobs.SessionEnvVar, "s1")

	// Nothing to wait for: it ends at once and says so.
	if r := result(t, waitCmd()); r.code != 0 || !strings.Contains(r.out, "nothing to wait for") {
		t.Fatalf("no jobs: %+v", r)
	}
	id := jobOf(t, m, "s1", cwd, "job", false)
	bg := waitCmd()
	stillWaiting(t, bg)
	// The Stop hook of the same turn finds the background wait and leaves the session to it.
	if code, out, errs := hookRun(pluginArgs("wait"), stopEventOf("s1")); code != 0 || out != "" || errs != "" {
		t.Fatalf("hook beside a background wait: %d %q %q", code, out, errs)
	}
	line := endJob(t, m, id)
	if r := result(t, bg); r.code != 0 || r.out != line+"\n" {
		t.Fatalf("background wait: %+v, want the line on stdout", r)
	}
	if code, _, errs := hookRun(pluginArgs("wait"), stopEventOf("s1")); code != 0 || errs != "" {
		t.Fatalf("the hook repeated the line: %d %q", code, errs)
	}

	// The other way round: with a hook already waiting, the command ends at once and says why.
	id = jobOf(t, m, "s1", cwd, "next", false)
	hook := waiting("s1")
	stillWaiting(t, hook)
	if r := result(t, waitCmd()); r.code != 0 || !strings.Contains(r.out, "already waits") || strings.Contains(r.out, "[jobs:job-done]") {
		t.Fatalf("background wait beside a hook: %+v", r)
	}
	line = endJob(t, m, id)
	if r := result(t, hook); r.code != 2 || r.err != line+"\n" {
		t.Fatalf("hook: %+v", r)
	}

	// A session the plugin never recorded (hooks off) is served by directory: --session and the cwd.
	t.Chdir(cwd)
	id = jobOf(t, m, "s9", cwd, "hooks off", false)
	bg = waitCmd("--session", "s9")
	stillWaiting(t, bg)
	line = endJob(t, m, id)
	if r := result(t, bg); r.code != 0 || r.out != line+"\n" {
		t.Fatalf("background wait of an unrecorded session: %+v", r)
	}
}

// The safety net: a line nobody delivered (no waiter ran, or its limit passed) is shown at the next
// prompt, or at the next session start, once.
func TestHookWaitSafetyNetAtPromptAndSessionStart(t *testing.T) {
	m := plainAgent(t)
	cwd := t.TempDir()
	bound(t, "s1", cwd)
	line := endJob(t, m, jobOf(t, m, "s1", cwd, "missed", false))
	code, out, errs := hookRun(pluginArgs("brief-reminder"), promptEventOf("s1", cwd))
	if code != 0 || errs != "" || !strings.Contains(out, line+"\n") {
		t.Fatalf("prompt: %d %q %q, want the line %q", code, out, errs, line)
	}
	if _, out, _ := hookRun(pluginArgs("brief-reminder"), promptEventOf("s1", cwd)); strings.Contains(out, line) {
		t.Fatalf("shown at two prompts: %q", out)
	}
	if code, _, errs := hookRun(pluginArgs("wait"), stopEventOf("s1")); code != 0 || errs != "" {
		t.Fatalf("the hook repeated a line the prompt showed: %d %q", code, errs)
	}

	line = endJob(t, m, jobOf(t, m, "s1", cwd, "missed again", false))
	code, out, errs = hookRun(pluginArgs("bind"), bindEvent("s1", cwd))
	if code != 0 || errs != "" || !strings.Contains(out, line+"\n") {
		t.Fatalf("session start: %d %q %q, want the line", code, out, errs)
	}
	if _, out, _ := hookRun(pluginArgs("brief-reminder"), promptEventOf("s1", cwd)); strings.Contains(out, line) {
		t.Fatalf("shown at the session start and again at the prompt: %q", out)
	}
	// The hook from settings.json has no part in this.
	line = endJob(t, m, jobOf(t, m, "s1", cwd, "third", false))
	if _, out, _ := hookRun([]string{"brief-reminder", "--agent", "test"}, promptEventOf("s1", cwd)); strings.Contains(out, line) {
		t.Fatalf("the settings hook showed the line: %q", out)
	}
	rec, err := m.Store.LastSessionDelivery("s1")
	if err != nil || rec == nil || rec.Via != jobs.ViaSessionStart {
		t.Fatalf("last delivery: %+v, %v", rec, err)
	}
}

// After /clear (a new session_id in the same project) the lines of the session that is gone are
// shown to the new one, by project directory.
func TestHookWaitSafetyNetByDirectoryAfterClear(t *testing.T) {
	m := plainAgent(t)
	cwd := t.TempDir()
	bound(t, "before", cwd)
	id := jobOf(t, m, "before", cwd, "started before the clear", false)
	if code, _, errs := hookRun(pluginArgs("session-end"), sessionEndEventOf("before")); code != 0 || errs != "" {
		t.Fatalf("session-end: %d %q", code, errs)
	}
	line := endJob(t, m, id)
	other := t.TempDir()
	if _, out, _ := hookRun(pluginArgs("bind"), bindEvent("elsewhere", other)); strings.Contains(out, line) {
		t.Fatalf("a session of another project got the line: %q", out)
	}
	if code, out, errs := hookRun(pluginArgs("bind"), bindEvent("after", cwd)); code != 0 || errs != "" || !strings.Contains(out, line+"\n") {
		t.Fatalf("the session after the clear: %d %q %q", code, out, errs)
	}
}

// doctor delivery says which path serves a session.
func TestHookWaitDoctorDelivery(t *testing.T) {
	plainAgent(t)
	cwd := t.TempDir()
	bound(t, "s1", cwd)
	var out bytes.Buffer
	if err := doctorDelivery([]string{"--agent", "test", "--session", "s1"}, &out); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), "Stop hook") {
		t.Fatalf("doctor delivery: %q", out.String())
	}
	t.Setenv(jobs.SessionEnvVar, "unknown-session")
	out.Reset()
	if err := doctorDelivery([]string{"--agent", "test"}, &out); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), "not recorded") {
		t.Fatalf("doctor delivery of an unrecorded session: %q", out.String())
	}
}

// The launcher runs `hook wait` in place of itself (exec), so the waiting process is the one Claude
// Code started and ends when Claude Code ends it; the binary's exit code (2 wakes) reaches Claude
// Code. Its switch and a job session end it before the binary is started.
func TestHookWaitScript(t *testing.T) {
	home := t.TempDir()
	log := recordingLauncher(t, home, "2")
	stdout, _, code := pluginScript(t, pluginRoot, home, "wait", `{"x":1}`)
	if code != 2 || stdout != "ran\n" {
		t.Fatalf("wait: exit %d stdout %q, want the binary's exit 2", code, stdout)
	}
	if got := readLog(t, log); got != "args=hook wait --source plugin --agent solo stdin={\"x\":1}\n" {
		t.Fatalf("the binary was called with %q", got)
	}
	script, err := os.ReadFile(filepath.Join(pluginRoot, "scripts", "plugin-hook.sh"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(script), `exec "$bin" hook wait`) {
		t.Error("the launcher does not exec the waiter: a killed launcher would leave the waiter behind")
	}
	for _, env := range []string{"CLAUDE_PLUGIN_OPTION_HOOK_WAIT=false", "CLAUDE_PLUGIN_OPTION_hook_wait=off", jobs.JobEnvVar + "=some-job"} {
		home := t.TempDir()
		log := recordingLauncher(t, home, "2")
		if stdout, stderr, code := pluginScript(t, pluginRoot, home, "wait", "{}", env); code != 0 || stdout != "" || stderr != "" || readLog(t, log) != "" {
			t.Errorf("%s: exit %d stdout %q stderr %q calls %q", env, code, stdout, stderr, readLog(t, log))
		}
	}
	// Without the binary, or without an agent, it is a silent exit 0, never a wake.
	if stdout, stderr, code := pluginScript(t, pluginRoot, t.TempDir(), "wait", "{}"); code != 0 || stdout != "" || stderr != "" {
		t.Errorf("no binary: exit %d stdout %q stderr %q", code, stdout, stderr)
	}
}

// `agent-jobs start` run from a session's shell records that session as the job's origin, like job_start.
func TestSessionDeliveryStartRecordsSession(t *testing.T) {
	m := plainAgent(t)
	project := t.TempDir()
	t.Setenv(jobs.SessionEnvVar, "cli-session")
	t.Setenv("CLAUDE_PROJECT_DIR", project)
	got := captureStdoutErr(t, func() error {
		return cmdStart([]string{"--agent", "test", "--title", "t", "--kind", "general", "--brief", "b", "--model", "sonnet"})
	})
	if got.err != nil {
		t.Fatal(got.err)
	}
	rec, err := m.Store.SessionDelivery(strings.TrimSpace(got.stdout))
	if err != nil || rec == nil || rec.SessionID != "cli-session" || rec.Cwd != project {
		t.Fatalf("record of the started job: %+v, %v", rec, err)
	}
}

// TestHookWaitHelperProcess is not a test of its own: started by TestHookWaitRealProcess through the
// launcher, it is `agent-jobs hook …` as a real process (this test binary in the binary's place).
func TestHookWaitHelperProcess(t *testing.T) {
	pidFile := os.Getenv("HOOKWAIT_HELPER_PID")
	if pidFile == "" {
		return
	}
	if err := os.WriteFile(pidFile, []byte(strconv.Itoa(os.Getpid())), 0o600); err != nil {
		os.Exit(97)
	}
	waitTick, waitRecheck = 20*time.Millisecond, 200*time.Millisecond
	os.Exit(runHook(pluginArgs("wait"), os.Stdin, os.Stdout, os.Stderr, open))
}

// The Stop command of hooks.json as Claude Code runs it, with a real process behind it: the process
// that was started is the waiter itself (no shell is left in between), its exit code 2 and the line
// reach the caller, and ending that one process ends the wait with nothing left behind.
func TestHookWaitRealProcess(t *testing.T) {
	m := plainAgent(t)
	cwd := t.TempDir()
	bound(t, "s1", cwd)
	id := jobOf(t, m, "s1", cwd, "job", false)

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
	command := ""
	for _, g := range file.Hooks["Stop"] {
		for _, h := range g.Hooks {
			if h.AsyncRewake {
				command = h.Command
			}
		}
	}
	if command == "" {
		t.Fatal("hooks.json has no Stop hook with asyncRewake")
	}
	root, err := filepath.Abs(pluginRoot)
	if err != nil {
		t.Fatal(err)
	}
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	home := t.TempDir()
	writeExec(t, filepath.Join(home, ".agent-jobs/bin/agent-jobs"),
		"#!/bin/sh\nexec \""+self+"\" -test.run='^TestHookWaitHelperProcess$'\n")
	pidFile := filepath.Join(home, "waiter.pid")
	start := func() (*exec.Cmd, *bytes.Buffer) {
		t.Helper()
		_ = os.Remove(pidFile)
		cmd := exec.Command("sh", "-c", command)
		cmd.Env = []string{"PATH=" + os.Getenv("PATH"), "HOME=" + home, "CLAUDE_PLUGIN_ROOT=" + root,
			"AGENT_JOBS_HOME=" + os.Getenv("AGENT_JOBS_HOME"), "AGENT_JOBS_AGENT=test", "HOOKWAIT_HELPER_PID=" + pidFile}
		cmd.Stdin = strings.NewReader(stopEventOf("s1"))
		var errb bytes.Buffer
		cmd.Stderr = &errb
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}
		// The waiter is the very process that was started: sh and the launcher were replaced by exec.
		deadline := time.Now().Add(10 * time.Second)
		for {
			if got, err := os.ReadFile(pidFile); err == nil && len(got) > 0 {
				if string(got) != strconv.Itoa(cmd.Process.Pid) {
					_ = cmd.Process.Kill()
					t.Fatalf("the waiter runs as pid %s, the hook was started as pid %d: a process is left in between", got, cmd.Process.Pid)
				}
				break
			}
			if time.Now().After(deadline) {
				_ = cmd.Process.Kill()
				t.Fatalf("the waiter did not start: %s", errb.String())
			}
			time.Sleep(10 * time.Millisecond)
		}
		return cmd, &errb
	}
	exitCode := func(cmd *exec.Cmd) int {
		t.Helper()
		done := make(chan error, 1)
		go func() { done <- cmd.Wait() }()
		select {
		case <-done:
		case <-time.After(10 * time.Second):
			_ = cmd.Process.Kill()
			t.Fatal("the waiter did not end")
		}
		return cmd.ProcessState.ExitCode()
	}

	// Ended from outside (the hook's timeout, the end of the session): one signal, and it is gone.
	cmd, _ := start()
	time.Sleep(300 * time.Millisecond)
	if err := cmd.Process.Signal(syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}
	if code := exitCode(cmd); code == 2 {
		t.Fatalf("a waiter that was ended woke the session (exit %d)", code)
	}

	cmd, errb := start()
	time.Sleep(time.Second)
	line := endJob(t, m, id)
	if code := exitCode(cmd); code != 2 || errb.String() != line+"\n" {
		t.Fatalf("wake: exit %d stderr %q, want 2 and %q", code, errb.String(), line)
	}
	cpu := cmd.ProcessState.UserTime() + cmd.ProcessState.SystemTime()
	t.Logf("the waiter used %s of CPU in about 1 s of waiting at a 20 ms tick, start and delivery included", cpu)
}

// runningJobOf is jobOf with the job claimed, as the daemon's launch leaves it.
func runningJobOf(t *testing.T, m *jobs.Manager, session, cwd, title string) string {
	t.Helper()
	id := jobOf(t, m, session, cwd, title, false)
	if err := m.Store.Claim(id, "tok-"+id, time.Now()); err != nil {
		t.Fatal(err)
	}
	return id
}

// daemonUp makes the waiters see a living (or dead) daemon.
func daemonUp(t *testing.T, up bool) {
	t.Helper()
	prev := daemonAlive
	daemonAlive = func(string) bool { return up }
	t.Cleanup(func() { daemonAlive = prev })
}

const promptEventFmt = `{"session_id":"%s","hook_event_name":"UserPromptSubmit","prompt":"hi","cwd":"%s"}`

// F2 of the wake review: the still-running wakes of a session are bounded. A job that runs on wakes
// the session at three limits, then the hook ends silently; a prompt of the user, or a delivered line,
// starts the count again.
func TestHookWaitStillRunningIsBounded(t *testing.T) {
	fastWait(t)
	daemonUp(t, true)
	m := plainAgent(t)
	cwd := t.TempDir()
	bound(t, "s1", cwd)
	id := runningJobOf(t, m, "s1", cwd, "endless")
	hookWaitMax = 150 * time.Millisecond
	for i := 1; i <= 3; i++ {
		r := result(t, waiting("s1"))
		if r.code != 2 || !strings.HasPrefix(r.err, "[jobs:still-running] ") || !strings.Contains(r.err, id) || strings.Count(r.err, "\n") != 1 {
			t.Fatalf("limit %d: %d %q, want a still-running wake", i, r.code, r.err)
		}
	}
	for i := 4; i <= 8; i++ {
		if r := result(t, waiting("s1")); r.code != 0 || r.out != "" || r.err != "" {
			t.Fatalf("limit %d woke the session without news: %+v", i, r)
		}
	}
	// The user's prompt is news of its own: the count starts again.
	if code, _, errs := hookRun(pluginArgs("brief-reminder"), fmt.Sprintf(promptEventFmt, "s1", cwd)); code != 0 || errs != "" {
		t.Fatalf("prompt hook: %d %q", code, errs)
	}
	if r := result(t, waiting("s1")); r.code != 2 || !strings.HasPrefix(r.err, "[jobs:still-running] ") {
		t.Fatalf("after a prompt: %+v, want a still-running wake", r)
	}
	// So is a delivered line.
	other := jobOf(t, m, "s1", cwd, "short", false)
	ch := waiting("s1")
	line := endJob(t, m, other)
	if r := result(t, ch); r.code != 2 || r.err != line+"\n" {
		t.Fatalf("the line of the job that ended: %+v", r)
	}
	for i := 1; i <= 3; i++ {
		if r := result(t, waiting("s1")); r.code != 2 || !strings.HasPrefix(r.err, "[jobs:still-running] ") {
			t.Fatalf("limit %d after a delivered line: %+v", i, r)
		}
	}
	if r := result(t, waiting("s1")); r.code != 0 || r.err != "" {
		t.Fatalf("the fourth limit after a delivered line woke the session: %+v", r)
	}
}

// F2: with no job running (queued only), or with the daemon dead, the session is not woken with
// still-running lines: one line says what is wrong and how to fix it, once.
func TestHookWaitNothingRunningOrDeadDaemonSaysSoOnce(t *testing.T) {
	fastWait(t)
	m := plainAgent(t)
	cwd, cwd2 := t.TempDir(), t.TempDir()
	bound(t, "dead", cwd)
	bound(t, "queued", cwd2)
	hookWaitMax = 150 * time.Millisecond

	// A running job and no daemon: it cannot end.
	daemonUp(t, false)
	id := runningJobOf(t, m, "dead", cwd, "orphan")
	r := result(t, waiting("dead"))
	if r.code != 2 || !strings.Contains(r.err, id) || !strings.Contains(r.err, "daemon is not running") ||
		!strings.Contains(r.err, "agent-jobs setup") || strings.Count(r.err, "\n") != 1 {
		t.Fatalf("dead daemon, first limit: %d %q", r.code, r.err)
	}
	for i := 2; i <= 30; i++ {
		if r := result(t, waiting("dead")); r.code != 0 || r.out != "" || r.err != "" {
			t.Fatalf("dead daemon, limit %d woke the session again: %+v", i, r)
		}
	}

	// A living daemon and a job that is only queued: nothing is running.
	daemonUp(t, true)
	qid := jobOf(t, m, "queued", cwd2, "never starts", false)
	r = result(t, waiting("queued"))
	if r.code != 2 || !strings.Contains(r.err, qid) || !strings.Contains(r.err, "none is running") || strings.Count(r.err, "\n") != 1 {
		t.Fatalf("queued only, first limit: %d %q", r.code, r.err)
	}
	for i := 2; i <= 5; i++ {
		if r := result(t, waiting("queued")); r.code != 0 || r.err != "" {
			t.Fatalf("queued only, limit %d woke the session again: %+v", i, r)
		}
	}
}

// A new binary next to a daemon that still runs the old one: that daemon does not record job-done lines
// for sessions, so nothing would wake them. The SessionStart hook and doctor say that a restart is
// needed; with the daemon current, or not running, they say nothing of it.
func TestHookBindSaysWhenTheDaemonNeedsARestart(t *testing.T) {
	m := plainAgent(t)
	cwd := t.TempDir()
	pid := 1 << 22 // no such process
	info := func(version string) {
		t.Helper()
		b, _ := json.Marshal(jobs.DaemonInfo{Version: version, PID: pid, StartedAt: time.Now()})
		if err := os.WriteFile(filepath.Join(m.StateDir, jobs.DaemonInfoFile), b, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	said := func() bool {
		t.Helper()
		code, out, errs := hookRun(pluginArgs("bind"), bindEvent("s1", cwd))
		if code != 0 || errs != "" {
			t.Fatalf("bind: %d %q", code, errs)
		}
		return strings.Contains(out, "0.9.0") && strings.Contains(out, "agent-jobs setup") && strings.Contains(out, "restart")
	}
	info("0.9.0")
	if said() {
		t.Fatal("a daemon that is not running was reported as outdated")
	}
	unlock, err := m.LockDaemon()
	if err != nil {
		t.Fatal(err)
	}
	defer unlock()
	pid = os.Getpid()
	info("0.9.0")
	if !said() {
		t.Fatal("the SessionStart hook does not say that the running daemon is an older version")
	}
	var doc bytes.Buffer
	if err := doctorDelivery([]string{"--agent", m.Agent, "--session", "s1"}, &doc); err != nil || !strings.Contains(doc.String(), "0.9.0") {
		t.Fatalf("doctor delivery: %q, %v", doc.String(), err)
	}
	info(jobs.Version)
	if said() {
		t.Fatal("a current daemon was reported as outdated")
	}
}

// A daemon that is away for a moment at the hook's limit (it is being restarted) is not reported as
// not running: the waiter looks again first.
func TestHookWaitDaemonAwayForAMomentIsNotCalledDead(t *testing.T) {
	fastWait(t)
	calls := 0
	prev := daemonAlive
	daemonAlive = func(string) bool { calls++; return calls > 1 }
	t.Cleanup(func() { daemonAlive = prev })
	m := plainAgent(t)
	cwd := t.TempDir()
	bound(t, "s1", cwd)
	id := runningJobOf(t, m, "s1", cwd, "runs through a restart")
	hookWaitMax = 150 * time.Millisecond
	r := result(t, waiting("s1"))
	if r.code != 2 || !strings.Contains(r.err, id) || strings.Contains(r.err, "daemon is not running") || !strings.Contains(r.err, "still running") {
		t.Fatalf("at the limit during a restart: %d %q", r.code, r.err)
	}
}

// wakePromptLive is the UserPromptSubmit input Claude Code 2.1.358 gave the prompt hook when a Stop
// hook woke the session (session id and paths replaced).
func wakePromptLive(t *testing.T) string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join("testdata", "wake-prompt-live.json"))
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// Claude Code fires UserPromptSubmit when a Stop hook wakes the session. That is not the user
// speaking: the bound of three still-running wakes holds through it. The end of a background command
// arrives the same way; a user's own text that mentions the tag is a prompt.
func TestHookWaitWakePromptIsNotTheUserSpeaking(t *testing.T) {
	fastWait(t)
	daemonUp(t, true)
	m := plainAgent(t)
	cwd := t.TempDir()
	bound(t, "SESSION", cwd)
	runningJobOf(t, m, "SESSION", cwd, "endless")
	hookWaitMax = 150 * time.Millisecond
	live := wakePromptLive(t)
	prompt := func(what, input string) {
		t.Helper()
		if code, _, errs := hookRun(pluginArgs("brief-reminder"), input); code != 0 || errs != "" {
			t.Fatalf("prompt hook (%s): %d %q", what, code, errs)
		}
	}
	promptOf := func(text string) string {
		b, _ := json.Marshal(map[string]string{"session_id": "SESSION", "hook_event_name": "UserPromptSubmit", "cwd": cwd, "prompt": text})
		return string(b)
	}
	for i := 1; i <= 3; i++ {
		if r := result(t, waiting("SESSION")); r.code != 2 || !strings.HasPrefix(r.err, "[jobs:still-running] ") {
			t.Fatalf("limit %d: %+v, want a still-running wake", i, r)
		}
		prompt("the wake", live)
	}
	if r := result(t, waiting("SESSION")); r.code != 0 || r.out != "" || r.err != "" {
		t.Fatalf("a fourth wake without news: %+v", r)
	}
	// The end of a background command: the same notification with another summary.
	prompt("a background command ended", promptOf("<task-notification>\n<task-id>b1</task-id>\n<status>completed</status>\n<summary>Background command \"agent-jobs wait\" completed (exit code 0)</summary>\n</task-notification>"))
	if r := result(t, waiting("SESSION")); r.code != 0 || r.err != "" {
		t.Fatalf("a wake after the end of a background command: %+v", r)
	}
	// The user's own words about such a tag are a prompt.
	prompt("the user", promptOf("what does <task-notification>\n<summary>Stop hook feedback</summary>\n</task-notification> mean?"))
	if r := result(t, waiting("SESSION")); r.code != 2 || !strings.HasPrefix(r.err, "[jobs:still-running] ") {
		t.Fatalf("after the user's prompt: %+v, want a still-running wake", r)
	}
}

// N4 of the control review: `agent-jobs wait --timeout D` ends at D, always, and says which jobs still
// run. Only a wait without an explicit timeout waits on silently once the lines without news are used
// up: its limit is its own, nobody asked for an end.
func TestWaitWithExplicitTimeoutAlwaysEnds(t *testing.T) {
	fastWait(t)
	daemonUp(t, true)
	m := plainAgent(t)
	cwd := t.TempDir()
	bound(t, "s1", cwd)
	id := runningJobOf(t, m, "s1", cwd, "endless")
	for i := 1; i <= 3; i++ {
		if r := result(t, waitCmd("--session", "s1", "--timeout", "150ms")); r.code != 0 || !strings.HasPrefix(r.out, "[jobs:still-running] ") {
			t.Fatalf("limit %d: %+v, want a still-running line", i, r)
		}
	}
	// The lines without news are used up: the wait still ends at its timeout and names the job.
	r := result(t, waitCmd("--session", "s1", "--timeout", "150ms"))
	if r.code != 0 || r.err != "" || !strings.HasPrefix(r.out, "agent-jobs wait: the timeout of 150ms passed") || !strings.Contains(r.out, id) ||
		strings.Contains(r.out, "nothing to wait for") || strings.Count(r.out, "\n") != 1 {
		t.Fatalf("an explicit timeout with the lines used up: %+v", r)
	}
	// Without --timeout the limit is the command's own: it waits on.
	prev := backgroundWaitMax
	backgroundWaitMax = 150 * time.Millisecond
	t.Cleanup(func() { backgroundWaitMax = prev })
	// Everything was said already, also that nothing runs (the job below is cancelled before its line
	// is due, and a limit may pass in between).
	dir, err := jobs.StateDir("test")
	if err != nil {
		t.Fatal(err)
	}
	if err := jobs.WriteWakeNote(dir, "s1", jobs.WakeNote{Still: jobs.MaxStillWakes, Idle: true}); err != nil {
		t.Fatal(err)
	}
	ch := waitCmd("--session", "s1")
	time.Sleep(600 * time.Millisecond)
	stillWaiting(t, ch)
	line := endJob(t, m, id)
	if r := result(t, ch); r.code != 0 || r.out != line+"\n" {
		t.Fatalf("the wait without a timeout after the job ended: %+v", r)
	}
}
