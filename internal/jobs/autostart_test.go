package jobs

import (
	"bytes"
	"context"
	"encoding/json"
	"log"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/qwwiwi/agent-jobs/internal/store"
)

// planned is a task with a plan of its own (brief, kind, model), waiting for the given tasks.
func planned(key, brief string, dependsOn ...string) MilestoneTaskInput {
	in := MilestoneTaskInput{Key: key, Title: "task " + key, Brief: strp(brief), Kind: strp("general"), Model: strp("sonnet")}
	if len(dependsOn) > 0 {
		in.DependsOn, in.DependsWhy = deps(dependsOn...), why(dependsOn...)
	}
	return in
}

func autoMilestone(t *testing.T, m *Manager, auto bool, tasks ...MilestoneTaskInput) *MilestoneView {
	t.Helper()
	v, err := m.CreateMilestone(context.Background(), MilestoneCreate{Title: "stage", AutoStart: auto, Tasks: tasks})
	if err != nil {
		t.Fatal(err)
	}
	return v
}

// taskJobs are the jobs of one task of a milestone, oldest first.
func taskJobs(t *testing.T, m *Manager, mid int64, key string) []*store.Job {
	t.Helper()
	all, err := m.Store.MilestoneJobs(context.Background(), mid)
	if err != nil {
		t.Fatal(err)
	}
	var out []*store.Job
	for _, j := range all {
		if j.TaskKey == key {
			out = append(out, j)
		}
	}
	return out
}

// oneJob is the only job of a task; the test fails when the task has none or several.
func oneJob(t *testing.T, m *Manager, mid int64, key string) *store.Job {
	t.Helper()
	js := taskJobs(t, m, mid, key)
	if len(js) != 1 {
		t.Fatalf("task %s has %d jobs, want 1", key, len(js))
	}
	return js[0]
}

// finishJob waits for the running job's wrapper to exit and collects it with a tick.
func finishJob(t *testing.T, m *Manager, id string) *store.Job {
	t.Helper()
	waitFor(t, "exit_code of "+id, 20*time.Second, func() bool {
		_, ok := readExitCode(m.JobDir(id))
		return ok
	})
	tick(t, m)
	return get(t, m, id)
}

func setOutcome(t *testing.T, m *Manager, id, outcome string) {
	t.Helper()
	if err := m.SetOutcome(id, outcome, ""); err != nil {
		t.Fatal(err)
	}
}

func ledger(t *testing.T, m *Manager, mid int64) []store.AutoStart {
	t.Helper()
	rows, err := m.Store.MilestoneAutoStarts(context.Background(), mid)
	if err != nil {
		t.Fatal(err)
	}
	return rows
}

// holdLaunches keeps queued jobs queued (no job slot) until the returned func is called.
func holdLaunches(m *Manager) (release func()) {
	prev, zero := m.Cfg.MaxRunning, 0
	m.Cfg.MaxRunning = &zero
	return func() { m.Cfg.MaxRunning = prev }
}

