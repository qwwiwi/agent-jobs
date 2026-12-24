package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"
)

// ErrAutoStartExists is returned when an automatic start finds the task already taken: a ledger row of
// the same task and generation, or a job on the task. The caller skips the task; nothing was written.
var ErrAutoStartExists = errors.New("the task was already started")

// AutoStartRef marks a job the daemon starts by itself on a ready task of a milestone (G03): the insert
// writes the ledger row of the job's milestone and task in its own transaction. Not a column of jobs.
type AutoStartRef struct {
	// Generation counts the daemon's attempts on the task: 1, then one more after each refused start
	// whose plan was changed.
	Generation int
	// Plan identifies the task's plan the attempt was made with (a hash; opaque to the store).
	Plan string
	// Session and Cwd are the job's origin (SetJobOrigin), written with the job: the session that
	// switched auto_start on and its project directory. Both empty: no origin is written.
	Session, Cwd string
}

// insertAutoOrigin writes the origin of the auto-started job j inside the job insert's transaction,
// after the job row: nobody ever sees the job without the session it belongs to.
func insertAutoOrigin(q querier, j *Job) error {
	if j.AutoStart.Session == "" && j.AutoStart.Cwd == "" {
		return nil
	}
	if _, err := q.ExecContext(context.Background(), `INSERT INTO session_deliveries (job_id, session_id, cwd, recorded_at)
		VALUES (?, ?, ?, ?) ON CONFLICT(job_id) DO NOTHING`, j.ID, j.AutoStart.Session, j.AutoStart.Cwd, j.CreatedAt.Unix()); err != nil {
		return fmt.Errorf("job origin: %w", err)
	}
	return nil
}

// AutoStart is one row of the ledger milestone_autostarts: one attempt of the daemon to start a task.
// JobID is the job it queued; a refused start has none and carries Error, the reason.
type AutoStart struct {
	MilestoneID int64
	TaskKey     string
	Generation  int
	JobID       string
	Error       string
	Plan        string
	CreatedAt   time.Time
	// AnnouncedAt is when the start's announcement line was delivered (nil = not yet; a refusal has none).
	AnnouncedAt *time.Time
}

// autoStartSchema is applied on every Open (CREATE … IF NOT EXISTS): the ledger of the daemon's automatic
// starts, and the one row that says why the gate command holds them ("" = it does not).
const autoStartSchema = `
CREATE TABLE IF NOT EXISTS milestone_autostarts (
	milestone_id INTEGER NOT NULL,
	task_key     TEXT NOT NULL,
	generation   INTEGER NOT NULL,
	job_id       TEXT NOT NULL DEFAULT '',
	error        TEXT NOT NULL DEFAULT '',
	plan         TEXT NOT NULL DEFAULT '',
	created_at   INTEGER NOT NULL,
	announced_at INTEGER,
	PRIMARY KEY (milestone_id, task_key, generation)
);
CREATE TABLE IF NOT EXISTS milestone_autostart_hold (
	id      INTEGER PRIMARY KEY CHECK (id = 1),
	reason  TEXT NOT NULL,
	held_at INTEGER NOT NULL
);
`

const autoStartCols = `milestone_id, task_key, generation, job_id, error, plan, created_at, announced_at`

// insertAutoStart writes the ledger row of job j inside the job insert's transaction, before the job
// row: ErrAutoStartExists when the task has a job already or the row exists.
func insertAutoStart(q querier, j *Job) error {
	ctx := context.Background()
	var n int
	if err := q.QueryRowContext(ctx, `SELECT COUNT(*) FROM jobs WHERE milestone_id = ? AND task_key = ?`,
		j.MilestoneID, j.TaskKey).Scan(&n); err != nil {
		return fmt.Errorf("auto start: %w", err)
	}
	if n > 0 {
		return ErrAutoStartExists
	}
	return writeAutoStart(q, AutoStart{MilestoneID: j.MilestoneID, TaskKey: j.TaskKey, Generation: j.AutoStart.Generation,
		JobID: j.ID, Plan: j.AutoStart.Plan}, j.CreatedAt)
}

