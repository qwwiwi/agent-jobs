package jobs

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/qwwiwi/agent-jobs/internal/store"
)

// The acceptance step's wait for the gate lock counts from the end of the prepare phase, as the
// daemon's deadline does: after a 10-minute prepare a 1-minute job still has its wait.
func TestAcceptanceLockWaitStartsAfterPrepare(t *testing.T) {
	m := newManager(t)
	j := enqueue(t, m, "x", func(r *StartRequest) { r.TimeoutMinutes = 1 })
	now := time.Now().Truncate(time.Second)
	started := now.Add(-(10*time.Minute + 5*time.Second))
	mustExec(t, rawDB(t, m), `UPDATE jobs SET started_at=?, prepare_sec=600 WHERE id=?`, started.Unix(), j.ID)
	a, err := openAcceptance(m.JobDir(j.ID), "")
	if err != nil {
		t.Fatal(err)
	}
	defer a.st.Close()
	if want := started.Add(10 * time.Minute); !a.started.Equal(want) {
		t.Fatalf("the lock wait counts from %s, want %s (the start moved by prepare_sec)", a.started, want)
	}
	// 5 s of the job's own time used: 2 x 1 min less the margin and those 5 s are left.
	if wait, _ := acceptanceLockWait(a.started, a.jobTimeout, now); wait != 2*time.Minute-acceptanceLockMargin-5*time.Second {
		t.Fatalf("lock wait after a 10-minute prepare: %s", wait)
	}
}

// A daemon that died between ending a lost launch and requeueing it left a failed row that says a retry
// is queued: the next daemon finishes the requeue. A row whose requeue was refused stays failed.
func TestLostLaunchRequeueFinishedByNextDaemon(t *testing.T) {
	m := newManager(t)
	t.Setenv("AGENT_JOBS_CLAUDE_BIN", filepath.Join(t.TempDir(), "claude-being-replaced"))
	note := launchRetryPrefix + "claude exited with code 127 before its first turn (the runner binary was not found) (retry 1 of 3 queued)"
	left := enqueue(t, m, "do it", nil)
	refused := enqueue(t, m, "do it too", nil)
	tick(t, m)
	waitExit(t, m, left.ID)
	waitExit(t, m, refused.ID)
	db := rawDB(t, m)
	// What the daemon's death leaves: the attempt ended as failed with the note, nothing requeued.
	mustExec(t, db, `UPDATE jobs SET status='failed', error=?, finished_at=?, duration_sec=1 WHERE id=?`, note, time.Now().Unix(), left.ID)
	mustExec(t, db, `UPDATE jobs SET status='failed', error=?, finished_at=?, duration_sec=1 WHERE id=?`,
		note+"; not requeued: the job dir has no prompt.md", time.Now().Unix(), refused.ID)
	m2, err := Open("test")
	if err != nil {
		t.Fatal(err)
	}
	defer m2.Close()
	m2.SelfBin, m2.KillGrace, m2.Log = m.SelfBin, m.KillGrace, m.Log
	tick(t, m2)
	j := get(t, m, left.ID)
	if j.Status != store.StatusQueued || j.Attempt != 1 {
		t.Fatalf("the next daemon did not finish the requeue: %s attempt %d (%q)", j.Status, j.Attempt, j.Error)
	}
	atts, err := m.Store.Attempts(left.ID)
	if err != nil || len(atts) != 1 || atts[0].Error != note {
		t.Fatalf("archived attempt: %+v %v", atts, err)
	}
	if r := get(t, m, refused.ID); r.Status != store.StatusFailed {
		t.Fatalf("a row whose requeue was refused was requeued: %s", r.Status)
	}
	tick(t, m2)
	if j = get(t, m, left.ID); j.Status != store.StatusRunning || j.Attempt != 2 {
		t.Fatalf("the requeued job did not start in the next tick: %s attempt %d (%q)", j.Status, j.Attempt, j.Error)
	}
}

