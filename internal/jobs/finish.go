package jobs

import (
	"archive/tar"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"syscall"
	"time"
	"unicode"

	"github.com/qwwiwi/agent-jobs/internal/store"
)

// MaxTitleRunes caps the title inside the job-done line.
const MaxTitleRunes = 120

// Printable keeps only printable characters: every whitespace (tab, CR, LF, …) becomes a space,
// control and format characters (Ctrl-U, ESC, DEL, C1, bidi overrides, zero-width) are dropped,
// runs of spaces collapse, and the result is capped to max runes (0 = no cap). Text typed into a
// live tmux session must never carry keystrokes of its own.
func Printable(s string, max int) string {
	var b strings.Builder
	for _, r := range s {
		switch {
		case unicode.IsSpace(r):
			b.WriteRune(' ')
		case unicode.IsPrint(r):
			b.WriteRune(r)
		}
	}
	out := strings.Join(strings.Fields(b.String()), " ")
	if rs := []rune(out); max > 0 && len(rs) > max {
		out = string(rs[:max-1]) + "…"
	}
	return out
}

// CostText is a cost for people: "unknown" when it is not known (a codex job, a killed attempt), never
// $0.00 for it.
func CostText(cost float64, unknown bool) string {
	if unknown {
		return "unknown"
	}
	return fmt.Sprintf("$%.2f", cost)
}

// CodexLimitsNA is how the turn and budget caps of a codex job are shown: codex has none, the timeout
// is its only limit.
const CodexLimitsNA = "n/a (codex)"

// LimitsText is a job's limits for people: turns · budget · timeout.
func LimitsText(j *store.Job) string {
	if j.Runner == store.RunnerCodex {
		return fmt.Sprintf("%s turns · %s budget · %dm", CodexLimitsNA, CodexLimitsNA, j.TimeoutMinutes)
	}
	return fmt.Sprintf("%d turns · $%g · %dm", j.MaxTurns, j.MaxBudgetUSD, j.TimeoutMinutes)
}

// doneLinePrefix starts a single job's job-done line; a coalesced line (coalescedLine) carries each
// job's line without it.
const doneLinePrefix = "[jobs:job-done] job "

const processLimitHitNote = "hit the process limit"

func processLimitNote(status string, res StreamResult) string {
	reason := processLimitReason
	if status == store.StatusSucceeded {
		reason = processLimitHitNote
	}
	if limit := res.ProcessLimit; limit != nil {
		if status == store.StatusSucceeded {
			reason = fmt.Sprintf("%s %d times", reason, limit.Count)
		}
		return fmt.Sprintf("%s (job_tasks_max=%d)", reason, limit.Max)
	}
	if res.ProcessLimitHit {
		return reason
	}
	return ""
}

// DoneLine is the one line delivered to the agent's live session.
// The model and the reasoning effort follow the duration (rows from before the effort was recorded
// show neither). A job failed because processes survived it says so at the end of the line; a job
// whose folder is at least dirNote bytes (Config.JobDirNoteBytes; 0 = never), or too big to measure
// within the walk's bounds, says how big it is; a resumed attempt
// says «resumed» with its attempt number (and «fresh session» when the session could not be resumed).
// A coder job that ended fast with no commits over its base carries suspiciousNote (#132).
// A job whose claude had no login says so with what to do (NotLoggedInNote).
// An owner-waits job ends the line with OwnerWaitsMarker.
func DoneLine(j *store.Job, dirNote int64) string { return doneLine(j, dirNote, "", "", "", "") }

// doneLine is DoneLine with the cost text replaced by cost when it is not empty (an estimate), with
// suspicious, when it is not empty, marking a fast empty coder job, and with uiNote, when it is not
// empty, saying a ui: true job has a UI diff and no ui-check/ evidence.
func doneLine(j *store.Job, dirNote int64, cost, suspicious, uiNote, affectedNote string) string {
	if cost == "" {
		cost = CostText(j.CostUSD, j.CostIsUnknown())
		if j.CostIsUnknown() {
			cost = "cost " + cost
		}
	}
	line := doneLinePrefix + Printable(j.ID, 64)
	if strings.HasPrefix(affectedNote, "affected checks not_run") {
		line += " · " + affectedNote + " ·"
		affectedNote = ""
	}
	line += fmt.Sprintf(" %s %s · %d turns · %s · %dm",
		RedactPrintable(j.Title, MaxTitleRunes), j.Status, j.Turns, cost, (j.DurationSec+30)/60)
	if j.ReasoningEffort != "" {
		line += fmt.Sprintf(" · model %s · effort %s", Printable(j.Model, 64), j.ReasoningEffort)
	}
	if c := Containment(j); c != "" && (j.ScopeUnit == "" || j.ScopePending) {
		line += " · " + c // the weaker containment, or a scope stop still pending, is said on the line
	}
	note, _, _ := strings.Cut(j.Error, "; ")
	if note == processLimitReason || strings.HasPrefix(note, processLimitReason+" (job_tasks_max=") ||
		note == processLimitHitNote || strings.HasPrefix(note, processLimitHitNote+" ") {
		line += " · " + RedactPrintable(note, 120)
	}
	if strings.Contains(j.Error, ReasonSurvivors) {
		line += " · " + ReasonSurvivors
	}
	if strings.Contains(j.Error, ReviewChangedWarning) {
		line += " · " + ReviewChangedWarning
	}
	if strings.Contains(j.Error, NotLoggedInNote) {
		line += " · " + NotLoggedInNote
	}
	if n := prepareNote(j); n != "" {
		line += " · " + n
	}
	if n := acceptanceNote(j); n != "" {
		line += " · " + n
	}
	if affectedNote != "" {
		line += " · " + affectedNote
	}
	switch {
	case dirNote > 0 && j.DirPartial:
		line += " · job dir at least " + SizeText(j.DirBytes) + " (not fully measured)"
	case dirNote > 0 && j.DirBytes >= dirNote:
		line += " · job dir " + SizeText(j.DirBytes)
	}
	if n := OffContractNote(j.Error); n != "" {
		line += " · " + n
	}
	if j.CommitSkipped != "" {
		line += " · " + commitSkippedMark + commitSkipField(j.CommitSkipped)
	}
	if why, ok := autoContinuedFrom(j.PendingContext); ok && j.Attempt > 1 {
		line += fmt.Sprintf(" · auto-continued (attempt %d; %s", j.Attempt, why)
		if j.RunMode == store.RunFallback {
			line += "; fresh session"
		}
		line += ")"
	} else if j.Attempt > 1 {
		line += fmt.Sprintf(" · resumed (attempt %d", j.Attempt)
		if j.RunMode == store.RunFallback {
			line += ", fresh session"
		}
		line += ")"
	}
	if len(j.WaitFor) > 0 {
		line += " · serialized wait for " + strings.Join(j.WaitFor, ", ")
	}
	if j.Parent != "" {
		line += " · parent " + j.Parent + " (serialized stack)"
	}
	if j.MergeNote != "" {
		line += " · " + j.MergeNote
	}
	if j.Branch != "" {
		line += " · branch " + j.Branch
		if j.BranchNote != "" {
			line += " (" + j.BranchNote + ")"
		}
	} else if j.BranchNote != "" {
		line += " · " + j.BranchNote
	}
	if j.ControlJob != "" {
		line += " · control review " + Printable(j.ControlJob, 64) + " queued"
	} else if j.ControlNote != "" {
		line += " · " + Printable(j.ControlNote, 320)
	}
	if f := FixLoopBypass(j); f != "" {
		line += " · " + f
	}
	if suspicious != "" {
		line += " · " + suspicious
	}
	if uiNote != "" {
		line += " · " + uiNote
	}
	if j.OwnerWaits {
		line += " · " + OwnerWaitsMarker
	}
	return RedactText(line) // the title and the error come from the brief and the job
}

