package main

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/qwwiwi/agent-jobs/internal/jobs"
	"github.com/qwwiwi/agent-jobs/internal/store"
)

func TestWatcherImportRefusedInsideJob(t *testing.T) {
	t.Setenv(jobs.JobEnvVar, "example")
	err := cmdWatcher([]string{"import", "--agent", "test", "--input", "does-not-exist"})
	if err == nil || !strings.Contains(err.Error(), "inside a job") {
		t.Fatalf("expected job refusal before opening input, got %v", err)
	}
}

func TestWatcherCLIImportListSet(t *testing.T) {
	// This fixture represents the orchestrator and operates only on its temporary state.
	t.Setenv(jobs.JobEnvVar, "example")
	if err := os.Unsetenv(jobs.JobEnvVar); err != nil {
		t.Fatal(err)
	}
	t.Setenv("AGENT_JOBS_HOME", t.TempDir())
	input := filepath.Join(t.TempDir(), "findings.jsonl")
	if err := os.WriteFile(input, []byte(`{"source":"dialogue","word":"request","key":"entry","quote":"review the result","status":"open"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	out := captureStdout(t, func() error { return cmdWatcher([]string{"import", "--agent", "test", "--input", input}) })
	if !strings.Contains(out, "Imported 1 findings") {
		t.Fatalf("import: %q", out)
	}
	list := func(args ...string) string {
		return captureStdout(t, func() error { return cmdFindings(append([]string{"--agent", "test", "--json"}, args...)) })
	}
	if got := list(); !strings.Contains(got, `"untrusted_quote": "review the result"`) {
		t.Fatalf("list: %s", got)
	}
	captureStdout(t, func() error {
		return cmdFinding([]string{"set", "--agent", "test", "F1", "taken", "--ref", "intention 7"})
	})
	if got := list(); strings.TrimSpace(got) != "[]" {
		t.Fatalf("default list after triage: %s", got)
	}
	if got := list("--status", "taken", "--source", "dialogue"); !strings.Contains(got, "intention 7") {
		t.Fatalf("taken: %s", got)
	}
}

func TestWatcherHookWithPendingOutcome(t *testing.T) {
	orch := bindableAgent(t, "test")
	writeAgentConfig(t, "test", map[string]any{
		"notify_tmux_target": "orch-session", "orchestrator_dir": orch, "watcher": map[string]bool{"enabled": true},
	})
	m, err := open("test")
	if err != nil {
		t.Fatal(err)
	}
	defer m.Close()
	var out, diag bytes.Buffer
	run := func(sub, event string, stdout *bytes.Buffer) int {
		t.Helper()
		diag.Reset()
		return runHook([]string{sub, "--agent", "test"}, strings.NewReader(event), stdout, &diag, open)
	}
	if rc := run("bind", bindEvent("s1", orch), &out); rc != 0 || diag.Len() != 0 {
		t.Fatalf("bind: %d %q", rc, diag.String())
	}
	if _, err := m.Store.PutFinding(store.Finding{Source: "audit", Word: "lost", Key: "example"}, m.Now()); err != nil {
		t.Fatal(err)
	}
	finished := m.Now().Add(-time.Hour)
	if err := m.Store.Insert(&store.Job{ID: "finished", Agent: "test", Title: "result", Kind: "fix", Brief: "test",
		Status: store.StatusSucceeded, Model: "sonnet", CreatedAt: finished, FinishedAt: &finished}); err != nil {
		t.Fatal(err)
	}
	input := fmt.Sprintf(`{"session_id":"s1","hook_event_name":"UserPromptSubmit","cwd":%q,"prompt":"hello"}`, orch)
	out.Reset()
	if rc := run("brief-reminder", input, &out); rc != 0 || diag.Len() != 0 ||
		!strings.Contains(out.String(), "[jobs:pending-outcome]") || !strings.Contains(out.String(), "[jobs:watcher]") {
		t.Fatalf("prompt: %d stdout %q stderr %q", rc, out.String(), diag.String())
	}
	out.Reset()
	if rc := run("brief-reminder", input, &out); rc != 0 || out.Len() != 0 || diag.Len() != 0 {
		t.Fatalf("repeat: %d stdout %q stderr %q", rc, out.String(), diag.String())
	}
}

func TestWatcherHookWithoutTmux(t *testing.T) {
	t.Setenv("AGENT_JOBS_HOME", t.TempDir())
	orch := t.TempDir()
	dir, err := jobs.StateDir("test")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	config := fmt.Sprintf(`{"watcher":{"enabled":true},"orchestrator_dir":%q}`, orch)
	if err := os.WriteFile(filepath.Join(dir, "config.json"), []byte(config), 0o600); err != nil {
		t.Fatal(err)
	}
	m, err := open("test")
	if err != nil {
		t.Fatal(err)
	}
	defer m.Close()
	if _, err := m.Store.PutFinding(store.Finding{Source: "checklist", Word: "quiet", Key: "example"}, m.Now()); err != nil {
		t.Fatal(err)
	}
	var out, diag bytes.Buffer
	if rc := runHook([]string{"bind", "--agent", "test"}, strings.NewReader(bindEvent("s1", orch)), &out, &diag, open); rc != 0 || diag.Len() != 0 || !strings.Contains(out.String(), "F1 quiet") {
		t.Fatalf("bind: %d stdout %q stderr %q", rc, out.String(), diag.String())
	}
	out.Reset()
	if _, err := m.Store.PutFinding(store.Finding{Source: "audit", Word: "lost", Key: "another"}, m.Now()); err != nil {
		t.Fatal(err)
	}
	input := fmt.Sprintf(`{"session_id":"s1","hook_event_name":"UserPromptSubmit","cwd":%q,"prompt":"hello"}`, orch)
	if rc := runHook([]string{"brief-reminder", "--agent", "test"}, strings.NewReader(input), &out, &diag, open); rc != 0 || diag.Len() != 0 || !strings.Contains(out.String(), "F2 lost") {
		t.Fatalf("prompt: %d stdout %q stderr %q", rc, out.String(), diag.String())
	}
}

func TestWatcherRunNowContinuesAfterPartFailure(t *testing.T) {
	t.Setenv("AGENT_JOBS_HOME", t.TempDir())
	t.Setenv(jobs.JobEnvVar, "")
	if err := os.Unsetenv(jobs.JobEnvVar); err != nil {
		t.Fatal(err)
	}
	writeAgentConfig(t, "test", map[string]any{"watcher": map[string]bool{"enabled": true}})
	err := cmdWatcher([]string{"run-now", "--agent", "test"})
	if err == nil || !strings.Contains(err.Error(), "dialogue") {
		t.Fatalf("want reported dialogue configuration failure, got %v", err)
	}
	m, err := open("test")
	if err != nil {
		t.Fatal(err)
	}
	defer m.Close()
	got := captureStdout(t, func() error { return cmdStatus([]string{"--agent", "test"}) })
	for _, part := range []string{"audit", "checklist"} {
		p, err := m.Store.LastWatcherPass(part)
		if err != nil || p == nil || p.FinishedAt == nil || p.ErrorClass != "" {
			t.Errorf("%s did not record a completed pass: %+v %v", part, p, err)
		}
		if !strings.Contains(got, part+" last pass: ") || strings.Contains(got, part+" last pass: none") {
			t.Errorf("status did not show the %s pass: %q", part, got)
		}
	}
}
