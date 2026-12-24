package jobs

import (
	"context"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/qwwiwi/agent-jobs/internal/store"
)

func strp(s string) *string { return &s }

// A milestone made without the G03a fields has none: its tasks carry no plan, auto_start is off, and a
// job_start on a task needs everything it needed before.
func TestMilestoneTaskPlanDefaults(t *testing.T) {
	m := newManager(t)
	ctx := context.Background()
	v, err := m.CreateMilestone(ctx, MilestoneCreate{Title: "plain", Tasks: []MilestoneTaskInput{{Key: "T1", Title: "one"}}})
	if err != nil {
		t.Fatal(err)
	}
	tv := taskOf(t, v, "T1")
	if v.AutoStart || tv.Brief != "" || tv.Kind != "" || tv.Model != "" || tv.Complexity != "" || tv.Repo != "" || tv.Base != "" ||
		tv.Paths == nil || len(tv.Paths) != 0 {
		t.Fatalf("defaults: auto_start %v, task %+v", v.AutoStart, tv)
	}
	for name, r := range map[string]StartRequest{
		"brief is required":               {Title: "x", Kind: "general", Model: "sonnet", Milestone: v.ID, Task: "T1"},
		"kind":                            {Title: "x", Brief: "b", Model: "sonnet", Milestone: v.ID, Task: "T1"},
		"model or complexity is required": {Title: "x", Kind: "general", Brief: "b", Milestone: v.ID, Task: "T1"},
	} {
		if _, err := m.Enqueue(r); err == nil || !strings.Contains(err.Error(), name) {
			t.Errorf("a task without a plan, call without %q: %v", name, err)
		}
	}
	j := enqueue(t, m, "explicit", func(r *StartRequest) { r.Milestone, r.Task = v.ID, "T1" })
	if j.Brief != "explicit" || j.Kind != "general" || j.Model != "sonnet" || j.RepoPath != "" || j.Title != "test job" {
		t.Fatalf("job as before: %+v", j)
	}
}

// milestone_create and milestone_set store a task's plan and the milestone's auto_start, milestone_get
// returns them; a nil field keeps the stored value, an empty one clears it.
func TestMilestoneTaskPlanStoredAndEdited(t *testing.T) {
	m := newManager(t)
	ctx := context.Background()
	repo := newRepo(t)
	paths := []string{"internal/a.go", "docs/"}
	v, err := m.CreateMilestone(ctx, MilestoneCreate{Title: "planned", AutoStart: true, Tasks: []MilestoneTaskInput{{Key: "T1", Title: "one",
		Brief: strp("do the thing"), Kind: strp("fix"), Model: strp("opus"), Complexity: strp("hard"), Repo: strp(repo),
		Base: strp("main"), Paths: &paths}}})
	if err != nil {
		t.Fatal(err)
	}
	_, main, _ := milestoneRepo(repo)
	tv := taskOf(t, tree(t, m, v.ID), "T1")
	if !v.AutoStart || tv.Brief != "do the thing" || tv.Kind != "fix" || tv.Model != "opus" || tv.Complexity != "hard" ||
		tv.Repo != main || tv.Base != "main" || !slices.Equal(tv.Paths, paths) {
		t.Fatalf("stored: auto_start %v, task %+v", v.AutoStart, tv)
	}
	// A title edit keeps the plan; auto_start stays without a value.
	v, err = m.SetMilestone(ctx, MilestoneSet{ID: v.ID, Tasks: []MilestoneTaskInput{{Key: "T1", Title: "renamed"}}})
	if err != nil {
		t.Fatal(err)
	}
	if tv := taskOf(t, v, "T1"); !v.AutoStart || tv.Title != "renamed" || tv.Brief != "do the thing" || tv.Repo != main || !slices.Equal(tv.Paths, paths) {
		t.Fatalf("after a title edit: auto_start %v, task %+v", v.AutoStart, tv)
	}
	off, none := false, []string{}
	v, err = m.SetMilestone(ctx, MilestoneSet{ID: v.ID, AutoStart: &off, Tasks: []MilestoneTaskInput{{Key: "T1",
		Brief: strp(""), Model: strp(""), Repo: strp(""), Base: strp(""), Paths: &none, Kind: strp("general")}}})
	if err != nil {
		t.Fatal(err)
	}
	if tv := taskOf(t, v, "T1"); v.AutoStart || tv.Brief != "" || tv.Model != "" || tv.Repo != "" || tv.Base != "" || len(tv.Paths) != 0 ||
		tv.Kind != "general" || tv.Complexity != "hard" {
		t.Fatalf("after clearing: auto_start %v, task %+v", v.AutoStart, tv)
	}
}