// SizeText is a byte count for people, in binary units ("512 B", "1.5 MB", "2.0 GB").
func SizeText(n int64) string {
	const unit = 1 << 10
	if n < unit {
		return fmt.Sprintf("%d B", n)
	}
	v, i := float64(n)/unit, 0
	for v >= unit && i < 3 {
		v /= unit
		i++
	}
	return fmt.Sprintf("%.1f %cB", v, "KMGT"[i])
}

// ReviewChangedWarning marks a review job whose worktree differed from its base when it ended: the
// guard refuses writes into it (--read-only), so this is the second layer (a program that wrote by
// itself, a script the job ran). It is appended to the job's error and shown on the job-done line.
const ReviewChangedWarning = "WARNING: review job changed the worktree"

// noteReviewChanges appends ReviewChangedWarning to a finished review job whose worktree has commits
// past the base, staged, unstaged or untracked (not ignored) changes, or whose prepared worktree is
// gone or inaccessible. Run after the skill links are removed (they are not the job's change). A codex
// research job is checked the same way: it is read-only in intent, and under codex_sandbox
// worktree-full-access no codex sandbox keeps it from writing.
func (m *Manager) noteReviewChanges(j *store.Job) {
	readOnly := j.Kind == "review" || (j.Runner == store.RunnerCodex && j.Kind == "research")
	if !readOnly || j.RepoPath == "" {
		return
	}
	work := filepath.Join(m.JobDir(j.ID), "work")
	if _, err := os.Stat(work); err != nil {
		// No worktree.json: prepare never created the worktree, so there is nothing to compare.
		if _, err := os.Stat(filepath.Join(m.JobDir(j.ID), "worktree.json")); err != nil {
			return
		}
		m.appendReviewNote(j, []string{"worktree missing or inaccessible"})
		return
	}
	var what []string
	head, err := git(work, "rev-parse", "HEAD")
	if err == nil {
		var base string
		if base, err = git(work, "rev-parse", "--verify", j.BaseCommit+"^{commit}"); err == nil && head != base {
			what = append(what, "HEAD moved from the base commit")
		}
	}
	if err == nil {
		var st string
		if st, err = gitLong(work, "status", "--porcelain", "--untracked-files=all"); err == nil && st != "" {
			what = append(what, fmt.Sprintf("%d changed or untracked paths", len(strings.Split(st, "\n"))))
		}
	}
	if err != nil {
		m.Log.Printf("job %s: review worktree check: %s", j.ID, RedactText(err.Error()))
		what = append(what, "worktree check failed")
	}
	if len(what) == 0 {
		return
	}
	m.appendReviewNote(j, what)
}

// appendReviewNote logs ReviewChangedWarning with what was found and appends it to the job's error.
func (m *Manager) appendReviewNote(j *store.Job, what []string) {
	note := ReviewChangedWarning + " (" + strings.Join(what, ", ") + ")"
	m.Log.Printf("job %s: %s", j.ID, note)
	if err := m.Store.AppendError(j.ID, note); err != nil {
		m.Log.Printf("job %s: record note: %v", j.ID, err)
	}
}

// Containment says how a launched job's processes were contained: "scope <unit>" (its own systemd user
// scope; "…, stop pending" while a failed stop is retried) or "session only" (the weaker fallback:
// cgroup_scope off, or auto without a working user manager). "" for a job that never launched.
func Containment(j *store.Job) string {
	switch {
	case j.ScopeUnit != "" && j.ScopePending:
		return "scope " + j.ScopeUnit + ", stop pending"
	case j.ScopeUnit != "":
		return "scope " + j.ScopeUnit
	case j.StartedAt == nil:
		return ""
	}
	return "session only"
}

