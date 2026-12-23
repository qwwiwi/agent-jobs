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
		if _, err := s.SetFinding(id, status, "evidence", "", now); err != nil {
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
		if _, err := s.SetFinding(id, "open", "", "", now); err == nil {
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
	if _, err := s.SetFinding(id, "dismissed", " \n ", "", now); err == nil {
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
	if err := s.RecordWatcherWake(Wake{At: now, Category: "watcher", Ref: "first"}, fresh); err != nil {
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
