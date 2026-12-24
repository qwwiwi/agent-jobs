//go:build linux

package jobs

import (
	"os"
	"os/exec"
	"strings"
	"testing"

	"github.com/qwwiwi/agent-jobs/internal/store"
)

// The host process of a session (the Claude Code process, as the plugin's SessionStart hook finds it in
// AGENT_JOBS_HOST_PID): what tells a crashed session from a living one, and a /clear from a new session.

// hostProc starts a process that stands for a session's host and records it as the host of session.
func hostProc(t *testing.T, m *Manager, session string) (kill func()) {
	t.Helper()
	c := exec.Command("sleep", "120")
	if err := c.Start(); err != nil {
		t.Fatal(err)
	}
	done := false
	kill = func() {
		if !done {
			done = true
			_ = c.Process.Kill()
			_, _ = c.Process.Wait()
		}
	}
	t.Cleanup(kill)
	start, ok := ProcessStartTime(c.Process.Pid)
	if !ok {
		t.Fatal("no start time of the host process")
	}
	if err := m.Store.SetHookSessionHost(session, c.Process.Pid, start); err != nil {
		t.Fatal(err)
	}
	return kill
}

func bindAs(t *testing.T, m *Manager, in SessionStartInput) {
	t.Helper()
	if transport, err := m.BindPluginSession(in, ""); err != nil || transport != store.HookTransportHook {
		t.Fatalf("bind %s: transport %q, %v", in.SessionID, transport, err)
	}
}

// The hook records a host only when it is certain: a living ancestor of the hook's own process.
func TestSessionHostIsRecordedOnlyWhenCertain(t *testing.T) {
	m := newManager(t)
	cwd := t.TempDir()
	stranger := exec.Command("sleep", "120")
	if err := stranger.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = stranger.Process.Kill(); _, _ = stranger.Process.Wait() })
	for name, tc := range map[string]struct {
		pid  int
		want bool
	}{
		"the parent":        {os.Getppid(), true},
		"not given":         {0, false},
		"init":              {1, false},
		"not an ancestor":   {stranger.Process.Pid, false},
		"no such process":   {1 << 22, false},
		"this process":      {os.Getpid(), false},
		"a negative number": {-5, false},
	} {
		bindAs(t, m, SessionStartInput{SessionID: "s", Cwd: cwd, HostPID: tc.pid})
		rec, err := m.Store.HookSessionRecord("s")
		if err != nil || rec == nil {
			t.Fatal(rec, err)
		}
		if got := rec.HostPID != 0 && rec.HostStart != ""; got != tc.want || (got && rec.HostPID != tc.pid) {
			t.Fatalf("%s: host recorded %v (%d %q), want %v", name, got, rec.HostPID, rec.HostStart, tc.want)
		}
	}
}

// A session that died without a SessionEnd (a kill, a reboot) no longer keeps its line: once its host
// process is gone the line goes to the next session of the project directory. A session whose host was
// not identified keeps the rule it had.
func TestSessionDeliveryCrashedSessionLineGoesToNextSession(t *testing.T) {
	m := newManager(t)
	cwd, cwd2 := t.TempDir(), t.TempDir()
	openSession(t, m, "crashed", cwd)
	crash := hostProc(t, m, "crashed")
	openSession(t, m, "unknown-host", cwd2)
	j := startedBy(t, m, "crashed", cwd, nil)
	j2 := startedBy(t, m, "unknown-host", cwd2, nil)
	crash()
	finishNow(t, m, j.ID)
	finishNow(t, m, j2.ID)
	openSession(t, m, "next", cwd)
	if lines := claimLines(t, m, "next", ViaSessionStart); len(lines) != 1 || !strings.Contains(lines[0], j.ID) {
		t.Fatalf("the next session of the project got %q, want the line of %s", lines, j.ID)
	}
	// The crashed session's record is not closed: should it live after all, its hooks still serve it.
	if st := waitState(t, m, "crashed"); !st.Serves {
		t.Fatal("the record of a session found gone was closed")
	}
	openSession(t, m, "next2", cwd2)
	if lines := claimLines(t, m, "next2", ViaSessionStart); len(lines) != 0 {
		t.Fatalf("a session without an identified host lost its line to another: %q", lines)
	}
	if lines := claimLines(t, m, "unknown-host", ViaPrompt); len(lines) != 1 {
		t.Fatalf("the session without an identified host got %q", lines)
	}
}

// A session whose recorded host is gone but which is evidently alive (its own hook runs) had its host
// misidentified: the host is forgotten and the session keeps its lines.
func TestSessionHostMisidentifiedIsForgotten(t *testing.T) {
	m := newManager(t)
	cwd := t.TempDir()
	openSession(t, m, "alive", cwd)
	kill := hostProc(t, m, "alive")
	kill()
	if st := waitState(t, m, "alive"); !st.HostGone {
		t.Fatal("a dead host is not reported")
	}
	if err := m.SessionProvedAlive("alive"); err != nil {
		t.Fatal(err)
	}
	rec, err := m.Store.HookSessionRecord("alive")
	if err != nil || rec.HostPID != 0 || rec.Gone {
		t.Fatalf("after the proof of life: %+v, %v", rec, err)
	}
	if st := waitState(t, m, "alive"); st.HostGone {
		t.Fatal("the host is still reported gone")
	}
}

