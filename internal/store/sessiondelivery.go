package store

import (
	"database/sql"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"
)

// session_deliveries is the delivery record of job-done lines per session, one row per job: which
// session started the job (SetJobOrigin), the line that is due once the job ended (SessionLineDue,
// written by the daemon), and which path showed it (ClaimSessionLines, ConfirmSessionLines). It is what
// lets a session without tmux be woken by the plugin's Stop hook, by a background `agent-jobs wait` or
// by the prompt hook, with every line shown once whichever of them comes first.
//
// A path first claims the due lines under a token, shows them, and then confirms the token. A path that
// dies in between leaves a claim that expires, so its lines are offered again: a repeat is possible
// after a crash, a loss is not.
//
// A row is for the job's latest attempt: a resumed job that ends again is due again.
const sessionDeliveriesSchema = `
CREATE TABLE IF NOT EXISTS session_deliveries (
	job_id       TEXT PRIMARY KEY,
	attempt      INTEGER NOT NULL DEFAULT 0,
	session_id   TEXT NOT NULL DEFAULT '',
	cwd          TEXT NOT NULL DEFAULT '',
	recorded_at  INTEGER NOT NULL,
	line         TEXT NOT NULL DEFAULT '',
	due_at       INTEGER,
	claimed_by   TEXT NOT NULL DEFAULT '',
	claimed_via  TEXT NOT NULL DEFAULT '',
	claim_token  TEXT NOT NULL DEFAULT '',
	claimed_at   INTEGER,
	delivered_at INTEGER
);
CREATE INDEX IF NOT EXISTS session_deliveries_session ON session_deliveries (session_id);
CREATE INDEX IF NOT EXISTS session_deliveries_cwd ON session_deliveries (cwd);
`

// SessionDelivery is one row of session_deliveries.
type SessionDelivery struct {
	JobID   string
	Attempt int
	// SessionID is the session that started the job, "" when it is not known.
	SessionID string
	// Cwd is that session's project directory, "" when it is not known.
	Cwd  string
	Line string
	// DueAt is when the line became due; zero while the job has not ended.
	DueAt time.Time
	// ClaimedBy is the session that took the line and Via the path it took it on.
	ClaimedBy string
	Via       string
	ClaimedAt time.Time
	// DeliveredAt is when the line was confirmed as shown; zero until then.
	DeliveredAt time.Time
}

// SessionWait is what a session still has to wait for.
type SessionWait struct {
	// InFlight are the session's jobs that have not ended, or ended and have no line yet.
	InFlight []string
	// Running counts the jobs of InFlight that run now (the others are queued, or ended without a line yet).
	Running int
	// Pending counts the lines that are due and not confirmed as shown, claimed or not.
	Pending int
}

// noSessionDeliveries reports an error of a database from before the table (opened read-only, so not
// migrated): it has no record of any delivery.
func noSessionDeliveries(err error) bool {
	return err != nil && (strings.Contains(err.Error(), "no such table") || missingColumn(err))
}

// sessionEligible is the condition under which the row d belongs to a session, with the arguments
// (session id, session id, project directory): the session started the job, or the session that did
// is gone (not known, never recorded, closed, or its host process found gone) and this one works in the
// same project directory.
const sessionEligible = `((? <> '' AND d.session_id = ?)
	OR (d.cwd <> '' AND d.cwd = ? AND NOT EXISTS (
		SELECT 1 FROM hook_sessions h WHERE h.session_id = d.session_id AND h.closed_at IS NULL AND h.gone_at IS NULL)))`

// SetJobOrigin records which session started jobID and from which project directory. A job started
// again by another session (a resume) belongs to that one from then on.
func (s *Store) SetJobOrigin(jobID, sessionID, cwd string, now time.Time) error {
	if jobID == "" {
		return errors.New("job origin: empty job id")
	}
	_, err := s.db.Exec(`INSERT INTO session_deliveries (job_id, session_id, cwd, recorded_at) VALUES (?, ?, ?, ?)
		ON CONFLICT(job_id) DO UPDATE SET session_id = excluded.session_id, cwd = excluded.cwd, recorded_at = excluded.recorded_at`,
		jobID, sessionID, cwd, now.Unix())
	if err != nil {
		return fmt.Errorf("job origin: %w", err)
	}
	return nil
}

