package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

// The CLI takes and shows a task's own plan and auto_start: `milestone create|set` accept the fields of
// the tools (and refuse what they refuse), `milestone <id> --json` is the milestone_get tree, and the
// text view names each planned task's plan; a milestone without plans prints as before.
func TestMilestoneCLITaskPlan(t *testing.T) {
	t.Setenv("AGENT_JOBS_HOME", t.TempDir())
	repo := filepath.Join(t.TempDir(), "backend-repo")
	if out, err := exec.Command("git", "init", "-q", repo).CombinedOutput(); err != nil {
		t.Fatalf("git init: %v %s", err, out)
	}
	input := filepath.Join(t.TempDir(), "milestone.json")
	if err := os.WriteFile(input, []byte(`{"title": "Stage", "auto_start": true, "tasks": [
		{"key": "T1", "title": "backend", "brief": "change the backend\nand test it", "kind": "fix", "complexity": "hard",
		 "repo": "`+repo+`", "base": "main", "paths": ["internal/", "docs/a.md"]},
		{"key": "T2", "title": "plain"}]}`), 0o644); err != nil {
		t.Fatal(err)
	}
	out := captureStdout(t, func() error { return cmdMilestoneEdit("create", []string{"--agent", "test", "--input", input}, nil) })
	v := decodeTree(t, out)
	if !v.AutoStart || v.Tasks[0].Kind != "fix" || v.Tasks[0].Complexity != "hard" || v.Tasks[0].Base != "main" ||
		filepath.Base(v.Tasks[0].Repo) != "backend-repo" || len(v.Tasks[0].Paths) != 2 || len(v.Phases) != 2 {
		t.Fatalf("created tree:\n%s", out)
	}
	if want := treeJSON(t, v.ID); out != want {
		t.Fatalf("CLI create output is not the milestone_get tree:\n%s\nwant\n%s", out, want)
	}
	id := strconv.FormatInt(v.ID, 10)
	text := captureStdout(t, func() error { return cmdMilestone([]string{"--agent", "test", id}) })
	for _, want := range []string{"auto-start: on", "T1 plan: kind fix · complexity hard · repo " + v.Tasks[0].Repo + " · base main · paths internal/, docs/a.md · brief 30 bytes"} {
		if !strings.Contains(text, want) {
			t.Errorf("milestone %s lacks %q:\n%s", id, want, text)
		}
	}
	if strings.Contains(text, "T2 plan") {
		t.Errorf("a task without a plan got a plan line:\n%s", text)
	}
	// A refused value, word for word the tool's refusal; an unknown field is the schema's.
	c := captureStdoutErr(t, func() error {
		return cmdMilestoneEdit("set", []string{"--agent", "test", "--input", "-", id}, strings.NewReader(`[{"key": "T2", "kind": "deploy"}]`))
	})
	if c.err == nil || !strings.Contains(c.err.Error(), `task T2: kind "deploy" must be one of review|fix|research|general`) {
		t.Errorf("set with an unknown kind: %v", c.err)
	}
	c = captureStdoutErr(t, func() error {
		return cmdMilestoneEdit("set", []string{"--agent", "test", "--input", "-", id}, strings.NewReader(`{"auto_start": "yes"}`))
	})
	if c.err == nil || !strings.Contains(c.err.Error(), "auto_start") {
		t.Errorf("set with auto_start of the wrong type: %v", c.err)
	}
	out = captureStdout(t, func() error {
		return cmdMilestoneEdit("set", []string{"--agent", "test", "--input", "-", id}, strings.NewReader(`{"auto_start": false, "tasks": [{"key": "T1", "brief": "", "kind": "", "complexity": "", "repo": "", "base": "", "paths": []}]}`))
	})
	if v := decodeTree(t, out); v.AutoStart || v.Tasks[0].Kind != "" || v.Tasks[0].Repo != "" || len(v.Tasks[0].Paths) != 0 {
		t.Fatalf("after clearing:\n%s", out)
	}
	text = captureStdout(t, func() error { return cmdMilestone([]string{"--agent", "test", id}) })
	if strings.Contains(text, "auto-start") || strings.Contains(text, "plan:") {
		t.Errorf("a milestone without plans prints more than before:\n%s", text)
	}
}
