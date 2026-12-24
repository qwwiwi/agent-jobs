package jobs

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/qwwiwi/agent-jobs/internal/store"
)

// A launch that never reached the model (issues #227, #256) is not the job's failure: the runner binary
// was missing when the wrapper started it (the exec failed or the launcher script exited 127 before any
// turn, as happens while the CLI updates itself), or the repository's prepare step was killed, timed out
// or never got a prepare slot, or its wrapper died in it. The daemon ends such an attempt as failed with
// the reason (it is archived like any attempt, so the history shows every lost launch) and puts the job
// back into the queue: same brief, same limits, the update of a resume kept, and whatever is amended
// while it waits. The lost attempt costs nothing: its cost is a known 0, not an unknown one counted at
// the budget, and the limits of the next attempt are the lost one's, not their remainder.
//
// The job is requeued at most MaxLaunchRetries times in a row (counted from the archived attempts, so a
// daemon restart does not reset it); the launch after the last one fails the job with the reason. It is
// never started in the tick that put it back, and while what its lost attempt left is still being ended
// (a scope stop that is retried, a live process group) it stays queued and says so (JobWaiting) instead
// of being refused at launch. A prepare step that fails by its own exit code is a real failure and is
// not repeated; an exit code of 129 to 192 counts as a signal (128+N), since the step's shell reports a
// killed child that way (a higher one, as ssh's 255, is the step's own). An OpenRouter job and a job with sources are never requeued (as job_resume
// refuses them): they fail with the reason.

// MaxLaunchRetries is how many times in a row a job whose launch never reached the model goes back to
// the queue.
const MaxLaunchRetries = 3

const (
	// maxSignal is the highest signal number (Linux SIGRTMAX): a prepare exit of 128+1..128+maxSignal is
	// a step killed by a signal.
	maxSignal = 64
	// launchRetryQueued ends the note of an attempt that is put back into the queue: a failed row whose
	// error still has it, and no "not requeued:", was never requeued (finishPendingRequeues).
	launchRetryQueued = " queued)"
	// launchRetryPrefix starts the error of an attempt that ended before its runner reached the model and
	// was put back into the queue.
	launchRetryPrefix = "launch did not reach the model: "
	// launchRetryMark is in the error of every such attempt, requeued or not (neverRan, lostLaunches).
	launchRetryMark = "did not reach the model"
	// notRequeuedMark starts the note of a lost launch that was not put back into the queue.
	notRequeuedMark = "not requeued: "
)

// launchNeverReached is why the attempt with the trusted result res never reached the model ("" = it
// did, or it failed for a reason of its own). res may be a snapshot of an attempt whose wrapper is gone.
func launchNeverReached(res StreamResult) string {
	if res.Turns > 0 || res.Found || res.Progressed {
		return ""
	}
	if p := res.Prepare; p != nil {
		switch fail := prepareFailure(*p); {
		case fail == "":
			// The step passed: the runner decides below.
		case p.Failure == prepareUnfinished, p.Failure == prepareStopped, strings.HasPrefix(p.Failure, prepareLockFailure):
			return fail
		case p.Failure == "" && (p.TimedOut || (p.Exit > 128 && p.Exit <= 128+maxSignal)):
			return fail
		default:
			return "" // its own exit code, or it could not run at all: a real failure
		}
	}
	if !res.Completed || res.ExitCode != 127 || res.SweepFailure != "" || res.PrepareFailure != "" || res.ProviderFailure != "" ||
		res.CodexStop != "" || res.GateFailure != "" || res.IdleReason != "" {
		return ""
	}
	return res.program() + " exited with code 127 before its first turn (the runner binary was not found)"
}

// lostLaunches counts the newest archived attempts of the job that never reached the model, back to the
// first that did (or was refused for another reason).
func lostLaunches(earlier []store.Attempt) int {
	n := 0
	for i := len(earlier) - 1; i >= 0 && strings.Contains(earlier[i].Error, launchRetryMark); i-- {
		n++
	}
	return n
}

// noAttemptRan reports whether no attempt of the queued or claimed job j ever reached the model: every
// archived attempt is a lost launch (or was refused at launch), so there is no session to continue.
func (m *Manager) noAttemptRan(j *store.Job) bool {
	earlier, err := m.Store.Attempts(j.ID)
	if err != nil || len(earlier) == 0 {
		return false
	}
	for _, a := range earlier {
		if !neverRan(a.Turns, a.Error) {
			return false
		}
	}
	return true
}