// SessionNoticeDue records a line that is due to a session without being a job's: key names it (it takes
// the place of the job id and must not be one), sessionID and cwd say whose it is, as for a job. It is
// taken and shown once like a job-done line; the same key recorded again changes nothing.
func (s *Store) SessionNoticeDue(key, sessionID, cwd, line string, now time.Time) error {
	_, err := s.SessionNoticeOnce(key, sessionID, cwd, line, now)
	return err
}

// SessionNoticeOnce reports whether it added a new notice so callers can wake
// the session only when there is a new line.
func (s *Store) SessionNoticeOnce(key, sessionID, cwd, line string, now time.Time) (bool, error) {
	if key == "" {
		return false, errors.New("session notice: empty key")
	}
	result, err := s.db.Exec(`INSERT INTO session_deliveries (job_id, session_id, cwd, recorded_at, line, due_at)
		VALUES (?, ?, ?, ?, ?, ?) ON CONFLICT(job_id) DO NOTHING`, key, sessionID, cwd, now.Unix(), line, now.Unix())
	if err != nil {
		return false, fmt.Errorf("session notice: %w", err)
	}
	inserted, err := result.RowsAffected()
	return inserted == 1, err
}

func unixOrZero(v sql.NullInt64) time.Time {
	if !v.Valid {
		return time.Time{}
	}
	return time.Unix(v.Int64, 0)
}

const sessionDeliveryColumns = `d.job_id, d.attempt, d.session_id, d.cwd, d.line, d.due_at, d.claimed_by, d.claimed_via, d.claimed_at, d.delivered_at`

func scanSessionDelivery(row interface{ Scan(...any) error }) (*SessionDelivery, error) {
	var d SessionDelivery
	var due, claimed, delivered sql.NullInt64
	if err := row.Scan(&d.JobID, &d.Attempt, &d.SessionID, &d.Cwd, &d.Line, &due, &d.ClaimedBy, &d.Via, &claimed, &delivered); err != nil {
		return nil, err
	}
	d.DueAt, d.ClaimedAt, d.DeliveredAt = unixOrZero(due), unixOrZero(claimed), unixOrZero(delivered)
	return &d, nil
}

// SessionDelivery returns the record of jobID, nil when there is none.
func (s *Store) SessionDelivery(jobID string) (*SessionDelivery, error) {
	d, err := scanSessionDelivery(s.db.QueryRow(`SELECT `+sessionDeliveryColumns+` FROM session_deliveries d WHERE d.job_id = ?`, jobID))
	switch {
	case errors.Is(err, sql.ErrNoRows) || noSessionDeliveries(err):
		return nil, nil
	case err != nil:
		return nil, fmt.Errorf("session delivery: %w", err)
	}
	return d, nil
}

// SessionLineDue records line as due for the given attempt of jobID. The same attempt reported again
// (the daemon retries its notify step after a crash) changes nothing, so a line that was already shown
// is not shown again; a newer attempt replaces the line and is due afresh.
func (s *Store) SessionLineDue(jobID string, attempt int, line string, now time.Time) error {
	_, err := s.db.Exec(`INSERT INTO session_deliveries (job_id, attempt, recorded_at, line, due_at) VALUES (?, ?, ?, ?, ?)
		ON CONFLICT(job_id) DO UPDATE SET attempt = excluded.attempt, line = excluded.line, due_at = excluded.due_at,
			claimed_by = '', claimed_via = '', claim_token = '', claimed_at = NULL, delivered_at = NULL
		WHERE session_deliveries.due_at IS NULL OR session_deliveries.attempt <> excluded.attempt`,
		jobID, attempt, now.Unix(), line, now.Unix())
	if err != nil {
		return fmt.Errorf("session line due: %w", err)
	}
	return nil
}