// DoneLineFor is the job-done line as notify delivers it: a job whose cost was not reported but could be
// estimated from its tokens (its stats row) shows "cost $0.42 est." instead of "cost unknown".
func (m *Manager) DoneLineFor(j *store.Job) string {
	cost := ""
	if j.CostIsUnknown() {
		if st, err := m.Store.GetStats(j.ID); err == nil && st.CostSource == store.CostSourceEstimated {
			cost = "cost " + EstimatedCostText(st.CostUSD+st.CostEstimatedUSD)
		}
	}
	if j.Runner == store.RunnerCodex {
		cost = m.codexDoneCost(j, cost) // a codex job's token usage rides on the cost field
	}
	line := doneLine(j, m.Config().JobDirNoteBytes(), cost, m.suspiciousNote(j), m.uiEvidenceNote(j), m.affectedDoneNote(j))
	// A job on a task whose upstream stopped being done while it ran says so (autostart.go).
	if note := m.upstreamNote(j); note != "" {
		line += " · " + note
	}
	return line
}

// suspiciousFastEmpty is how fast a coder job may finish with no commits of its own before its
// job-done line flags it: under three minutes almost always means a brief or sandbox mismatch, not
// finished work (#132).
const suspiciousFastEmpty = 3 * time.Minute

// suspiciousNote marks a coder job that ended within suspiciousFastEmpty without one commit over
// its base: kind fix or general (CoderKinds), status succeeded or cancelled — the issue's
// «blocked», the ending a stopped job or a dropped milestone task gets — and a repository, with
// the merge check's finding that the head is still the base commit (no extra git call; without a
// finding there is no note, so a job without a worktree is never flagged on a guess). The minutes
// are the line's own rounded duration. "" for everything else: never for review or research jobs
// or a job without a repository, and a job that already failed needs no extra suspicion.
func (m *Manager) suspiciousNote(j *store.Job) string {
	if !slices.Contains(CoderKinds, j.Kind) ||
		(j.Status != store.StatusSucceeded && j.Status != store.StatusCancelled) ||
		time.Duration(j.DurationSec)*time.Second >= suspiciousFastEmpty ||
		j.RepoPath == "" {
		return ""
	}
	if no, ok := m.noCommitsOverBase(j); !ok || !no {
		return ""
	}
	return fmt.Sprintf("suspicious: no commits in %dm", (j.DurationSec+30)/60)
}

// checkMerge records the merge check of a job about to be notified (MergeNote) on its row and on j;
// a failure to record it is logged, the line then still carries it. Each delivery attempt checks
// again: the job's head or its branch may have moved since a failed one, and MergeNote's cache keeps
// a retry with neither moved from running merge-tree again. A new "" (the head reset to the base, or
// the worktree gone) is recorded too, so an earlier result is not sent.
func (m *Manager) checkMerge(j *store.Job) {
	note := m.MergeNote(j)
	if note == j.MergeNote {
		return
	}
	j.MergeNote = note
	if err := m.Store.SetMergeNote(j.ID, note); err != nil {
		m.Log.Printf("job %s: record merge check: %v", j.ID, err)
	}
}

// recoverResultBranches publishes the result branch of every ended job that has none recorded,
// stopped jobs included. Jobs without commits are skipped cheaply by publishResultBranch.
func (m *Manager) recoverResultBranches() error {
	jobs, err := m.Store.PendingResultBranch()
	if err != nil {
		return err
	}
	for _, j := range jobs {
		if err := m.publishResultBranch(j); err != nil {
			return err
		}
	}
	return nil
}

// notifyPending delivers job-done lines. A job is marked notified only after tmux accepted the
// line; a failing tmux keeps it pending and it is retried next tick (cleanup waits for a delivered
// notify, so the worktree is kept meanwhile). With no target configured, notify is off: the line is
// written to the log and the job is marked notified right away, so the 30-minute cleanup still runs.
func (m *Manager) notifyPending() error {
	// Recover a daemon crash between finishing a row and publishing its branch. This runs before
	// delivery (and cleanup), so both the notification and job_result carry the recorded outcome.
	// It is independent of notification: a stopped job is never notified but keeps its commits.
	if err := m.recoverResultBranches(); err != nil {
		return err
	}
	// A fix started from a review queues its control review now that its result branch is recorded,
	// and before its line is delivered, which names the review (#197 item 7).
	unrecorded, err := m.chainControlReviews()
	if err != nil {
		m.Log.Printf("control reviews: %v", err)
	}
	if unrecorded == nil && err != nil {
		// The pending list itself could not be read: a line delivered now could miss its review.
		return err
	}
	jobs, err := m.Store.PendingNotify()
	if err != nil {
		return err
	}
	// A fix whose control review could not be linked waits: the next tick links the same child by its
	// key, and only then does its line (which names the child) go out.
	deliver := jobs[:0]
	for _, j := range jobs {
		if unrecorded[j.ID] {
			continue
		}
		if isLandJudge(j) {
			// A landing owns notification for its internal judge.
			if err := m.Store.MarkNotified(j.ID, m.Now()); err != nil {
				return err
			}
			continue
		}
		deliver = append(deliver, j)
	}
	jobs = deliver
	if len(jobs) == 0 {
		return nil
	}
	t := m.Config().NotifyTmuxTarget
	if t == "" && !m.Config().Notify.enabled() {
		for _, j := range jobs {
			m.checkMerge(j)
			m.Log.Printf("notify off (notify_tmux_target not configured), marked notified: %s", m.DoneLineFor(j))
			// No tmux and no sink: a session without tmux fetches the line itself (sessiondelivery.go).
			if err := m.sessionLinesDue("", []*store.Job{j}); err != nil {
				return err
			}
			if j.OwnerWaits {
				if err := m.Store.BeginOwnerPending(j.ID, store.OwnerNotifyOff, m.Now()); err != nil {
					return err
				}
			}
			if err := m.Store.MarkNotified(j.ID, m.Now()); err != nil {
				return err
			}
			m.forgetMergeNote(j.ID)
		}
		return nil
	}
	for _, batch := range m.notifyBatches(jobs, m.Now()) {
		stalled, err := m.deliverDone(t, batch)
		if err != nil {
			return err
		}
		if stalled {
			// A stalled tmux (or lock holder) would cost every other line the same wait: the rest
			// are retried next tick, the tick goes on.
			break
		}
	}
	return nil
}

// maxCoalescedJobs caps how many jobs one coalesced job-done line names; more due at once (a backlog
// after a long tmux outage) go out as several lines, so a line stays a readable prompt.
const maxCoalescedJobs = 10

