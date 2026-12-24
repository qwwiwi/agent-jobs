package jobs

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/qwwiwi/agent-jobs/internal/store"
)

// collectOnce launches (or waits for) the job's wrapper, waits for its exit_code and collects it.
func collectOnce(t *testing.T, m *Manager, id string) *store.Job {
	t.Helper()
	_ = os.Remove(filepath.Join(m.JobDir(id), "exit_code"))
	return runToEnd(t, m, id)
}

func TestLaunchNeverReached(t *testing.T) {
	killed := &PrepareResult{Command: "x", Ran: true, Exit: 137}
	timedOut := &PrepareResult{Command: "x", Ran: true, Exit: -1, TimedOut: true}
	ownExit := &PrepareResult{Command: "x", Ran: true, Exit: 4}
	lockWait := &PrepareResult{Command: "x", Failure: prepareLockFailure + "still held after 1h0m0s"}
	noDir := &PrepareResult{Command: "x", Failure: prepareReasonPrefix + "did not run: dir \"sub\": no such file"}
	for name, c := range map[string]struct {
		res  StreamResult
		want string
	}{
		"runner missing":          {StreamResult{Completed: true, ExitCode: 127}, "exited with code 127"},
		"127 after turns":         {StreamResult{Completed: true, ExitCode: 127, Turns: 3, Found: true}, ""},
		"127 after progress":      {StreamResult{Completed: true, ExitCode: 127, Progressed: true}, ""},
		"own exit 1":              {StreamResult{Completed: true, ExitCode: 1}, ""},
		"prepare killed":          {StreamResult{Completed: true, ExitCode: 1, Prepare: killed, PrepareFailure: prepareFailure(*killed)}, "prepare failed (exit 137"},
		"prepare timed out":       {StreamResult{Completed: true, ExitCode: 1, Prepare: timedOut, PrepareFailure: prepareFailure(*timedOut)}, "prepare failed (timeout"},
		"prepare lock wait":       {StreamResult{Completed: true, ExitCode: 1, Prepare: lockWait, PrepareFailure: prepareFailure(*lockWait)}, "prepare lock"},
		"prepare own exit code":   {StreamResult{Completed: true, ExitCode: 1, Prepare: ownExit, PrepareFailure: prepareFailure(*ownExit)}, ""},
		"prepare could not run":   {StreamResult{Completed: true, ExitCode: 1, Prepare: noDir, PrepareFailure: prepareFailure(*noDir)}, ""},
		"provider failure":        {StreamResult{Completed: true, ExitCode: 127, ProviderFailure: "no key"}, ""},
		"success":                 {StreamResult{Completed: true, Found: true, Turns: 2, Subtype: "success"}, ""},
		"wrapper died in prepare": {StreamResult{Prepare: &PrepareResult{Command: "x", Failure: prepareUnfinished}}, "prepare did not finish"},
		"wrapper died in runner":  {StreamResult{Progressed: true}, ""},
		"wrapper died, no record": {StreamResult{}, ""},
	} {
		got := launchNeverReached(c.res)
		if (c.want == "") != (got == "") || !strings.Contains(got, c.want) {
			t.Errorf("%s: got %q, want %q", name, got, c.want)
		}
	}
}