// G03b: with auto_start on, the daemon's tick starts every ready task that carries a brief, with the
// task's own plan and on_overlap serialize; a task without a brief stays manual; a blocked task waits
// for its dependency's accepted outcome. Without auto_start (the default) nothing starts by itself.
func TestAutoStartStartsReadyTasksWithABrief(t *testing.T) {
	m := newManager(t)
	off := autoMilestone(t, m, false, planned("T1", "do it"))
	on := autoMilestone(t, m, true,
		planned("T1", "do the first"),
		MilestoneTaskInput{Key: "T2", Title: "no brief"},
		planned("T3", "do the third", "T1"))
	tick(t, m)
	if n := len(taskJobs(t, m, off.ID, "T1")); n != 0 {
		t.Fatalf("a milestone without auto_start got %d jobs", n)
	}
	j := oneJob(t, m, on.ID, "T1")
	if j.Brief != "do the first" || j.Kind != "general" || j.Model != "sonnet" || j.Title != "task T1" {
		t.Fatalf("the job of T1: %+v", j)
	}
	if n := len(taskJobs(t, m, on.ID, "T2")) + len(taskJobs(t, m, on.ID, "T3")); n != 0 {
		t.Fatalf("a task without a brief or a blocked one was started: %d jobs", n)
	}
	// Succeeded is not accepted: the dependent still waits.
	if j = finishJob(t, m, j.ID); j.Status != store.StatusSucceeded {
		t.Fatalf("T1's job: %s %s", j.Status, j.Error)
	}
	tick(t, m)
	if n := len(taskJobs(t, m, on.ID, "T3")); n != 0 {
		t.Fatalf("T3 started before T1's outcome was accepted")
	}
	setOutcome(t, m, j.ID, OutcomeAccepted)
	tick(t, m)
	oneJob(t, m, on.ID, "T3")
	// Further ticks start nothing more: one job per task, T2 never.
	tick(t, m)
	tick(t, m)
	oneJob(t, m, on.ID, "T1")
	oneJob(t, m, on.ID, "T3")
	if n := len(taskJobs(t, m, on.ID, "T2")); n != 0 {
		t.Fatalf("the task without a brief got %d jobs", n)
	}
	if rows := ledger(t, m, on.ID); len(rows) != 2 {
		t.Fatalf("ledger: %+v", rows)
	}
	if rows := ledger(t, m, off.ID); len(rows) != 0 {
		t.Fatalf("ledger of the milestone without auto_start: %+v", rows)
	}
}

// Two daemons ticking at once, and a daemon restarted afterwards, start one job for a ready task.
func TestAutoStartTwoTicksAndARestartStartOneJob(t *testing.T) {
	m := newManager(t)
	m2, err := Open("test")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = m2.Close() })
	m2.SelfBin, m2.Log, m2.KillGrace = selfBin, m.Log, m.KillGrace
	v := autoMilestone(t, m, true, planned("T1", "FAKE_SLEEP=5"), planned("T2", "FAKE_SLEEP=5"))
	done := make(chan error, 6)
	for i := 0; i < 3; i++ {
		go func() { done <- m.Tick() }()
		go func() { done <- m2.Tick() }()
	}
	for i := 0; i < 6; i++ {
		if err := <-done; err != nil {
			t.Fatal(err)
		}
	}
	// The restarted daemon: a new manager on the same state.
	m3, err := Open("test")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = m3.Close() })
	m3.SelfBin, m3.Log, m3.KillGrace = selfBin, m.Log, m.KillGrace
	tick(t, m3)
	tick(t, m3)
	oneJob(t, m, v.ID, "T1")
	oneJob(t, m, v.ID, "T2")
	if rows := ledger(t, m, v.ID); len(rows) != 2 {
		t.Fatalf("ledger: %+v", rows)
	}
}

// A dependency that stops being accepted after the dependent was started: a queued dependent waits, a
// running one is not killed and its job-done line says so, and its own dependents do not start.
func TestAutoStartRejectedDependency(t *testing.T) {
	m := newManager(t)
	logf := notifyTo(t, m)
	v := autoMilestone(t, m, true, planned("T1", "do T1"), planned("T2", "FAKE_SLEEP=2", "T1"), planned("T3", "do T3", "T2"))
	tick(t, m)
	j1 := finishJob(t, m, oneJob(t, m, v.ID, "T1").ID)
	setOutcome(t, m, j1.ID, OutcomeAccepted)

	// T2 is queued by the daemon and held in the queue; T1 is rejected meanwhile.
	release := holdLaunches(m)
	tick(t, m)
	j2 := oneJob(t, m, v.ID, "T2")
	if j2.Status != store.StatusQueued {
		t.Fatalf("T2's job: %s", j2.Status)
	}
	setOutcome(t, m, j1.ID, OutcomeDiscarded)
	release()
	tick(t, m)
	if j2 = get(t, m, j2.ID); j2.Status != store.StatusQueued {
		t.Fatalf("the queued dependent of a rejected task is %s, want queued", j2.Status)
	}
	if w := taskOf(t, tree(t, m, v.ID), "T2").Waiting; !strings.Contains(w, "waiting for T1") {
		t.Fatalf("T2 waiting: %q", w)
	}

	// Accepted again, T2 runs; T1 is rejected while it runs.
	setOutcome(t, m, j1.ID, OutcomeAccepted)
	tick(t, m)
	if j2 = get(t, m, j2.ID); j2.Status != store.StatusRunning {
		t.Fatalf("T2's job: %s %s", j2.Status, j2.Error)
	}
	setOutcome(t, m, j1.ID, OutcomeDiscarded)
	if j2 = finishJob(t, m, j2.ID); j2.Status != store.StatusSucceeded {
		t.Fatalf("the running dependent of a rejected task: %s %s (it must not be killed)", j2.Status, j2.Error)
	}
	b, _ := os.ReadFile(logf)
	var doneLine string
	for _, l := range strings.Split(string(b), "\n") {
		if strings.Contains(l, "[jobs:job-done] job "+j2.ID) {
			doneLine = l
		}
	}
	if !strings.Contains(doneLine, "upstream T1 is no longer accepted") {
		t.Fatalf("T2's job-done line does not name the rejected upstream: %q\n%s", doneLine, b)
	}
	// T2 itself is accepted, yet T3 does not start while T1 above it is not done.
	setOutcome(t, m, j2.ID, OutcomeAccepted)
	tick(t, m)
	tick(t, m)
	if n := len(taskJobs(t, m, v.ID, "T3")); n != 0 {
		t.Fatalf("T3 started below a rejected T1: %d jobs", n)
	}
	setOutcome(t, m, j1.ID, OutcomeAccepted)
	tick(t, m)
	oneJob(t, m, v.ID, "T3")
}

