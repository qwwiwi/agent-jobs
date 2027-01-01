package mcp

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/qwwiwi/agent-jobs/internal/jobs"
	"github.com/qwwiwi/agent-jobs/internal/store"
)

func TestAffectedChecksToolViews(t *testing.T) {
	m := newManager(t)
	m.Cfg.AcceptanceAllowed = true
	cs := connect(t, mustServer(t, m))
	repo := t.TempDir()
	profile := `{"checks":{"smoke":{"command":["true"],"timeout_seconds":10}},"default":["smoke"]}`
	if err := os.WriteFile(filepath.Join(repo, ".agent-jobs-checks.json"), []byte(profile), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, args := range [][]string{
		{"init", "-q"},
		{"add", ".agent-jobs-checks.json"},
		{"-c", "user.name=Test", "-c", "user.email=test@example.com", "commit", "-qm", "Add check profile"},
	} {
		cmd := exec.Command("git", args...)
		cmd.Dir = repo
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %s (%v)", args, out, err)
		}
	}
	var queued JobView
	call(t, cs, "job_start", startArgs(func(a map[string]any) {
		a["kind"], a["repo"], a["checks"] = "fix", repo, "affected"
	}), &queued)
	if queued.AffectedChecks == nil || queued.AffectedChecks.Status != "pending" || queued.AffectedChecks.ProfileVersion == "" {
		t.Fatalf("missing queued affected checks: %+v", queued.AffectedChecks)
	}
	now := m.Now()
	const token = "test-launch"
	if err := m.Store.Claim(queued.ID, token, now); err != nil {
		t.Fatal(err)
	}
	result := &jobs.AffectedChecksResult{
		ProfileVersion: queued.AffectedChecks.ProfileVersion, Commit: queued.BaseCommit, Attempt: 1, Status: "not_run",
		Checks: []jobs.AffectedCheckResult{{Name: "smoke", Status: "not_run", Reason: "missing executable"}},
	}
	raw, err := json.Marshal(jobs.StreamResult{Completed: true, AffectedCommit: queued.BaseCommit, AffectedChecks: result})
	if err != nil {
		t.Fatal(err)
	}
	if err := m.Store.SetWrapperResult(queued.ID, token, string(raw)); err != nil {
		t.Fatal(err)
	}
	if err := m.Store.Finish(queued.ID, token, store.StatusFailed, 1, 0, 1, "affected checks failed (smoke: missing executable)", now); err != nil {
		t.Fatal(err)
	}
	id := map[string]any{"id": queued.ID}
	var status JobView
	var done JobResultOutput
	call(t, cs, "job_status", id, &status)
	call(t, cs, "job_result", id, &done)
	for _, view := range []*jobs.AffectedChecksResult{status.AffectedChecks, done.AffectedChecks} {
		if view == nil || view.Status != "not_run" || view.Commit != queued.BaseCommit ||
			len(view.Checks) != 1 || view.Checks[0].Reason != "missing executable" || view.Checks[0].Exit != nil {
			t.Fatalf("missing unavailable outcome: %+v", view)
		}
	}
	if !strings.Contains(done.DoneLine, "affected checks not_run smoke") {
		t.Fatalf("done line: %s", done.DoneLine)
	}
}
