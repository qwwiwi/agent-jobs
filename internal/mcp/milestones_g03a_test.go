package mcp

import (
	"slices"
	"strings"
	"testing"

	"github.com/qwwiwi/agent-jobs/internal/jobs"
)

// G03a over MCP: milestone_create takes a task's own plan and auto_start, milestone_get returns them
// with the phase rows, and job_start needs only the milestone and the task: what the call leaves out is
// the task's, what it gives wins.
func TestMilestoneTaskPlanOverMCP(t *testing.T) {
	m := newManager(t)
	cs := connect(t, mustServer(t, m))
	repo, _ := gitRepo(t)
	var v jobs.MilestoneView
	call(t, cs, "milestone_create", map[string]any{"title": "Stage", "auto_start": true, "tasks": []any{
		map[string]any{"key": "T1", "title": "backend", "brief": "change the backend", "kind": "fix", "model": "opus",
			"repo": repo, "base": "main", "paths": []any{"internal/"}},
		map[string]any{"key": "T2", "title": "plain"},
	}}, &v)
	var got jobs.MilestoneView
	call(t, cs, "milestone_get", map[string]any{"id": v.ID}, &got)
	t1 := got.Tasks[0]
	if !got.AutoStart || t1.Brief != "change the backend" || t1.Kind != "fix" || t1.Model != "opus" || t1.Repo == "" || t1.Base != "main" ||
		!slices.Equal(t1.Paths, []string{"internal/"}) {
		t.Fatalf("milestone_get: auto_start %v, task %+v", got.AutoStart, t1)
	}
	if len(got.Phases) != 2 || got.Phases[0].Label != "T1 backend" || got.Phases[0].State != jobs.TaskReady || got.Phases[0].Percent != 0 {
		t.Fatalf("phase rows: %+v", got.Phases)
	}
	var jv JobView
	call(t, cs, "job_start", map[string]any{"milestone": v.ID, "task": "T1"}, &jv)
	if jv.Title != "backend" || jv.Kind != "fix" || jv.Model != "opus" || jv.RepoPath != t1.Repo || jv.Milestone != v.ID || jv.Task != "T1" {
		t.Fatalf("job_start(milestone, task) alone: %+v", jv)
	}
	call(t, cs, "job_start", map[string]any{"milestone": v.ID, "task": "T1", "model": "sonnet", "title": "mine"}, &jv)
	if jv.Model != "sonnet" || jv.Title != "mine" || jv.Kind != "fix" {
		t.Fatalf("an explicit model and title: %+v", jv)
	}
	// A task without a plan still needs what job_start needed; a job of no milestone too.
	if msg := callErr(t, cs, "job_start", map[string]any{"milestone": v.ID, "task": "T2", "title": "x", "model": "sonnet"}); !strings.Contains(msg, "brief is required") {
		t.Errorf("job_start on a task without a brief: %q", msg)
	}
	if msg := callErr(t, cs, "job_start", map[string]any{"title": "x", "model": "sonnet", "brief": "b"}); !strings.Contains(msg, "kind") {
		t.Errorf("job_start without a kind: %q", msg)
	}
	if msg := callErr(t, cs, "job_start", map[string]any{"kind": "general", "model": "sonnet", "brief": "b"}); !strings.Contains(msg, "title is required") {
		t.Errorf("job_start without a title: %q", msg)
	}
	// A refused value is refused by the tool, the milestone unchanged.
	if msg := callErr(t, cs, "milestone_set", map[string]any{"id": v.ID, "auto_start": false, "tasks": []any{
		map[string]any{"key": "T2", "kind": "deploy"}}}); !strings.Contains(msg, "kind") || !strings.Contains(msg, "T2") {
		t.Errorf("milestone_set with an unknown kind: %q", msg)
	}
	call(t, cs, "milestone_get", map[string]any{"id": v.ID}, &got)
	if !got.AutoStart || got.Tasks[1].Kind != "" {
		t.Fatalf("a refused milestone_set changed the milestone: %+v", got)
	}
	call(t, cs, "milestone_set", map[string]any{"id": v.ID, "auto_start": false}, &got)
	if got.AutoStart {
		t.Fatal("auto_start: false did not switch it off")
	}
}
