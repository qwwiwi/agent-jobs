package jobs

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/qwwiwi/agent-jobs/internal/store"
)

// The daemon's automatic starts (G03): on every tick, before the queue is launched, each ready task of
// an open milestone with auto_start on that carries a brief is queued through the job_start path, once.
// Nothing is launched here: the start gate, max_running and max_parallel stay the only launch limits.
//
// Off switches: the milestone's own auto_start (off by default), config auto_start: false (off for every
// milestone), and a task without a brief, which stays manual. The owner's gate command (config
// auto_start_gate_cmd) holds a tick's starts when it does not exit 0.
//
// The ledger (store.AutoStart) makes a start happen once: its row and the job are inserted in one
// transaction, so two ticks, or a restarted daemon, never queue a second job for a task. A start the
// job_start checks refuse is recorded there too, with the reason, announced once, and not tried again
// until the task's plan changes. A refusal that passes with time (a daily cap, a database that did not
// answer: ErrTryLater) is not recorded: the start is tried again at the next tick.
//
// The gate command runs before the lifecycle lock is taken (autoStartGateStep), in a reduced environment
// (autoStartGateEnv), and both switches are read again after it. A job queued here that has not started
// is held while either switch is off (autoStartHolds).

// autoStartGateTimeout is the limit of the gate command of the automatic starts (config
// auto_start_gate_cmd); a variable so tests can shorten it.
var autoStartGateTimeout = 10 * time.Second

// autoStartLinePrefix starts the announcement line of the automatic starts.
const autoStartLinePrefix = "[jobs:auto-start] "

// maxAutoStartLineTasks bounds how many starts one announcement line names; more are counted.
const maxAutoStartLineTasks = 20

// autoStartConfigOff is what milestone_get shows as auto_start_held while the config switch is off.
const autoStartConfigOff = "automatic starts are off in the config (auto_start: false)"

// autoStartDue is one task the daemon is about to start.
type autoStartDue struct {
	ms   *store.Milestone
	task store.MilestoneTask
	ref  store.AutoStartRef
}

// taskPlanID identifies the plan of a task's job: a refused start is tried again only once it changed.
func taskPlanID(ms *store.Milestone, t store.MilestoneTask) string {
	// The milestone's own repository and branch belong to it: a task without its own falls back to them,
	// so correcting them makes a refused task due again.
	b, _ := json.Marshal([]any{t.Brief, t.Kind, t.Model, t.Complexity, t.Repo, t.Base, t.Paths, t.Skills, t.Sources, ms.Repo, ms.Branch})
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:8])
}

// upstreamNotDone lists the tasks above key, at any depth, that are neither done nor dropped, as "T1
// (failed)", in dependency order. Nothing is looked at above a dropped task or one that is not done.
func upstreamNotDone(tasks []store.MilestoneTask, st map[string]string, key string) []string {
	byKey := map[string]store.MilestoneTask{}
	for _, t := range tasks {
		byKey[t.Key] = t
	}
	var out []string
	seen := map[string]bool{key: true}
	var walk func(k string)
	walk = func(k string) {
		for _, d := range byKey[k].DependsOn {
			dt, ok := byKey[d]
			if !ok || seen[d] {
				continue
			}
			seen[d] = true
			switch {
			case dt.Dropped:
			case st[d] != TaskDone:
				out = append(out, fmt.Sprintf("%s (%s)", d, st[d]))
			default:
				walk(d)
			}
		}
	}
	walk(key)
	return out
}

// latestAutoStarts is the newest ledger row of each task (rows come with a task's generations ascending).
func latestAutoStarts(rows []store.AutoStart) map[string]store.AutoStart {
	out := map[string]store.AutoStart{}
	for _, r := range rows {
		out[r.TaskKey] = r
	}
	return out
}

