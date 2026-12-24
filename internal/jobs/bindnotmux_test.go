package jobs

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/qwwiwi/agent-jobs/internal/store"
)

// finishedJob inserts a finished job without an outcome, so the pending-outcome block has something to say.
func finishedJob(t *testing.T, m *Manager, id string) {
	t.Helper()
	at := m.Now().Add(-time.Hour)
	if err := m.Store.Insert(&store.Job{ID: id, Agent: m.Agent, Title: "finished " + id, Kind: "fix", Brief: "b",
		Status: store.StatusSucceeded, Model: "sonnet", CreatedAt: at, FinishedAt: &at}); err != nil {
		t.Fatal(err)
	}
}

// emits reports whether the pending-outcome block is injected into sessionID now, and records it as delivered.
func emits(t *testing.T, m *Manager, sessionID string) bool {
	t.Helper()
	em, err := m.PendingOutcomeReminder(sessionID)
	if err != nil {
		t.Fatal(err)
	}
	if em == nil {
		return false
	}
	if err := em.Commit(); err != nil {
		t.Fatal(err)
	}
	return true
}

// Without tmux the plugin's SessionStart records the session by its session_id: no notify target, no
// pane and no orchestrator_dir are a normal state, not an error. Every recorded session is held, so two
// sessions in one project are both served.
func TestBindNoTmuxRecordsSession(t *testing.T) {
	m := newManager(t)
	cwd := t.TempDir()
	for _, id := range []string{"s1", "s2"} {
		transport, err := m.BindPluginSession(SessionStartInput{SessionID: id, Cwd: cwd}, "")
		if err != nil || transport != store.HookTransportHook {
			t.Fatalf("bind %s: transport %q, err %v", id, transport, err)
		}
	}
	for _, id := range []string{"s1", "s2"} {
		if holds, err := m.StopHookHolds(id); err != nil || !holds {
			t.Errorf("session %s is not held: %v %v", id, holds, err)
		}
		if serves, err := m.PluginServes(id); err != nil || !serves {
			t.Errorf("session %s is not served by the plugin: %v %v", id, serves, err)
		}
	}
	if holds, _ := m.StopHookHolds("never-started"); holds {
		t.Error("a session that never started is held")
	}
	if bound, _, err := m.Store.HookSession(); err != nil || bound != "" {
		t.Errorf("the tmux binding changed without tmux: %q %v", bound, err)
	}
}

// With an orchestrator_dir configured only a session inside it is recorded; one elsewhere is not an
// error either, it is just not served.
func TestBindNoTmuxOutsideOrchestratorDir(t *testing.T) {
	m := newManager(t)
	orch := t.TempDir()
	m.Cfg.OrchestratorDir = orch
	transport, err := m.BindPluginSession(SessionStartInput{SessionID: "out", Cwd: t.TempDir()}, "")
	if err != nil || transport != "" {
		t.Fatalf("outside orchestrator_dir: transport %q, err %v", transport, err)
	}
	if holds, _ := m.StopHookHolds("out"); holds {
		t.Error("a session outside orchestrator_dir is held")
	}
	transport, err = m.BindPluginSession(SessionStartInput{SessionID: "in", Cwd: orch}, "")
	if err != nil || transport != store.HookTransportHook {
		t.Fatalf("inside orchestrator_dir: transport %q, err %v", transport, err)
	}
}