func writeAutoStart(q execer, a AutoStart, now time.Time) error {
	res, err := q.ExecContext(context.Background(), `INSERT INTO milestone_autostarts (milestone_id, task_key, generation, job_id,
		error, plan, created_at) VALUES (?, ?, ?, ?, ?, ?, ?) ON CONFLICT(milestone_id, task_key, generation) DO NOTHING`,
		a.MilestoneID, a.TaskKey, a.Generation, a.JobID, a.Error, a.Plan, now.Unix())
	if err != nil {
		return fmt.Errorf("auto start: %w", err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return fmt.Errorf("auto start: %w", err)
	}
	if n == 0 {
		return ErrAutoStartExists
	}
	return nil
}

// RecordAutoStartRefusal writes the ledger row of a start that was refused (a.Error, no job):
// ErrAutoStartExists when the task's generation has a row already.
func (s *Store) RecordAutoStartRefusal(a AutoStart, now time.Time) error {
	a.JobID = ""
	return writeAutoStart(s.db, a, now)
}

func scanAutoStarts(rows *sql.Rows) ([]AutoStart, error) {
	defer rows.Close()
	var out []AutoStart
	for rows.Next() {
		var a AutoStart
		var created int64
		var announced sql.NullInt64
		if err := rows.Scan(&a.MilestoneID, &a.TaskKey, &a.Generation, &a.JobID, &a.Error, &a.Plan, &created, &announced); err != nil {
			return nil, fmt.Errorf("scan auto start: %w", err)
		}
		a.CreatedAt, a.AnnouncedAt = time.Unix(created, 0), convTS(announced)
		out = append(out, a)
	}
	return out, rows.Err()
}

// MilestoneAutoStarts returns the ledger rows of milestone id, by task in the order of their first
// attempt, each task's generations ascending.
func (s *Store) MilestoneAutoStarts(ctx context.Context, id int64) ([]AutoStart, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT `+autoStartCols+` FROM milestone_autostarts WHERE milestone_id = ?
		ORDER BY (SELECT MIN(rowid) FROM milestone_autostarts f WHERE f.milestone_id = milestone_autostarts.milestone_id
			AND f.task_key = milestone_autostarts.task_key), generation`, id)
	if err != nil && strings.Contains(err.Error(), "no such table") {
		return nil, nil // a database opened read-only before the ledger existed
	}
	if err != nil {
		return nil, fmt.Errorf("auto starts: %w", err)
	}
	return scanAutoStarts(rows)
}

// PendingAutoStartAnnouncements returns the ledger rows whose announcement line was not delivered yet,
// oldest first: the started jobs and the refused starts.
func (s *Store) PendingAutoStartAnnouncements(ctx context.Context) ([]AutoStart, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT `+autoStartCols+` FROM milestone_autostarts
		WHERE announced_at IS NULL ORDER BY created_at, rowid`)
	if err != nil {
		return nil, fmt.Errorf("auto start announcements: %w", err)
	}
	return scanAutoStarts(rows)
}

// autoStartMigrations add columns to milestone_autostarts (run after autoStartSchema; a duplicate column
// is skipped). All additive: a binary without them names its columns and leaves these alone.
var autoStartMigrations = []string{
	// When the user resumed the job by hand before it ever ran: from then on it is the user's start and
	// the auto-start switches do not hold it. NULL = not released.
	`ALTER TABLE milestone_autostarts ADD COLUMN released_at INTEGER`,
}

// ReleaseAutoStart records that jobID, queued by the daemon, was taken over by the user (a job_resume):
// AutoStartedJob no longer names it. A job the daemon did not queue is no error.
func (s *Store) ReleaseAutoStart(jobID string, now time.Time) error {
	if _, err := s.db.Exec(`UPDATE milestone_autostarts SET released_at = ? WHERE job_id = ? AND released_at IS NULL`,
		now.Unix(), jobID); err != nil {
		return fmt.Errorf("release auto start: %w", err)
	}
	return nil
}

// AutoStartedJob reports whether the daemon itself queued jobID (the ledger names it) and the user did
// not take it over since (ReleaseAutoStart).
func (s *Store) AutoStartedJob(jobID string) (bool, error) {
	var n int
	err := s.db.QueryRow(`SELECT COUNT(*) FROM milestone_autostarts WHERE job_id = ? AND released_at IS NULL`, jobID).Scan(&n)
	if err != nil && strings.Contains(err.Error(), "no such column") {
		// A store from before the column, opened for reading: nothing was released yet.
		err = s.db.QueryRow(`SELECT COUNT(*) FROM milestone_autostarts WHERE job_id = ?`, jobID).Scan(&n)
	}
	if err != nil && strings.Contains(err.Error(), "no such table") {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("auto started job: %w", err)
	}
	return n > 0, nil
}

// MarkAutoStartsAnnounced marks rows announced and, in the same transaction, queues their line for the
// sinks of config notify (sink nil = none configured).
func (s *Store) MarkAutoStartsAnnounced(rows []AutoStart, now time.Time, sink *SinkDelivery) error {
	tx, err := s.db.Begin()
	if err != nil {
		return fmt.Errorf("mark auto starts announced: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	for _, a := range rows {
		if _, err := tx.Exec(`UPDATE milestone_autostarts SET announced_at = ? WHERE milestone_id = ? AND task_key = ?
			AND generation = ? AND announced_at IS NULL`, now.Unix(), a.MilestoneID, a.TaskKey, a.Generation); err != nil {
			return fmt.Errorf("mark auto starts announced: %w", err)
		}
	}
	if sink != nil {
		if err := queueSinkDeliveryTx(tx, sink, now); err != nil {
			return err
		}
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("mark auto starts announced: %w", err)
	}
	return nil
}

// AutoStartHold returns why the gate command holds the automatic starts ("" = it does not). A database
// opened read-only before the table existed has no hold.
func (s *Store) AutoStartHold(ctx context.Context) (string, error) {
	var reason string
	err := s.db.QueryRowContext(ctx, `SELECT reason FROM milestone_autostart_hold WHERE id = 1`).Scan(&reason)
	if errors.Is(err, sql.ErrNoRows) || (err != nil && strings.Contains(err.Error(), "no such table")) {
		return "", nil
	}
	if err != nil {
		return "", fmt.Errorf("auto start hold: %w", err)
	}
	return reason, nil
}

// SetAutoStartHold records why the automatic starts are held ("" clears it).
func (s *Store) SetAutoStartHold(reason string, now time.Time) error {
	var err error
	if reason == "" {
		_, err = s.db.Exec(`DELETE FROM milestone_autostart_hold WHERE id = 1`)
	} else {
		_, err = s.db.Exec(`INSERT INTO milestone_autostart_hold (id, reason, held_at) VALUES (1, ?, ?)
			ON CONFLICT(id) DO UPDATE SET reason = excluded.reason, held_at = excluded.held_at`, reason, now.Unix())
	}
	if err != nil {
		return fmt.Errorf("set auto start hold: %w", err)
	}
	return nil
}