// notifyBatches splits the pending jobs (oldest finish first) into the lines this tick delivers, each
// a batch of jobs. With notify_coalesce_seconds 0 every job is a line of its own. Otherwise an
// owner-waits job is still a line of its own, delivered at once and first; the other jobs are held
// together (dueGroups) and, once due, go out as lines of at most maxCoalescedJobs jobs. Held jobs
// are only rows not marked notified: nothing of the window lives in memory, so a restarted daemon
// works it out again from the finish times.
func (m *Manager) notifyBatches(jobs []*store.Job, now time.Time) [][]*store.Job {
	c := m.Config()
	window := c.NotifyCoalesce()
	var out [][]*store.Job
	var held []*store.Job
	for _, j := range jobs {
		if window <= 0 || j.OwnerWaits {
			out = append(out, []*store.Job{j})
			continue
		}
		held = append(held, j)
	}
	for _, group := range dueGroups(held, now, window, c.NotifyCoalesceMax()) {
		for len(group) > maxCoalescedJobs {
			out, group = append(out, group[:maxCoalescedJobs]), group[maxCoalescedJobs:]
		}
		out = append(out, group)
	}
	return out
}

// dueGroups rebuilds the coalescing windows from the held jobs' finish times and returns the groups
// that are due now. Walking the jobs chronologically, a job joins the open group only if it finished
// inside that group's window (before the last member's finish plus window) and before maxWait from
// the group's first finish; otherwise the group closed earlier and is due, however late the next job
// arrived, so a later completion never revives an expired window. The last group is due once window
// has passed since its last finish or maxWait since its first. A row without a finish time is due at
// once, as a group of its own.
func dueGroups(held []*store.Job, now time.Time, window, maxWait time.Duration) [][]*store.Job {
	var out, timed [][]*store.Job
	var dated []*store.Job
	for _, j := range held {
		if j.FinishedAt == nil {
			out = append(out, []*store.Job{j})
			continue
		}
		dated = append(dated, j)
	}
	sort.SliceStable(dated, func(a, b int) bool { return dated[a].FinishedAt.Before(*dated[b].FinishedAt) })
	var cur []*store.Job
	for _, j := range dated {
		if len(cur) > 0 {
			first, last := *cur[0].FinishedAt, *cur[len(cur)-1].FinishedAt
			if !j.FinishedAt.Before(last.Add(window)) || !j.FinishedAt.Before(first.Add(maxWait)) {
				timed = append(timed, cur)
				cur = nil
			}
		}
		cur = append(cur, j)
	}
	if len(cur) > 0 {
		first, last := *cur[0].FinishedAt, *cur[len(cur)-1].FinishedAt
		if !now.Before(last.Add(window)) || !now.Before(first.Add(maxWait)) {
			timed = append(timed, cur)
		}
	}
	return append(out, timed...)
}

// deliverDone types one job-done line for batch: a single job's own line (DoneLineFor), or one
// coalesced line for several. Every job of the batch is marked notified only after tmux accepted the
// line; a failed delivery keeps all of them pending for the next tick. stalled reports a tmux
// timeout, after which the caller stops this tick's deliveries; err is a store failure.
func (m *Manager) deliverDone(target string, batch []*store.Job) (stalled bool, err error) {
	for _, j := range batch {
		// An owner-waits job's pending record exists before its line can reach the session, so an
		// owner_replied right after the line (before the mark below) has a record to clear.
		if j.OwnerWaits {
			if err := m.Store.BeginOwnerPending(j.ID, store.OwnerDelivering, m.Now()); err != nil {
				return false, err
			}
		}
		m.checkMerge(j)
	}
	// The line of each job is also due to the session that started it, when that session has no tmux
	// pane (sessiondelivery.go). What tmux types below is not changed by it.
	if err := m.sessionLinesDue(target, batch); err != nil {
		return false, err
	}
	line := m.DoneLineFor(batch[0])
	if len(batch) > 1 {
		line = m.coalescedLine(batch)
	}
	ref := WakeJobDone + ":" + strings.Join(batchRefs(batch), ",")
	if target == "" {
		// No tmux target: the sinks of config notify alone carry the line. It is queued for them
		// (notify_sink_outbox, keyed by ref) together with the mark notified, so the cleanup of the
		// batch proceeds whatever they answer; they run after the lifecycle lock is released
		// (deliverSinks). An owner-waits attempt stays delivering until they delivered it, and a
		// failed sink leaves it there. The idle note is a tmux matter and does not ride. The SLO
		// breach note rides, and its breaches are marked noted in that same transaction: a rejected
		// insert keeps them pending, so the next line carries them again.
		note, noted := m.sloNote()
		if note != "" {
			line += " · " + note
		}
		sink := m.sinkDelivery(ref, line, batch, true)
		if sink != nil {
			sink.Noted = noted
		}
		if err := m.Store.MarkNotifiedSinks(batchIDList(batch), m.Now(), nil, sink); err != nil {
			return false, err
		}
		m.recordWake(WakeJobDone, ref, batchMembers(batch), len(Printable(line, 0)))
		for _, j := range batch {
			m.forgetMergeNote(j.ID)
		}
		return false, nil
	}
	// An emptied queue adds its idle note to this same line (#165), never a line of its own. The note
	// is only a candidate here: its final check runs inside the tmux delivery, under the idle lock.
	note, epoch, retry := m.idleDelivery(batch)
	var rode bool
	var sent string
	err = m.withTmuxLock(func(ctx context.Context) error {
		return m.deliverVia(ctx, WakeJobDone, ref, batchMembers(batch), line, true,
			func(ctx context.Context, l string) (l2 string, err error) {
				defer func() { sent = l2 }()
				if err := m.waitPaneOutOfMode(ctx, target); err != nil {
					return "", err
				}
				if note == "" {
					return l, m.typeTmux(ctx, target, l)
				}
				var terr error
				rode, terr = m.typeLineWithNote(ctx, target, l, note, epoch)
				if rode {
					l += " · " + note
				}
				return l, terr
			})
	})
	if err != nil {
		m.Log.Printf("job %s: notify failed, retry next tick: %s", batchIDs(batch), RedactText(err.Error()))
		return errors.Is(err, errTmuxTimeout), nil
	}
	for _, j := range batch {
		if afterDoneLineSent != nil {
			afterDoneLineSent(j)
		}
	}
	// The acknowledgement of the line and the record of the note it carried are one transaction: if
	// either cannot be written, the line stays pending and is delivered again, instead of a delivered
	// note that nothing remembers. The mark comes from the delivery record saved before typing: a retry
	// of a delivery that may already have typed its note (tmux accepted it, the acknowledgement failed)
	// counts the note whatever the queue looks like now, never dropping its bookkeeping. One transaction
	// for the whole batch: a failure leaves every member pending, so the retry is the same line again
	// (the same delivery identity), never a smaller batch.
	var mark *store.IdleMark
	if rode || (retry && note != "") {
		mark = &store.IdleMark{Kind: store.IdleNote, Epoch: epoch}
	}
	// The sinks of config notify get the line tmux accepted, queued in the same transaction as its
	// acknowledgement (once per batch) and run after the lifecycle lock is released: they never hold
	// up or fail the session's own delivery.
	if err := m.Store.MarkNotifiedSinks(batchIDList(batch), m.Now(), mark, m.sinkDelivery(ref, sent, batch, false)); err != nil {
		return false, err
	}
	m.sessionLinesTmux(batch)
	for _, j := range batch {
		m.forgetMergeNote(j.ID)
	}
	return false, nil
}