// A codex binary that is missing when the daemon checks codex before the launch (the CLI updating
// itself) is a lost launch: the job goes back to the queue and runs once the binary is back.
func TestCodexBinaryMissingAtLaunchIsLostLaunch(t *testing.T) {
	m := newCodexManager(t)
	good := os.Getenv("AGENT_JOBS_CODEX_BIN")
	t.Setenv("AGENT_JOBS_CODEX_BIN", filepath.Join(t.TempDir(), "codex-being-replaced"))
	j := enqueue(t, m, "review the thing", codexReview)
	tick(t, m)
	if j = get(t, m, j.ID); j.Status != store.StatusQueued || j.Attempt != 1 {
		t.Fatalf("after the lost launch: %s attempt %d (%q)", j.Status, j.Attempt, j.Error)
	}
	atts, err := m.Store.Attempts(j.ID)
	if err != nil || len(atts) != 1 {
		t.Fatalf("attempts: %+v %v", atts, err)
	}
	if a := atts[0]; a.Status != store.StatusFailed || !strings.HasPrefix(a.Error, launchRetryPrefix) ||
		!strings.Contains(a.Error, "not found") || !strings.Contains(a.Error, "retry 1 of 3") || a.CostUnknown || a.CostUSD != 0 {
		t.Fatalf("archived attempt: %+v", a)
	}
	t.Setenv("AGENT_JOBS_CODEX_BIN", good)
	if j = runToEnd(t, m, j.ID); j.Status != store.StatusSucceeded || j.Attempt != 2 {
		t.Fatalf("second launch: %s attempt %d (%q)", j.Status, j.Attempt, j.Error)
	}
}