// The runner binary is missing while the CLI updates itself: the wrapper's exec fails (exit 127, 0
// turns). The job is not failed: it goes back to the queue with its brief, takes an amendment there, is
// not started in the tick that requeued it, and runs once the binary is back. The lost launch costs
// nothing: the job's limits are what they were and the archived attempt has a known cost of 0.
func TestRunnerMissingIsRequeuedWithBriefAndAmendments(t *testing.T) {
	m := newManager(t)
	sessionsHome(t, true)
	good := os.Getenv("AGENT_JOBS_CLAUDE_BIN")
	t.Setenv("AGENT_JOBS_CLAUDE_BIN", filepath.Join(t.TempDir(), "claude-being-replaced"))
	j := enqueue(t, m, "BRIEF_MARKER do the task", nil)
	budget, turns, timeout := j.MaxBudgetUSD, j.MaxTurns, j.TimeoutMinutes
	j = collectOnce(t, m, j.ID)
	if j.Status != store.StatusQueued || j.Attempt != 1 {
		t.Fatalf("after the lost launch: %s attempt %d (%q)", j.Status, j.Attempt, j.Error)
	}
	if j.MaxBudgetUSD != budget || j.MaxTurns != turns || j.TimeoutMinutes != timeout {
		t.Fatalf("the lost launch was charged: $%v/%d turns/%d min, want $%v/%d/%d", j.MaxBudgetUSD, j.MaxTurns, j.TimeoutMinutes, budget, turns, timeout)
	}
	atts, err := m.Store.Attempts(j.ID)
	if err != nil || len(atts) != 1 {
		t.Fatalf("attempts: %+v %v", atts, err)
	}
	if a := atts[0]; a.Status != store.StatusFailed || !strings.HasPrefix(a.Error, launchRetryPrefix) ||
		!strings.Contains(a.Error, "exited with code 127") || !strings.Contains(a.Error, "retry 1 of 3") || a.CostUnknown || a.CostUSD != 0 {
		t.Fatalf("archived attempt: %+v", a)
	}
	if _, err := m.Amend(j.ID, "AMEND_MARKER also do this"); err != nil {
		t.Fatalf("amend of the requeued job: %v", err)
	}
	t.Setenv("AGENT_JOBS_CLAUDE_BIN", good)
	j = collectOnce(t, m, j.ID)
	if j.Status != store.StatusSucceeded || j.Attempt != 2 {
		t.Fatalf("second launch: %s attempt %d (%q)", j.Status, j.Attempt, j.Error)
	}
	prompt := readFile(t, filepath.Join(m.JobDir(j.ID), fallbackPromptFile))
	if !strings.Contains(prompt, "BRIEF_MARKER") || !strings.Contains(prompt, "AMEND_MARKER") {
		t.Fatalf("the relaunched job lost its brief or its amendment:\n%s", prompt)
	}
	if strings.Contains(prompt, "could not be resumed") || strings.Contains(prompt, "## Previous attempt") {
		t.Fatalf("a job that never reached the model is told about a previous session:\n%s", prompt)
	}
}

// The job is not started in the tick that put it back: the binary may still be missing.
func TestRunnerMissingRelaunchWaitsForNextTick(t *testing.T) {
	m := newManager(t)
	t.Setenv("AGENT_JOBS_CLAUDE_BIN", filepath.Join(t.TempDir(), "claude-being-replaced"))
	j := enqueue(t, m, "do it", nil)
	tick(t, m)
	waitExit(t, m, j.ID)
	tick(t, m) // collects, requeues, and launches other queued jobs: not this one
	if j = get(t, m, j.ID); j.Status != store.StatusQueued {
		t.Fatalf("relaunched in the tick that requeued it: %s attempt %d", j.Status, j.Attempt)
	}
	tick(t, m)
	if j = get(t, m, j.ID); j.Status != store.StatusRunning || j.Attempt != 2 {
		t.Fatalf("next tick: %s attempt %d (%q)", j.Status, j.Attempt, j.Error)
	}
}

// At most three relaunches: the fourth lost launch fails the job with the reason.
func TestRunnerMissingFailsAfterThreeRetries(t *testing.T) {
	m := newManager(t)
	t.Setenv("AGENT_JOBS_CLAUDE_BIN", filepath.Join(t.TempDir(), "claude-gone"))
	j := enqueue(t, m, "do it", nil)
	for i := 1; i <= MaxLaunchRetries; i++ {
		if j = collectOnce(t, m, j.ID); j.Status != store.StatusQueued || j.Attempt != i {
			t.Fatalf("try %d: %s attempt %d (%q)", i, j.Status, j.Attempt, j.Error)
		}
	}
	j = collectOnce(t, m, j.ID)
	if j.Status != store.StatusFailed || j.Attempt != MaxLaunchRetries+1 {
		t.Fatalf("after the last try: %s attempt %d (%q)", j.Status, j.Attempt, j.Error)
	}
	if !strings.Contains(j.Error, "exited with code 127") || !strings.Contains(j.Error, "4 launches did not reach the model") ||
		!strings.Contains(j.Error, "not retried") {
		t.Fatalf("final reason: %q", j.Error)
	}
	if j.CostUnknown {
		t.Fatal("the last lost launch counts at an unknown cost")
	}
	tick(t, m)
	if j = get(t, m, j.ID); j.Status != store.StatusFailed {
		t.Fatalf("requeued again after the last try: %s", j.Status)
	}
}