// Every value job_start would refuse is refused when it is planned, by milestone_create and by
// milestone_set; a refused milestone_set changes nothing.
func TestMilestoneTaskPlanRefusedValues(t *testing.T) {
	m := newManager(t)
	ctx := context.Background()
	notRepo := t.TempDir()
	many := make([]string, 65)
	for i := range many {
		many[i] = "dir" + strings.Repeat("x", i%7) + "/" + string(rune('a'+i%26)) + strings.Repeat("y", i/26)
	}
	big := strings.Repeat("x", m.Config().maxBriefBytes()+1)
	cases := []struct {
		name string
		in   MilestoneTaskInput
		want string
	}{
		{"unknown kind", MilestoneTaskInput{Kind: strp("deploy")}, "kind"},
		{"gate kind", MilestoneTaskInput{Kind: strp(KindJudge)}, "kind"},
		{"malformed model", MilestoneTaskInput{Model: strp("-rm")}, "model"},
		{"malformed openrouter slug", MilestoneTaskInput{Model: strp("openrouter:nope")}, "OpenRouter"},
		{"unknown complexity", MilestoneTaskInput{Complexity: strp("huge")}, "complexity"},
		{"path that leaves the repository", MilestoneTaskInput{Kind: strp("fix"), Paths: &[]string{"../x"}}, "paths"},
		{"absolute path", MilestoneTaskInput{Kind: strp("fix"), Paths: &[]string{"/etc/passwd"}}, "paths"},
		{"too many paths", MilestoneTaskInput{Kind: strp("fix"), Paths: &many}, "at most 64"},
		{"paths on a review task", MilestoneTaskInput{Kind: strp("review"), Paths: &[]string{"a.go"}}, "fix/general"},
		{"relative repo", MilestoneTaskInput{Repo: strp("some/repo")}, "absolute path"},
		{"missing repo", MilestoneTaskInput{Repo: strp(filepath.Join(notRepo, "missing"))}, "not a git repository"},
		{"repo that is no repository", MilestoneTaskInput{Repo: strp(notRepo)}, "not a git repository"},
		{"base that reads as a flag", MilestoneTaskInput{Base: strp("--upload-pack=x")}, "base"},
		{"base with a newline", MilestoneTaskInput{Base: strp("main\nx")}, "base"},
		{"brief above the cap", MilestoneTaskInput{Brief: &big}, "brief"},
		{"brief that is not UTF-8", MilestoneTaskInput{Brief: strp("a\xffb")}, "UTF-8"},
	}
	v, err := m.CreateMilestone(ctx, MilestoneCreate{Title: "kept", Tasks: []MilestoneTaskInput{{Key: "T1", Title: "one", Kind: strp("fix"), Brief: strp("kept")}}})
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range cases {
		in := c.in
		in.Key, in.Title = "T1", "one"
		if _, err := m.CreateMilestone(ctx, MilestoneCreate{Title: "m", Tasks: []MilestoneTaskInput{in}}); err == nil ||
			!strings.Contains(err.Error(), c.want) || !strings.Contains(err.Error(), "T1") {
			t.Errorf("create, %s: %v (want %q and the task key)", c.name, err, c.want)
		}
		if _, err := m.SetMilestone(ctx, MilestoneSet{ID: v.ID, Title: "changed", Tasks: []MilestoneTaskInput{in}}); err == nil ||
			!strings.Contains(err.Error(), c.want) {
			t.Errorf("set, %s: %v (want %q)", c.name, err, c.want)
		}
	}
	// A kind that makes the stored paths invalid is refused too: the pair is checked, not the field.
	if _, err := m.SetMilestone(ctx, MilestoneSet{ID: v.ID, Tasks: []MilestoneTaskInput{{Key: "T1", Paths: &[]string{"a.go"}}}}); err != nil {
		t.Fatal(err)
	}
	if _, err := m.SetMilestone(ctx, MilestoneSet{ID: v.ID, Tasks: []MilestoneTaskInput{{Key: "T1", Kind: strp("research")}}}); err == nil ||
		!strings.Contains(err.Error(), "fix/general") {
		t.Errorf("kind research over stored paths: %v", err)
	}
	after := tree(t, m, v.ID)
	if tv := taskOf(t, after, "T1"); after.Title != "kept" || tv.Kind != "fix" || tv.Brief != "kept" || !slices.Equal(tv.Paths, []string{"a.go"}) {
		t.Fatalf("refused edits changed the milestone: %+v", after)
	}
	if list, _ := m.ListMilestones(ctx, MilestoneListRequest{}); len(list.Milestones) != 1 {
		t.Fatalf("a refused create stored a milestone: %d", len(list.Milestones))
	}
}

