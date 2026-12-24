package jobs

import (
	"context"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/qwwiwi/agent-jobs/internal/store"
)

// The non-blocking findings of the wake and auto-start review, on the daemon's automatic starts.

// A refusal that passes with time (a daily cap) is not final: nothing is written to the ledger and the
// start is tried again at every tick. A refusal that only a change of the plan lifts is recorded once,
// as before, and announced to the session that switched auto_start on, once.
func TestAutoStartTemporaryRefusalIsRetriedAPermanentOneIsAnnounced(t *testing.T) {
	m := newManager(t)
	cwd := t.TempDir()
	openSession(t, m, "s1", cwd)
	one := 1
	m.Cfg.CodexJobsPerDay = &one
	enqueue(t, m, "uses up the cap", codexStart("gpt-5.5"))
	repo := newRepo(t)
	gitT(t, repo, "branch", "feat")
	capped := planned("T1", "review it")
	capped.Kind, capped.Model = strp("review"), strp("gpt-5.5")
	gone := planned("T2", "do T2")
	gone.Repo, gone.Base = strp(repo), strp("feat")
	v := autoMilestone(t, m, true, capped, gone)
	if err := m.RecordMilestoneOrigin(v.ID, "s1", cwd); err != nil {
		t.Fatal(err)
	}
	gitT(t, repo, "branch", "-D", "feat")
	for i := 0; i < 3; i++ {
		tick(t, m)
	}
	rows := ledger(t, m, v.ID)
	if len(rows) != 1 || rows[0].TaskKey != "T2" || rows[0].JobID != "" {
		t.Fatalf("ledger after three ticks: %+v, want the one refusal of T2 and nothing of the capped T1", rows)
	}
	// The permanent refusal reaches the session, once.
	lines := claimLines(t, m, "s1", ViaHookWait)
	if len(lines) != 1 || !strings.HasPrefix(lines[0], autoStartLinePrefix) || !strings.Contains(lines[0], "T2") ||
		!strings.Contains(lines[0], "feat") || strings.Contains(lines[0], "T1") {
		t.Fatalf("the session was told %q, want one line about the refused T2", lines)
	}
	tick(t, m)
	if lines := claimLines(t, m, "s1", ViaHookWait); len(lines) != 0 {
		t.Fatalf("the refusal was announced again: %q", lines)
	}
	// The cap no longer holds: the capped task starts without anybody touching its plan.
	five := 5
	m.Cfg.CodexJobsPerDay = &five
	tick(t, m)
	oneJob(t, m, v.ID, "T1")
}

// The plan a refusal was made with includes the milestone's own repository and branch, which a task
// without its own falls back to: correcting them makes the refused task due again.
func TestAutoStartPlanCoversTheMilestoneRepoAndBranch(t *testing.T) {
	task := store.MilestoneTask{Key: "T1", Brief: "do T1", Kind: "fix"}
	ms := func(repo, branch string) *store.Milestone { return &store.Milestone{Repo: repo, Branch: branch} }
	plan := taskPlanID(ms("/r", "main"), task)
	if plan != taskPlanID(ms("/r", "main"), task) {
		t.Fatal("the plan id of one plan differs between two calls")
	}
	if plan == taskPlanID(ms("/r", "develop"), task) {
		t.Fatal("the milestone's branch is not part of the plan a refusal is tied to")
	}
	if plan == taskPlanID(ms("/other", "main"), task) {
		t.Fatal("the milestone's repository is not part of the plan a refusal is tied to")
	}
}

// The gate command runs without the lifecycle lock (a cancel does not wait for it), in a reduced
// environment, and a switch turned off while it runs is honoured in the same tick.
func TestAutoStartGateOutsideTheLockReducedEnvSwitchReadAgain(t *testing.T) {
	m := newManager(t)
	t.Setenv("REVIEW_SECRET_TOKEN", "do-not-leak")
	dir := t.TempDir()
	envFile, started := filepath.Join(dir, "env"), filepath.Join(dir, "started")
	m.Cfg.AutoStartGateCmd = "env > " + envFile + "; touch " + started + "; sleep 1"
	v := autoMilestone(t, m, true, planned("T1", "do T1"))
	done := make(chan error, 1)
	go func() { done <- m.Tick() }()
	waitFor(t, "the gate command to start", 10*time.Second, func() bool {
		_, err := os.Stat(started)
		return err == nil
	})
	// The lifecycle lock is free while the gate runs.
	begin := time.Now()
	unlock, err := m.lock()
	if err != nil {
		t.Fatal(err)
	}
	unlock()
	if d := time.Since(begin); d > 400*time.Millisecond {
		t.Fatalf("the lifecycle lock was held for %s while the gate command ran", d)
	}
	// The owner switches the milestone off while the gate still runs.
	off := false
	if _, err := m.SetMilestone(context.Background(), MilestoneSet{ID: v.ID, AutoStart: &off}); err != nil {
		t.Fatal(err)
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if n := len(taskJobs(t, m, v.ID, "T1")); n != 0 {
		t.Fatalf("%d jobs were queued after auto_start was switched off during the gate", n)
	}
	b, err := os.ReadFile(envFile)
	if err != nil {
		t.Fatal(err)
	}
	env := string(b)
	if strings.Contains(env, "REVIEW_SECRET_TOKEN") {
		t.Fatal("the gate command got a variable of the daemon that is not on its list")
	}
	for _, want := range []string{"PATH=", "HOME=", "AGENT_JOBS_AGENT=test"} {
		if !strings.Contains(env, want) {
			t.Fatalf("the gate command's environment lacks %s:\n%s", want, env)
		}
	}
}

// At its timeout the whole process tree of the gate command ends, also a child that left its process
// group and session.
func TestAutoStartGateTimeoutEndsTheWholeTree(t *testing.T) {
	if _, err := os.Stat("/proc/self/environ"); err != nil {
		t.Skip("no /proc: only the process group is ended here")
	}
	m := newManager(t)
	prev := autoStartGateTimeout
	autoStartGateTimeout = 400 * time.Millisecond
	t.Cleanup(func() { autoStartGateTimeout = prev })
	pidFile := filepath.Join(t.TempDir(), "pid")
	m.Cfg.AutoStartGateCmd = "setsid sh -c 'echo $$ > " + pidFile + "; exec sleep 60' & sleep 60"
	v := autoMilestone(t, m, true, planned("T1", "do T1"))
	tick(t, m)
	if held := tree(t, m, v.ID).AutoStartHeld; !strings.Contains(held, "timed out") {
		t.Fatalf("held reason: %q", held)
	}
	b, err := os.ReadFile(pidFile)
	if err != nil {
		t.Fatal(err)
	}
	pid, err := strconv.Atoi(strings.TrimSpace(string(b)))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = syscall.Kill(pid, syscall.SIGKILL) })
	waitFor(t, "the child that left the gate's process group to end", 5*time.Second, func() bool {
		p, err := procStatFull(pid)
		return err != nil || p.state == "Z"
	})
}