// After /clear the new session id is the successor of the old one when both ran in one host process:
// the old session's lines and jobs are the new session's, another open session of the project does not
// take them, and the MCP server's stale id resolves to the new one. Where the host is not certain, or
// two sessions of one process were cleared together, the directory rule stays.
func TestSessionDeliveryClearFollowsTheHostProcess(t *testing.T) {
	m := newManager(t)
	cwd := t.TempDir()
	host := os.Getppid()
	bindAs(t, m, SessionStartInput{SessionID: "a", Cwd: cwd, HostPID: host, Source: "startup"})
	bindAs(t, m, SessionStartInput{SessionID: "b", Cwd: cwd})
	j := startedBy(t, m, "a", cwd, nil)
	if err := m.EndPluginSessionWith("a", "clear"); err != nil {
		t.Fatal(err)
	}
	bindAs(t, m, SessionStartInput{SessionID: "a2", Cwd: cwd, HostPID: host, Source: "clear"})
	// The job a started is a2's to wait for, not b's.
	if st := waitState(t, m, "a2"); len(st.InFlight) != 1 || st.InFlight[0] != j.ID {
		t.Fatalf("in flight of the session after /clear: %v", st.InFlight)
	}
	if st := waitState(t, m, "b"); len(st.InFlight) != 0 {
		t.Fatalf("the other session of the project waits for it: %v", st.InFlight)
	}
	// A job started through the MCP server, which still carries the old id.
	j2 := startedBy(t, m, "a", cwd, nil)
	if rec, err := m.Store.SessionDelivery(j2.ID); err != nil || rec.SessionID != "a2" {
		t.Fatalf("the stale id was recorded as %+v, %v", rec, err)
	}
	finishNow(t, m, j.ID)
	finishNow(t, m, j2.ID)
	if lines := claimLines(t, m, "b", ViaHookWait); len(lines) != 0 {
		t.Fatalf("the other session of the project took %q", lines)
	}
	if lines := claimLines(t, m, "a2", ViaHookWait); len(lines) != 2 {
		t.Fatalf("the session after /clear got %q, want both lines", lines)
	}

	// Two sessions of one process cleared together: which one a new id continues is not certain.
	bindAs(t, m, SessionStartInput{SessionID: "c", Cwd: cwd, HostPID: host})
	bindAs(t, m, SessionStartInput{SessionID: "d", Cwd: cwd, HostPID: host})
	for _, id := range []string{"c", "d"} {
		if err := m.EndPluginSessionWith(id, "clear"); err != nil {
			t.Fatal(err)
		}
	}
	bindAs(t, m, SessionStartInput{SessionID: "e", Cwd: cwd, HostPID: host, Source: "clear"})
	for _, id := range []string{"c", "d"} {
		if rec, err := m.Store.HookSessionRecord(id); err != nil || rec.Successor != "" {
			t.Fatalf("%s got a successor although two were cleared: %+v, %v", id, rec, err)
		}
	}
	// A session that starts without /clear continues nobody.
	bindAs(t, m, SessionStartInput{SessionID: "f", Cwd: cwd, HostPID: host})
	if err := m.EndPluginSessionWith("f", "clear"); err != nil {
		t.Fatal(err)
	}
	bindAs(t, m, SessionStartInput{SessionID: "g", Cwd: cwd, HostPID: host, Source: "startup"})
	if rec, err := m.Store.HookSessionRecord("f"); err != nil || rec.Successor != "" {
		t.Fatalf("a startup continued a cleared session: %+v, %v", rec, err)
	}
}

// The session's directory is the project directory Claude Code names, as for a job's origin: with a
// hook cwd below it, the line of a session that is gone still finds the project's next session.
func TestSessionDeliveryHookPrefersProjectDir(t *testing.T) {
	m := newManager(t)
	project := t.TempDir()
	sub := project + "/pkg"
	if err := os.Mkdir(sub, 0o755); err != nil {
		t.Fatal(err)
	}
	bindAs(t, m, SessionStartInput{SessionID: "old", Cwd: sub, ProjectDir: project})
	j := startedBy(t, m, "old", project, nil)
	if err := m.EndPluginSessionWith("old", "other"); err != nil {
		t.Fatal(err)
	}
	finishNow(t, m, j.ID)
	bindAs(t, m, SessionStartInput{SessionID: "new", Cwd: sub, ProjectDir: project})
	if lines := claimLines(t, m, "new", ViaSessionStart); len(lines) != 1 {
		t.Fatalf("the next session, started in a subdirectory, got %q", lines)
	}
}

// A host recorded from another pid namespace (a session in a container, the daemon outside) cannot be
// looked up here: it is never called gone. One of this namespace that does not exist is.
func TestSessionHostOfAnotherPidNamespaceIsNotCalledGone(t *testing.T) {
	const noSuchPid = 1 << 22
	if !sessionHostGone(noSuchPid, pidNamespace()+":12345") {
		t.Fatal("a process of this namespace that does not exist is not gone")
	}
	if !sessionHostGone(noSuchPid, "12345") {
		t.Fatal("a host recorded without a namespace that does not exist is not gone")
	}
	if sessionHostGone(noSuchPid, "pid:[1]:12345") {
		t.Fatal("a host of another pid namespace was called gone")
	}
	if start, ok := sessionHostOf(os.Getppid()); !ok || !strings.HasPrefix(start, pidNamespace()+":") || sessionHostGone(os.Getppid(), start) {
		t.Fatalf("the parent: %q %v", start, ok)
	}
}