// The off switches: the global config key, the milestone's own auto_start, a task without a brief.
func TestAutoStartKillSwitches(t *testing.T) {
	m := newManager(t)
	ctx := context.Background()
	v := autoMilestone(t, m, true, planned("T1", "do T1"), MilestoneTaskInput{Key: "T2", Title: "manual"})
	no := false
	m.Cfg.AutoStart = &no
	tick(t, m)
	tick(t, m)
	if n := len(taskJobs(t, m, v.ID, "T1")); n != 0 {
		t.Fatalf("config auto_start false: %d jobs started", n)
	}
	if held := tree(t, m, v.ID).AutoStartHeld; !strings.Contains(held, "auto_start") {
		t.Fatalf("milestone_get does not say the config holds the starts: %q", held)
	}
	if rows := ledger(t, m, v.ID); len(rows) != 0 {
		t.Fatalf("ledger with the config switch off: %+v", rows)
	}
	// The global switch back on, the milestone's own off.
	m.Cfg.AutoStart = nil
	if _, err := m.SetMilestone(ctx, MilestoneSet{ID: v.ID, AutoStart: &no}); err != nil {
		t.Fatal(err)
	}
	tick(t, m)
	if n := len(taskJobs(t, m, v.ID, "T1")); n != 0 {
		t.Fatalf("milestone auto_start false: %d jobs started", n)
	}
	yes := true
	if _, err := m.SetMilestone(ctx, MilestoneSet{ID: v.ID, AutoStart: &yes}); err != nil {
		t.Fatal(err)
	}
	tick(t, m)
	oneJob(t, m, v.ID, "T1")
	if n := len(taskJobs(t, m, v.ID, "T2")); n != 0 {
		t.Fatalf("a task without a brief was started: %d jobs", n)
	}
	if held := tree(t, m, v.ID).AutoStartHeld; held != "" {
		t.Fatalf("held with every switch on: %q", held)
	}
	// A closed milestone starts nothing.
	w := autoMilestone(t, m, true, planned("T1", "do T1"))
	if _, err := m.SetMilestone(ctx, MilestoneSet{ID: w.ID, Status: store.MilestoneDropped}); err != nil {
		t.Fatal(err)
	}
	tick(t, m)
	if n := len(taskJobs(t, m, w.ID, "T1")); n != 0 {
		t.Fatalf("a dropped milestone got %d jobs", n)
	}
}

