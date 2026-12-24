package store

import (
	"database/sql"
	"path/filepath"
	"testing"
	"time"
)

// A database whose hook_sessions and milestones tables come from before the host process, the /clear
// successor and the auto-start origin: a read-only open reads it as «no host, no origin» without an
// error, Open adds the columns and keeps every row, and an older binary's statements still run.
func TestHookSessionsColumnsAreAdditive(t *testing.T) {
	path := filepath.Join(t.TempDir(), "jobs.db")
	s, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Unix(1000, 0)
	if err := s.RecordHookSession("old", HookTransportHook, "/p", now); err != nil {
		t.Fatal(err)
	}
	id, err := s.CreateMilestone(&Milestone{Title: "m", AutoStart: true}, nil, now)
	if err != nil {
		t.Fatal(err)
	}
	// Back to the tables of the version before: the columns this change added are dropped.
	for _, col := range []string{"host_pid", "host_start", "gone_at", "cleared_at", "successor"} {
		if _, err := s.db.Exec(`ALTER TABLE hook_sessions DROP COLUMN ` + col); err != nil {
			t.Fatal(err)
		}
	}
	for _, col := range []string{"auto_session", "auto_cwd"} {
		if _, err := s.db.Exec(`ALTER TABLE milestones DROP COLUMN ` + col); err != nil {
			t.Fatal(err)
		}
	}
	_ = s.Close()

	ro, err := OpenReadOnly(path)
	if err != nil {
		t.Fatal(err)
	}
	if rec, err := ro.HookSessionRecord("old"); err != nil || rec == nil || rec.Cwd != "/p" || rec.HostPID != 0 || rec.Gone {
		t.Fatalf("read-only, before the columns: %+v, %v", rec, err)
	}
	if st, err := ro.SessionWaitState("old", "/p"); err != nil || len(st.InFlight) != 0 || st.Pending != 0 {
		t.Fatalf("read-only wait state: %+v, %v", st, err)
	}
	if open, err := ro.OpenHookSessions(); err != nil || len(open) != 0 {
		t.Fatalf("read-only open sessions: %+v, %v", open, err)
	}
	if session, cwd, err := ro.MilestoneAutoOrigin(id); err != nil || session != "" || cwd != "" {
		t.Fatalf("read-only auto origin: %q %q %v", session, cwd, err)
	}
	if got := ro.ResolveSession("old"); got != "old" {
		t.Fatalf("read-only resolve: %q", got)
	}
	_ = ro.Close()

	s, err = Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	rec, err := s.HookSessionRecord("old")
	if err != nil || rec == nil || rec.Cwd != "/p" || rec.Closed || rec.HostPID != 0 || rec.Successor != "" {
		t.Fatalf("after the migration: %+v, %v", rec, err)
	}
	// The statements of the binary before, verbatim: they name their columns and still run.
	for _, q := range []string{
		`INSERT INTO hook_sessions (session_id, transport, cwd, bound_at, closed_at) VALUES ('by-old', 'hook', '/p', 5, NULL)
			ON CONFLICT(session_id) DO UPDATE SET transport = excluded.transport, cwd = excluded.cwd,
			bound_at = excluded.bound_at, closed_at = NULL`,
		`UPDATE hook_sessions SET closed_at = 6 WHERE session_id = 'by-old'`,
	} {
		if _, err := s.db.Exec(q); err != nil {
			t.Fatalf("an older statement on the migrated database: %v\n%s", err, q)
		}
	}
	if err := s.SetHookSessionHost("old", 42, "777"); err != nil {
		t.Fatal(err)
	}
	if err := s.SetMilestoneAutoOrigin(id, "old", "/p"); err != nil {
		t.Fatal(err)
	}
	var n sql.NullInt64
	if err := s.db.QueryRow(`SELECT host_pid FROM hook_sessions WHERE session_id = 'old'`).Scan(&n); err != nil || n.Int64 != 42 {
		t.Fatalf("host after the migration: %v %v", n, err)
	}
}