// ResetSessionLine starts the record of jobID afresh for a new end: the job was queued again (a resume),
// so the line it gets when it ends again is due again, whatever attempt number that end carries. Whose
// job it is stays. No record is no error.
func (s *Store) ResetSessionLine(jobID string) error {
	_, err := s.db.Exec(`UPDATE session_deliveries SET line = '', due_at = NULL, claimed_by = '', claimed_via = '',
		claim_token = '', claimed_at = NULL, delivered_at = NULL WHERE job_id = ?`, jobID)
	if err != nil {
		return fmt.Errorf("reset session line: %w", err)
	}
	return nil
}

// SessionLineDelivered records that the line of the given attempt of jobID reached session by on path
// via without a claim (tmux typed it).
func (s *Store) SessionLineDelivered(jobID string, attempt int, line, by, via string, now time.Time) error {
	_, err := s.db.Exec(`INSERT INTO session_deliveries (job_id, attempt, recorded_at, line, due_at, claimed_by, claimed_via, claimed_at, delivered_at)
		VALUES (?1, ?2, ?3, ?4, ?3, ?5, ?6, ?3, ?3)
		ON CONFLICT(job_id) DO UPDATE SET attempt = excluded.attempt, line = excluded.line, due_at = excluded.due_at,
			claimed_by = excluded.claimed_by, claimed_via = excluded.claimed_via, claim_token = '',
			claimed_at = excluded.claimed_at, delivered_at = excluded.delivered_at`,
		jobID, attempt, now.Unix(), line, by, via)
	if err != nil {
		return fmt.Errorf("session line delivered: %w", err)
	}
	return nil
}