// The limit tier gate (config auto_start_gate_cmd): exit 0 lets the starts through, anything else, a
// timeout too, holds them for the tick with a reason milestone_get shows. It runs once per tick, and
// only when there is something to start.
func TestAutoStartGateCommand(t *testing.T) {
	t.Run("yes: exit 0 starts the tasks, one run for the whole tick", func(t *testing.T) {
		m := newManager(t)
		runs := filepath.Join(t.TempDir(), "runs")
		m.Cfg.AutoStartGateCmd = "echo run >> " + runs
		v := autoMilestone(t, m, true, planned("T1", "do T1"), planned("T2", "do T2"))
		tick(t, m)
		oneJob(t, m, v.ID, "T1")
		oneJob(t, m, v.ID, "T2")
		if b, _ := os.ReadFile(runs); strings.Count(string(b), "run") != 1 {
			t.Fatalf("the gate command ran %d times for one tick with two starts", strings.Count(string(b), "run"))
		}
		tick(t, m) // nothing to start: the command is not run
		if b, _ := os.ReadFile(runs); strings.Count(string(b), "run") != 1 {
			t.Fatalf("the gate command ran with nothing to start: %q", b)
		}
	})
	t.Run("no: a non-zero exit holds the starts with a readable reason, a later yes releases them", func(t *testing.T) {
		m := newManager(t)
		m.Cfg.AutoStartGateCmd = "exit 3"
		v := autoMilestone(t, m, true, planned("T1", "do T1"))
		tick(t, m)
		tick(t, m)
		if n := len(taskJobs(t, m, v.ID, "T1")); n != 0 {
			t.Fatalf("the gate said no and %d jobs started", n)
		}
		if held := tree(t, m, v.ID).AutoStartHeld; !strings.Contains(held, "auto_start_gate_cmd") || !strings.Contains(held, "3") {
			t.Fatalf("held reason: %q", held)
		}
		if rows := ledger(t, m, v.ID); len(rows) != 0 {
			t.Fatalf("a held start left a ledger row: %+v", rows)
		}
		m.Cfg.AutoStartGateCmd = "exit 0"
		tick(t, m)
		oneJob(t, m, v.ID, "T1")
		if held := tree(t, m, v.ID).AutoStartHeld; held != "" {
			t.Fatalf("held after the gate said yes: %q", held)
		}
	})
	t.Run("timeout: a command past its limit is killed and holds the starts", func(t *testing.T) {
		m := newManager(t)
		prev := autoStartGateTimeout
		autoStartGateTimeout = 300 * time.Millisecond
		t.Cleanup(func() { autoStartGateTimeout = prev })
		m.Cfg.AutoStartGateCmd = "sleep 30"
		v := autoMilestone(t, m, true, planned("T1", "do T1"))
		start := time.Now()
		tick(t, m)
		if d := time.Since(start); d > 10*time.Second {
			t.Fatalf("the tick waited %s for a gate command limited to %s", d, autoStartGateTimeout)
		}
		if n := len(taskJobs(t, m, v.ID, "T1")); n != 0 {
			t.Fatalf("the gate timed out and %d jobs started", n)
		}
		if held := tree(t, m, v.ID).AutoStartHeld; !strings.Contains(held, "timed out") {
			t.Fatalf("held reason: %q", held)
		}
	})
}

// A start the job_start checks refuse marks the task as failed to start, once: later ticks do not try
// again and write nothing more. After the task's plan is changed it is tried again.
func TestAutoStartRefusedStartDoesNotLoop(t *testing.T) {
	m := newManager(t)
	ctx := context.Background()
	repo := newRepo(t)
	gitT(t, repo, "branch", "feat")
	task := planned("T1", "do T1")
	task.Repo, task.Base = strp(repo), strp("feat")
	v := autoMilestone(t, m, true, task, planned("T2", "do T2"))
	gitT(t, repo, "branch", "-D", "feat") // the planned base is gone when the daemon comes to start the task
	for i := 0; i < 3; i++ {
		tick(t, m)
	}
	if n := len(taskJobs(t, m, v.ID, "T1")); n != 0 {
		t.Fatalf("a refused start left %d jobs", n)
	}
	oneJob(t, m, v.ID, "T2") // the other task is not held up
	rows := ledger(t, m, v.ID)
	var refused []store.AutoStart
	for _, r := range rows {
		if r.TaskKey == "T1" {
			refused = append(refused, r)
		}
	}
	if len(refused) != 1 || refused[0].JobID != "" || !strings.Contains(refused[0].Error, "feat") {
		t.Fatalf("ledger of the refused task after three ticks: %+v", refused)
	}
	tv := taskOf(t, tree(t, m, v.ID), "T1")
	if !strings.Contains(tv.AutoStartError, "feat") || tv.Status != TaskReady {
		t.Fatalf("milestone_get of the refused task: status %s, auto_start_error %q", tv.Status, tv.AutoStartError)
	}
	// The plan changes: the next tick tries again and starts it.
	if _, err := m.SetMilestone(ctx, MilestoneSet{ID: v.ID, Tasks: []MilestoneTaskInput{{Key: "T1", Base: strp("main")}}}); err != nil {
		t.Fatal(err)
	}
	if e := taskOf(t, tree(t, m, v.ID), "T1").AutoStartError; e != "" {
		t.Fatalf("auto_start_error after the plan changed: %q", e)
	}
	tick(t, m)
	oneJob(t, m, v.ID, "T1")
	if e := taskOf(t, tree(t, m, v.ID), "T1").AutoStartError; e != "" {
		t.Fatalf("auto_start_error of a started task: %q", e)
	}
}