// relaunchRefusal is why a lost launch of j is not put back into the queue ("" = it is).
func (m *Manager) relaunchRefusal(j *store.Job) string {
	if err := refuseOpenRouterResume(j); err != nil {
		return "an openrouter job is never requeued"
	}
	if err := refuseSources(j.Sources); err != nil {
		return err.Error()
	}
	if _, err := os.Lstat(filepath.Join(m.JobDir(j.ID), "prompt.md")); err != nil {
		return "the job dir has no prompt.md"
	}
	if err := m.errArchived(j); err != nil {
		return err.Error()
	}
	return ""
}

// finishLostLaunch ends the running attempt of j, which never reached the model (reason), and puts the
// job back into the queue; after MaxLaunchRetries such attempts in a row, or when it may not be requeued,
// the job stays failed with the reason. The caller holds the lifecycle lock (collect).
func (m *Manager) finishLostLaunch(j *store.Job, res StreamResult, dur int, reason string, now time.Time) {
	res.uncharged = true
	lost := MaxLaunchRetries // fail closed: an unreadable history is not retried
	earlier, err := m.Store.Attempts(j.ID)
	if err != nil {
		m.Log.Printf("job %s: read the earlier attempts: %v", j.ID, err)
	} else {
		lost = lostLaunches(earlier)
	}
	refusal := m.relaunchRefusal(j)
	if lost >= MaxLaunchRetries || refusal != "" {
		msg := fmt.Sprintf("%s; %d launches %s, not retried", reason, lost+1, launchRetryMark)
		if lost < MaxLaunchRetries {
			msg = fmt.Sprintf("%s; the launch %s and is not retried: %s", reason, launchRetryMark, refusal)
		}
		m.finish(j, store.StatusFailed, res, false, dur, RedactPrintable(msg, 400), now)
		return
	}
	// The reason is cut first: the note's end is what tells a row that was never requeued.
	note := fmt.Sprintf("%s%s (retry %d of %d%s", launchRetryPrefix, RedactPrintable(reason, 320), lost+1, MaxLaunchRetries, launchRetryQueued)
	st, got, ok := m.finish(j, store.StatusFailed, res, false, dur, note, now)
	if !ok {
		return
	}
	if st != store.StatusFailed || got != note {
		// finish recorded something else (a scope that could not be stopped yet): the launch is lost all
		// the same, and the requeued job waits for that stop (launchQueued).
		if err := m.Store.AppendError(j.ID, note); err != nil {
			m.Log.Printf("job %s: record note: %v", j.ID, err)
		}
	}
	if !m.requeueLostLaunch(j.ID) {
		return
	}
	m.Log.Printf("job %s: attempt %d %s; requeued (retry %d of %d), it starts in a later tick", j.ID, j.Attempt,
		RedactText(reason), lost+1, MaxLaunchRetries)
}

// requeueLostLaunch puts the failed job id, whose last attempt never reached the model, back into the
// queue with the limits and the update it had; false (with the reason appended to its error, so the row
// no longer says a retry is queued) when it could not. The caller holds the lifecycle lock.
func (m *Manager) requeueLostLaunch(id string) bool {
	cur, err := m.Store.Get(id)
	if err == nil && cur.Status != store.StatusFailed {
		err = fmt.Errorf("the job is %s", cur.Status)
	}
	if err == nil {
		// The requeued attempt starts with no zero-commits evidence, as a resumed one does.
		m.clearNoCommits(id)
		lim := store.ResumeLimits{MaxTurns: cur.MaxTurns, MaxBudgetUSD: cur.MaxBudgetUSD, TimeoutMinutes: cur.TimeoutMinutes}
		err = m.underIdleLock(func() error { return m.requeue(id, lim, cur.PendingContext, "") })
	}
	if err != nil {
		m.notRequeued(id, err)
		return false
	}
	if m.relaunched == nil {
		m.relaunched = map[string]bool{}
	}
	m.relaunched[id] = true
	return true
}

// notRequeued records why the lost launch of job id was not put back into the queue.
func (m *Manager) notRequeued(id string, why error) {
	skip := notRequeuedMark + why.Error()
	m.Log.Printf("job %s: %s", id, RedactText(skip))
	if errors.Is(why, store.ErrNotFound) {
		return
	}
	if err := m.Store.AppendError(id, RedactPrintable(skip, 300)); err != nil {
		m.Log.Printf("job %s: record note: %v", id, err)
	}
}