// One milestone spans two repositories: each task names its own, and a job_start that gives only the
// milestone and the task runs the task's stored plan in the task's repository, from the task's base.
func TestMilestoneTwoTasksInTwoRepositories(t *testing.T) {
	m := newManager(t)
	ctx := context.Background()
	repoA, repoB, repoM := newRepo(t), newRepo(t), newRepo(t)
	gitT(t, repoB, "branch", "develop")
	gitT(t, repoB, "commit", "-q", "--allow-empty", "-m", "ahead of develop")
	develop, _ := git(repoB, "rev-parse", "develop")
	headA, _ := git(repoA, "rev-parse", "HEAD")
	headM, _ := git(repoM, "rev-parse", "HEAD")
	v, err := m.CreateMilestone(ctx, MilestoneCreate{Title: "two repos", Repo: repoM, Tasks: []MilestoneTaskInput{
		{Key: "T1", Title: "backend", Brief: strp("change the backend"), Kind: strp("fix"), Complexity: strp("normal"),
			Repo: strp(repoA), Paths: &[]string{"internal/"}},
		{Key: "T2", Title: "frontend", Brief: strp("change the frontend"), Kind: strp("general"), Model: strp("opus"),
			Repo: strp(repoB), Base: strp("develop")},
		{Key: "T3", Title: "docs", Brief: strp("write the docs"), Kind: strp("general"), Model: strp("sonnet")},
	}})
	if err != nil {
		t.Fatal(err)
	}
	start := func(key string) *store.Job {
		t.Helper()
		j, err := m.Enqueue(StartRequest{Milestone: v.ID, Task: key})
		if err != nil {
			t.Fatalf("job_start(milestone, %s) alone: %v", key, err)
		}
		return j
	}
	_, mainA, _ := milestoneRepo(repoA)
	_, mainB, _ := milestoneRepo(repoB)
	_, mainM, _ := milestoneRepo(repoM)
	j1, j2, j3 := start("T1"), start("T2"), start("T3")
	wantModel, _ := resolveModel(m.Config().Models, "fix", "", "normal")
	if j1.Title != "backend" || j1.Brief != "change the backend" || j1.Kind != "fix" || j1.Complexity != "normal" || j1.Model != wantModel ||
		!samePath(j1.RepoPath, mainA) || j1.BaseCommit != headA || !slices.Equal(j1.Paths, []string{"internal/"}) {
		t.Errorf("T1 job: %+v", j1)
	}
	if j2.Brief != "change the frontend" || j2.Kind != "general" || j2.Model != "opus" || !samePath(j2.RepoPath, mainB) ||
		j2.BaseCommit != develop || j2.BaseBranch != "refs/heads/develop" {
		t.Errorf("T2 job: repo %s base %s (%s), want %s at develop %s; %+v", j2.RepoPath, j2.BaseCommit, j2.BaseBranch, mainB, develop, j2)
	}
	// A task without a repo of its own, started from its stored brief, runs in the milestone's.
	if j3.Brief != "write the docs" || !samePath(j3.RepoPath, mainM) || j3.BaseCommit != headM {
		t.Errorf("T3 job: repo %s base %s, want the milestone's %s at %s", j3.RepoPath, j3.BaseCommit, mainM, headM)
	}
	wantStatuses(t, tree(t, m, v.ID), map[string]string{"T1": TaskRunning, "T2": TaskRunning, "T3": TaskRunning})
}