// One announcement line per tick names every automatic start of it, through the tmux delivery; it is
// not sent again.
func TestAutoStartAnnouncementIsOneLinePerTick(t *testing.T) {
	m := newManager(t)
	logf := notifyTo(t, m)
	v := autoMilestone(t, m, true, planned("T1", "FAKE_SLEEP=3"), planned("T2", "FAKE_SLEEP=3"))
	tick(t, m)
	j1, j2 := oneJob(t, m, v.ID, "T1"), oneJob(t, m, v.ID, "T2")
	announced := func() []string {
		b, _ := os.ReadFile(logf)
		var out []string
		for _, l := range strings.Split(string(b), "\n") {
			if strings.Contains(l, "[jobs:auto-start]") {
				out = append(out, l)
			}
		}
		return out
	}
	lines := announced()
	if len(lines) != 1 || !strings.Contains(lines[0], j1.ID) || !strings.Contains(lines[0], j2.ID) ||
		!strings.Contains(lines[0], "T1") || !strings.Contains(lines[0], "T2") {
		t.Fatalf("announcement lines: %q", lines)
	}
	tick(t, m)
	if again := announced(); len(again) != 1 {
		t.Fatalf("announced again: %q", again)
	}
	for _, r := range ledger(t, m, v.ID) {
		if r.AnnouncedAt == nil {
			t.Fatalf("ledger row not marked announced: %+v", r)
		}
	}
}