// coalescedLine is the one job-done line for several jobs (#162): "[jobs:job-done] N jobs: " and then
// each job's own line without its "[jobs:job-done] job " prefix, joined by "; ". Every job keeps the
// fields of its own line, so nothing a single line says is lost.
func (m *Manager) coalescedLine(batch []*store.Job) string {
	parts := make([]string, 0, len(batch))
	for _, j := range batch {
		line := m.DoneLineFor(j)
		parts = append(parts, strings.TrimPrefix(line, doneLinePrefix))
	}
	return fmt.Sprintf("[jobs:job-done] %d jobs: %s", len(batch), strings.Join(parts, "; "))
}

// batchMembers are the ids of a delivery's jobs, sorted: the same batch gives the same identity
// whatever the order the store returned it in.
func batchMembers(batch []*store.Job) []string {
	ids := make([]string, 0, len(batch))
	for _, j := range batch {
		ids = append(ids, j.ID)
	}
	sort.Strings(ids)
	return ids
}

// batchRefs are the delivery identities of a batch's jobs, sorted by job id. A job's identity is its id,
// its attempt and when that attempt finished: a job delivered again after a resume (a new attempt, a
// new finish) is a new delivery, not the retry of the first.
func batchRefs(batch []*store.Job) []string {
	sorted := slices.Clone(batch)
	sort.SliceStable(sorted, func(a, b int) bool { return sorted[a].ID < sorted[b].ID })
	refs := make([]string, 0, len(sorted))
	for _, j := range sorted {
		ref := fmt.Sprintf("%s@%d", j.ID, j.Attempt)
		if j.FinishedAt != nil {
			ref += fmt.Sprintf(".%d", j.FinishedAt.Unix())
		}
		refs = append(refs, ref)
	}
	return refs
}

// batchIDList are the ids of a batch's jobs, in batch order.
func batchIDList(batch []*store.Job) []string {
	ids := make([]string, 0, len(batch))
	for _, j := range batch {
		ids = append(ids, j.ID)
	}
	return ids
}

// batchIDs names the jobs of a delivery for the log: "id" or "id1, id2, …".
func batchIDs(batch []*store.Job) string { return strings.Join(batchIDList(batch), ", ") }

// afterDoneLineSent, when set (tests only), runs after tmux accepted a job-done line and before the
// job is marked notified: the gap where the session may already act on the line.
var afterDoneLineSent func(j *store.Job)

// PaneModePoll is how often the target pane is asked whether it left its tmux mode; a variable so
// tests can shorten it.
var PaneModePoll = 200 * time.Millisecond

// paneInMode is what #{pane_in_mode} answers for a pane that is in one (copy-mode, view-mode).
const paneInMode = "1"

// waitPaneOutOfMode polls the target pane until it is out of any tmux mode. A pane in copy-mode
// swallows send-keys -l and still exits 0, so a line typed into it is lost with no error and the job
// is marked notified for a notification nobody ever saw. Waiting within ctx keeps the line for the
// next poll; a pane still in a mode at the deadline is an errTmuxTimeout, which the caller retries
// on its next tick. A tmux that cannot answer the format (an old one, a target that no longer
// exists) must not block delivery at all: it is typed as before.
func (m *Manager) waitPaneOutOfMode(ctx context.Context, target string) error {
	var seenInMode bool
	stuck := func() error {
		return fmt.Errorf("%w: pane %s did not leave its tmux mode within %s (pane_in_mode=%q)",
			errTmuxTimeout, target, TmuxDeliveryTimeout, paneInMode)
	}
	for {
		out, err := m.runTmuxOutput(ctx, "display-message", "-p", "-t", target, "#{pane_in_mode}")
		if err != nil {
			if !errors.Is(err, errTmuxTimeout) {
				return nil
			}
			// The deadline can land on a probe rather than on the wait below; a pane known to be in a
			// mode is reported as such, so the retried delivery says why it waits.
			if seenInMode {
				return stuck()
			}
			return err
		}
		if strings.TrimSpace(out) != paneInMode {
			return nil
		}
		seenInMode = true
		select {
		case <-ctx.Done():
			return stuck()
		case <-time.After(PaneModePoll):
		}
	}
}

