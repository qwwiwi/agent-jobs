package store

import (
	"database/sql"
	"path/filepath"
	"testing"
	"time"
)

// The migration is additive: a database from before the table gets it on the next Open with every
// other row untouched, and a read-only open of an old database reads «no record» instead of failing.
func TestSessionDeliveryMigrationIsAdditive(t *testing.T) {
	path := filepath.Join(t.TempDir(), "jobs.db")
	s, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Unix(1_800_000_000, 0)
	if err := s.Insert(&Job{ID: "j1", Agent: "a", Title: "t", Kind: "fix", Brief: "b", Status: StatusQueued, Model: "sonnet", CreatedAt: now}); err != nil {
		t.Fatal(err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	raw, err := sql.Open("sqlite", "file:"+path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := raw.Exec(`DROP TABLE session_deliveries`); err != nil {
		t.Fatalf("the table is not there after Open: %v", err)
	}
	_ = raw.Close()

	ro, err := OpenReadOnly(path)
	if err != nil {
		t.Fatal(err)
	}
	if st, err := ro.SessionWaitState("s1", "/p"); err != nil || len(st.InFlight) != 0 || st.Pending != 0 {
		t.Fatalf("old database read-only: %+v, %v", st, err)
	}
	if rec, err := ro.SessionDelivery("j1"); err != nil || rec != nil {
		t.Fatalf("old database read-only: %+v, %v", rec, err)
	}
	_ = ro.Close()

	s, err = Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if j, err := s.Get("j1"); err != nil || j.Title != "t" {
		t.Fatalf("job row after the migration: %+v, %v", j, err)
	}
	if err := s.SetJobOrigin("j1", "s1", "/p", now); err != nil {
		t.Fatal(err)
	}
	if st, err := s.SessionWaitState("s1", "/p"); err != nil || len(st.InFlight) != 1 {
		t.Fatalf("after the migration: %+v, %v", st, err)
	}
}

// A resumed job ends a second time: its new attempt's line is due again, to the session that
// resumed it when that is recorded, and the first attempt's delivery does not hide it.
func TestSessionDeliveryNewAttemptIsDueAgain(t *testing.T) {
	s, err := Open(filepath.Join(t.TempDir(), "jobs.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	now := time.Unix(1_800_000_000, 0)
	if err := s.Insert(&Job{ID: "j1", Agent: "a", Title: "t", Kind: "fix", Brief: "b", Status: StatusFailed, Model: "sonnet", CreatedAt: now, Attempt: 1}); err != nil {
		t.Fatal(err)
	}
	if err := s.SetJobOrigin("j1", "s1", "/p", now); err != nil {
		t.Fatal(err)
	}
	if err := s.SessionLineDue("j1", 1, "first", now); err != nil {
		t.Fatal(err)
	}
	got, err := s.ClaimSessionLines("s1", "/p", "hook-wait", "tok1", now, time.Minute)
	if err != nil || len(got) != 1 || got[0].Line != "first" || got[0].Attempt != 1 {
		t.Fatalf("first attempt: %+v, %v", got, err)
	}
	if err := s.ConfirmSessionLines("tok1", now); err != nil {
		t.Fatal(err)
	}
	// The same attempt reported due again (a retried notify step) changes nothing.
	if err := s.SessionLineDue("j1", 1, "first, later wording", now); err != nil {
		t.Fatal(err)
	}
	if got, _ := s.ClaimSessionLines("s1", "/p", "hook-wait", "tok2", now, time.Minute); len(got) != 0 {
		t.Fatalf("the same attempt became due twice: %+v", got)
	}
	if err := s.SessionLineDue("j1", 2, "second", now.Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	got, err = s.ClaimSessionLines("s1", "/p", "prompt", "tok3", now.Add(time.Hour), time.Minute)
	if err != nil || len(got) != 1 || got[0].Line != "second" || got[0].Attempt != 2 {
		t.Fatalf("second attempt: %+v, %v", got, err)
	}
	if err := s.ConfirmSessionLines("tok3", now.Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	last, err := s.LastSessionDelivery("s1")
	if err != nil || last == nil || last.JobID != "j1" || last.Via != "prompt" || last.Attempt != 2 {
		t.Fatalf("last delivery: %+v, %v", last, err)
	}
	if err := s.MarkNotified("j1", now.Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	if err := s.PruneSessionDeliveries(now.Add(2 * time.Hour)); err != nil {
		t.Fatal(err)
	}
	if rec, _ := s.SessionDelivery("j1"); rec != nil {
		t.Fatalf("an old delivered record was not pruned: %+v", rec)
	}
}

// A job from long ago that is resumed: its record is fresh again, and no record is pruned while its
// job has not been notified, so the new attempt's line still finds its session.
func TestSessionDeliveryPruneSparesAResumedJob(t *testing.T) {
	s, err := Open(filepath.Join(t.TempDir(), "jobs.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	old := time.Unix(1_800_000_000, 0)
	now := old.Add(40 * 24 * time.Hour)
	for _, id := range []string{"resumed", "ended"} {
		if err := s.Insert(&Job{ID: id, Agent: "a", Title: "t", Kind: "fix", Brief: "b", Status: StatusFailed, Model: "sonnet", CreatedAt: old, FinishedAt: &old}); err != nil {
			t.Fatal(err)
		}
		if err := s.SetJobOrigin(id, "s1", "/p", old); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.SetJobOrigin("resumed", "s2", "/p", now); err != nil {
		t.Fatal(err)
	}
	if err := s.PruneSessionDeliveries(now.Add(-30 * 24 * time.Hour)); err != nil {
		t.Fatal(err)
	}
	if rec, _ := s.SessionDelivery("resumed"); rec == nil || rec.SessionID != "s2" {
		t.Fatalf("the record of a resumed job was pruned: %+v", rec)
	}
	// "ended" failed and was never notified: its line is still to come, so its record stays too.
	if rec, _ := s.SessionDelivery("ended"); rec == nil {
		t.Fatal("the record of a job that was not notified yet was pruned")
	}
	if err := s.MarkNotified("ended", now); err != nil {
		t.Fatal(err)
	}
	if err := s.PruneSessionDeliveries(now.Add(-30 * 24 * time.Hour)); err != nil {
		t.Fatal(err)
	}
	if rec, _ := s.SessionDelivery("ended"); rec != nil {
		t.Fatalf("an old record of a notified job was kept: %+v", rec)
	}
}
