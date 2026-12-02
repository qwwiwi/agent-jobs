package store

import (
	"errors"
	"path/filepath"
	"slices"
	"testing"
	"time"
)

// A store created before merge_gate_repos gets the table on Open; names are added (sorted, no
// duplicates, none with a comma), and retiring a repository records its latest approval's seq and forgets
// its names; a repository without an approval cannot be retired.
func TestGateRepos(t *testing.T) {
	path := filepath.Join(t.TempDir(), "jobs.db")
	s, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.Exec(`DROP TABLE merge_gate_repos`); err != nil {
		t.Fatal(err)
	}
	if g, err := s.GateRepoOf("/r"); err != nil || g.Repo != "" {
		t.Fatalf("no table: %+v %v", g, err)
	}
	_ = s.Close()
	if s, err = Open(path); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	defer s.Close()
	if g, err := s.GateRepoOf("/r"); err != nil || g.Repo != "" || g.Names != nil {
		t.Fatalf("no record: %+v %v", g, err)
	}
	if err := s.AddGateRepoNames("/r", []string{"b/x", "a/y"}); err != nil {
		t.Fatal(err)
	}
	if err := s.AddGateRepoNames("/r", []string{"a/y", "c/z"}); err != nil {
		t.Fatal(err)
	}
	if err := s.AddGateRepoNames("/r", []string{"a,b/c"}); err == nil {
		t.Fatal("a name with a comma stored")
	}
	if g, err := s.GateRepoOf("/r"); err != nil || g.Repo != "/r" || !slices.Equal(g.Names, []string{"a/y", "b/x", "c/z"}) || g.RetiredSeq != 0 {
		t.Fatalf("names: %+v %v", g, err)
	}
	if _, err := s.RetireGateRepo("/r"); !errors.Is(err, ErrNotGated) {
		t.Fatalf("retired without an approval: %v", err)
	}
	for range 2 {
		if err := s.PutApproval(ChecklistApproval{Repo: "/r", ChecklistID: "demo", Version: 1, ChecklistSHA256: "h", BriefSHA256: "b",
			Quote: "yes", ApprovedAt: time.Now()}); err != nil {
			t.Fatal(err)
		}
	}
	last, err := s.LatestApproval("/r")
	if err != nil {
		t.Fatal(err)
	}
	seq, err := s.RetireGateRepo("/r")
	if err != nil || seq != last.Seq {
		t.Fatalf("retire: %d %v (latest %d)", seq, err, last.Seq)
	}
	if g, err := s.GateRepoOf("/r"); err != nil || g.Names != nil || g.RetiredSeq != last.Seq {
		t.Fatalf("after retire: %+v %v", g, err)
	}
}

