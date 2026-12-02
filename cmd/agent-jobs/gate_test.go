package main

import (
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/qwwiwi/agent-jobs/internal/checklist"
	"github.com/qwwiwi/agent-jobs/internal/jobs"
	"github.com/qwwiwi/agent-jobs/internal/mcp"
	"github.com/qwwiwi/agent-jobs/internal/store"
)

// `agent-jobs gate slicing` and `gate verdict` print slicing_get / judge_get as JSON.
func TestGateCLI(t *testing.T) {
	t.Setenv("AGENT_JOBS_HOME", t.TempDir())
	repo := t.TempDir()
	if out, err := exec.Command("git", "-C", repo, "init", "-q").CombinedOutput(); err != nil {
		t.Fatalf("git init: %v %s", err, out)
	}
	repo, _ = filepath.EvalSymlinks(repo)
	if err := os.Mkdir(filepath.Join(repo, "brief"), 0o755); err != nil {
		t.Fatal(err)
	}
	brief := "# Brief\n\nI want a login page.\n"
	list := "# Checklist\n\n- id: demo\n- brief: brief/BRIEF.md\n- version: 2\n- approved: no\n\n" + checklist.TableHeader +
		"\n|---|---|---|---|\n| R01 | a login page | live | brief |\n"
	if err := os.WriteFile(checklist.BriefPath(repo), []byte(brief), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(checklist.ChecklistPath(repo), []byte(list), 0o644); err != nil {
		t.Fatal(err)
	}
	c, err := checklist.Parse(list)
	if err != nil {
		t.Fatal(err)
	}
	m, err := jobs.Open("test")
	if err != nil {
		t.Fatal(err)
	}
	if err := m.Store.Insert(&store.Job{ID: "s1", Agent: "test", Title: "t", Kind: jobs.KindSlicing, Brief: "b", Status: store.StatusRunning,
		Model: "opus", MaxTurns: 1, MaxBudgetUSD: 1, TimeoutMinutes: 1, CreatedAt: time.Now(), LaunchToken: "tok"}); err != nil {
		t.Fatal(err)
	}
	if _, err := m.Store.PutSlicing("tok", store.SlicingResult{JobID: "s1", Repo: repo, ChecklistID: "demo", Version: 2,
		ChecklistSHA256: checklist.Hash(c.Rows, []byte(brief)), Unmapped: []store.Quote{{Quote: "I want a login page."}}, CreatedAt: time.Now()}); err != nil {
		t.Fatal(err)
	}
	_ = m.Close()

	var sg mcp.SlicingGetOutput
	out := captureStdout(t, func() error { return cmdGate([]string{"slicing", "--agent", "test", "--repo", repo}) })
	if err := json.Unmarshal([]byte(out), &sg); err != nil || sg.ChecklistID != "demo" || sg.Summary == nil || !sg.Summary.Current ||
		sg.Summary.Undecided != 1 || len(sg.Undecided) != 1 {
		t.Fatalf("gate slicing: %s %v", out, err)
	}
	var vv jobs.VerdictView
	out = captureStdout(t, func() error {
		return cmdGate([]string{"verdict", "--agent", "test", "--repo", repo, "--sha", strings.Repeat("a", 40)})
	})
	if err := json.Unmarshal([]byte(out), &vv); err != nil || vv.Verdict != nil {
		t.Fatalf("gate verdict: %s %v", out, err)
	}
	// release-check: the result as JSON, an error unless it passed (here: no stored approval, so it
	// fails closed).
	gitOut(t, repo, "commit", "-q", "--allow-empty", "-m", "c")
	sha := strings.TrimSpace(gitOut(t, repo, "rev-parse", "HEAD"))
	var rc jobs.ReleaseCheckResult
	c2 := captureStdoutErr(t, func() error {
		return cmdGate([]string{"release-check", "--agent", "test", "--repo", repo, "--sha", sha})
	})
	if err := json.Unmarshal([]byte(c2.stdout), &rc); err != nil || rc.Pass || rc.SHA != sha ||
		!strings.Contains(rc.OwnerLine, "mismatch: approval") || !errors.Is(c2.err, errReleaseFailed) {
		t.Fatalf("gate release-check: %s %v %v", c2.stdout, err, c2.err)
	}
	if err := cmdGate([]string{"release-check", "--agent", "test", "--repo", repo, "--sha", "abc"}); err == nil ||
		errors.Is(err, errReleaseFailed) {
		t.Fatalf("release-check with a short sha: %v", err)
	}
	if err := cmdGate([]string{"judge"}); err == nil || !strings.Contains(err.Error(), "usage") {
		t.Fatalf("unknown subcommand: %v", err)
	}
	if err := cmdGate([]string{"slicing", "--agent", "test", "--repo", repo, "--sha", "x"}); err == nil {
		t.Fatal("gate slicing took --sha")
	}
}

func gitOut(t *testing.T, repo string, args ...string) string {
	t.Helper()
	full := append([]string{"-C", repo, "-c", "user.name=T", "-c", "user.email=t@example.com"}, args...)
	out, err := exec.Command("git", full...).Output()
	if err != nil {
		t.Fatalf("git %v: %v", args, err)
	}
	return string(out)
}

// `agent-jobs gate retire --agent A REPO` takes a repository with a stored approval out of the merge
// gate, also when its work tree is gone; one without an approval, a missing or extra REPO is an error.
func TestGateRetireCLI(t *testing.T) {
	t.Setenv("AGENT_JOBS_HOME", t.TempDir())
	gone := filepath.Join(t.TempDir(), "gone")
	m, err := jobs.Open("test")
	if err != nil {
		t.Fatal(err)
	}
	if err := m.Store.PutApproval(store.ChecklistApproval{Repo: gone, ChecklistID: "demo", Version: 1, ChecklistSHA256: "h",
		BriefSHA256: "b", Quote: "yes", ApprovedAt: time.Now()}); err != nil {
		t.Fatal(err)
	}
	_ = m.Close()
	for _, args := range [][]string{{"retire", "--agent", "test"}, {"retire", "--agent", "test", gone, "x"}} {
		if err := cmdGate(args); err == nil || !strings.Contains(err.Error(), "usage: agent-jobs gate retire") {
			t.Errorf("%q: %v", args, err)
		}
	}
	if err := cmdGate([]string{"retire", "--agent", "test", t.TempDir()}); !errors.Is(err, store.ErrNotGated) {
		t.Fatalf("an ungated repo: %v", err)
	}
	out := captureStdout(t, func() error { return cmdGate([]string{"retire", "--agent", "test", gone}) })
	if !strings.Contains(out, "retired "+gone+" from the merge gate") {
		t.Fatalf("retire: %q", out)
	}
	m, err = jobs.Open("test")
	if err != nil {
		t.Fatal(err)
	}
	defer m.Close()
	if g, err := m.Store.GateRepoOf(gone); err != nil || g.RetiredSeq == 0 {
		t.Fatalf("not retired: %+v %v", g, err)
	}
}

// `agent-jobs gate retire --agent A --owner-word "<message id>: <quote>" REPO` retires on the owner's
// recorded word: the record (agent, message id, quote, the approval's checklist id, version and hash)
// is stored and shown by `status`; a word that is empty or has no message id retires nothing.
func TestGateRetireCLIOwnerWord(t *testing.T) {
	t.Setenv("AGENT_JOBS_HOME", t.TempDir())
	gone := filepath.Join(t.TempDir(), "gone")
	m, err := jobs.Open("test")
	if err != nil {
		t.Fatal(err)
	}
	if err := m.Store.PutApproval(store.ChecklistApproval{Repo: gone, ChecklistID: "demo", Version: 3, ChecklistSHA256: "hash3",
		BriefSHA256: "b", Quote: "yes", ApprovedAt: time.Now()}); err != nil {
		t.Fatal(err)
	}
	_ = m.Close()
	for _, word := range []string{"", "  ", "85630: ", "retire it", "85630 retire it", "0: retire it", "85630: ?!"} {
		err := cmdGate([]string{"retire", "--agent", "test", "--owner-word", word, gone})
		if err == nil || !strings.Contains(err.Error(), "--owner-word") {
			t.Errorf("word %q: %v", word, err)
		}
	}
	m, err = jobs.Open("test")
	if err != nil {
		t.Fatal(err)
	}
	if g, err := m.Store.GateRepoOf(gone); err != nil || g.RetiredSeq != 0 {
		t.Fatalf("a refused word retired the repository: %+v %v", g, err)
	}
	_ = m.Close()
	const quote = "Нет, ты должен сам уметь снимать"
	out := captureStdout(t, func() error {
		return cmdGate([]string{"retire", "--agent", "test", "--owner-word", "85630: " + quote, gone})
	})
	if !strings.Contains(out, "retired "+gone+" from the merge gate") || !strings.Contains(out, "85630") {
		t.Fatalf("retire: %q", out)
	}
	m, err = jobs.Open("test")
	if err != nil {
		t.Fatal(err)
	}
	defer m.Close()
	r, err := m.Store.LatestGateRetirement(gone)
	if err != nil || r == nil {
		t.Fatalf("record: %+v %v", r, err)
	}
	if r.By != store.RetiredByAgent || r.Agent != "test" || r.MessageID != "85630" || r.Quote != quote || r.ChecklistID != "demo" ||
		r.Version != 3 || r.ChecklistSHA256 != "hash3" || r.At.IsZero() {
		t.Fatalf("record: %+v", r)
	}
	status := captureStdout(t, func() error { return printMergeGates(m) })
	if !strings.Contains(status, "retired") || !strings.Contains(status, "85630") || !strings.Contains(status, quote) ||
		!strings.Contains(status, "agent test") {
		t.Fatalf("status: %q", status)
	}
}