// sendTmux types the sanitized line literally (-l) and then presses Enter as a separate key,
// on the configured tmux socket (-L) when there is one. Every tmux call is bound to ctx: on its
// end the call's process group is killed and errTmuxTimeout returned.
func (m *Manager) sendTmux(ctx context.Context, target, line string) error {
	if err := m.waitPaneOutOfMode(ctx, target); err != nil {
		return err
	}
	return m.typeTmux(ctx, target, line)
}

// typeTmux is the keystrokes of sendTmux: the sanitized line, then Enter, for a pane already out of
// its tmux mode.
func (m *Manager) typeTmux(ctx context.Context, target, line string) error {
	line = tmuxArgEscape(Printable(line, 0))
	if err := m.runTmux(ctx, "send-keys", "-t", target, "-l", line); err != nil {
		return fmt.Errorf("tmux send-keys: %w", err)
	}
	if err := m.runTmux(ctx, "send-keys", "-t", target, "Enter"); err != nil {
		return fmt.Errorf("tmux send-keys Enter: %w", err)
	}
	return nil
}

// tmuxArgEscape keeps a final ';' of an argument literal. tmux parses its command-line arguments
// for command separators (cmd-parse.y, cmd_parse_from_arguments) by the argument's final byte: one
// ending in ';' ends a command there, and how preceding backslashes are taken varies (tmux 3.4 types
// both "a\;" and "a\\;" as "a;"). So a line ending in ';' gets one trailing space, which keeps the
// final byte off ';' regardless of what precedes it. It runs after Printable, which would trim the
// space. A ';' anywhere else is literal already.
func tmuxArgEscape(s string) string {
	if strings.HasSuffix(s, ";") {
		return s + " "
	}
	return s
}

// runTmux runs one tmux command within ctx, in a process group of its own that is killed when ctx
// ends (WaitDelay bounds the wait for pipes a straggler may hold open).
func (m *Manager) runTmux(ctx context.Context, args ...string) error {
	_, err := m.runTmuxOutput(ctx, args...)
	return err
}

// runTmuxOutput is runTmux that returns the command's stdout.
func (m *Manager) runTmuxOutput(ctx context.Context, args ...string) (string, error) {
	cmd := exec.CommandContext(ctx, m.Config().tmuxBin(), m.Config().tmuxArgs(args...)...)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error { return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL) }
	cmd.WaitDelay = time.Second
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	err := cmd.Run()
	if err == nil {
		return stdout.String(), nil
	}
	if ctx.Err() != nil {
		return "", fmt.Errorf("%w (%v)", errTmuxTimeout, ctx.Err())
	}
	return "", fmt.Errorf("%w: %s", err, strings.TrimSpace(stderr.String()+stdout.String()))
}

// After cleanupBackoffAfter consecutive failed cleanups of a job, the next tries wait twice as long
// each time (one tick first), at most cleanupBackoffMax, and only the back-off itself is logged.
const (
	cleanupBackoffAfter = 3
	cleanupBackoffMax   = time.Hour
)

// errRepoGone is a cleanup refused because the job's repo_path no longer exists. Only the daemon's
// row names the repository (job-writable files are never used to find another one, #57), so such a
// cleanup cannot succeed: once the back-off reaches its cap the row is marked skipped for good.
var errRepoGone = errors.New("repo_path is gone")

// cleanupFail is a job's run of failed cleanups (in memory: a daemon restart retries at once).
type cleanupFail struct {
	n    int
	next time.Time // no retry before this
}

func (m *Manager) cleanupDue() error {
	jobs, err := m.Store.PendingCleanup()
	if err != nil {
		return err
	}
	now := m.Now()
	for id := range m.cleanupFails {
		if !slices.ContainsFunc(jobs, func(j *store.Job) bool { return j.ID == id }) {
			delete(m.cleanupFails, id) // cleaned, skipped, resumed or pruned meanwhile
		}
	}
	for _, j := range jobs {
		if j.NotifiedAt == nil || now.Sub(*j.NotifiedAt) < CleanupDelay {
			continue
		}
		if k := m.lifecycleHoldKind(j); k == holdScope || k == holdAdvisor {
			continue // processes of the job may still use the worktree; retried after the scope stop
		} // a live process group is refused by Cleanup itself: reported, with a backoff
		f := m.cleanupFails[j.ID]
		if now.Before(f.next) {
			continue // backing off
		}
		if err := m.Cleanup(j); err != nil {
			if err := m.cleanupFailed(j, f, now, err); err != nil {
				return err
			}
			continue
		}
		if f.n > 0 {
			delete(m.cleanupFails, j.ID)
			if f.n >= cleanupBackoffAfter {
				m.Log.Printf("job %s: cleanup succeeded after %d failed attempts", j.ID, f.n)
			}
		}
		if err := m.Store.MarkCleaned(j.ID, now); err != nil {
			return err
		}
	}
	return nil
}

// cleanupFailed records one more failed cleanup of job j (f is its run so far). The first
// cleanupBackoffAfter failures are logged and retried on the next tick; at that count the back-off
// is logged once, and later tries wait 2, 4, 8 … ticks (at most cleanupBackoffMax) and log nothing.
// A cleanup refused with errRepoGone whose wait has reached the cap is marked skipped (one log line):
// it is never retried and the job's folder is kept (prune leaves an uncleaned repo job alone).
func (m *Manager) cleanupFailed(j *store.Job, f cleanupFail, now time.Time, err error) error {
	f.n++
	msg := RedactText(err.Error())
	wait := time.Duration(0)
	if f.n >= cleanupBackoffAfter {
		wait = cleanupBackoffMax
		if k := f.n - cleanupBackoffAfter + 1; k < 16 {
			wait = min(TickInterval<<k, cleanupBackoffMax)
		}
		f.next = now.Add(wait)
	}
	if errors.Is(err, errRepoGone) && wait >= cleanupBackoffMax {
		if err := m.Store.MarkCleanupSkipped(j.ID, now); err != nil {
			return err
		}
		delete(m.cleanupFails, j.ID)
		m.Log.Printf("job %s: repo_path gone; cleanup skipped, remove manually (failed %d times, not retried, "+
			"worktree and job folder kept): %s", j.ID, f.n, msg)
		return nil
	}
	switch {
	case f.n < cleanupBackoffAfter:
		m.Log.Printf("job %s: cleanup failed (will retry, worktree kept): %s", j.ID, msg)
	case f.n == cleanupBackoffAfter:
		m.Log.Printf("job %s: cleanup failed (worktree kept): %s; failed %d times in a row, backing off "+
			"(retries up to every %s, not logged until it succeeds)", j.ID, msg, f.n, cleanupBackoffMax)
	}
	if m.cleanupFails == nil {
		m.cleanupFails = make(map[string]cleanupFail)
	}
	m.cleanupFails[j.ID] = f
	return nil
}

