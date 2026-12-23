package main

import (
	"os"
	"strings"
	"testing"

	"github.com/qwwiwi/agent-jobs/internal/jobs"
)

func TestWatcherChecklistRunNowCLI(t *testing.T) {
	t.Setenv(jobs.JobEnvVar, "synthetic-job")
	if err := os.Unsetenv(jobs.JobEnvVar); err != nil {
		t.Fatal(err)
	}
	t.Setenv("AGENT_JOBS_HOME", t.TempDir())
	writeAgentConfig(t, "test", map[string]any{"watcher": map[string]any{"enabled": true, "parts": []string{"audit"}}})
	args := []string{"run-now", "--agent", "test", "--part", "checklist"}

	lastResult := func() string {
		t.Helper()
		m, err := open("test")
		if err != nil {
			t.Fatal(err)
		}
		defer m.Close()
		p, err := m.Store.LastWatcherPass("checklist")
		if err != nil {
			t.Fatal(err)
		}
		if p == nil {
			return ""
		}
		return p.Result
	}

	out := captureStdout(t, func() error { return cmdWatcher(append(args, "--dry-run")) })
	if !strings.Contains(out, "Checklist dry run") || lastResult() != "" {
		t.Fatalf("dry run wrote a pass or produced unexpected output: %q", out)
	}
	out = captureStdout(t, func() error { return cmdWatcher(args) })
	if !strings.Contains(out, "Checklist pass") || lastResult() != "ok" {
		t.Fatalf("run-now did not record a successful pass: %q", out)
	}
	if err := os.Setenv(jobs.JobEnvVar, "synthetic-job"); err != nil {
		t.Fatal(err)
	}
	if err := cmdWatcher(args); err == nil || !strings.Contains(err.Error(), "inside a job") {
		t.Fatalf("run-now from inside a job: %v", err)
	}
}