// End to end with the fake claude: a milestone over two repositories, T1 first, then T2 and T3 side by
// side, then T4, every job started by the daemon alone as the outcomes are accepted.
func TestAutoStartMilestoneDAGEndToEnd(t *testing.T) {
	m := newManager(t)
	ctx := context.Background()
	repoA, repoB := newRepo(t), newRepo(t)
	_, mainA, _ := milestoneRepo(repoA)
	_, mainB, _ := milestoneRepo(repoB)
	inB := planned("T3", "FAKE_SLEEP=2 third", "T1")
	inB.Repo = strp(repoB)
	v, err := m.CreateMilestone(ctx, MilestoneCreate{Title: "dag", Repo: repoA, AutoStart: true, Tasks: []MilestoneTaskInput{
		planned("T1", "first"), planned("T2", "FAKE_SLEEP=2 second", "T1"), inB, planned("T4", "last", "T2", "T3"),
	}})
	if err != nil {
		t.Fatal(err)
	}
	count := func() int {
		t.Helper()
		all, err := m.Store.MilestoneJobs(ctx, v.ID)
		if err != nil {
			t.Fatal(err)
		}
		return len(all)
	}

	tick(t, m)
	if count() != 1 {
		t.Fatalf("after the first tick: %d jobs, want T1 alone", count())
	}
	j1 := finishJob(t, m, oneJob(t, m, v.ID, "T1").ID)
	if j1.Status != store.StatusSucceeded || !samePath(j1.RepoPath, mainA) {
		t.Fatalf("T1's job: %s %s in %s", j1.Status, j1.Error, j1.RepoPath)
	}
	tick(t, m)
	if count() != 1 {
		t.Fatalf("T1 succeeded but is not accepted: %d jobs", count())
	}
	setOutcome(t, m, j1.ID, OutcomeAccepted)

	// T2 and T3 start in the same tick and run side by side, each in its own repository.
	tick(t, m)
	j2, j3 := oneJob(t, m, v.ID, "T2"), oneJob(t, m, v.ID, "T3")
	if j2.Status != store.StatusRunning || j3.Status != store.StatusRunning {
		t.Fatalf("T2 %s, T3 %s: want both running at once", j2.Status, j3.Status)
	}
	if j2.OnOverlap != "serialize" || j3.OnOverlap != "serialize" {
		t.Fatalf("on_overlap of T2 %q, T3 %q: want serialize", j2.OnOverlap, j3.OnOverlap)
	}
	if !samePath(j2.RepoPath, mainA) || !samePath(j3.RepoPath, mainB) {
		t.Fatalf("T2 in %s, T3 in %s; want %s and %s", j2.RepoPath, j3.RepoPath, mainA, mainB)
	}
	if count() != 3 {
		t.Fatalf("%d jobs while T2 and T3 run, want 3 (no T4)", count())
	}
	j2 = finishJob(t, m, j2.ID)
	j3 = finishJob(t, m, j3.ID)
	if j2.Status != store.StatusSucceeded || j3.Status != store.StatusSucceeded {
		t.Fatalf("T2 %s %s, T3 %s %s", j2.Status, j2.Error, j3.Status, j3.Error)
	}
	setOutcome(t, m, j2.ID, OutcomeAccepted)
	tick(t, m)
	if count() != 3 {
		t.Fatalf("T4 started with T3 not accepted: %d jobs", count())
	}
	setOutcome(t, m, j3.ID, OutcomeAccepted)
	tick(t, m)
	j4 := finishJob(t, m, oneJob(t, m, v.ID, "T4").ID)
	if j4.Status != store.StatusSucceeded || !samePath(j4.RepoPath, mainA) {
		t.Fatalf("T4's job: %s %s in %s", j4.Status, j4.Error, j4.RepoPath)
	}
	setOutcome(t, m, j4.ID, OutcomeAccepted)
	tick(t, m)
	if count() != 4 {
		t.Fatalf("%d jobs at the end, want 4", count())
	}
	wantStatuses(t, tree(t, m, v.ID), map[string]string{"T1": TaskDone, "T2": TaskDone, "T3": TaskDone, "T4": TaskDone})
	for _, r := range ledger(t, m, v.ID) {
		if r.JobID == "" || r.Error != "" {
			t.Fatalf("ledger row: %+v", r)
		}
	}
}

// The config switch auto_start is read again on the daemon's next tick; the gate command is not: a
// command that appears in the file after the daemon started is not run until a restart.
func TestAutoStartConfigSwitchIsHotGateCommandIsNot(t *testing.T) {
	m := newManager(t)
	m.WatchDaemonConfig()
	var logs bytes.Buffer
	m.Log = log.New(&logs, "", 0)
	v := autoMilestone(t, m, true, planned("T1", "do T1"))
	marker := filepath.Join(t.TempDir(), "ran")
	gate := "touch " + marker + "; exit 1"
	b, _ := json.Marshal(map[string]any{"auto_start": false, "auto_start_gate_cmd": gate})
	writeReloadConfig(t, m, string(b))
	tick(t, m)
	if n := len(taskJobs(t, m, v.ID, "T1")); n != 0 {
		t.Fatalf("auto_start false written to the config file: %d jobs started", n)
	}
	b, _ = json.Marshal(map[string]any{"auto_start_gate_cmd": gate})
	writeReloadConfig(t, m, string(b))
	tick(t, m)
	oneJob(t, m, v.ID, "T1")
	if _, err := os.Stat(marker); err == nil {
		t.Fatal("a gate command added to the config file after the daemon started was run without a restart")
	}
	if !strings.Contains(logs.String(), "changed key auto_start_gate_cmd requires daemon restart") {
		t.Fatalf("auto_start_gate_cmd is not reported as waiting for a restart: %s", logs.String())
	}
}