// finishPendingRequeues finishes, once per daemon process, the requeues an earlier daemon died in: a
// failed job whose error still has the note of a queued retry was ended as a lost launch and never put
// back (finishLostLaunch ends the attempt, then requeues it; other notes may follow it, the sweep's for
// one). One whose requeue was refused says "not requeued:" and stays. A job that was reported or cleaned up
// since, or that may not be requeued, stays failed and says so. The caller holds the lifecycle lock
// (collect, before anything is delivered in this tick).
func (m *Manager) finishPendingRequeues() {
	if m.pendingRequeuesDone {
		return
	}
	failed, err := m.Store.ListByStatus(store.StatusFailed)
	if err != nil {
		m.Log.Printf("pending requeues: %v", err) // tried again next tick
		return
	}
	m.pendingRequeuesDone = true
	for _, j := range failed {
		if !strings.Contains(j.Error, launchRetryPrefix) || !strings.Contains(j.Error, launchRetryQueued) ||
			strings.Contains(j.Error, notRequeuedMark) {
			continue
		}
		if j.NotifiedAt != nil || j.CleanedAt != nil {
			m.notRequeued(j.ID, errors.New("the daemon stopped before the requeue and the job was reported as failed since"))
			continue
		}
		if refusal := m.relaunchRefusal(j); refusal != "" {
			m.notRequeued(j.ID, errors.New(refusal))
			continue
		}
		if m.requeueLostLaunch(j.ID) {
			m.Log.Printf("job %s: its lost launch was ended by an earlier daemon and never requeued; requeued now", j.ID)
		}
	}
}

// errRunnerMissing marks a launch refused because the runner binary was not there when the daemon
// checked the runner before spawning it (the CLI updating itself): a lost launch, not a refusal.
var errRunnerMissing = errors.New("the runner binary was not found")

// lostAtLaunch ends the claimed, not yet spawned attempt of j as a lost launch (err is why its launch
// was refused) and puts the job back into the queue as finishLostLaunch does; false when the attempt
// could not be ended, so the caller refuses the launch as usual.
func (m *Manager) lostAtLaunch(j *store.Job, token string, err error) bool {
	j.LaunchToken = token
	m.finishLostLaunch(j, StreamResult{}, 0, err.Error(), m.Now())
	cur, gerr := m.Store.Get(j.ID)
	return gerr == nil && cur.Status != store.StatusRunning
}

// NotLoggedInNote is in the error of an attempt whose claude answered that it has no login (notLoggedIn)
// and on the job's job-done line: what happened and what to do, in plain words.
const NotLoggedInNote = "Claude Code is not logged in on this machine: start `claude` in a terminal, run /login, then resume the job"

// loginMarkers are claude's own words for a missing or refused login, in lower case.
var loginMarkers = []string{"not logged in", "please run /login", "invalid api key"}

// loginRefusal is what claude said in the result res when it ended because Claude Code has no login
// ("" = it did not end that way): one result event that is an error at no cost and carries claude's own
// message ("Not logged in · Please run /login"). No request reached the model. A result that cost
// something is the model's own text and never counts. The wrapper records it (StreamResult.NoLogin)
// from what it read on the runner's stdout.
func loginRefusal(res StreamResult) string {
	if res.Runner == store.RunnerCodex || !res.Found || !res.IsError || res.CostUSD != 0 {
		return ""
	}
	text := strings.ToLower(res.Text)
	for _, marker := range loginMarkers {
		if strings.Contains(text, marker) {
			return RedactPrintable(strings.TrimSpace(res.Text), 80)
		}
	}
	return ""
}

// notLoggedIn is what claude said when the attempt of j with the trusted result res failed because
// Claude Code has no login ("" = it failed for another reason, or not at all). An OpenRouter job runs
// on a key of its own, so what its claude says about a login never counts.
func notLoggedIn(j *store.Job, res StreamResult) string {
	if IsOpenRouterJob(j) || res.Runner == store.RunnerCodex || !res.Completed || res.ExitCode == 0 || !res.Found || !res.IsError || res.CostUSD != 0 ||
		res.SweepFailure != "" || res.PrepareFailure != "" || res.ProviderFailure != "" || res.GateFailure != "" || res.IdleReason != "" {
		return ""
	}
	return res.NoLogin
}

// finishNoLogin ends the running attempt of j, whose claude answered that it has no login (said, see
// notLoggedIn). The launch never reached the model, so by the rules above it costs nothing and uses
// none of the job's minutes and turns; unlike a runner binary that is being replaced, a login does not
// come back by itself, so the job is never put back into the queue: it fails with what to do, and a
// resume after the login starts it with its brief. The caller holds the lifecycle lock (collect).
func (m *Manager) finishNoLogin(j *store.Job, res StreamResult, dur int, said string, now time.Time) {
	res.uncharged = true
	res.Turns = 0 // claude counts its own answer as a turn; the model had none
	msg := fmt.Sprintf("%s (claude said: %s); the launch %s and is not retried: a login does not come back by itself",
		NotLoggedInNote, said, launchRetryMark)
	m.finish(j, store.StatusFailed, res, false, dur, msg, now)
}