// autoStartsDue lists the tasks of ms the daemon starts now: ready with every task above them done, no
// job yet, a brief, and no ledger row but a refusal made with another plan. A failed task, one in review
// and one that ever had a job are never started here.
func (m *Manager) autoStartsDue(ctx context.Context, ms *store.Milestone) ([]autoStartDue, error) {
	tasks, err := m.Store.MilestoneTasks(ctx, ms.ID)
	if err != nil {
		return nil, err
	}
	jobs, err := m.Store.MilestoneJobs(ctx, ms.ID)
	if err != nil {
		return nil, err
	}
	rows, err := m.Store.MilestoneAutoStarts(ctx, ms.ID)
	if err != nil {
		return nil, err
	}
	st, latest := TaskStatuses(tasks, jobs), latestAutoStarts(rows)
	var due []autoStartDue
	for _, t := range tasks {
		if t.Dropped || st[t.Key] != TaskReady || strings.TrimSpace(t.Brief) == "" ||
			slices.ContainsFunc(jobs, func(j *store.Job) bool { return j.TaskKey == t.Key }) ||
			len(upstreamNotDone(tasks, st, t.Key)) > 0 {
			continue
		}
		ref := store.AutoStartRef{Generation: 1, Plan: taskPlanID(ms, t)}
		if l, ok := latest[t.Key]; ok {
			if l.JobID != "" || l.Plan == ref.Plan {
				continue
			}
			ref.Generation = l.Generation + 1
		}
		due = append(due, autoStartDue{ms: ms, task: t, ref: ref})
	}
	return due, nil
}

// ErrTryLater marks a refusal of a start that passes with time and without a change of the plan: a
// daily cap. The daemon's automatic starts try such a start again instead of recording it as refused.
var ErrTryLater = errors.New("refused for now")

// laterError is an error that is ErrTryLater and reads as the error it wraps.
type laterError struct{ error }

func (laterError) Is(target error) bool { return target == ErrTryLater }
func (e laterError) Unwrap() error      { return e.error }

// autoGateResult is what the gate command said in one tick.
type autoGateResult struct {
	// ran is false when the command was not run: none is configured, or nothing was due.
	ran  bool
	hold string
}

// autoStart is the tick's step of the automatic starts (under the lifecycle lock, before launchQueued):
// it queues what is due, then delivers the announcement of what was queued or refused.
func (m *Manager) autoStart() error {
	err := m.queueAutoStarts()
	return errors.Join(err, m.announceAutoStarts())
}

// autoStartsNow lists what the daemon would start now: the due tasks of every open milestone with
// auto_start on, nothing while the switch of the configuration is off. Both switches are read at each call.
func (m *Manager) autoStartsNow(ctx context.Context) ([]autoStartDue, error) {
	if !m.Config().AutoStartOn() {
		return nil, nil
	}
	list, err := m.Store.ListMilestones(ctx, store.MilestoneFilter{Status: store.MilestoneOpen})
	if err != nil {
		return nil, err
	}
	var due []autoStartDue
	for _, ms := range list {
		if !ms.AutoStart {
			continue
		}
		d, err := m.autoStartsDue(ctx, ms)
		if err != nil {
			return nil, err
		}
		due = append(due, d...)
	}
	return due, nil
}

// autoStartGateStep runs the owner's gate command for this tick, before the lifecycle lock is taken
// (Tick): one run for the whole tick, and only when there is something to start. A slow command so
// holds up neither cancel nor a manual tick. What it said is used by queueAutoStarts, which reads both
// switches again: one turned off while the command ran is honoured in the same tick.
func (m *Manager) autoStartGateStep() {
	m.autoGate = autoGateResult{}
	cmd := strings.TrimSpace(m.Config().AutoStartGateCmd)
	if cmd == "" {
		return
	}
	due, err := m.autoStartsNow(context.Background())
	if err != nil || len(due) == 0 {
		return // an error is met again, and reported, under the lock
	}
	m.autoGate = autoGateResult{ran: true, hold: runAutoStartGate(cmd, m.StateDir, m.Agent)}
	// The configuration may have been edited while the command ran.
	m.RefreshDaemonConfig()
}