// The shipped record (#99): a merge_gate_repos table from before it gets its columns on Open (a
// read-only store opened before that reads no shipped record); MarkGateShipped keeps the names and the
// retirement; ReleasePassesAt lists the passes at one checklist id, version and hash, newest first.
func TestGateRepoShipped(t *testing.T) {
	path := filepath.Join(t.TempDir(), "jobs.db")
	s, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	for _, q := range []string{`DROP TABLE merge_gate_repos`, `CREATE TABLE merge_gate_repos (repo TEXT PRIMARY KEY,
		names TEXT NOT NULL DEFAULT '', retired_seq INTEGER NOT NULL DEFAULT 0, updated_at INTEGER NOT NULL)`,
		`INSERT INTO merge_gate_repos (repo, names, retired_seq, updated_at) VALUES ('/r', 'a/y', 3, 1)`} {
		if _, err := s.db.Exec(q); err != nil {
			t.Fatal(err)
		}
	}
	_ = s.Close()
	ro, err := OpenReadOnly(path)
	if err != nil {
		t.Fatal(err)
	}
	if g, err := ro.GateRepoOf("/r"); err != nil || g.RetiredSeq != 3 || g.ShippedSeq != 0 || !slices.Equal(g.Names, []string{"a/y"}) {
		t.Fatalf("old table, read-only: %+v %v", g, err)
	}
	_ = ro.Close()
	if s, err = Open(path); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	defer s.Close()
	if err := s.MarkGateShipped("/r", 0, "abc", time.Now()); err == nil {
		t.Fatal("shipped without a seq")
	}
	at := time.Unix(1_800_000_000, 0).UTC()
	if err := s.MarkGateShipped("/r", 5, "abc", at); err != nil {
		t.Fatal(err)
	}
	if g, err := s.GateRepoOf("/r"); err != nil || g.RetiredSeq != 3 || g.ShippedSeq != 5 || g.ShippedSHA != "abc" ||
		!g.ShippedAt.Equal(at) || !slices.Equal(g.Names, []string{"a/y"}) {
		t.Fatalf("shipped: %+v %v", g, err)
	}
	if err := s.MarkGateShipped("/new", 7, "def", at); err != nil {
		t.Fatal(err)
	}
	if g, err := s.GateRepoOf("/new"); err != nil || g.ShippedSeq != 7 || g.Names != nil || g.RetiredSeq != 0 {
		t.Fatalf("shipped, new record: %+v %v", g, err)
	}

	for i, p := range []ReleasePass{
		{Repo: "/r", SHA: "s1", ChecklistID: "demo", Version: 2, ChecklistSHA256: "h", CreatedAt: at},
		{Repo: "/r", SHA: "s2", ChecklistID: "demo", Version: 2, ChecklistSHA256: "h", CreatedAt: at.Add(time.Hour)},
		{Repo: "/r", SHA: "s3", ChecklistID: "demo", Version: 2, ChecklistSHA256: "other", CreatedAt: at},
		{Repo: "/r", SHA: "s4", ChecklistID: "demo", Version: 1, ChecklistSHA256: "h", CreatedAt: at},
		{Repo: "/x", SHA: "s5", ChecklistID: "demo", Version: 2, ChecklistSHA256: "h", CreatedAt: at},
	} {
		if err := s.PutReleasePass(p); err != nil {
			t.Fatalf("%d: %v", i, err)
		}
	}
	ps, err := s.ReleasePassesAt("/r", "demo", 2, "h")
	if err != nil || len(ps) != 2 || ps[0].SHA != "s2" || ps[1].SHA != "s1" {
		t.Fatalf("passes: %+v %v", ps, err)
	}
}

