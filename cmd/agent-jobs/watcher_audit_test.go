package main

import (
	"os"
	"strings"
	"testing"

	"github.com/qwwiwi/agent-jobs/internal/jobs"
)

func TestWatcherAuditRunNowDryRun(t *testing.T) {
	t.Setenv("AGENT_JOBS_HOME", t.TempDir())
	t.Setenv(jobs.JobEnvVar, "")
	if err := os.Unsetenv(jobs.JobEnvVar); err != nil {
		t.Fatal(err)
	}
	writeAgentConfig(t, "test", map[string]any{})
	m, err := open("test")
	if err != nil {
		t.Fatal(err)
	}
	defer m.Close()

	out := captureStdout(t, func() error {
		return cmdWatcher([]string{"run-now", "--agent", "test", "--part", "audit", "--dry-run"})
	})
	if strings.TrimSpace(out) != "[]" {
		t.Fatalf("want empty candidate list, got %q", out)
	}
	has, err := m.Store.HasWatcher()
	if err != nil || has {
		t.Fatalf("dry run must not create watcher tables, got %t, %v", has, err)
	}
}