func (m *Manager) queueAutoStarts() error {
	ctx := context.Background()
	gate := m.autoGate
	m.autoGate = autoGateResult{}
	due, err := m.autoStartsNow(ctx)
	if err != nil {
		return err
	}
	hold := ""
	if strings.TrimSpace(m.Config().AutoStartGateCmd) != "" && len(due) > 0 {
		if !gate.ran {
			// Something became due after the gate step of this tick: it waits for the next tick's gate.
			return nil
		}
		if hold = gate.hold; hold != "" {
			m.Log.Printf("auto start: %d tasks held this tick: %s", len(due), hold)
		}
	}
	if err := m.setAutoStartHold(ctx, hold); err != nil {
		return err
	}
	if hold != "" {
		return nil
	}
	later := map[string]string{}
	for _, d := range due {
		key := fmt.Sprintf("%d/%s", d.ms.ID, d.task.Key)
		j, err := m.enqueueAutoStart(d)
		switch {
		case err == nil:
			m.Log.Printf("auto start: milestone %d task %s -> job %s", d.ms.ID, d.task.Key, j.ID)
			// A waiter of the session the job belongs to (enqueueAutoStart) looks again.
			m.touchSessionWake()
		case errors.Is(err, store.ErrAutoStartExists):
			// Started meanwhile (another tick, or a job_start on the task): nothing to do.
		case errors.Is(err, ErrTryLater) || store.IsDBError(err):
			// Refused for now (a daily cap, a database that did not answer): nothing is recorded and the
			// next tick tries again. Logged when the reason changes, not at every tick.
			reason := RedactPrintable(err.Error(), 300)
			later[key] = reason
			if m.autoStartLater[key] != reason {
				m.Log.Printf("auto start: milestone %d task %s refused for now, tried again at every tick: %s", d.ms.ID, d.task.Key, reason)
			}
		default:
			// Refused by the job_start checks: recorded once, with the reason, and announced
			// (announceAutoStarts); not tried again until the task's plan changes (autoStartsDue).
			reason := RedactPrintable(err.Error(), 300)
			m.Log.Printf("auto start: milestone %d task %s refused: %s", d.ms.ID, d.task.Key, reason)
			rerr := m.Store.RecordAutoStartRefusal(store.AutoStart{MilestoneID: d.ms.ID, TaskKey: d.task.Key,
				Generation: d.ref.Generation, Plan: d.ref.Plan, Error: reason}, m.Now())
			if rerr != nil && !errors.Is(rerr, store.ErrAutoStartExists) {
				return rerr
			}
		}
	}
	m.autoStartLater = later
	return nil
}

// enqueueAutoStart queues the job of one due task. The job is the session's that switched auto_start on
// (its job-done line wakes that session), and that origin is written in the transaction that inserts
// the job: a waiter that looks at any moment finds the task about to start or the job in flight. A
// milestone without a recorded session or directory gives none, as does a fault (ensureAutoOrigin
// looks again before the line is due).
func (m *Manager) enqueueAutoStart(d autoStartDue) (*store.Job, error) {
	if session, cwd, err := m.Store.MilestoneAutoOrigin(d.ms.ID); err != nil {
		m.logf("auto start: milestone %d task %s: session not recorded: %v", d.ms.ID, d.task.Key, err)
	} else if session != "" || cwd != "" {
		d.ref.Session, d.ref.Cwd = m.Store.ResolveSession(session), projectDir(cwd)
	}
	r := StartRequest{Milestone: d.ms.ID, Task: d.task.Key, autoStart: &d.ref}
	// Overlap admission applies to a fix/general job with a repository: such a start waits for the
	// jobs it overlaps instead of running next to them.
	if coderJob(d.task.Kind) && (d.task.Repo != "" || d.ms.Repo != "") {
		r.OnOverlap = "serialize"
	}
	return m.Enqueue(r)
}

// setAutoStartHold stores why the gate command holds the starts ("" = it does not), writing only a change.
func (m *Manager) setAutoStartHold(ctx context.Context, reason string) error {
	cur, err := m.Store.AutoStartHold(ctx)
	if err != nil || cur == reason {
		return err
	}
	return m.Store.SetAutoStartHold(reason, m.Now())
}