// SessionWaitState returns what the session sessionID, working in project directory cwd, still waits
// for. A stopped job has no line and is not waited for.
func (s *Store) SessionWaitState(sessionID, cwd string) (SessionWait, error) {
	var st SessionWait
	rows, err := s.db.Query(`SELECT d.job_id, j.status FROM session_deliveries d JOIN jobs j ON j.id = d.job_id
		WHERE `+sessionEligible+` AND (j.status IN ('queued', 'running')
			OR (j.status <> 'stopped' AND j.notified_at IS NULL
				AND NOT (d.due_at IS NOT NULL AND d.attempt = j.attempt)))
		ORDER BY j.created_at, d.job_id`, sessionID, sessionID, cwd)
	if noSessionDeliveries(err) {
		return st, nil
	}
	if err != nil {
		return st, fmt.Errorf("session wait state: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var id, status string
		if err := rows.Scan(&id, &status); err != nil {
			return st, fmt.Errorf("session wait state: %w", err)
		}
		st.InFlight = append(st.InFlight, id)
		if status == StatusRunning {
			st.Running++
		}
	}
	if err := rows.Err(); err != nil {
		return st, fmt.Errorf("session wait state: %w", err)
	}
	err = s.db.QueryRow(`SELECT COUNT(*) FROM session_deliveries d
		WHERE `+sessionEligible+` AND d.due_at IS NOT NULL AND d.delivered_at IS NULL`, sessionID, sessionID, cwd).Scan(&st.Pending)
	if err != nil {
		return st, fmt.Errorf("session wait state: %w", err)
	}
	return st, nil
}

// ClaimSessionLines takes every line that is due to the session and not shown yet, under token, and
// returns them oldest first. A line another path claimed less than ttl ago is left to that path; an
// older claim is a path that died, and its line is taken over.
func (s *Store) ClaimSessionLines(sessionID, cwd, via, token string, now time.Time, ttl time.Duration) ([]SessionDelivery, error) {
	if token == "" {
		return nil, errors.New("claim session lines: empty token")
	}
	rows, err := s.db.Query(`UPDATE session_deliveries AS d SET claimed_by = ?, claimed_via = ?, claim_token = ?, claimed_at = ?
		WHERE `+sessionEligible+` AND d.due_at IS NOT NULL AND d.delivered_at IS NULL
			AND (d.claimed_at IS NULL OR d.claimed_at <= ?)
		RETURNING `+strings.ReplaceAll(sessionDeliveryColumns, "d.", ""),
		sessionID, via, token, now.Unix(), sessionID, sessionID, cwd, now.Add(-ttl).Unix())
	if err != nil {
		return nil, fmt.Errorf("claim session lines: %w", err)
	}
	defer rows.Close()
	var out []SessionDelivery
	for rows.Next() {
		d, err := scanSessionDelivery(rows)
		if err != nil {
			return nil, fmt.Errorf("claim session lines: %w", err)
		}
		out = append(out, *d)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("claim session lines: %w", err)
	}
	sort.SliceStable(out, func(a, b int) bool {
		if !out[a].DueAt.Equal(out[b].DueAt) {
			return out[a].DueAt.Before(out[b].DueAt)
		}
		return out[a].JobID < out[b].JobID
	})
	return out, nil
}

// ConfirmSessionLines marks the lines claimed under token as shown. A claim that was taken over in the
// meantime is no longer this token's, and is left alone.
func (s *Store) ConfirmSessionLines(token string, now time.Time) error {
	if _, err := s.db.Exec(`UPDATE session_deliveries SET delivered_at = ? WHERE claim_token = ? AND claim_token <> '' AND delivered_at IS NULL`,
		now.Unix(), token); err != nil {
		return fmt.Errorf("confirm session lines: %w", err)
	}
	return nil
}

// ReleaseSessionLines gives back the lines claimed under token that were not shown after all.
func (s *Store) ReleaseSessionLines(token string) error {
	if _, err := s.db.Exec(`UPDATE session_deliveries SET claimed_by = '', claimed_via = '', claim_token = '', claimed_at = NULL
		WHERE claim_token = ? AND claim_token <> '' AND delivered_at IS NULL`, token); err != nil {
		return fmt.Errorf("release session lines: %w", err)
	}
	return nil
}

// LastSessionDelivery returns the line shown to sessionID last, nil when none was.
func (s *Store) LastSessionDelivery(sessionID string) (*SessionDelivery, error) {
	d, err := scanSessionDelivery(s.db.QueryRow(`SELECT `+sessionDeliveryColumns+` FROM session_deliveries d
		WHERE d.claimed_by = ? AND d.delivered_at IS NOT NULL ORDER BY d.delivered_at DESC, d.rowid DESC LIMIT 1`, sessionID))
	switch {
	case errors.Is(err, sql.ErrNoRows) || noSessionDeliveries(err):
		return nil, nil
	case err != nil:
		return nil, fmt.Errorf("last session delivery: %w", err)
	}
	return d, nil
}

// PruneSessionDeliveries drops the records recorded before the given time whose job is over: shown, or
// of a job that no longer exists or will get no line. A job that runs, waits, or ended and was not
// notified yet keeps its record, however old.
func (s *Store) PruneSessionDeliveries(before time.Time) error {
	_, err := s.db.Exec(`DELETE FROM session_deliveries WHERE recorded_at < ? AND COALESCE(due_at, 0) < ?
		AND NOT EXISTS (SELECT 1 FROM jobs j WHERE j.id = session_deliveries.job_id
			AND (j.status IN ('queued', 'running') OR (j.status <> 'stopped' AND j.notified_at IS NULL)))`,
		before.Unix(), before.Unix())
	if err != nil {
		return fmt.Errorf("prune session deliveries: %w", err)
	}
	return nil
}

// OpenHookSessions returns the sessions the plugin's hooks serve now, oldest start first.
func (s *Store) OpenHookSessions() ([]HookSessionRecord, error) {
	rows, err := s.db.Query(`SELECT session_id, transport, cwd, bound_at, host_pid, host_start, gone_at FROM hook_sessions
		WHERE closed_at IS NULL ORDER BY bound_at, session_id`)
	if noSessionDeliveries(err) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("open hook sessions: %w", err)
	}
	defer rows.Close()
	var out []HookSessionRecord
	for rows.Next() {
		var rec HookSessionRecord
		var at int64
		var gone sql.NullInt64
		if err := rows.Scan(&rec.SessionID, &rec.Transport, &rec.Cwd, &at, &rec.HostPID, &rec.HostStart, &gone); err != nil {
			return nil, fmt.Errorf("open hook sessions: %w", err)
		}
		rec.BoundAt, rec.Gone = time.Unix(at, 0), gone.Valid
		out = append(out, rec)
	}
	return out, rows.Err()
}
