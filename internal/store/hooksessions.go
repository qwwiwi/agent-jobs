package store

import (
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"
)

// hook_sessions holds one row per session the plugin's hooks serve, keyed by Claude Code's session_id
// (`hook bind --source plugin`, the plugin's SessionStart hook). It is what makes a binding possible
// without tmux, and what the hooks registered by hand in settings.json read to stay quiet in a session
// the plugin already serves. hook_session (one row, the tmux binding) is not touched by it.
const hookSessionsSchema = `
CREATE TABLE IF NOT EXISTS hook_sessions (
	session_id TEXT PRIMARY KEY,
	transport  TEXT NOT NULL,
	cwd        TEXT NOT NULL,
	bound_at   INTEGER NOT NULL,
	closed_at  INTEGER
);
`

// hookSessionsMigrations add columns to hook_sessions (run after hookSessionsSchema; a duplicate column is
// skipped). All additive: a binary without them names its columns and leaves these alone.
var hookSessionsMigrations = []string{
	// The process that hosts the session (the Claude Code process, as the SessionStart hook saw it) and
	// its start time; 0 and '' when it could not be identified for certain.
	`ALTER TABLE hook_sessions ADD COLUMN host_pid INTEGER NOT NULL DEFAULT 0`,
	`ALTER TABLE hook_sessions ADD COLUMN host_start TEXT NOT NULL DEFAULT ''`,
	// When the host process was found gone without a SessionEnd (a crash, a reboot): the session's lines
	// then go to the next session of its project directory. NULL = not found gone.
	`ALTER TABLE hook_sessions ADD COLUMN gone_at INTEGER`,
	// When the session ended by /clear, and the session id that took its place in the same process.
	`ALTER TABLE hook_sessions ADD COLUMN cleared_at INTEGER`,
	`ALTER TABLE hook_sessions ADD COLUMN successor TEXT NOT NULL DEFAULT ''`,
}

// How a job-done line reaches a recorded session.
const (
	// HookTransportTmux: the session runs in the notify tmux pane and is also the tmux-bound one.
	HookTransportTmux = "tmux"
	// HookTransportHook: no tmux pane; the session is reached through its hooks only.
	HookTransportHook = "hook"
)

// HookSessionRecord is one row of hook_sessions.
type HookSessionRecord struct {
	SessionID string
	Transport string
	// Cwd is the session's working directory at its last SessionStart.
	Cwd string
	// BoundAt is the session's last SessionStart (startup, resume, clear or compaction).
	BoundAt time.Time
	// Closed is true after the session's SessionEnd, until it starts again.
	Closed bool
	// HostPID and HostStart identify the process that hosts the session (0 and "" = not identified).
	HostPID   int
	HostStart string
	// Gone is true once the host process was found gone without a SessionEnd.
	Gone bool
	// Successor is the session id that took this one's place after /clear ("" = none known).
	Successor string
}

// Open reports whether the session can still take its own lines: not ended and not found gone.
func (r *HookSessionRecord) Open() bool { return r != nil && !r.Closed && !r.Gone }

// missingColumn reports an error of a database from before a column (opened read-only, so not migrated).
func missingColumn(err error) bool {
	return err != nil && strings.Contains(err.Error(), "no such column")
}

// RecordHookSession records sessionID as served by the plugin's hooks, or refreshes its record: a
// session that starts again (a resume, a compaction) is open again.
func (s *Store) RecordHookSession(sessionID, transport, cwd string, now time.Time) error {
	if sessionID == "" {
		return errors.New("record hook session: empty session id")
	}
	_, err := s.db.Exec(`INSERT INTO hook_sessions (session_id, transport, cwd, bound_at, closed_at) VALUES (?, ?, ?, ?, NULL)
		ON CONFLICT(session_id) DO UPDATE SET transport = excluded.transport, cwd = excluded.cwd,
			bound_at = excluded.bound_at, closed_at = NULL, host_pid = 0, host_start = '', gone_at = NULL,
			cleared_at = NULL, successor = ''`, sessionID, transport, cwd, now.Unix())
	if err != nil {
		return fmt.Errorf("record hook session: %w", err)
	}
	return nil
}

// HookSessionRecord returns the record of sessionID, nil when there is none. A database from before
// the table existed (opened read-only, so not migrated) has no record of any session.
func (s *Store) HookSessionRecord(sessionID string) (*HookSessionRecord, error) {
	rec := HookSessionRecord{SessionID: sessionID}
	var at int64
	var closed, gone sql.NullInt64
	err := s.db.QueryRow(`SELECT transport, cwd, bound_at, closed_at, host_pid, host_start, gone_at, successor
		FROM hook_sessions WHERE session_id = ?`, sessionID).
		Scan(&rec.Transport, &rec.Cwd, &at, &closed, &rec.HostPID, &rec.HostStart, &gone, &rec.Successor)
	if missingColumn(err) {
		err = s.db.QueryRow(`SELECT transport, cwd, bound_at, closed_at FROM hook_sessions WHERE session_id = ?`, sessionID).
			Scan(&rec.Transport, &rec.Cwd, &at, &closed)
	}
	switch {
	case errors.Is(err, sql.ErrNoRows):
		return nil, nil
	case err != nil && strings.Contains(err.Error(), "no such table"):
		return nil, nil
	case err != nil:
		return nil, fmt.Errorf("hook session record: %w", err)
	}
	rec.BoundAt = time.Unix(at, 0)
	rec.Closed, rec.Gone = closed.Valid, gone.Valid
	return &rec, nil
}

