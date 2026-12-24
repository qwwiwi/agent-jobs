//go:build linux

package main

import (
	"os/exec"
	"strings"
	"testing"

	"github.com/qwwiwi/agent-jobs/internal/jobs"
)

// sessionHost starts a process that stands for the Claude Code process of session and records it.
func sessionHost(t *testing.T, m *jobs.Manager, session string) (kill func()) {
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
	start, ok := jobs.ProcessStartTime(c.Process.Pid)
	if !ok {
		t.Fatal("no start time of the host process")
	}
	if err := m.Store.SetHookSessionHost(session, c.Process.Pid, start); err != nil {
		t.Fatal(err)
	}
	return kill
}

// A background `agent-jobs wait` whose session died (its shell lives on) does not take the line and
// record it as shown to nobody: it ends, and the next session of the project gets the line.
func TestHookWaitBackgroundWaitEndsWhenTheSessionIsGone(t *testing.T) {
	fastWait(t)
	m := plainAgent(t)
	cwd := t.TempDir()
	bound(t, "s1", cwd)
	kill := sessionHost(t, m, "s1")
	id := jobOf(t, m, "s1", cwd, "outlives its session", false)
	ch := waitCmd("--session", "s1")
	stillWaiting(t, ch)
	kill()
	line := endJob(t, m, id)
	if r := result(t, ch); r.code != 0 || strings.Contains(r.out, id) {
		t.Fatalf("the wait of a dead session: %+v", r)
	}
	if rec, err := m.Store.SessionDelivery(id); err != nil || rec == nil || !rec.DeliveredAt.IsZero() {
		t.Fatalf("the line was recorded as shown: %+v, %v", rec, err)
	}
	_, out, _ := hookRun(pluginArgs("bind"), bindEvent("s2", cwd))
	if !strings.Contains(out, line) {
		t.Fatalf("the next session of the project did not get the line: %q", out)
	}
}

// A recorded host that is gone when the session's own Stop hook starts was never the session's process:
// the hook forgets it and waits and delivers as it always did.
func TestHookWaitHostGoneAtStartIsForgotten(t *testing.T) {
	fastWait(t)
	longWait(t)
	m := plainAgent(t)
	cwd := t.TempDir()
	bound(t, "s1", cwd)
	kill := sessionHost(t, m, "s1")
	kill()
	id := jobOf(t, m, "s1", cwd, "misidentified host", false)
	ch := waiting("s1")
	stillWaiting(t, ch)
	line := endJob(t, m, id)
	if r := result(t, ch); r.code != 2 || r.err != line+"\n" {
		t.Fatalf("the hook of a living session with a misidentified host: %+v", r)
	}
	if rec, err := m.Store.HookSessionRecord("s1"); err != nil || rec.HostPID != 0 || rec.Gone {
		t.Fatalf("the host was not forgotten: %+v, %v", rec, err)
	}
}