// A job that waited out the start gate and was then put back by a failed scope probe keeps its wait: it
// starts at the next tick instead of waiting the whole bound again.
func TestUnclaimKeepsStartGateWait(t *testing.T) {
	h := busyHost
	m := gateManager(t, &h)
	now := time.Now().Truncate(time.Second)
	m.Now = func() time.Time { return now }
	j := enqueue(t, m, "FAKE_SLEEP=20", nil)
	tick(t, m)
	since := get(t, m, j.ID).StartWaitSince
	if since == nil {
		t.Fatal("the start gate recorded no wait")
	}
	t.Setenv("AGENT_JOBS_CGROUP_SCOPE", ScopeAuto)
	fakeProbe(t, errors.New("bus timeout"))
	if err := os.WriteFile(filepath.Join(m.StateDir, scopeOKFile), []byte("x\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	now = now.Add(16 * time.Minute)
	tick(t, m) // the bounded wait is over: claimed, the scope probe fails, put back
	got := get(t, m, j.ID)
	if got.Status != store.StatusQueued || got.Attempt != 0 {
		t.Fatalf("after the failed probe: %s attempt %d", got.Status, got.Attempt)
	}
	if got.StartWaitSince == nil || !got.StartWaitSince.Equal(*since) || got.StartWait == "" {
		t.Fatalf("the unclaimed job lost its start gate wait: since %v (was %v), %q", got.StartWaitSince, since, got.StartWait)
	}
	t.Setenv("AGENT_JOBS_CGROUP_SCOPE", ScopeOff)
	now = now.Add(time.Minute)
	tick(t, m)
	if got = get(t, m, j.ID); got.Status != store.StatusRunning {
		t.Fatalf("the job waits again after the failed probe: %s (%s)", got.Status, got.StartWait)
	}
}

// Only 129..192 (128 + a signal number) is a prepare step killed by a signal: exit 255 (ssh) and the
// like are the step's own failure and are not repeated.
func TestPrepareExitAbove192IsNotASignal(t *testing.T) {
	for exit, lost := range map[int]bool{128: false, 129: true, 137: true, 192: true, 193: false, 255: false} {
		p := &PrepareResult{Command: "x", Ran: true, Exit: exit}
		got := launchNeverReached(StreamResult{Completed: true, ExitCode: 1, Prepare: p, PrepareFailure: prepareFailure(*p)})
		if (got != "") != lost {
			t.Errorf("prepare exit %d: lost launch %q, want lost=%v", exit, got, lost)
		}
	}
}

// Lost launches use none of the minutes all attempts share: three of an hour each leave a later resume
// its time.
func TestLostLaunchesUseNoMinutes(t *testing.T) {
	lost := launchRetryPrefix + "prepare failed (timeout after 3600s) (retry 1 of 3 queued)"
	earlier := []store.Attempt{{DurationSec: 3600, Error: lost}, {DurationSec: 3600, Error: lost}, {DurationSec: 300, Error: "timeout after 5 minutes"}}
	j := &store.Job{DurationSec: 3600, Error: "prepare failed; 4 launches did not reach the model, not retried", TimeoutMinutes: 45, MaxTurns: 10, MaxBudgetUSD: 1}
	if _, _, minutes := attemptsUsage(j, earlier); minutes != 5 {
		t.Fatalf("minutes used %d, want 5 (the attempt that ran)", minutes)
	}
	l, err := resumeLimits(j, earlier, Limits{})
	if err != nil || l.TimeoutMinutes != 45 {
		t.Fatalf("resume after a lost launch: %d minutes, %v; want its whole 45", l.TimeoutMinutes, err)
	}
}

// The prepare phase is off the job's clock in the attempt's recorded duration too: 5 minutes of work
// behind a 50-minute prepare count as 5 minutes, so the job can be resumed with what is left.
func TestAttemptDurationExcludesPrepare(t *testing.T) {
	m := newManager(t)
	noAutoContinue(m)
	j := enqueue(t, m, "FAKE_SLEEP=20", nil)
	tick(t, m)
	mustExec(t, rawDB(t, m), `UPDATE jobs SET started_at=?, prepare_sec=3000 WHERE id=?`, time.Now().Add(-55*time.Minute).Unix(), j.ID)
	got, err := m.Stop(j.ID, "test")
	if err != nil {
		t.Fatal(err)
	}
	if got.DurationSec < 295 || got.DurationSec > 400 {
		t.Fatalf("duration %ds, want about 300 (55 minutes less the 50-minute prepare)", got.DurationSec)
	}
	earlier, err := m.Store.Attempts(j.ID)
	if err != nil {
		t.Fatal(err)
	}
	// The error, if any, is about the stopped attempt's unknown cost: only the minutes matter here.
	if l, _ := resumeLimits(got, earlier, Limits{}); l.TimeoutMinutes < 38 || l.TimeoutMinutes > 40 {
		t.Fatalf("resume limits %+v: want about 40 minutes left of 45", l)
	}
}

// Review 09ed N1: an attempt stopped or cancelled while its prepare phase still runs spent none of the
// job's time (prepare_sec is only written when the phase ends), so a resume has all of its minutes.
func TestEndDuringPrepareCountsNoJobTime(t *testing.T) {
	for _, end := range []string{"stop", "cancel"} {
		t.Run(end, func(t *testing.T) {
			m := newManager(t)
			noAutoContinue(m)
			j := enqueue(t, m, "FAKE_SLEEP=20", nil)
			tick(t, m)
			mustExec(t, rawDB(t, m), `UPDATE jobs SET started_at=?, prepare_deadline=?, prepare_sec=0 WHERE id=?`,
				time.Now().Add(-50*time.Minute).Unix(), time.Now().Add(time.Hour).Unix(), j.ID)
			if end == "stop" {
				if _, err := m.Stop(j.ID, "test"); err != nil {
					t.Fatal(err)
				}
			} else if err := m.Cancel(j.ID); err != nil {
				t.Fatal(err)
			}
			got := get(t, m, j.ID)
			if got.DurationSec != 0 {
				t.Fatalf("%s during prepare records %ds of the job's time, want 0", end, got.DurationSec)
			}
			if end != "stop" {
				return
			}
			earlier, err := m.Store.Attempts(j.ID)
			if err != nil {
				t.Fatal(err)
			}
			// The error, if any, is about the stopped attempt's unknown cost: only the minutes matter here.
			if l, _ := resumeLimits(got, earlier, Limits{}); l.TimeoutMinutes != got.TimeoutMinutes {
				t.Fatalf("resume limits %+v: want all %d minutes left", l, got.TimeoutMinutes)
			}
		})
	}
}

// Review 09ed N2: a note appended after the row turned failed and before the requeue (the sweep's) does
// not hide the pending requeue from the next daemon; a refused one still stays failed.
func TestLostLaunchRequeueSurvivesLaterNote(t *testing.T) {
	m := newManager(t)
	t.Setenv("AGENT_JOBS_CLAUDE_BIN", filepath.Join(t.TempDir(), "claude-being-replaced"))
	note := launchRetryPrefix + "x (retry 1 of 3 queued)"
	sweep := "; 1 process(es) outside the job's process group killed"
	left := enqueue(t, m, "do it", nil)
	refused := enqueue(t, m, "do it too", nil)
	tick(t, m)
	waitExit(t, m, left.ID)
	waitExit(t, m, refused.ID)
	db := rawDB(t, m)
	mustExec(t, db, `UPDATE jobs SET status='failed', error=?, finished_at=?, duration_sec=1 WHERE id=?`,
		note+sweep, time.Now().Unix(), left.ID)
	mustExec(t, db, `UPDATE jobs SET status='failed', error=?, finished_at=?, duration_sec=1 WHERE id=?`,
		note+"; not requeued: the job dir has no prompt.md"+sweep, time.Now().Unix(), refused.ID)
	m2, err := Open("test")
	if err != nil {
		t.Fatal(err)
	}
	defer m2.Close()
	m2.SelfBin, m2.KillGrace, m2.Log = m.SelfBin, m.KillGrace, m.Log
	tick(t, m2)
	if j := get(t, m, left.ID); j.Status != store.StatusQueued || j.Attempt != 1 {
		t.Fatalf("the next daemon did not finish the requeue: %s attempt %d (%q)", j.Status, j.Attempt, j.Error)
	}
	if r := get(t, m, refused.ID); r.Status != store.StatusFailed {
		t.Fatalf("a row whose requeue was refused was requeued: %s", r.Status)
	}
}
