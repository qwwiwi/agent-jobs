package store

import (
	"database/sql"
	"fmt"
	"path/filepath"
	"testing"
	"time"
)

// IsDBError is for faults that pass with time. A rule of the schema that a statement broke does not:
// retrying it for ever would hide it.
func TestIsDBErrorIsOnlyForFaultsThatPass(t *testing.T) {
	s, err := Open(filepath.Join(t.TempDir(), "jobs.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	_, err = s.db.Exec(`INSERT INTO hook_sessions (session_id, transport, cwd, bound_at) VALUES ('a', NULL, '/p', 1)`)
	if err == nil {
		t.Fatal("the constraint did not refuse")
	}
	if IsDBError(fmt.Errorf("insert: %w", err)) {
		t.Fatalf("a broken constraint counts as a fault that passes: %v", err)
	}
	if !IsDBError(fmt.Errorf("x: %w", sql.ErrConnDone)) {
		t.Fatal("a closed connection does not count")
	}
	// A database another connection holds locked: busy.
	path := filepath.Join(t.TempDir(), "busy.db")
	a, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer a.Close()
	tx, err := a.db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback() }()
	if _, err := tx.Exec(`INSERT INTO hook_sessions (session_id, transport, cwd, bound_at) VALUES ('a', 'hook', '/p', 1)`); err != nil {
		t.Fatal(err)
	}
	b, err := sql.Open("sqlite", "file:"+path+"?_pragma=busy_timeout(50)")
	if err != nil {
		t.Fatal(err)
	}
	defer b.Close()
	_, err = b.Exec(`INSERT INTO hook_sessions (session_id, transport, cwd, bound_at) VALUES ('b', 'hook', '/p', ?)`, time.Now().Unix())
	if err == nil || !IsDBError(fmt.Errorf("insert: %w", err)) {
		t.Fatalf("a busy database does not count as a fault that passes: %v", err)
	}
}