// F1 of the wake review: a job the daemon starts by itself belongs to the session that switched
// auto_start on. Without tmux that session is woken by each job's line, a ready task the daemon is about
// to start counts as in flight, so the chain T1 -> T2 -> T3 runs with nobody typing; when that session
// is gone the line goes to the next session of the same project directory.
func TestAutoStartJobWakesTheSessionThatSwitchedItOn(t *testing.T) {
	m := newManager(t)
	cwd := t.TempDir()
	openSession(t, m, "s1", cwd)
	v := autoMilestone(t, m, true, planned("T1", "one"), planned("T2", "two", "T1"), planned("T3", "three", "T2"))
	if err := m.RecordMilestoneOrigin(v.ID, "s1", cwd); err != nil {
		t.Fatal(err)
	}
	// Before the daemon's next tick the ready task already counts: a Stop hook that looks now waits.
	if st := waitState(t, m, "s1"); len(st.InFlight) != 1 || !strings.Contains(st.InFlight[0], "T1") {
		t.Fatalf("in flight before the first tick: %v, want the ready task T1", st.InFlight)
	}
	tick(t, m)
	j1 := oneJob(t, m, v.ID, "T1")
	if rec, err := m.Store.SessionDelivery(j1.ID); err != nil || rec == nil || rec.SessionID != "s1" || rec.Cwd != projectDir(cwd) {
		t.Fatalf("origin of the auto-started job: %+v, %v", rec, err)
	}
	if st := waitState(t, m, "s1"); len(st.InFlight) != 1 || st.InFlight[0] != j1.ID {
		t.Fatalf("in flight while T1 runs: %v", st.InFlight)
	}
	finishJob(t, m, j1.ID)
	if lines := claimLines(t, m, "s1", ViaHookWait); len(lines) != 1 || !strings.Contains(lines[0], j1.ID) {
		t.Fatalf("lines of s1 after T1: %q", lines)
	}
	// T1 ended and nobody accepted it yet: nothing is about to start, the session is not held.
	if st := waitState(t, m, "s1"); len(st.InFlight) != 0 {
		t.Fatalf("in flight before T1 is accepted: %v", st.InFlight)
	}
	// The session accepts T1 and ends its turn before the daemon ticks: T2 is about to start.
	setOutcome(t, m, j1.ID, OutcomeAccepted)
	if st := waitState(t, m, "s1"); len(st.InFlight) != 1 || !strings.Contains(st.InFlight[0], "T2") {
		t.Fatalf("in flight after T1 was accepted: %v, want the ready task T2", st.InFlight)
	}
	// Another session of another project is not held by it.
	other := t.TempDir()
	openSession(t, m, "other", other)
	if st := waitState(t, m, "other"); len(st.InFlight) != 0 {
		t.Fatalf("a session of another project waits for the milestone: %v", st.InFlight)
	}
	tick(t, m)
	j2 := oneJob(t, m, v.ID, "T2")
	// The session that switched auto_start on is gone: the next session of the project gets the line,
	// and is held by the task that is about to start.
	if err := m.EndPluginSession("s1"); err != nil {
		t.Fatal(err)
	}
	openSession(t, m, "s2", cwd)
	finishJob(t, m, j2.ID)
	if lines := claimLines(t, m, "s2", ViaSessionStart); len(lines) != 1 || !strings.Contains(lines[0], j2.ID) {
		t.Fatalf("lines of the next session of the project: %q", lines)
	}
	setOutcome(t, m, j2.ID, OutcomeAccepted)
	if st := waitState(t, m, "s2"); len(st.InFlight) != 1 || !strings.Contains(st.InFlight[0], "T3") {
		t.Fatalf("in flight of the next session: %v, want the ready task T3", st.InFlight)
	}
	// With the switch off nothing is about to start.
	off := false
	if _, err := m.SetMilestone(context.Background(), MilestoneSet{ID: v.ID, AutoStart: &off}); err != nil {
		t.Fatal(err)
	}
	if st := waitState(t, m, "s2"); len(st.InFlight) != 0 {
		t.Fatalf("in flight with auto_start off: %v", st.InFlight)
	}
}

