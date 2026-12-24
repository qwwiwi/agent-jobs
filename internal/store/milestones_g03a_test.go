package store

import (
	"context"
	"database/sql"
	"path/filepath"
	"slices"
	"testing"
	"time"
)

// v090MilestoneSchema is the milestone part of a v0.9.0 database: the tables as that version created
// them, with every column its migrations added (skills, depends_why, sources).
const v090MilestoneSchema = `
CREATE TABLE milestones (
	id           INTEGER PRIMARY KEY AUTOINCREMENT,
	title        TEXT NOT NULL,
	goal         TEXT NOT NULL DEFAULT '',
	repo         TEXT NOT NULL DEFAULT '',
	branch       TEXT NOT NULL DEFAULT '',
	checklist_id TEXT,
	ord          INTEGER NOT NULL DEFAULT 0,
	status       TEXT NOT NULL CHECK (status IN ('open','done','dropped')),
	max_parallel INTEGER,
	created_at   INTEGER NOT NULL,
	updated_at   INTEGER NOT NULL,
	closed_at    INTEGER,
	close_note   TEXT NOT NULL DEFAULT ''
);
CREATE TABLE milestone_tasks (
	milestone_id INTEGER NOT NULL,
	key          TEXT NOT NULL,
	title        TEXT NOT NULL,
	depends_on   TEXT NOT NULL DEFAULT '',
	covers       TEXT NOT NULL DEFAULT '',
	dropped      INTEGER NOT NULL DEFAULT 0,
	created_at   INTEGER NOT NULL,
	updated_at   INTEGER NOT NULL,
	skills       TEXT NOT NULL DEFAULT '',
	depends_why  TEXT NOT NULL DEFAULT '',
	sources      TEXT NOT NULL DEFAULT '',
	PRIMARY KEY (milestone_id, key)
);
INSERT INTO milestones (title, repo, branch, status, created_at, updated_at) VALUES ('old stage', '/r/a', 'main', 'open', 1, 1);
INSERT INTO milestone_tasks (milestone_id, key, title, depends_on, covers, skills, dropped, created_at, updated_at)
	VALUES (1, 'T1', 'old task', '', 'R01', '', 0, 1, 1);
`

// A v0.9.0 database gains the G03a columns on Open with empty defaults: the old milestone and its task
// read back unchanged, with no plan of their own and auto_start off. The statements the v0.9.0 binary
// runs (their explicit column lists) still work on the migrated tables and leave the new columns alone.
func TestMilestoneTaskPlanMigratesOldDatabase(t *testing.T) {
	path := filepath.Join(t.TempDir(), "jobs.db")
	raw, err := sql.Open("sqlite", "file:"+path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := raw.Exec(stage1Schema + v090MilestoneSchema); err != nil {
		t.Fatal(err)
	}
	_ = raw.Close()
	s, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	ctx := context.Background()
	ms, err := s.GetMilestone(ctx, 1)
	if err != nil || ms.Title != "old stage" || ms.Repo != "/r/a" || ms.Branch != "main" || ms.AutoStart {
		t.Fatalf("old milestone: %+v %v", ms, err)
	}
	tasks, err := s.MilestoneTasks(ctx, 1)
	if err != nil || len(tasks) != 1 {
		t.Fatalf("old tasks: %+v %v", tasks, err)
	}
	if o := tasks[0]; o.Title != "old task" || !slices.Equal(o.Covers, []string{"R01"}) || o.Brief != "" || o.Kind != "" ||
		o.Model != "" || o.Complexity != "" || o.Repo != "" || o.Base != "" || len(o.Paths) != 0 {
		t.Fatalf("old task got a plan: %+v", o)
	}
	// The new fields round-trip, paths with a comma included.
	now := time.Unix(1770000000, 0)
	plan := MilestoneTask{Key: "T2", Title: "planned", Brief: "do it\nline two", Kind: "fix", Model: "opus", Complexity: "hard",
		Repo: "/r/b", Base: "develop", Paths: []string{"internal/a,b.go", "docs/**"}}
	err = s.UpdateMilestone(ctx, 1, now, func(ms *Milestone, _ []MilestoneTask, _ []*Job) (*Milestone, []MilestoneTask, error) {
		next := *ms
		next.AutoStart = true
		return &next, []MilestoneTask{plan}, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	ms, _ = s.GetMilestone(ctx, 1)
	tasks, _ = s.MilestoneTasks(ctx, 1)
	if !ms.AutoStart || len(tasks) != 2 {
		t.Fatalf("after update: %+v %+v", ms, tasks)
	}
	if g := tasks[1]; g.Brief != plan.Brief || g.Kind != "fix" || g.Model != "opus" || g.Complexity != "hard" || g.Repo != "/r/b" ||
		g.Base != "develop" || !slices.Equal(g.Paths, plan.Paths) {
		t.Fatalf("plan round trip: %+v", g)
	}
	id, err := s.CreateMilestone(&Milestone{Title: "new", AutoStart: true}, []MilestoneTask{plan}, now)
	if err != nil {
		t.Fatal(err)
	}
	if ms, _ := s.GetMilestone(ctx, id); ms == nil || !ms.AutoStart {
		t.Fatalf("created with auto_start: %+v", ms)
	}
	if list, err := s.ListMilestones(ctx, MilestoneFilter{}); err != nil || len(list) != 2 {
		t.Fatalf("list: %+v %v", list, err)
	}
	// The v0.9.0 binary's writes, verbatim column lists: an insert, the task upsert and the milestone update.
	for _, q := range []string{
		`INSERT INTO milestones (title, goal, repo, branch, checklist_id, ord, status, max_parallel, created_at, updated_at)
			VALUES ('by old binary', '', '', '', NULL, 0, 'open', NULL, 2, 2)`,
		`INSERT INTO milestone_tasks (milestone_id, key, title, depends_on, covers, skills, dropped, created_at, updated_at)
			VALUES (1, 'T2', 'renamed by old binary', '', '', '', 0, 3, 3) ON CONFLICT(milestone_id, key) DO UPDATE SET title=excluded.title,
			depends_on=excluded.depends_on, covers=excluded.covers, skills=excluded.skills, dropped=excluded.dropped,
			updated_at=excluded.updated_at`,
		`UPDATE milestones SET title='old stage', goal='', branch='main', ord=0, status='open', max_parallel=NULL, closed_at=NULL,
			close_note='', updated_at=3 WHERE id=1`,
	} {
		if _, err := s.db.Exec(q); err != nil {
			t.Fatalf("v0.9.0 statement on the migrated database: %v\n%s", err, q)
		}
	}
	ms, _ = s.GetMilestone(ctx, 1)
	tasks, _ = s.MilestoneTasks(ctx, 1)
	if !ms.AutoStart || tasks[1].Title != "renamed by old binary" || tasks[1].Brief != plan.Brief || tasks[1].Repo != "/r/b" ||
		!slices.Equal(tasks[1].Paths, plan.Paths) {
		t.Fatalf("an old binary's write lost the plan: %+v %+v", ms, tasks[1])
	}
	// Opening again changes nothing (a duplicate column is skipped).
	_ = s.Close()
	s2, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer s2.Close()
	if tasks, err := s2.MilestoneTasks(ctx, 1); err != nil || len(tasks) != 2 || tasks[1].Kind != "fix" {
		t.Fatalf("second open: %+v %v", tasks, err)
	}
}