// Every retirement is appended to the audit log (merge_gate_retirements) with the approval it retired:
// the owner's own (terminal) as by owner, the agent's on the owner's word with the agent, the message
// id and the quote. A word without a message id, a quote or an agent is refused and retires nothing.
func TestGateRetirementRecord(t *testing.T) {
	s, err := Open(filepath.Join(t.TempDir(), "jobs.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if r, err := s.LatestGateRetirement("/r"); err != nil || r != nil {
		t.Fatalf("no retirement yet: %+v %v", r, err)
	}
	if err := s.PutApproval(ChecklistApproval{Repo: "/r", ChecklistID: "demo", Version: 2, ChecklistSHA256: "h2", BriefSHA256: "b",
		Quote: "yes", ApprovedAt: time.Now()}); err != nil {
		t.Fatal(err)
	}
	at := time.Unix(1_800_000_000, 0).UTC()
	for _, w := range []GateOwnerWord{{Agent: "", MessageID: "7", Quote: "retire"}, {Agent: "a", MessageID: "", Quote: "retire"},
		{Agent: "a", MessageID: "7", Quote: " "}} {
		if _, err := s.RetireGateRepoOnOwnerWord("/r", w, at); err == nil {
			t.Fatalf("stored %+v", w)
		}
	}
	if g, err := s.GateRepoOf("/r"); err != nil || g.RetiredSeq != 0 {
		t.Fatalf("a refused word retired: %+v %v", g, err)
	}
	if _, err := s.RetireGateRepoOnOwnerWord("/none", GateOwnerWord{Agent: "a", MessageID: "7", Quote: "retire"}, at); !errors.Is(err, ErrNotGated) {
		t.Fatalf("ungated: %v", err)
	}
	seq, err := s.RetireGateRepoOnOwnerWord("/r", GateOwnerWord{Agent: "thrall", MessageID: "85630", Quote: "retire it", Session: "claude pid 7"}, at)
	if err != nil {
		t.Fatal(err)
	}
	r, err := s.LatestGateRetirement("/r")
	if err != nil || r == nil {
		t.Fatalf("record: %+v %v", r, err)
	}
	want := GateRetirement{ID: r.ID, Repo: "/r", ApprovalSeq: seq, ChecklistID: "demo", Version: 2, ChecklistSHA256: "h2",
		By: RetiredByAgent, Agent: "thrall", MessageID: "85630", Quote: "retire it", Session: "claude pid 7", At: at}
	if *r != want || r.ID == 0 {
		t.Fatalf("record: %+v, want %+v", *r, want)
	}
	if g, err := s.GateRepoOf("/r"); err != nil || g.RetiredSeq != seq {
		t.Fatalf("retired: %+v %v", g, err)
	}
	// The owner's own retirement is appended too; the log keeps both.
	if _, err := s.RetireGateRepo("/r"); err != nil {
		t.Fatal(err)
	}
	r2, err := s.LatestGateRetirement("/r")
	if err != nil || r2 == nil || r2.By != RetiredByOwner || r2.Agent != "" || r2.MessageID != "" || r2.ID <= r.ID || r2.ChecklistSHA256 != "h2" {
		t.Fatalf("owner record: %+v %v", r2, err)
	}
	all, err := s.GateRetirements("/r")
	if err != nil || len(all) != 2 || all[0] != want || all[1].By != RetiredByOwner {
		t.Fatalf("log: %+v %v", all, err)
	}
}

// A store whose retirement log was created before the log had the session column gets the column on
// Open: its old rows read with an empty session, new rows carry theirs.
func TestGateRetirementSessionColumnAdded(t *testing.T) {
	path := filepath.Join(t.TempDir(), "jobs.db")
	s, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.PutApproval(ChecklistApproval{Repo: "/r", ChecklistID: "demo", Version: 1, ChecklistSHA256: "h", BriefSHA256: "b",
		Quote: "yes", ApprovedAt: time.Now()}); err != nil {
		t.Fatal(err)
	}
	for _, q := range []string{`DROP TABLE merge_gate_retirements`, `CREATE TABLE merge_gate_retirements (
		id INTEGER PRIMARY KEY AUTOINCREMENT, repo TEXT NOT NULL, approval_seq INTEGER NOT NULL, checklist_id TEXT NOT NULL,
		version INTEGER NOT NULL, checklist_sha256 TEXT NOT NULL, retired_by TEXT NOT NULL, agent TEXT NOT NULL DEFAULT '',
		message_id TEXT NOT NULL DEFAULT '', quote TEXT NOT NULL DEFAULT '', retired_at INTEGER NOT NULL)`,
		`INSERT INTO merge_gate_retirements (repo, approval_seq, checklist_id, version, checklist_sha256, retired_by, retired_at)
		VALUES ('/r', 1, 'demo', 1, 'h', 'owner', 1800000000)`} {
		if _, err := s.db.Exec(q); err != nil {
			t.Fatal(err)
		}
	}
	_ = s.Close()
	if s, err = Open(path); err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if r, err := s.LatestGateRetirement("/r"); err != nil || r == nil || r.By != RetiredByOwner || r.Session != "" {
		t.Fatalf("old row: %+v %v", r, err)
	}
	if _, err := s.RetireGateRepoOnOwnerWord("/r", GateOwnerWord{Agent: "a", MessageID: "7", Quote: "retire", Session: "claude pid 9"},
		time.Now()); err != nil {
		t.Fatal(err)
	}
	if r, err := s.LatestGateRetirement("/r"); err != nil || r == nil || r.Session != "claude pid 9" {
		t.Fatalf("new row: %+v %v", r, err)
	}
}
