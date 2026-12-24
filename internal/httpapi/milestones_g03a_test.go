package httpapi

import (
	"context"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/qwwiwi/agent-jobs/internal/jobs"
)

// The API shows a task's own plan, auto_start and the phase rows as milestone_get does, with its own
// rules kept: a task's repo is its folder name (no path leaves the API) and every text is capped.
func TestMilestoneTaskPlanOnAPI(t *testing.T) {
	f := newFixture(t)
	repo := filepath.Join(t.TempDir(), "backend-repo")
	if out, err := exec.Command("git", "init", "-q", repo).CombinedOutput(); err != nil {
		t.Fatalf("git init: %v %s", err, out)
	}
	s := func(v string) *string { return &v }
	long := strings.Repeat("b", MaxFieldBytes+50)
	v, err := f.m.CreateMilestone(context.Background(), jobs.MilestoneCreate{Title: "Stage", AutoStart: true, Tasks: []jobs.MilestoneTaskInput{
		{Key: "T1", Title: "backend", Brief: &long, Kind: s("fix"), Model: s("opus"), Complexity: s("hard"), Repo: &repo, Base: s("main"),
			Paths: &[]string{"internal/"}},
		{Key: "T2", Title: "plain"}}})
	if err != nil {
		t.Fatal(err)
	}
	got := f.get(t, fmt.Sprintf("/v1/milestones/%d", v.ID), http.StatusOK)
	if got["auto_start"] != true {
		t.Errorf("auto_start: %v", got["auto_start"])
	}
	t1 := got["tasks"].([]any)[0].(map[string]any)
	if t1["kind"] != "fix" || t1["model"] != "opus" || t1["complexity"] != "hard" || t1["base"] != "main" ||
		fmt.Sprint(t1["paths"]) != "[internal/]" || t1["repo"] != "backend-repo" || t1["brief"] != long[:MaxFieldBytes] {
		t.Errorf("task plan on the API: %v", t1)
	}
	if strings.Contains(fmt.Sprint(got), filepath.Dir(repo)) {
		t.Errorf("the API returned a repository path: %v", got)
	}
	if t2 := got["tasks"].([]any)[1].(map[string]any); t2["repo"] != nil || t2["brief"] != nil || fmt.Sprint(t2["paths"]) != "[]" {
		t.Errorf("a task without a plan: %v", t2)
	}
	phases, _ := got["phases"].([]any)
	if len(phases) != 2 {
		t.Fatalf("phases: %v", got["phases"])
	}
	if p := phases[0].(map[string]any); p["key"] != "T1" || p["label"] != "T1 backend" || p["percent"] != float64(0) || p["state"] != jobs.TaskReady {
		t.Errorf("phase row: %v", p)
	}
	list := f.get(t, "/v1/milestones?tree=1", http.StatusOK)
	if ms := list["milestones"].([]any)[0].(map[string]any); ms["auto_start"] != true || len(ms["phases"].([]any)) != 2 ||
		strings.Contains(fmt.Sprint(ms), filepath.Dir(repo)) {
		t.Errorf("the list with the tree: %v", ms)
	}
}

// G03b: the reason of a refused automatic start is an error text that may hold a path, so the API
// returns a fixed message in its place (milestone_get over MCP has the reason).
func TestAutoStartRefusalOnAPIHasNoPath(t *testing.T) {
	f := newFixture(t)
	repo := filepath.Join(t.TempDir(), "gone-repo")
	if out, err := exec.Command("git", "init", "-q", repo).CombinedOutput(); err != nil {
		t.Fatalf("git init: %v %s", err, out)
	}
	s := func(v string) *string { return &v }
	v, err := f.m.CreateMilestone(context.Background(), jobs.MilestoneCreate{Title: "Stage", AutoStart: true, Tasks: []jobs.MilestoneTaskInput{
		{Key: "T1", Title: "backend", Brief: s("change the backend"), Kind: s("general"), Model: s("sonnet"), Repo: &repo}}})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.RemoveAll(repo); err != nil { // the daemon's start of T1 is refused: its repository is gone
		t.Fatal(err)
	}
	if err := f.m.Tick(); err != nil {
		t.Fatal(err)
	}
	tree, err := f.m.MilestoneTree(context.Background(), v.ID)
	if err != nil || !strings.Contains(tree.Tasks[0].AutoStartError, "gone-repo") {
		t.Fatalf("the manager's tree: auto_start_error %q, %v", tree.Tasks[0].AutoStartError, err)
	}
	got := f.get(t, fmt.Sprintf("/v1/milestones/%d", v.ID), http.StatusOK)
	t1 := got["tasks"].([]any)[0].(map[string]any)
	if t1["auto_start_error"] != autoStartRefused || strings.Contains(fmt.Sprint(got), filepath.Dir(repo)) {
		t.Errorf("the API's refused task: %v", t1)
	}
}
