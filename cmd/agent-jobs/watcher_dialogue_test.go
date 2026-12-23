package main

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/qwwiwi/agent-jobs/internal/jobs"
)

func TestWatcherDialogueCLIPreviewAndRun(t *testing.T) {
	t.Setenv(jobs.JobEnvVar, "example")
	if err := os.Unsetenv(jobs.JobEnvVar); err != nil {
		t.Fatal(err)
	}
	t.Setenv("AGENT_JOBS_HOME", t.TempDir())
	t.Setenv("AGENT_JOBS_CGROUP_SCOPE", jobs.ScopeOff)
	dir := filepath.Join(t.TempDir(), "journal")
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	at := now.Add(-2 * time.Hour)
	line := fmt.Sprintf(`{"id":"sample-message","ts":%q,"role":"owner","text":"Please sort the sample cards."}`+"\n",
		at.Format(time.RFC3339))
	if err := os.WriteFile(filepath.Join(dir, at.Format(time.DateOnly)+".jsonl"), []byte(line), 0o600); err != nil {
		t.Fatal(err)
	}
	writeAgentConfig(t, "sample", map[string]any{
		"watcher": map[string]any{"enabled": true, "journal_dir": dir},
	})
	fake := filepath.Join(t.TempDir(), "sample-model")
	const script = `#!/bin/sh
while IFS= read -r line; do :; done
cat <<'RESULT'
{"type":"result","subtype":"success","result":"{\"findings\":[{\"kind\":\"request\",\"entry\":\"sample-message\",\"side\":\"owner\",\"quote\":\"Please sort the sample cards\"}],\"notes\":[]}","total_cost_usd":0.01}
RESULT
`
	if err := os.WriteFile(fake, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("AGENT_JOBS_CLAUDE_BIN", fake)
	args := []string{"run-now", "--agent", "sample", "--part", "dialogue"}
	preview := captureStdout(t, func() error { return cmdWatcher(append(args, "--dry-run")) })
	if !strings.Contains(preview, `"result": "preview"`) ||
		!strings.Contains(preview, `"untrusted_quote": "Please sort the sample cards"`) {
		t.Fatalf("preview: %s", preview)
	}
	list := func() string {
		return captureStdout(t, func() error { return cmdFindings([]string{"--agent", "sample", "--json"}) })
	}
	if strings.TrimSpace(list()) != "[]" {
		t.Fatal("preview persisted a finding")
	}
	out := captureStdout(t, func() error { return cmdWatcher(args) })
	if !strings.Contains(out, `"recorded": 1`) || !strings.Contains(list(), `"untrusted_quote": "Please sort the sample cards"`) {
		t.Fatalf("run-now: %s", out)
	}
}

func TestWatcherDialogueCLIRefusesJob(t *testing.T) {
	t.Setenv(jobs.JobEnvVar, "sample-job")
	err := cmdWatcher([]string{"run-now", "--agent", "sample", "--part", "dialogue", "--dry-run"})
	if err == nil || !strings.Contains(err.Error(), "inside a job") {
		t.Fatalf("inside-job refusal: %v", err)
	}
}