// An argument job_start gives wins over the value stored on the task, field by field.
func TestMilestoneExplicitArgumentWinsOverStoredPlan(t *testing.T) {
	m := newManager(t)
	ctx := context.Background()
	repo := newRepo(t)
	gitT(t, repo, "branch", "develop")
	gitT(t, repo, "branch", "other")
	gitT(t, repo, "commit", "-q", "--allow-empty", "-m", "main moves on")
	gitT(t, repo, "checkout", "-q", "other")
	gitT(t, repo, "commit", "-q", "--allow-empty", "-m", "other moves on")
	gitT(t, repo, "checkout", "-q", "main")
	other, _ := git(repo, "rev-parse", "other")
	develop, _ := git(repo, "rev-parse", "develop")
	v, err := m.CreateMilestone(ctx, MilestoneCreate{Title: "m", Tasks: []MilestoneTaskInput{{Key: "T1", Title: "stored title",
		Brief: strp("stored brief"), Kind: strp("fix"), Model: strp("opus"), Repo: strp(repo), Base: strp("develop"),
		Paths: &[]string{"stored/"}}}})
	if err != nil {
		t.Fatal(err)
	}
	j, err := m.Enqueue(StartRequest{Title: "given title", Kind: "general", Brief: "given brief", Model: "sonnet", RepoPath: repo,
		Base: "other", Paths: []string{"given/"}, Milestone: v.ID, Task: "T1"})
	if err != nil {
		t.Fatal(err)
	}
	if j.Title != "given title" || j.Kind != "general" || j.Brief != "given brief" || j.Model != "sonnet" || j.BaseCommit != other ||
		!slices.Equal(j.Paths, []string{"given/"}) {
		t.Errorf("explicit arguments: %+v", j)
	}
	// A complexity given alone replaces the stored model: model and complexity are one choice.
	j, err = m.Enqueue(StartRequest{Complexity: "light", Milestone: v.ID, Task: "T1"})
	if err != nil {
		t.Fatal(err)
	}
	light, _ := resolveModel(m.Config().Models, "fix", "", "light")
	if j.Model != light || j.Complexity != "light" || j.Brief != "stored brief" || j.BaseCommit != develop || !slices.Equal(j.Paths, []string{"stored/"}) {
		t.Errorf("complexity given, the rest stored: model %s (want %s) %+v", j.Model, light, j)
	}
	// Given empty paths replace the plan; a review of the task does not inherit its paths (they are a
	// fix/general declaration) and still starts.
	j, err = m.Enqueue(StartRequest{Paths: []string{}, Milestone: v.ID, Task: "T1"})
	if err != nil || len(j.Paths) != 0 {
		t.Errorf("paths: [] given: %+v %v", j, err)
	}
	j, err = m.Enqueue(StartRequest{Kind: "review", Milestone: v.ID, Task: "T1"})
	if err != nil || j.Kind != "review" || len(j.Paths) != 0 || j.Brief != "stored brief" {
		t.Errorf("a review on a task with planned paths: %+v %v", j, err)
	}
}