// Jobs the daemon queued by itself and that have not started are held while auto-start is switched off,
// on the milestone or in the config, and go on when it is on again. A job somebody started on a task
// by hand is not held.
func TestAutoStartQueuedJobsAreHeldWhenTheSwitchGoesOff(t *testing.T) {
	m := newManager(t)
	ctx := context.Background()
	release := holdLaunches(m)
	v := autoMilestone(t, m, true, planned("T1", "FAKE_SLEEP=5"), MilestoneTaskInput{Key: "T2", Title: "manual"})
	tick(t, m)
	auto := oneJob(t, m, v.ID, "T1")
	manual := enqueue(t, m, "FAKE_SLEEP=5", func(r *StartRequest) { r.Milestone, r.Task = v.ID, "T2" })
	off, on := false, true
	if _, err := m.SetMilestone(ctx, MilestoneSet{ID: v.ID, AutoStart: &off}); err != nil {
		t.Fatal(err)
	}
	release()
	tick(t, m)
	tick(t, m)
	if j := get(t, m, auto.ID); j.Status != store.StatusQueued {
		t.Fatalf("the auto-started job is %s with the milestone's auto_start off, want it held in the queue", j.Status)
	}
	if w := m.JobWaiting(ctx, get(t, m, auto.ID)); !strings.Contains(w, "auto_start") {
		t.Fatalf("job_status does not say why it waits: %q", w)
	}
	if j := get(t, m, manual.ID); j.Status != store.StatusRunning {
		t.Fatalf("the job started by hand is %s, want it running", j.Status)
	}
	// On again on the milestone, off in the config: still held.
	if _, err := m.SetMilestone(ctx, MilestoneSet{ID: v.ID, AutoStart: &on}); err != nil {
		t.Fatal(err)
	}
	m.Cfg.AutoStart = &off
	tick(t, m)
	if j := get(t, m, auto.ID); j.Status != store.StatusQueued {
		t.Fatalf("the auto-started job is %s with the config's auto_start off", j.Status)
	}
	m.Cfg.AutoStart = nil
	tick(t, m)
	if j := get(t, m, auto.ID); j.Status != store.StatusRunning {
		t.Fatalf("the auto-started job is %s after auto_start was switched on again", j.Status)
	}
}

// Switching auto_start on from outside any session (a plain shell) does not take the milestone away
// from the session that owns it; with no owner yet, the shell's directory is recorded.
func TestAutoStartOriginIsKeptWhenSwitchedOnOutsideASession(t *testing.T) {
	m := newManager(t)
	cwd, shell := t.TempDir(), t.TempDir()
	v := autoMilestone(t, m, true, planned("T1", "do T1"))
	t.Setenv(SessionEnvVar, "")
	t.Setenv(projectDirEnvVar, shell)
	m.RecordMilestoneOriginFromEnv(v.ID)
	if session, dir, err := m.Store.MilestoneAutoOrigin(v.ID); err != nil || session != "" || dir != projectDir(shell) {
		t.Fatalf("origin from a shell with no owner yet: %q %q %v", session, dir, err)
	}
	if err := m.RecordMilestoneOrigin(v.ID, "s1", cwd); err != nil {
		t.Fatal(err)
	}
	m.RecordMilestoneOriginFromEnv(v.ID)
	if session, dir, err := m.Store.MilestoneAutoOrigin(v.ID); err != nil || session != "s1" || dir != projectDir(cwd) {
		t.Fatalf("origin after a switch from a plain shell: %q %q %v, want the session that owns it", session, dir, err)
	}
	t.Setenv(SessionEnvVar, "s2")
	m.RecordMilestoneOriginFromEnv(v.ID)
	if session, _, _ := m.Store.MilestoneAutoOrigin(v.ID); session != "s2" {
		t.Fatalf("origin after another session switched it on: %q", session)
	}
}
