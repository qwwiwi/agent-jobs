package store

import (
	"context"
	"errors"
	"path/filepath"
	"testing"
	"time"
)

// G03b: the ledger row of an automatic start and its job are one transaction, so two starts of the same
// task and generation leave one job, and a task that already has a job is never started by the daemon.
func TestAutoStartLedgerInsertsOneJob(t *testing.T) {
	s, err := Open(filepath.Join(t.TempDir(), "jobs.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	ctx := context.Background()
	now := time.Now()
	mid, _ := s.CreateMilestone(&Milestone{Title: "c", AutoStart: true},
		[]MilestoneTask{{Key: "T1", Title: "x"}, {Key: "T2", Title: "y"}, {Key: "T3", Title: "z"}}, now)

	first := milestoneJob("a", mid, "T1", now)
	first.AutoStart = &AutoStartRef{Generation: 1, Plan: "p1"}
	if err := s.Insert(first); err != nil {
		t.Fatalf("first automatic start: %v", err)
	}
	second := milestoneJob("b", mid, "T1", now)
	second.AutoStart = &AutoStartRef{Generation: 1, Plan: "p1"}
	if err := s.Insert(second); !errors.Is(err, ErrAutoStartExists) {
		t.Fatalf("second automatic start of the same task and generation: %v, want ErrAutoStartExists", err)
	}
	// Another generation of a task that has a job is refused too: the job is what counts.
	third := milestoneJob("c", mid, "T1", now)
	third.AutoStart = &AutoStartRef{Generation: 2, Plan: "p2"}
	if err := s.Insert(third); !errors.Is(err, ErrAutoStartExists) {
		t.Fatalf("automatic start of a task that has a job: %v, want ErrAutoStartExists", err)
	}
	jobs, err := s.MilestoneJobs(ctx, mid)
	if err != nil || len(jobs) != 1 || jobs[0].ID != "a" {
		t.Fatalf("jobs: %+v %v", jobs, err)
	}
	rows, err := s.MilestoneAutoStarts(ctx, mid)
	if err != nil || len(rows) != 1 || rows[0].TaskKey != "T1" || rows[0].Generation != 1 || rows[0].JobID != "a" ||
		rows[0].Plan != "p1" || rows[0].Error != "" || rows[0].AnnouncedAt != nil {
		t.Fatalf("ledger: %+v %v", rows, err)
	}

	// A manual job (no ledger reference) is inserted as before and writes no ledger row.
	if err := s.Insert(milestoneJob("m", mid, "T2", now)); err != nil {
		t.Fatal(err)
	}
	// A job the codex cap keeps out leaves no ledger row behind.
	capped := milestoneJob("d", mid, "T3", now)
	capped.Runner = RunnerCodex
	capped.AutoStart = &AutoStartRef{Generation: 1, Plan: "p"}
	if ok, err := s.InsertCapped(capped, now.Add(-time.Hour), 0); err != nil || ok {
		t.Fatalf("capped insert: ok=%v err=%v", ok, err)
	}
	if rows, _ := s.MilestoneAutoStarts(ctx, mid); len(rows) != 1 {
		t.Fatalf("ledger after a manual job and a capped one: %+v", rows)
	}
}

// A refused start is recorded once per task and generation; the announcement mark and the gate's hold
// reason round-trip.
func TestAutoStartRefusalAnnouncementAndHold(t *testing.T) {
	s, err := Open(filepath.Join(t.TempDir(), "jobs.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	ctx := context.Background()
	now := time.Unix(1790000000, 0)
	mid, _ := s.CreateMilestone(&Milestone{Title: "c", AutoStart: true}, []MilestoneTask{{Key: "T1", Title: "x"}, {Key: "T2", Title: "y"}}, now)
	refusal := AutoStart{MilestoneID: mid, TaskKey: "T1", Generation: 1, Plan: "p1", Error: "base \"gone\": not found"}
	if err := s.RecordAutoStartRefusal(refusal, now); err != nil {
		t.Fatal(err)
	}
	if err := s.RecordAutoStartRefusal(refusal, now); !errors.Is(err, ErrAutoStartExists) {
		t.Fatalf("second refusal of the same generation: %v", err)
	}
	j := milestoneJob("a", mid, "T2", now)
	j.AutoStart = &AutoStartRef{Generation: 1, Plan: "p"}
	if err := s.Insert(j); err != nil {
		t.Fatal(err)
	}
	// A started job and a refused start are announced, each once.
	pending, err := s.PendingAutoStartAnnouncements(ctx)
	if err != nil || len(pending) != 2 || pending[0].TaskKey != "T1" || pending[0].JobID != "" || pending[1].JobID != "a" {
		t.Fatalf("pending announcements: %+v %v", pending, err)
	}
	if err := s.MarkAutoStartsAnnounced(pending, now, nil); err != nil {
		t.Fatal(err)
	}
	if pending, _ := s.PendingAutoStartAnnouncements(ctx); len(pending) != 0 {
		t.Fatalf("announced twice: %+v", pending)
	}
	rows, _ := s.MilestoneAutoStarts(ctx, mid)
	if len(rows) != 2 || rows[0].Error == "" || rows[0].JobID != "" || rows[1].AnnouncedAt == nil {
		t.Fatalf("ledger: %+v", rows)
	}

	if r, err := s.AutoStartHold(ctx); err != nil || r != "" {
		t.Fatalf("hold on a fresh store: %q %v", r, err)
	}
	if err := s.SetAutoStartHold("gate said no", now); err != nil {
		t.Fatal(err)
	}
	if r, _ := s.AutoStartHold(ctx); r != "gate said no" {
		t.Fatalf("hold: %q", r)
	}
	if err := s.SetAutoStartHold("", now); err != nil {
		t.Fatal(err)
	}
	if r, _ := s.AutoStartHold(ctx); r != "" {
		t.Fatalf("hold after clear: %q", r)
	}
}