// A prepare step that timed out never started the runner: the job is requeued and the step runs again.
func TestPrepareTimeoutIsRequeued(t *testing.T) {
	m := newManager(t)
	sessionsHome(t, true)
	repo := newRepo(t)
	withPrepareConfig(t, m, []PrepareStep{{RepoGlob: filepath.Base(repo),
		Command: "echo run >> ../prep-runs.txt; test -d ../attempts || sleep 30"}}, "")
	t.Setenv("AGENT_JOBS_TEST_PREPARE_TIMEOUT_MS", "400")
	j := collectOnce(t, m, enqueue(t, m, "do it", inRepo(repo)).ID)
	if j.Status != store.StatusQueued {
		t.Fatalf("after the timed-out prepare: %s (%q)", j.Status, j.Error)
	}
	atts, err := m.Store.Attempts(j.ID)
	if err != nil || len(atts) != 1 || !strings.HasPrefix(atts[0].Error, launchRetryPrefix+"prepare failed (timeout after ") {
		t.Fatalf("attempts: %+v %v", atts, err)
	}
	j = collectOnce(t, m, j.ID)
	if j.Status != store.StatusSucceeded || j.Attempt != 2 {
		t.Fatalf("second launch: %s attempt %d (%q)", j.Status, j.Attempt, j.Error)
	}
	if n := strings.Count(readFile(t, filepath.Join(m.JobDir(j.ID), "prep-runs.txt")), "run"); n != 2 {
		t.Fatalf("prepare ran %d times, want 2", n)
	}
}

// A prepare step killed by a signal (the OOM killer) is requeued; one that fails by its own exit code is
// a real failure and is not repeated.
func TestPrepareKilledIsRequeuedOwnExitIsNot(t *testing.T) {
	m := newManager(t)
	repo := newRepo(t)
	withPrepareConfig(t, m, []PrepareStep{{RepoGlob: filepath.Base(repo), Command: "kill -KILL $$"}}, "")
	j := collectOnce(t, m, enqueue(t, m, "do it", inRepo(repo)).ID)
	if j.Status != store.StatusQueued {
		t.Fatalf("after the killed prepare: %s (%q)", j.Status, j.Error)
	}
	if err := m.Cancel(j.ID); err != nil {
		t.Fatalf("cancel of the requeued job: %v", err)
	}
	withPrepareConfig(t, m, []PrepareStep{{RepoGlob: filepath.Base(repo), Command: "exit 4"}}, "")
	j = collectOnce(t, m, enqueue(t, m, "do it", inRepo(repo)).ID)
	if j.Status != store.StatusFailed || !strings.HasPrefix(j.Error, "prepare failed (exit 4 ") || j.Attempt != 1 {
		t.Fatalf("own exit code: %s attempt %d (%q)", j.Status, j.Attempt, j.Error)
	}
	tick(t, m)
	if j = get(t, m, j.ID); j.Status != store.StatusFailed {
		t.Fatalf("a prepare that failed by its own exit code was repeated: %s", j.Status)
	}
}

// A job requeued while the scope of its lost launch is still being torn down waits for the stop (shown
// as its wait reason) instead of being refused at launch.
func TestRelaunchWaitsForScopeTeardown(t *testing.T) {
	m := newManager(t)
	sessionsHome(t, true)
	good := os.Getenv("AGENT_JOBS_CLAUDE_BIN")
	t.Setenv("AGENT_JOBS_CLAUDE_BIN", filepath.Join(t.TempDir(), "claude-being-replaced"))
	j := collectOnce(t, m, enqueue(t, m, "do it", nil).ID)
	if j.Status != store.StatusQueued {
		t.Fatalf("after the lost launch: %s (%q)", j.Status, j.Error)
	}
	t.Setenv("AGENT_JOBS_CLAUDE_BIN", good)
	if err := m.Store.SetScopePending(j.ID, true); err != nil {
		t.Fatal(err)
	}
	// retryScopeStops would clear the mark (no such unit): the launch check alone is under test.
	if err := m.launchQueued(); err != nil {
		t.Fatal(err)
	}
	j = get(t, m, j.ID)
	if j.Status != store.StatusQueued {
		t.Fatalf("launched or refused while its scope is not stopped: %s (%q)", j.Status, j.Error)
	}
	if w := m.JobWaiting(t.Context(), j); !strings.Contains(w, "scope of the job is not stopped yet") {
		t.Fatalf("waiting: %q", w)
	}
	if err := m.Store.SetScopePending(j.ID, false); err != nil {
		t.Fatal(err)
	}
	if j = collectOnce(t, m, j.ID); j.Status != store.StatusSucceeded {
		t.Fatalf("after the scope stopped: %s (%q)", j.Status, j.Error)
	}
}

