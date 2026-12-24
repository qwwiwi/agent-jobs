package store

import (
	"database/sql"
	"errors"
	"path/filepath"
	"testing"
	"time"
)

// A database from before commit_skipped gains the column on jobs and attempts, empty for the rows that were
// there; the reason is written only to a live attempt of the running launch, is archived with its attempt and
// does not carry over to the next one.
func TestCommitSkippedColumn(t *testing.T) {
	path := filepath.Join(t.TempDir(), "jobs.db")
	s, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Insert(idemJob("j", "")); err != nil {
		t.Fatal(err)
	}
	_ = s.Close()
	raw, err := sql.Open("sqlite", "file:"+path)
	if err != nil {
		t.Fatal(err)
	}
	for _, table := range []string{"jobs", "attempts"} { // the schema of the build before
		if _, err := raw.Exec(`ALTER TABLE ` + table + ` DROP COLUMN commit_skipped`); err != nil {
			t.Fatal(err)
		}
	}
	_ = raw.Close()
	if s, err = Open(path); err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	skipped := func() string {
		t.Helper()
		j, err := s.Get("j")
		if err != nil {
			t.Fatal(err)
		}
		return j.CommitSkipped
	}
	if got := skipped(); got != "" {
		t.Fatalf("a row from before the column has %q", got)
	}
	now := time.Unix(1760000000, 0)
	if err := s.Claim("j", "tok", now); err != nil {
		t.Fatal(err)
	}
	if err := s.SetCommitSkipped("j", "other", "x"); !errors.Is(err, ErrImmutable) {
		t.Fatalf("another launch wrote the reason: %v", err)
	}
	if err := s.SetCommitSkipped("j", "tok", "big.bin"); err != nil {
		t.Fatal(err)
	}
	if err := s.Finish("j", "tok", StatusFailed, 1, 0, 1, "", now); err != nil {
		t.Fatal(err)
	}
	if err := s.SetCommitSkipped("j", "tok", "late"); !errors.Is(err, ErrImmutable) {
		t.Fatalf("an ended attempt was written to: %v", err)
	}
	if got := skipped(); got != "big.bin" {
		t.Fatalf("recorded %q", got)
	}
	if err := s.Requeue("j", ResumeLimits{MaxTurns: 1, MaxBudgetUSD: 1, TimeoutMinutes: 1}, "", ""); err != nil {
		t.Fatal(err)
	}
	if got := skipped(); got != "" {
		t.Fatalf("the next attempt starts with %q", got)
	}
	if atts, err := s.Attempts("j"); err != nil || len(atts) != 1 || atts[0].CommitSkipped != "big.bin" {
		t.Fatalf("archived attempts %+v, %v", atts, err)
	}
}