// The one-repository rule stays: a job_start naming another repository than the milestone's is refused
// as before, and on a task with a repository of its own the rule compares against that one.
func TestMilestoneRepoCheckComparesAgainstTheTasksRepo(t *testing.T) {
	m := newManager(t)
	ctx := context.Background()
	repoM, repoT, stray := newRepo(t), newRepo(t), newRepo(t)
	gitT(t, repoM, "branch", "integration")
	gitT(t, repoM, "commit", "-q", "--allow-empty", "-m", "main moves on")
	integration, _ := git(repoM, "rev-parse", "integration")
	v, err := m.CreateMilestone(ctx, MilestoneCreate{Title: "m", Repo: repoM, Branch: "integration", Tasks: []MilestoneTaskInput{
		{Key: "T1", Title: "old style"}, {Key: "T2", Title: "own repo", Repo: strp(repoT)}}})
	if err != nil {
		t.Fatal(err)
	}
	_, mainM, _ := milestoneRepo(repoM)
	_, mainT, _ := milestoneRepo(repoT)
	on := func(key, repo string) (*store.Job, error) {
		return m.Enqueue(StartRequest{Title: "x", Kind: "general", Brief: "b", Model: "sonnet", RepoPath: repo, Milestone: v.ID, Task: key})
	}
	// Old behaviour, to the letter.
	_, err = on("T1", stray)
	if _, main, _ := milestoneRepo(stray); err == nil || !strings.Contains(err.Error(),
		"repo "+main+" is not the repository of milestone") || !strings.Contains(err.Error(), "("+mainM+")") {
		t.Errorf("another repository on a plain task: %v", err)
	}
	j, err := on("T1", repoM)
	if err != nil || !samePath(j.RepoPath, mainM) || j.BaseCommit != integration || j.BaseBranch != "refs/heads/integration" {
		t.Errorf("the milestone's repository, its branch as the base: %+v %v", j, err)
	}
	if j, err := on("T1", ""); err != nil || j.RepoPath != "" {
		t.Errorf("a call with its own brief and no repo stays without a repo: %+v %v", j, err)
	}
	// The task's own repository is the one compared.
	if _, err := on("T2", repoM); err == nil || !strings.Contains(err.Error(), "is not the repository of task T2") ||
		!strings.Contains(err.Error(), mainT) {
		t.Errorf("the milestone's repository on a task with its own: %v", err)
	}
	j, err = on("T2", repoT)
	if err != nil || !samePath(j.RepoPath, mainT) {
		t.Errorf("the task's repository: %+v %v", j, err)
	}
	// Left out, the task's repository is taken; the milestone's branch does not resolve there, so the
	// base is the repository's HEAD.
	head, _ := git(repoT, "rev-parse", "HEAD")
	if j, err := on("T2", ""); err != nil || !samePath(j.RepoPath, mainT) || j.BaseCommit != head {
		t.Errorf("repo left out on a task with its own: %+v %v", j, err)
	}
}

// milestone_get carries the rows of a status block: one per task that is not dropped, with a label of
// at most 12 characters, a percent and the task's state.
func TestMilestonePhaseRows(t *testing.T) {
	m := newManager(t)
	ctx := context.Background()
	v, err := m.CreateMilestone(ctx, MilestoneCreate{Title: "m", Tasks: []MilestoneTaskInput{
		{Key: "T1", Title: "store"}, {Key: "T2", Title: "a very long task title", DependsOn: deps("T1"), DependsWhy: why("T1")},
		{Key: "T3", Title: "gone"}, {Key: "T4", Title: "очень длинное название"}}})
	if err != nil {
		t.Fatal(err)
	}
	if v, err = m.SetMilestone(ctx, MilestoneSet{ID: v.ID, Drop: []string{"T3"}}); err != nil {
		t.Fatal(err)
	}
	want := []MilestonePhaseRow{{Key: "T1", Label: "T1 store", Percent: 0, State: TaskReady},
		{Key: "T2", Label: "T2 a very lo", Percent: 0, State: TaskBlocked}, {Key: "T4", Label: "T4 очень дли", Percent: 0, State: TaskReady}}
	if !slices.Equal(v.Phases, want) {
		t.Fatalf("phases: %+v, want %+v", v.Phases, want)
	}
	enqueue(t, m, "b", func(r *StartRequest) { r.Milestone, r.Task = v.ID, "T1" })
	if p := tree(t, m, v.ID).Phases[0]; p.State != TaskRunning || p.Percent != 50 {
		t.Errorf("a task with a job in flight: %+v", p)
	}
	for state, pct := range map[string]int{TaskReady: 0, TaskBlocked: 0, TaskFailed: 0, TaskRunning: 50, TaskReview: 80, TaskDone: 100} {
		if got := phasePercent(state); got != pct {
			t.Errorf("percent of %s: %d, want %d", state, got, pct)
		}
	}
	// A list without the tree has no rows; with it, the same rows.
	list, _ := m.ListMilestones(ctx, MilestoneListRequest{})
	if list.Milestones[0].Phases != nil {
		t.Errorf("phases without the tree: %+v", list.Milestones[0].Phases)
	}
	list, _ = m.ListMilestones(ctx, MilestoneListRequest{Tree: true})
	if len(list.Milestones[0].Phases) != 3 {
		t.Errorf("phases with the tree: %+v", list.Milestones[0].Phases)
	}
}