// fakeTmuxPane makes the notify target resolve to pane %7.
func fakeTmuxPane(t *testing.T, m *Manager) string {
	t.Helper()
	orch := t.TempDir()
	bin := filepath.Join(t.TempDir(), "tmux")
	script := "#!/bin/sh\ncase \"$*\" in\n*display-message*-t\\ orch-session*) echo %7 ;;\n*) echo \"no such target\" >&2; exit 1 ;;\nesac\n"
	if err := os.WriteFile(bin, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("AGENT_JOBS_TMUX_BIN", bin)
	m.Cfg.NotifyTmuxTarget = "orch-session"
	m.Cfg.OrchestratorDir = orch
	return orch
}

// The tmux binding keeps its rules: `hook bind` outside tmux is still refused with the same words, and
// a plugin session in the notify pane is bound exactly as before (transport tmux). A plugin session in
// another pane, or outside tmux, is recorded by its session_id and leaves the tmux binding alone.
func TestBindNoTmuxKeepsTmuxBinding(t *testing.T) {
	m := newManager(t)
	orch := fakeTmuxPane(t, m)

	err := m.BindHookSession(SessionStartInput{SessionID: "legacy", Cwd: orch}, "")
	if err == nil || err.Error() != "bind refused: not inside tmux ($TMUX_PANE is not set)" {
		t.Fatalf("legacy bind outside tmux: %v", err)
	}
	if err := m.BindHookSession(SessionStartInput{SessionID: "legacy", Cwd: orch}, "%9"); err == nil ||
		!strings.Contains(err.Error(), "is not the notify pane %7") {
		t.Fatalf("legacy bind in another pane: %v", err)
	}

	transport, err := m.BindPluginSession(SessionStartInput{SessionID: "in-pane", Cwd: orch}, "%7")
	if err != nil || transport != store.HookTransportTmux {
		t.Fatalf("plugin bind in the notify pane: transport %q, err %v", transport, err)
	}
	if bound, _, _ := m.Store.HookSession(); bound != "in-pane" {
		t.Fatalf("the tmux binding is %q, want in-pane", bound)
	}
	for _, pane := range []string{"", "%9"} {
		id := "desktop" + pane
		transport, err := m.BindPluginSession(SessionStartInput{SessionID: id, Cwd: orch}, pane)
		if err != nil || transport != store.HookTransportHook {
			t.Fatalf("plugin bind with pane %q: transport %q, err %v", pane, transport, err)
		}
		if holds, _ := m.StopHookHolds(id); !holds {
			t.Errorf("session %s is not held", id)
		}
	}
	if bound, _, _ := m.Store.HookSession(); bound != "in-pane" {
		t.Errorf("a session outside the pane moved the tmux binding to %q", bound)
	}
	if holds, _ := m.StopHookHolds("in-pane"); !holds {
		t.Error("the tmux session is no longer held")
	}
}

// Each session without tmux has its own dedupe state: a prompt in a second session of the same project
// does not make the first one repeat its block. A compaction (SessionStart again, same session_id)
// starts a new context epoch for that session only, so its block comes once more.
func TestBindNoTmuxSessionsDedupeSeparately(t *testing.T) {
	m := newManager(t)
	cwd := t.TempDir()
	finishedJob(t, m, "j1")
	bind := func(id string) {
		t.Helper()
		if _, err := m.BindPluginSession(SessionStartInput{SessionID: id, Cwd: cwd}, ""); err != nil {
			t.Fatal(err)
		}
	}
	bind("s1")
	bind("s2")
	if !emits(t, m, "s1") || !emits(t, m, "s2") {
		t.Fatal("each session gets the block once")
	}
	if emits(t, m, "s1") || emits(t, m, "s2") || emits(t, m, "s1") {
		t.Fatal("an unchanged block came again after a prompt in the other session")
	}

	// Compaction of s1, more than the double-start window later.
	now := m.Now().Add(time.Minute)
	m.Now = func() time.Time { return now }
	bind("s1")
	if !emits(t, m, "s1") {
		t.Error("no block in s1 after its compaction")
	}
	if emits(t, m, "s2") {
		t.Error("the compaction of s1 repeated the block in s2")
	}
}

// A second SessionStart hook for the same session within moments (the same hook installed twice: by
// the plugin and in settings.json) does not start one more epoch, so the block is not printed twice.
func TestBindNoTmuxDoubleStartIsOneEpoch(t *testing.T) {
	m := newManager(t)
	orch := fakeTmuxPane(t, m)
	finishedJob(t, m, "j1")
	in := SessionStartInput{SessionID: "s1", Cwd: orch}
	if err := m.BindHookSession(in, "%7"); err != nil { // the hook from settings.json ran first
		t.Fatal(err)
	}
	if !emits(t, m, "s1") {
		t.Fatal("the settings hook did not get its block")
	}
	if _, err := m.BindPluginSession(in, "%7"); err != nil {
		t.Fatal(err)
	}
	if emits(t, m, "s1") {
		t.Error("the plugin's SessionStart hook printed the block a second time")
	}
}

// SessionEnd closes the record: the session is no longer held. Starting it again (a resume with the
// same session_id) reopens it. /clear ends one session_id and starts another.
func TestBindNoTmuxSessionEndAndResume(t *testing.T) {
	m := newManager(t)
	cwd := t.TempDir()
	in := SessionStartInput{SessionID: "s1", Cwd: cwd}
	if _, err := m.BindPluginSession(in, ""); err != nil {
		t.Fatal(err)
	}
	if err := m.EndPluginSession("s1"); err != nil {
		t.Fatal(err)
	}
	if holds, _ := m.StopHookHolds("s1"); holds {
		t.Fatal("an ended session is still held")
	}
	if err := m.EndPluginSession("unknown"); err != nil {
		t.Fatalf("ending an unknown session: %v", err)
	}
	if _, err := m.BindPluginSession(in, ""); err != nil {
		t.Fatal(err)
	}
	if holds, _ := m.StopHookHolds("s1"); !holds {
		t.Fatal("a resumed session is not held")
	}
	// /clear: the old id ends, a new one starts.
	if err := m.EndPluginSession("s1"); err != nil {
		t.Fatal(err)
	}
	if _, err := m.BindPluginSession(SessionStartInput{SessionID: "s1-cleared", Cwd: cwd}, ""); err != nil {
		t.Fatal(err)
	}
	old, _ := m.StopHookHolds("s1")
	fresh, _ := m.StopHookHolds("s1-cleared")
	if old || !fresh {
		t.Errorf("after /clear: old held %v, new held %v", old, fresh)
	}
}

// Records of sessions that never sent SessionEnd do not pile up: a bind drops those older than 30 days,
// with their dedupe state.
func TestBindNoTmuxPrunesOldSessions(t *testing.T) {
	m := newManager(t)
	cwd := t.TempDir()
	finishedJob(t, m, "j1")
	if _, err := m.BindPluginSession(SessionStartInput{SessionID: "old", Cwd: cwd}, ""); err != nil {
		t.Fatal(err)
	}
	if !emits(t, m, "old") {
		t.Fatal("no block")
	}
	state := m.sessionEmitPath("old")
	if _, err := os.Stat(state); err != nil {
		t.Fatalf("the session has no dedupe state of its own: %v", err)
	}
	now := m.Now().Add(31 * 24 * time.Hour)
	m.Now = func() time.Time { return now }
	if _, err := m.BindPluginSession(SessionStartInput{SessionID: "new", Cwd: cwd}, ""); err != nil {
		t.Fatal(err)
	}
	if rec, err := m.Store.HookSessionRecord("old"); err != nil || rec != nil {
		t.Errorf("the 31-day-old record is still there: %+v %v", rec, err)
	}
	for _, f := range []string{state, state + ".lock"} {
		if _, err := os.Stat(f); !os.IsNotExist(err) {
			t.Errorf("%s is left after the prune: %v", filepath.Base(f), err)
		}
	}
}

// A hook from settings.json that served this session a moment ago recorded its emission in the shared
// state file. The plugin's SessionStart hook, which gives the session its own state, takes that record
// along instead of printing the same block again.
func TestBindNoTmuxAdoptsSharedState(t *testing.T) {
	m := newManager(t)
	if err := m.StartHookEpoch("s1"); err != nil { // the settings hook: no record of the session yet
		t.Fatal(err)
	}
	if em := m.planHook("s1", "kind", "state-1"); em == nil {
		t.Fatal("the settings hook did not get its block")
	} else if err := em.Commit(); err != nil {
		t.Fatal(err)
	}
	if _, err := m.BindPluginSession(SessionStartInput{SessionID: "s1", Cwd: t.TempDir()}, ""); err != nil {
		t.Fatal(err)
	}
	if em := m.planHook("s1", "kind", "state-1"); em != nil {
		em.Release()
		t.Error("the plugin's hook printed the block the settings hook had just printed")
	}
	if em := m.planHook("s2", "kind", "state-1"); em == nil {
		t.Error("another session did not get the block")
	} else {
		em.Release()
	}
}

// The settings hook takes a session back only from the record it looked at: when the plugin's hook
// refreshed the record in between (both run side by side at a compaction), the fresh record stays and the
// settings hook yields.
func TestBindNoTmuxStaleRecordIsNotTakenFromAFreshBind(t *testing.T) {
	m := newManager(t)
	cwd := t.TempDir()
	old := m.Now().Add(-time.Hour)
	if err := m.Store.RecordHookSession("s1", store.HookTransportHook, cwd, old); err != nil {
		t.Fatal(err)
	}
	// The plugin's hook refreshes the record after the settings hook read the old one.
	if _, err := m.BindPluginSession(SessionStartInput{SessionID: "s1", Cwd: cwd}, ""); err != nil {
		t.Fatal(err)
	}
	if gone, err := m.Store.DeleteHookSessionBoundAt("s1", old); err != nil || gone {
		t.Fatalf("the fresh record was deleted through the stale one: %v %v", gone, err)
	}
	if holds, _ := m.StopHookHolds("s1"); !holds {
		t.Fatal("the session lost its record")
	}
	// An untouched stale record is taken back, and the settings hook then serves the session.
	if err := m.Store.RecordHookSession("s2", store.HookTransportHook, cwd, old); err != nil {
		t.Fatal(err)
	}
	if m.SettingsHookYields("s2", true) {
		t.Error("the settings hook yields to a plugin that did not start the session again")
	}
	if rec, _ := m.Store.HookSessionRecord("s2"); rec != nil {
		t.Error("the stale record is still there")
	}
}

// SessionEnd drops the session's dedupe state but leaves its lock file: a hook of the same session
// that still holds the lock and a later one must not both own it.
func TestBindNoTmuxSessionEndKeepsTheLockFile(t *testing.T) {
	m := newManager(t)
	finishedJob(t, m, "j1")
	if _, err := m.BindPluginSession(SessionStartInput{SessionID: "s1", Cwd: t.TempDir()}, ""); err != nil {
		t.Fatal(err)
	}
	if !emits(t, m, "s1") {
		t.Fatal("no block")
	}
	state := m.sessionEmitPath("s1")
	if err := m.EndPluginSession("s1"); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(state); !os.IsNotExist(err) {
		t.Errorf("the dedupe state is left after SessionEnd: %v", err)
	}
	if _, err := os.Stat(state + ".lock"); err != nil {
		t.Errorf("the lock file was removed at SessionEnd: %v", err)
	}
}