// One prepare at a time on the box (prepare_parallel 1): two jobs' steps never overlap, and neither the
// wait for the lock nor the step eats the job's own timeout.
func TestPrepareOneAtATimeAndOffTheJobsClock(t *testing.T) {
	m := newManager(t)
	repo := newRepo(t)
	logFile := filepath.Join(t.TempDir(), "prep.log")
	t.Setenv("PREP_LOG", logFile)
	withPrepareConfig(t, m, []PrepareStep{{RepoGlob: filepath.Base(repo),
		Command: `echo start >> "$PREP_LOG"; sleep 2; echo end >> "$PREP_LOG"`}}, "")
	a := enqueue(t, m, "FAKE_SLEEP=20", inRepo(repo))
	b := enqueue(t, m, "FAKE_SLEEP=20", inRepo(repo))
	tick(t, m)
	waitFor(t, "a prepare phase on record", 10*time.Second, func() bool {
		return get(t, m, a.ID).PrepareDeadline != nil && get(t, m, b.ID).PrepareDeadline != nil
	})
	// While the phase runs, the attempt's deadline is the phase's own, not the job's.
	ja := get(t, m, a.ID)
	if d := jobDeadline(ja); !d.Equal(*ja.PrepareDeadline) {
		t.Fatalf("deadline in the prepare phase: %v, want %v", d, *ja.PrepareDeadline)
	}
	for _, id := range []string{a.ID, b.ID} {
		waitFor(t, "runner start of "+id, 20*time.Second, func() bool {
			_, err := os.Stat(filepath.Join(m.JobDir(id), "stream.jsonl"))
			return err == nil
		})
	}
	if got := strings.Join(strings.Fields(readFile(t, logFile)), " "); got != "start end start end" {
		t.Fatalf("the prepare steps overlapped: %q", got)
	}
	ja, jb := get(t, m, a.ID), get(t, m, b.ID)
	first, second := min(ja.PrepareSec, jb.PrepareSec), max(ja.PrepareSec, jb.PrepareSec)
	if first < 1 || second < 3 {
		t.Fatalf("prepare seconds off the clock: %d and %d, want >= 1 (the step) and >= 3 (the lock wait and the step)", first, second)
	}
	for _, j := range []*store.Job{ja, jb} {
		want := j.StartedAt.Add(time.Duration(j.TimeoutMinutes)*time.Minute + time.Duration(j.PrepareSec)*time.Second)
		if j.PrepareDeadline != nil || !jobDeadline(j).Equal(want) {
			t.Fatalf("deadline after the prepare phase: %v (phase deadline %v), want %v", jobDeadline(j), j.PrepareDeadline, want)
		}
	}
}

// The store's timeout claim follows the same deadline: the phase's own while it runs, then the job's
// moved by what the phase took.
func TestClaimTimeoutFollowsPreparePhase(t *testing.T) {
	m := newManager(t)
	j := enqueue(t, m, "x", nil)
	start := time.Now().Truncate(time.Second)
	if err := m.Store.Claim(j.ID, "tok", start); err != nil {
		t.Fatal(err)
	}
	late := start.Add(time.Duration(j.TimeoutMinutes)*time.Minute + 30*time.Second)
	if err := m.Store.SetPrepareStarted(j.ID, "tok", late.Add(time.Minute)); err != nil {
		t.Fatal(err)
	}
	if ok, err := m.Store.ClaimTimeout(j.ID, "tok", late); err != nil || ok {
		t.Fatalf("timed out inside its prepare phase: %v %v", ok, err)
	}
	if err := m.Store.SetPrepareDone(j.ID, "tok", 60); err != nil {
		t.Fatal(err)
	}
	if ok, err := m.Store.ClaimTimeout(j.ID, "tok", late); err != nil || ok {
		t.Fatalf("the prepare phase ate the job's timeout: %v %v", ok, err)
	}
	if ok, err := m.Store.ClaimTimeout(j.ID, "tok", late.Add(31*time.Second)); err != nil || !ok {
		t.Fatalf("no timeout past the moved deadline: %v %v", ok, err)
	}
}