// SetHookSessionHost records the process that hosts sessionID: its pid and start time.
func (s *Store) SetHookSessionHost(sessionID string, pid int, start string) error {
	if _, err := s.db.Exec(`UPDATE hook_sessions SET host_pid = ?, host_start = ?, gone_at = NULL WHERE session_id = ?`,
		pid, start, sessionID); err != nil {
		return fmt.Errorf("hook session host: %w", err)
	}
	return nil
}

// MarkHookSessionGone records that the host process of sessionID was found gone. The record stays open
// for the session's own hooks (should it live after all); only its lines go to the project's next session.
func (s *Store) MarkHookSessionGone(sessionID string, now time.Time) error {
	if _, err := s.db.Exec(`UPDATE hook_sessions SET gone_at = ? WHERE session_id = ? AND gone_at IS NULL AND closed_at IS NULL`,
		now.Unix(), sessionID); err != nil {
		return fmt.Errorf("hook session gone: %w", err)
	}
	return nil
}

// ForgetHookSessionHost drops what is recorded about the host process of sessionID: the session proved
// alive although its recorded host is gone, so the host was not the session's process.
func (s *Store) ForgetHookSessionHost(sessionID string) error {
	if _, err := s.db.Exec(`UPDATE hook_sessions SET host_pid = 0, host_start = '', gone_at = NULL WHERE session_id = ?`, sessionID); err != nil {
		return fmt.Errorf("hook session host: %w", err)
	}
	return nil
}

// MarkHookSessionCleared closes the record of sessionID as ended by /clear.
func (s *Store) MarkHookSessionCleared(sessionID string, now time.Time) error {
	if _, err := s.db.Exec(`UPDATE hook_sessions SET closed_at = ?, cleared_at = ? WHERE session_id = ?`, now.Unix(), now.Unix(), sessionID); err != nil {
		return fmt.Errorf("close hook session: %w", err)
	}
	return nil
}

// AdoptClearedSession makes newID the successor of the session that /clear ended in the same host
// process (pid, start) and project directory since the given time, and moves that session's lines not
// shown yet to newID. It returns the old session id, "" when there is no such session or more than one
// (several sessions of one process were cleared together): then nothing is changed.
func (s *Store) AdoptClearedSession(newID string, pid int, start, cwd string, since time.Time) (string, error) {
	if pid <= 0 || start == "" {
		return "", nil
	}
	tx, err := s.db.Begin()
	if err != nil {
		return "", fmt.Errorf("adopt cleared session: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	rows, err := tx.Query(`SELECT session_id FROM hook_sessions WHERE cleared_at IS NOT NULL AND cleared_at >= ?
		AND host_pid = ? AND host_start = ? AND cwd = ? AND successor = '' AND session_id <> ? LIMIT 2`,
		since.Unix(), pid, start, cwd, newID)
	if err != nil {
		return "", fmt.Errorf("adopt cleared session: %w", err)
	}
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			return "", fmt.Errorf("adopt cleared session: %w", err)
		}
		ids = append(ids, id)
	}
	if err := rows.Close(); err != nil {
		return "", fmt.Errorf("adopt cleared session: %w", err)
	}
	if len(ids) != 1 {
		return "", nil
	}
	if _, err := tx.Exec(`UPDATE hook_sessions SET successor = ? WHERE session_id = ?`, newID, ids[0]); err != nil {
		return "", fmt.Errorf("adopt cleared session: %w", err)
	}
	if _, err := tx.Exec(`UPDATE session_deliveries SET session_id = ? WHERE session_id = ? AND delivered_at IS NULL`, newID, ids[0]); err != nil {
		return "", fmt.Errorf("adopt cleared session: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return "", fmt.Errorf("adopt cleared session: %w", err)
	}
	return ids[0], nil
}

// ResolveSession follows the successors of sessionID (a session ended by /clear lives on under a new
// id) and returns the id that is current. An unknown id is returned as it is.
func (s *Store) ResolveSession(sessionID string) string {
	for i := 0; i < 8 && sessionID != ""; i++ {
		var next string
		if err := s.db.QueryRow(`SELECT successor FROM hook_sessions WHERE session_id = ?`, sessionID).Scan(&next); err != nil || next == "" {
			break
		}
		sessionID = next
	}
	return sessionID
}

// CloseHookSession marks the record of sessionID closed (its SessionEnd). No record is no error.
func (s *Store) CloseHookSession(sessionID string, now time.Time) error {
	if _, err := s.db.Exec(`UPDATE hook_sessions SET closed_at = ? WHERE session_id = ?`, now.Unix(), sessionID); err != nil {
		return fmt.Errorf("close hook session: %w", err)
	}
	return nil
}

// PruneHookSessions drops the records last started before the given time and returns their session ids.
func (s *Store) PruneHookSessions(before time.Time) ([]string, error) {
	rows, err := s.db.Query(`DELETE FROM hook_sessions WHERE bound_at < ? RETURNING session_id`, before.Unix())
	if err != nil {
		return nil, fmt.Errorf("prune hook sessions: %w", err)
	}
	defer rows.Close()
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, fmt.Errorf("prune hook sessions: %w", err)
		}
		ids = append(ids, id)
	}
	return ids, rows.Err()
}

// DeleteHookSessionBoundAt drops the record of sessionID only if it is still the one last started at
// boundAt, and reports whether it did.
func (s *Store) DeleteHookSessionBoundAt(sessionID string, boundAt time.Time) (bool, error) {
	res, err := s.db.Exec(`DELETE FROM hook_sessions WHERE session_id = ? AND bound_at = ?`, sessionID, boundAt.Unix())
	if err != nil {
		return false, fmt.Errorf("delete hook session: %w", err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return false, fmt.Errorf("delete hook session: %w", err)
	}
	return n > 0, nil
}