// autoStartHold names the auto-start switch that keeps the queued job j from being launched, "" when
// none does: a job the daemon itself queued, that has not started yet, waits while auto_start is off on
// its milestone or in the configuration, and goes on when it is on again. A job somebody started on a
// task, one that already ran (a requeue, a resume), and one the user resumed by hand before it ever ran
// (store ReleaseAutoStart) is not held.
func (m *Manager) autoStartHold(j *store.Job) string {
	if j.MilestoneID == 0 || j.Status != store.StatusQueued || j.Attempt > 0 {
		return ""
	}
	why := ""
	if !m.Config().AutoStartOn() {
		why = "auto_start is off in the config"
	} else if ms, err := m.Store.GetMilestone(context.Background(), j.MilestoneID); err != nil || ms == nil || ms.AutoStart {
		return ""
	} else {
		why = fmt.Sprintf("auto_start is off on milestone %d", j.MilestoneID)
	}
	if auto, err := m.Store.AutoStartedJob(j.ID); err != nil || !auto {
		return ""
	}
	return why
}

// autoStartHolds is autoStartHold as the waiting reason of the job itself.
func (m *Manager) autoStartHolds(j *store.Job) string {
	why := m.autoStartHold(j)
	if why == "" {
		return ""
	}
	return "queued by the daemon's auto-start and held: " + why + " (switch it on again, or job_cancel this job)"
}

// heldNote is what the waiting reason of a job that waits for dep adds to dep's status: "" unless dep
// is held by the auto-start switches. Without it the reason reads as if dep were about to start.
func (m *Manager) heldNote(dep *store.Job) string {
	why := m.autoStartHold(dep)
	if why == "" {
		return ""
	}
	return ", held: " + why + "; switch it on again, or job_cancel " + dep.ID
}

// autoStartGateEnvKeep are the variables of the daemon the gate command keeps. Everything else is
// dropped: the daemon's environment carries tokens a command of the owner's does not need to be handed.
// A command that needs one more reads it itself.
var autoStartGateEnvKeep = []string{"PATH", "HOME", "USER", "LOGNAME", "SHELL", "LANG", "LC_ALL", "TZ", "TMPDIR", "AGENT_JOBS_HOME"}

// autoStartGateMark is the variable that marks every process of one run of the gate command, so that
// its whole tree can be ended at the timeout, also a child that left the process group.
const autoStartGateMark = "AGENT_JOBS_AUTO_START_GATE"

// autoStartGateEnv is the gate command's environment: autoStartGateEnvKeep as the daemon has them,
// AGENT_JOBS_AGENT (the agent whose starts are gated) and the mark of this run.
func autoStartGateEnv(agent, mark string) []string {
	env := make([]string, 0, len(autoStartGateEnvKeep)+2)
	for _, k := range autoStartGateEnvKeep {
		if v, ok := os.LookupEnv(k); ok {
			env = append(env, k+"="+v)
		}
	}
	return append(env, "AGENT_JOBS_AGENT="+agent, autoStartGateMark+"="+mark)
}

