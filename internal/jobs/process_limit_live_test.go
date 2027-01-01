package jobs

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/qwwiwi/agent-jobs/internal/store"
)

func TestLiveJobProcessLimit(t *testing.T) {
	if os.Getenv("AGENT_JOBS_TEST_LIVE_PROCESS_LIMIT") != "1" {
		t.Skip("requires opt-in and a live systemd user manager with cgroup v2")
	}
	for _, mode := range []string{"runner exits", "runner recovers"} {
		t.Run(mode, func(t *testing.T) {
			m := scopedManager(t)
			m.Cfg.JobTasksMax = 48
			runner := filepath.Join(t.TempDir(), "runner")
			script := fmt.Sprintf(`#!/bin/bash
brief=$(cat)
while [[ ! -f ../release ]]; do sleep 0.1; done
if [[ $brief == *LIMIT_NEIGHBOR* ]]; then
  exec %q "$@" <<<"$brief"
fi
recurse() {
  if (( $1 > 0 )); then
    (recurse "$(($1 - 1))") &
    wait "$!"
  fi
}
# The depth is bounded even when the scope cap is missing.
recurse 64
if [[ $brief == *LIMIT_RECOVER* ]]; then
  while [[ ! -f ../recover ]]; do sleep 0.1; done
  exec %q "$@" <<<"$brief"
fi
exit 73
`, filepath.Join(fakeHelpr, "claude"), filepath.Join(fakeHelpr, "claude"))
			if err := os.WriteFile(runner, []byte(script), 0o700); err != nil {
				t.Fatal(err)
			}
			t.Setenv("AGENT_JOBS_CLAUDE_BIN", runner)
			brief := "LIMIT_RECURSE"
			if mode == "runner recovers" {
				brief += " LIMIT_RECOVER"
			}
			job := enqueue(t, m, brief, nil)
			neighbor := enqueue(t, m, "LIMIT_NEIGHBOR", nil)
			if err := m.Tick(); err != nil {
				t.Fatal(err)
			}
			job, neighbor = get(t, m, job.ID), get(t, m, neighbor.ID)
			if job.ScopeUnit == "" || neighbor.ScopeUnit == "" || job.ScopeUnit == neighbor.ScopeUnit {
				t.Fatalf("jobs need distinct scopes: %q, %q", job.ScopeUnit, neighbor.ScopeUnit)
			}
			var scope string
			waitFor(t, "wrapper scope", 10*time.Second, func() bool {
				cg, err := procCgroup(job.PID)
				if err != nil || filepath.Base(cg) != job.ScopeUnit {
					return false
				}
				scope = cg
				return true
			})
			if b, err := os.ReadFile(filepath.Join(cgroupRoot, scope, "pids.max")); err != nil || strings.TrimSpace(string(b)) != "48" {
				t.Fatalf("pids.max = %q, %v, want 48", b, err)
			}
			release := func(id string) {
				t.Helper()
				if err := os.WriteFile(filepath.Join(m.JobDir(id), "release"), nil, 0o600); err != nil {
					t.Fatal(err)
				}
			}
			release(job.ID)
			if mode == "runner recovers" {
				waitFor(t, "kernel denying a fork", 15*time.Second, func() bool {
					return readProcessLimit(scope) != nil
				})
				if err := m.Tick(); err != nil {
					t.Fatal(err)
				}
				if running := get(t, m, job.ID); running.Status != store.StatusRunning || !alive(job.PID) {
					t.Fatalf("job did not stay alive after a refused fork: %s %q", running.Status, running.Error)
				}
				if err := os.WriteFile(filepath.Join(m.JobDir(job.ID), "recover"), nil, 0o600); err != nil {
					t.Fatal(err)
				}
			}
			waitFor(t, "trusted wrapper completion", 20*time.Second, func() bool {
				_, ok := m.completedCode(job)
				return ok
			})
			waitFor(t, "wrapper exit before collection", 10*time.Second, func() bool {
				return gone(job.PID)
			})
			if err := m.Tick(); err != nil {
				t.Fatal(err)
			}
			done := get(t, m, job.ID)
			wantStatus, wantNote := store.StatusFailed, "killed: process limit (job_tasks_max=48)"
			if mode == "runner recovers" {
				wantStatus, wantNote = store.StatusSucceeded, "hit the process limit "
			}
			if line := m.DoneLineFor(done); done.Status != wantStatus || !strings.Contains(line, wantNote) || !strings.Contains(line, "(job_tasks_max=48)") {
				t.Fatalf("job: %s %q, line %s", done.Status, done.Error, line)
			}
			if state, _, err := scopeState(job.ScopeUnit); err != nil || state != "inactive" {
				t.Fatalf("job scope still active: %q, %v", state, err)
			}
			if pids, err := cgroupMembers(scope); len(pids) != 0 || err != nil && !os.IsNotExist(err) {
				t.Fatalf("job scope members after completion: %v, %v", pids, err)
			}
			if other := get(t, m, neighbor.ID); other.Status != store.StatusRunning || !alive(other.PID) {
				t.Fatalf("neighbor stopped with capped job: %s, pid %d", other.Status, other.PID)
			}
			release(neighbor.ID)
			waitFor(t, "neighbor completion", 15*time.Second, func() bool {
				_, ok := m.completedCode(neighbor)
				return ok
			})
			if err := m.Tick(); err != nil {
				t.Fatal(err)
			}
			if other := get(t, m, neighbor.ID); other.Status != store.StatusSucceeded {
				t.Fatalf("neighbor: %s %q", other.Status, other.Error)
			}
		})
	}
}
