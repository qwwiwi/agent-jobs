package store

import (
	"path/filepath"
	"testing"
	"time"
)

func watcherStore(t *testing.T) *Store {
	t.Helper()
	s, err := Open(filepath.Join(t.TempDir(), "jobs.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	if err := s.InitWatcher(); err != nil {
		t.Fatal(err)
	}
	return s
}

func TestFindingKeyWrittenOnce(t *testing.T) {
	s := watcherStore(t)
	now := time.Now()
	f := Finding{Source: "audit", Word: "lost", Key: "example"}
	id, err := s.PutFinding(f, now)
	if err != nil || id == 0 {
		t.Fatalf("first insert: %d %v", id, err)
	}
	for _, status := range []string{"open", "taken", "kept", "dismissed"} {
		if _, err := s.SetFinding(id, status, new("evidence"), nil, now); err != nil {
			t.Fatal(err)
		}
		if repeat, err := s.PutFinding(f, now); err != nil || repeat != 0 {
			t.Fatalf("%s repeat: %d %v", status, repeat, err)
		}
	}
	f.Key = "resolvable"
	id, err = s.PutFinding(f, now)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.ResolveFinding("audit", f.Key, now); err != nil {
		t.Fatal(err)
	}
	if reopened, err := s.PutFinding(f, now); err != nil || reopened != id {
		t.Fatalf("reopened: %d %v", reopened, err)
	}
}

func TestFindingSetRefusesResolvedAndBaseline(t *testing.T) {
	s := watcherStore(t)
	for _, status := range []string{"resolved", "baseline"} {
		now := time.Now()
		id, err := s.PutFinding(Finding{Source: "audit", Word: "lost", Key: status, Status: status}, now)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := s.SetFinding(id, "open", nil, nil, now); err == nil {
			t.Fatalf("changed %s", status)
		}
	}
}

func TestFindingSetDismissNeedsNote(t *testing.T) {
	s := watcherStore(t)
	now := time.Now()
	id, err := s.PutFinding(Finding{Source: "audit", Word: "lost", Key: "note"}, now)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.SetFinding(id, "dismissed", new(" \n "), nil, now); err == nil {
		t.Fatal("dismissed with a blank note")
	}
}

func TestWatcherImportTransactionRollsBackOnInvalidFinding(t *testing.T) {
	s := watcherStore(t)
	now := time.Now()
	findings := []Finding{
		{Source: "audit", Word: "lost", Key: "valid"},
		{Source: "audit", Word: "ignored", Key: "invalid"},
	}
	marks := []WatcherReadEntry{{Key: "entry", Day: now.UTC().Format(time.DateOnly)}}
	if _, err := s.ImportWatcher(findings, marks, now); err == nil {
		t.Fatal("invalid fixed word accepted")
	}
	rows, err := s.Findings("", "")
	read, rerr := s.WatcherEntryRead("entry")
	if err != nil || len(rows) != 0 || rerr != nil || read {
		t.Fatalf("partial import: rows=%v read=%v: %v %v", rows, read, err, rerr)
	}
}

func TestWatcherWakeReceiptLeavesReopenedFindingPending(t *testing.T) {
	s := watcherStore(t)
	now := time.Now()
	f := Finding{Source: "audit", Word: "lost", Key: "example"}
	if _, err := s.PutFinding(f, now); err != nil {
		t.Fatal(err)
	}
	fresh, _, err := s.WatcherWakeFindings(now, 8)
	if err != nil || len(fresh) != 1 {
		t.Fatalf("initial candidates: %v %v", fresh, err)
	}
	if err := s.ResolveFinding(f.Source, f.Key, now); err != nil {
		t.Fatal(err)
	}
	if _, err := s.PutFinding(f, now); err != nil {
		t.Fatal(err)
	}
	if err := s.RecordWatcherWake(Wake{At: now, Category: "watcher", Ref: "first"}, now, fresh); err != nil {
		t.Fatal(err)
	}
	fresh, _, err = s.WatcherWakeFindings(now, 8)
	if err != nil || len(fresh) != 1 {
		t.Fatalf("reopened finding must still wake: %v %v", fresh, err)
	}
}

func TestFindingLegacyImportMatchesLaterSpannedQuote(t *testing.T) {
	s := watcherStore(t)
	now := time.Now()
	legacy := Finding{Source: "dialogue", Word: "request", Entry: "entry", Quote: "please review the result", Status: "dismissed"}
	if count, err := s.ImportWatcher([]Finding{legacy}, nil, now); err != nil || count != 1 {
		t.Fatalf("legacy import: %d %v", count, err)
	}
	withSpan := legacy
	withSpan.Status = "open"
	withSpan.QuoteStart = 20
	withSpan.QuoteEnd = 44
	if id, err := s.PutFinding(withSpan, now); err != nil || id != 0 {
		t.Fatalf("previously dismissed quote returned: %d %v", id, err)
	}
}

func TestFindingSetPreservesOmittedFields(t *testing.T) {
	s := watcherStore(t)
	now := time.Now()
	id, err := s.PutFinding(Finding{Source: "audit", Word: "lost", Key: "finding"}, now)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.SetFinding(id, "dismissed", new("already reviewed"), new("item 7"), now); err != nil {
		t.Fatal(err)
	}
	f, err := s.SetFinding(id, "open", nil, nil, now)
	if err != nil || f.Note != "already reviewed" || f.Ref != "item 7" {
		t.Fatalf("triage details after reopening: %q, %q, %v", f.Note, f.Ref, err)
	}
	f, err = s.SetFinding(id, "taken", nil, new(""), now)
	if err != nil || f.Note != "already reviewed" || f.Ref != "" {
		t.Fatalf("explicit reference clear: %q, %q, %v", f.Note, f.Ref, err)
	}
}

func TestInitWatcherMigratesExistingSchema(t *testing.T) {
	s, err := Open(filepath.Join(t.TempDir(), "jobs.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if _, err := s.db.Exec(watcherSchema); err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	id, err := s.PutFinding(Finding{Source: "audit", Word: "lost", Key: "existing", ExportTries: 3}, now)
	if err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if err := s.InitWatcher(); err != nil {
			t.Fatal(err)
		}
	}
	var tries int
	var after int64
	if err := s.db.QueryRow("SELECT export_tries, export_after FROM watcher_findings WHERE id=?", id).Scan(&tries, &after); err != nil || tries != 3 || after != 0 {
		t.Fatalf("migration changed existing export state: %d %d %v", tries, after, err)
	}
	if _, err := s.WatcherDialogueReadFrom(); err != nil {
		t.Fatalf("first init did not install the dialogue cursor: %v", err)
	}
}