// killMarked ends every process whose environment carries the mark of a gate run (Linux: /proc; where
// there is no /proc only the process group is ended, by the caller). It looks a few times: a process
// may fork while the others are being ended.
func killMarked(mark string) {
	want := []byte(autoStartGateMark + "=" + mark)
	for pass := 0; pass < 3; pass++ {
		entries, err := os.ReadDir(procRoot)
		if err != nil {
			return
		}
		found := false
		for _, e := range entries {
			pid, err := strconv.Atoi(e.Name())
			if err != nil || pid <= 1 || pid == os.Getpid() {
				continue
			}
			env, err := os.ReadFile(filepath.Join(procRoot, e.Name(), "environ"))
			if err != nil || !slices.ContainsFunc(bytes.Split(env, []byte{0}), func(kv []byte) bool { return bytes.Equal(kv, want) }) {
				continue
			}
			found = true
			_ = syscall.Kill(pid, syscall.SIGKILL)
		}
		if !found {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// runAutoStartGate runs the owner's gate command (sh -c, in dir, its own process group, no input, output
// dropped, the environment autoStartGateEnv) within autoStartGateTimeout: "" when it exited 0, else why
// the starts are held. At the timeout its process group and every process that carries its mark end.
func runAutoStartGate(cmd, dir, agent string) string {
	mark := newToken()
	c := exec.Command("/bin/sh", "-c", cmd)
	c.Dir = dir
	c.Env = autoStartGateEnv(agent, mark)
	c.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := c.Start(); err != nil {
		return "auto_start_gate_cmd could not be run: " + RedactPrintable(err.Error(), 200)
	}
	done := make(chan error, 1)
	go func() { done <- c.Wait() }()
	select {
	case err := <-done:
		if err == nil {
			return ""
		}
		var exit *exec.ExitError
		if errors.As(err, &exit) && exit.ExitCode() >= 0 {
			return fmt.Sprintf("auto_start_gate_cmd exited %d", exit.ExitCode())
		}
		return "auto_start_gate_cmd failed: " + RedactPrintable(err.Error(), 200)
	case <-time.After(autoStartGateTimeout):
		_ = syscall.Kill(-c.Process.Pid, syscall.SIGKILL)
		killMarked(mark)
		<-done
		return fmt.Sprintf("auto_start_gate_cmd timed out after %s", autoStartGateTimeout)
	}
}

// autoStartItem is one start in the announcement: "T2 -> job <id>", or for a refused start "T2 not
// started: <reason> (change the task's plan to try again)".
func autoStartItem(r store.AutoStart) string {
	if r.JobID != "" {
		return fmt.Sprintf("%s -> job %s", r.TaskKey, r.JobID)
	}
	return fmt.Sprintf("%s not started: %s (change the task's plan with milestone_set and the daemon tries again)", r.TaskKey, r.Error)
}

// autoStartRef names a ledger row in a sink's delivery key and in a session notice.
func autoStartRef(r store.AutoStart) string {
	if r.JobID != "" {
		return r.JobID
	}
	return fmt.Sprintf("refused-%d-%s-%d", r.MilestoneID, r.TaskKey, r.Generation)
}

// refusalsDue makes each refused start of rows due to the session that switched auto_start on for its
// milestone, as one line of its own, shown once like a job-done line (store SessionNoticeDue): without
// tmux nothing else tells that session why the chain stopped. A started job is not announced this way:
// its job-done line comes, and a wake for every start would be a turn without news. With a tmux target
// only a session without tmux is told so (hookOriginOf), as for a job-done line.
func (m *Manager) refusalsDue(target string, rows []store.AutoStart) error {
	due := false
	for _, r := range rows {
		if r.JobID != "" {
			continue
		}
		session, cwd, err := m.Store.MilestoneAutoOrigin(r.MilestoneID)
		if err != nil {
			return err
		}
		session = m.Store.ResolveSession(session)
		if (session == "" && cwd == "") || (target != "" && !m.hookOriginOf(session, cwd)) {
			continue
		}
		line := Printable(fmt.Sprintf("%smilestone %d: %s", autoStartLinePrefix, r.MilestoneID, autoStartItem(r)), 0)
		if err := m.Store.SessionNoticeDue("auto-start:"+autoStartRef(r), session, cwd, line, m.Now()); err != nil {
			return err
		}
		due = true
	}
	if due {
		m.touchSessionWake()
	}
	return nil
}

// autoStartLine is the announcement of the automatic starts in rows: "[jobs:auto-start] milestone 3: T2
// -> job <id>, T3 -> job <id>; milestone 4: T1 -> job <id>". Past maxAutoStartLineTasks it only counts.
func autoStartLine(rows []store.AutoStart) string {
	if len(rows) > maxAutoStartLineTasks {
		refused := 0
		for _, r := range rows {
			if r.JobID == "" {
				refused++
			}
		}
		if refused > 0 {
			return fmt.Sprintf("%s%d tasks started, %d not started (milestone_list tree=true shows why in auto_start_error)",
				autoStartLinePrefix, len(rows)-refused, refused)
		}
		return fmt.Sprintf("%s%d tasks started (milestone_list tree=true)", autoStartLinePrefix, len(rows))
	}
	var order []int64
	groups := map[int64][]string{}
	for _, r := range rows {
		if _, ok := groups[r.MilestoneID]; !ok {
			order = append(order, r.MilestoneID)
		}
		groups[r.MilestoneID] = append(groups[r.MilestoneID], autoStartItem(r))
	}
	parts := make([]string, 0, len(order))
	for _, id := range order {
		parts = append(parts, fmt.Sprintf("milestone %d: %s", id, strings.Join(groups[id], ", ")))
	}
	return autoStartLinePrefix + strings.Join(parts, "; ")
}

// announceAutoStarts delivers one line for all the automatic starts not announced yet, started and
// refused (so the starts of one tick are one line), the way a job-done line goes: typed into
// notify_tmux_target, and queued for the sinks of config notify in the transaction that marks the starts
// announced. A failed tmux delivery keeps them pending for the next tick; with neither a target nor a
// sink the line is only logged. A refused start is also made due to the session that switched
// auto_start on (refusalsDue).
func (m *Manager) announceAutoStarts() error {
	rows, err := m.Store.PendingAutoStartAnnouncements(context.Background())
	if err != nil || len(rows) == 0 {
		return err
	}
	line := autoStartLine(rows)
	cfg := m.Config()
	target := cfg.NotifyTmuxTarget
	if err := m.refusalsDue(target, rows); err != nil {
		return err
	}
	switch {
	case target != "":
		if err := m.sendTmuxLocked(target, line); err != nil {
			m.Log.Printf("auto start: notify failed, retry next tick: %s", RedactText(err.Error()))
			return nil
		}
	case !cfg.Notify.enabled():
		m.Log.Printf("notify off (notify_tmux_target not configured): %s", line)
	}
	var sink *store.SinkDelivery
	if cfg.Notify.enabled() {
		refs := make([]string, 0, len(rows))
		for _, r := range rows {
			refs = append(refs, autoStartRef(r))
		}
		slices.Sort(refs)
		sink = &store.SinkDelivery{Ref: "auto-start:" + strings.Join(refs, ","), Line: Printable(line, 0)}
	}
	return m.Store.MarkAutoStartsAnnounced(rows, m.Now(), sink)
}

// autoStartView fills the automatic-start part of a milestone's tree: why its starts are held, and per
// task why its start was refused (while the refusal stands: no job, the same plan). A milestone without
// auto_start is left alone and nothing of the ledger is read.
func (m *Manager) autoStartView(ctx context.Context, ms *store.Milestone, tasks []store.MilestoneTask, jobs []*store.Job, v *MilestoneView) error {
	if !ms.AutoStart {
		return nil
	}
	if ms.Status == store.MilestoneOpen {
		if !m.Config().AutoStartOn() {
			v.AutoStartHeld = autoStartConfigOff
		} else if hold, err := m.Store.AutoStartHold(ctx); err != nil {
			return err
		} else {
			v.AutoStartHeld = hold
		}
	}
	rows, err := m.Store.MilestoneAutoStarts(ctx, ms.ID)
	if err != nil {
		return err
	}
	latest := latestAutoStarts(rows)
	for i, t := range tasks {
		l, ok := latest[t.Key]
		if !ok || l.JobID != "" || l.Plan != taskPlanID(ms, t) ||
			slices.ContainsFunc(jobs, func(j *store.Job) bool { return j.TaskKey == t.Key }) {
			continue
		}
		v.Tasks[i].AutoStartError = l.Error
	}
	return nil
}

// upstreamNote is the note a job-done line of a job on a task carries when a task above it is not done
// (any more): "upstream T1 is no longer accepted (failed)". A job starts only below done tasks, so this
// is a dependency whose outcome was changed, or whose task got a new job, while this job ran. The job
// is not killed for it; the tasks below it are not started by the daemon until the upstream is done again.
func (m *Manager) upstreamNote(j *store.Job) string {
	if j.MilestoneID == 0 || j.TaskKey == "" {
		return ""
	}
	ctx := context.Background()
	tasks, err := m.Store.MilestoneTasks(ctx, j.MilestoneID)
	if err != nil {
		return ""
	}
	jobs, err := m.Store.MilestoneJobs(ctx, j.MilestoneID)
	if err != nil {
		return ""
	}
	up := upstreamNotDone(tasks, TaskStatuses(tasks, jobs), j.TaskKey)
	switch len(up) {
	case 0:
		return ""
	case 1:
		key, status, _ := strings.Cut(up[0], " ")
		return fmt.Sprintf("upstream %s is no longer accepted %s", key, status)
	}
	return "upstream " + strings.Join(up, ", ") + " are no longer accepted"
}