func samePath(a, b string) bool {
	ra, err1 := filepath.EvalSymlinks(a)
	rb, err2 := filepath.EvalSymlinks(b)
	if err1 != nil || err2 != nil {
		return filepath.Clean(a) == filepath.Clean(b)
	}
	return ra == rb
}

// under reports whether path (symlinks resolved) lies strictly inside dir (symlinks resolved).
func under(path, dir string) bool {
	rp, err1 := filepath.EvalSymlinks(path)
	rd, err2 := filepath.EvalSymlinks(dir)
	if err1 != nil || err2 != nil {
		return false
	}
	rel, err := filepath.Rel(rd, rp)
	return err == nil && rel != "." && !filepath.IsAbs(rel) && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}

// verifyWorktree proves that <jobdir>/work is the worktree this job created: registered in the
// source repo at that path, with its admin dir under <repo's common git dir>/worktrees/ and equal to
// the one recorded at creation, carrying this job's owner mark.
func (m *Manager) verifyWorktree(j *store.Job, work string) error {
	var info WorktreeInfo
	b, err := os.ReadFile(filepath.Join(m.JobDir(j.ID), "worktree.json"))
	if err != nil {
		return fmt.Errorf("worktree.json: %w", err)
	}
	if err := json.Unmarshal(b, &info); err != nil {
		return fmt.Errorf("worktree.json: %w", err)
	}
	if !samePath(info.Path, work) {
		return fmt.Errorf("worktree.json path %s is not %s", info.Path, work)
	}
	list, err := git(j.RepoPath, "worktree", "list", "--porcelain")
	if err != nil {
		return err
	}
	registered := false
	for _, line := range strings.Split(list, "\n") {
		if p, ok := strings.CutPrefix(line, "worktree "); ok && samePath(p, work) {
			registered = true
		}
	}
	if !registered {
		return fmt.Errorf("%s is not a registered worktree of %s", work, j.RepoPath)
	}
	gitDir, err := git(work, "rev-parse", "--absolute-git-dir")
	if err != nil {
		return err
	}
	common, err := git(j.RepoPath, "rev-parse", "--path-format=absolute", "--git-common-dir")
	if err != nil {
		return err
	}
	if !under(gitDir, filepath.Join(common, "worktrees")) {
		return fmt.Errorf("worktree admin dir %s is not under %s", gitDir, filepath.Join(common, "worktrees"))
	}
	if !samePath(gitDir, info.GitDir) {
		return fmt.Errorf("worktree admin dir %s differs from the one recorded at creation (%s)", gitDir, info.GitDir)
	}
	owner, err := os.ReadFile(filepath.Join(gitDir, worktreeOwnerFile))
	if err != nil || strings.TrimSpace(string(owner)) != j.ID {
		return fmt.Errorf("worktree %s does not carry this job's owner mark", work)
	}
	return nil
}

// Cleanup verifies that <jobdir>/work is this job's own worktree, then saves (without touching
// the index or the files): diffstat.txt, commits.patch (format-patch base..HEAD), staged.patch
// (index vs HEAD), uncommitted.patch (working tree vs HEAD), untracked.tar (untracked, not ignored
// files); sets refs/agent-jobs/jobs/<id> to the job's last commit; and only then removes the worktree.
// Any failure before removal keeps the worktree, so no work is lost silently.
// Restore: see the restore block in docs/ARCHITECTURE.md (empty patches are skipped).
func (m *Manager) Cleanup(j *store.Job) error {
	dir := m.JobDir(j.ID)
	work := filepath.Join(dir, "work")
	if j.RepoPath == "" {
		return nil // empty work dir, nothing to preserve; prune comes later
	}
	if hold := m.lifecycleHold(j); hold != "" {
		return fmt.Errorf("refusing to touch %s: %s", work, hold)
	}
	fi, err := os.Lstat(work)
	if os.IsNotExist(err) {
		return nil // already removed
	}
	if err != nil {
		return fmt.Errorf("refusing to touch %s: %w", work, err)
	}
	if !fi.IsDir() || fi.Mode()&os.ModeSymlink != 0 {
		return fmt.Errorf("refusing to touch %s: not a real directory (%s)", work, fi.Mode().Type())
	}
	// Fail closed: the repository comes only from the row, never from a job-writable file (#57).
	if _, err := os.Lstat(j.RepoPath); errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("refusing to touch %s: repo %s: %w", work, j.RepoPath, errRepoGone)
	}
	if err := m.verifyWorktree(j, work); err != nil {
		return fmt.Errorf("refusing to touch %s: %w", work, err)
	}
	m.removeSkills(j) // removed when the attempt ended; again here, so no link reaches a patch
	drivers, err := repoDrivers(work)
	if err != nil {
		return err
	}
	if len(drivers) > 0 {
		return m.keepWithDrivers(j, dir, work, drivers)
	}
	untracked, err := gitRaw(work, "ls-files", "--others", "--exclude-standard", "-z")
	if err != nil {
		return err
	}
	var files []string
	for _, f := range strings.Split(string(untracked), "\x00") {
		if f != "" {
			files = append(files, f)
		}
	}
	// --no-ext-diff --no-textconv: the job may have set diff.external / a textconv in the repo config.
	stat, err := gitLong(work, "diff", "--no-ext-diff", "--no-textconv", "--stat", j.BaseCommit)
	if err != nil {
		return err
	}
	if len(files) > 0 {
		stat += "\nuntracked (untracked.tar):\n " + strings.Join(files, "\n ")
	}
	if err := writeAtomic(filepath.Join(dir, "diffstat.txt"), []byte(stat+"\n")); err != nil {
		return err
	}
	for _, p := range []struct {
		file string
		args []string
	}{
		{"commits.patch", []string{"format-patch", "--no-ext-diff", "--no-textconv", j.BaseCommit + "..HEAD", "--stdout"}},
		{"staged.patch", []string{"diff", "--no-ext-diff", "--no-textconv", "--cached", "--binary", "HEAD"}},
		{"uncommitted.patch", []string{"diff", "--no-ext-diff", "--no-textconv", "--binary", "HEAD"}},
	} {
		out, err := gitRaw(work, p.args...)
		if err != nil {
			return err
		}
		if err := writeAtomic(filepath.Join(dir, p.file), out); err != nil {
			return err
		}
	}
	if err := writeTar(filepath.Join(dir, "untracked.tar"), work, files); err != nil {
		return fmt.Errorf("untracked.tar: %w", err)
	}
	head, err := git(work, "rev-parse", "HEAD")
	if err != nil {
		return err
	}
	if _, err := git(j.RepoPath, "update-ref", "refs/agent-jobs/jobs/"+j.ID, head); err != nil {
		return err
	}
	if _, err := gitLong(j.RepoPath, "worktree", "remove", "--force", work); err != nil {
		return err
	}
	m.Log.Printf("job %s: worktree removed, patches saved, ref refs/agent-jobs/jobs/%s -> %s", j.ID, j.ID, head)
	return nil
}