// N1 of the control review: a waiter never sees a moment in which an auto-started task is neither
// "about to start" nor in flight. The job carries its origin from the transaction that inserts it, and
// "about to start" is read before the jobs: whenever the daemon queues the start, one of the two reads
// names it.
func TestAutoStartLeavesNoGapForAWaiter(t *testing.T) {
	m := newManager(t)
	cwd := t.TempDir()
	openSession(t, m, "s1", cwd)
	v := autoMilestone(t, m, true, planned("T1", "one"), planned("T2", "two"))
	if err := m.RecordMilestoneOrigin(v.ID, "s1", cwd); err != nil {
		t.Fatal(err)
	}
	queue := func(key string) *store.Job {
		t.Helper()
		due, err := m.autoStartsNow(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		for _, d := range due {
			if d.task.Key == key {
				j, err := m.enqueueAutoStart(d)
				if err != nil {
					t.Fatal(err)
				}
				return j
			}
		}
		t.Fatalf("task %s is not due", key)
		return nil
	}
	// The job is queued and nothing else has happened yet: it is the session's already.
	j1 := queue("T1")
	if rec, err := m.Store.SessionDelivery(j1.ID); err != nil || rec == nil || rec.SessionID != "s1" || rec.Cwd != projectDir(cwd) {
		t.Fatalf("origin right after the insert: %+v, %v", rec, err)
	}
	if st := waitState(t, m, "s1"); !slices.Contains(st.InFlight, j1.ID) {
		t.Fatalf("in flight right after the insert: %v, want %s", st.InFlight, j1.ID)
	}
	// The daemon queues T2 between the waiter's two reads: the waiter still sees it.
	var j2 *store.Job
	betweenWaitReads = func() { j2 = queue("T2") }
	t.Cleanup(func() { betweenWaitReads = func() {} })
	st := waitState(t, m, "s1")
	betweenWaitReads = func() {}
	if j2 == nil {
		t.Fatal("the step between the reads did not run")
	}
	if !slices.ContainsFunc(st.InFlight, func(s string) bool { return s == j2.ID || strings.Contains(s, "task T2 ") }) {
		t.Fatalf("T2 queued between the two reads: in flight %v, want T2 about to start or %s", st.InFlight, j2.ID)
	}
}

// N2 and N3 of the control review. A job the daemon queued is held while auto_start is off, and a job
// that waits for it says so. Once the user resumes the held job by hand it is the user's start: it is
// not held any more, also when it was stopped while still queued (attempt 0).
func TestAutoStartHoldEndsWithAManualResume(t *testing.T) {
	m := newManager(t)
	v := autoMilestone(t, m, true, planned("T1", "do T1"))
	release := holdLaunches(m)
	tick(t, m)
	release()
	j := oneJob(t, m, v.ID, "T1")
	off := false
	if _, err := m.SetMilestone(context.Background(), MilestoneSet{ID: v.ID, AutoStart: &off}); err != nil {
		t.Fatal(err)
	}
	tick(t, m)
	if j = get(t, m, j.ID); j.Status != store.StatusQueued || !strings.Contains(m.JobWaiting(context.Background(), j), "held: auto_start is off on milestone") {
		t.Fatalf("with auto_start off: %s, waiting %q", j.Status, m.JobWaiting(context.Background(), j))
	}
	// A job serialized behind the held one names the hold, not only "queued".
	behind := enqueue(t, m, "manual", nil)
	behind.WaitFor = []string{j.ID}
	if w := m.JobWaiting(context.Background(), behind); !strings.Contains(w, j.ID+" (queued, held: auto_start is off on milestone") {
		t.Fatalf("the job behind the held one waits for: %q", w)
	}
	if err := m.Cancel(behind.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := m.Stop(j.ID, "not yet"); err != nil {
		t.Fatal(err)
	}
	j, err := m.Resume(j.ID, "go on", Limits{})
	if err != nil {
		t.Fatal(err)
	}
	if j.Status != store.StatusQueued || j.Attempt != 0 {
		t.Fatalf("resumed: %s attempt %d, want queued at attempt 0", j.Status, j.Attempt)
	}
	if w := m.JobWaiting(context.Background(), j); strings.Contains(w, "held") {
		t.Fatalf("a job resumed by hand is still held: %q", w)
	}
	tick(t, m)
	if j = get(t, m, j.ID); j.Status == store.StatusQueued {
		t.Fatalf("a job resumed by hand did not start: waiting %q", m.JobWaiting(context.Background(), j))
	}
	finishJob(t, m, j.ID)
}