// driverKey reports a git config key that names a program git runs while diffing or reading the
// working tree: a filter driver (filter.<name>.clean/smudge/process), a diff driver command or textconv.
func driverKey(k string) bool {
	k = strings.ToLower(k)
	return strings.HasPrefix(k, "filter.") ||
		(strings.HasPrefix(k, "diff.") && (strings.HasSuffix(k, ".command") || strings.HasSuffix(k, ".textconv")))
}

// repoDrivers returns the driver keys (driverKey) in the repository-level config the job can write:
// the shared repo config (scope local) and the worktree's own config (scope worktree), includes
// followed (an included file reports the scope of the file that includes it). The daemon owner's
// global/system config (e.g. filter.lfs) is not the job's and does not count.
func repoDrivers(work string) ([]string, error) {
	out, err := gitRaw(work, repoDriversArgs...)
	if err != nil {
		return nil, err
	}
	return driverKeys(out), nil
}

// repoDriversArgs lists the config keys with their scopes for driverKeys.
var repoDriversArgs = []string{"config", "--list", "--show-scope", "--name-only", "--includes", "-z"}

// driverKeys returns the driver keys (driverKey) of scope local or worktree in the output of
// `git` repoDriversArgs.
func driverKeys(out []byte) []string {
	f := strings.Split(string(out), "\x00")
	var keys []string
	for i := 0; i+1 < len(f); i += 2 {
		scope, k := f[i], strings.TrimSpace(f[i+1])
		if (scope == "local" || scope == "worktree") && driverKey(k) && !slices.Contains(keys, k) {
			keys = append(keys, k)
		}
	}
	return keys
}

// keepWithDrivers is the cleanup of a job whose repository config names filter/diff drivers: any
// diff, format-patch or status would run them in the daemon, so no patch is made and the worktree is
// kept for a human to inspect. The job's last commit is still saved under refs/agent-jobs/jobs/<id>
// and the cleanup counts as done (it is not retried).
func (m *Manager) keepWithDrivers(j *store.Job, dir, work string, drivers []string) error {
	note := "cleanup skipped: the repository config names filter/diff drivers (" + strings.Join(drivers, ", ") +
		"); no patches were made, the worktree is kept: " + work
	if err := writeAtomic(filepath.Join(dir, "diffstat.txt"), []byte(note+"\n")); err != nil {
		return err
	}
	head, err := git(work, "rev-parse", "HEAD")
	if err != nil {
		return err
	}
	if _, err := git(j.RepoPath, "update-ref", "refs/agent-jobs/jobs/"+j.ID, head); err != nil {
		return err
	}
	m.Log.Printf("job %s: %s; ref refs/agent-jobs/jobs/%s -> %s", j.ID, note, j.ID, head)
	return nil
}

// writeTar archives files (paths relative to root) into dst: regular files and symlinks.
// Anything else (an embedded repository, a socket) fails the cleanup, so the worktree is kept.
func writeTar(dst, root string, files []string) error {
	tmp := dst + ".tmp"
	f, err := os.OpenFile(tmp, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	defer f.Close()
	tw := tar.NewWriter(f)
	for _, rel := range files {
		full := filepath.Join(root, rel)
		fi, err := os.Lstat(full)
		if err != nil {
			return err
		}
		link := ""
		switch {
		case fi.Mode().IsRegular():
		case fi.Mode()&os.ModeSymlink != 0:
			if link, err = os.Readlink(full); err != nil {
				return err
			}
		default:
			return fmt.Errorf("%s is not a regular file or symlink (%s)", rel, fi.Mode().Type())
		}
		hdr, err := tar.FileInfoHeader(fi, link)
		if err != nil {
			return err
		}
		hdr.Name = filepath.ToSlash(rel)
		if err := tw.WriteHeader(hdr); err != nil {
			return err
		}
		if fi.Mode().IsRegular() {
			src, err := os.Open(full)
			if err != nil {
				return err
			}
			_, err = io.Copy(tw, src)
			_ = src.Close()
			if err != nil {
				return err
			}
		}
	}
	if err := tw.Close(); err != nil {
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	return os.Rename(tmp, dst)
}

// gitRaw returns raw stdout (patches must not be trimmed), bounded by gitLongTimeout: Cleanup runs it
// under the lifecycle lock (#100).
func gitRaw(dir string, args ...string) ([]byte, error) {
	return gitBytes(gitLongTimeout, dir, daemonGitEnv(), args...)
}
