package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"time"
)

const landSchema = `
CREATE TABLE IF NOT EXISTS land_requests (
	id TEXT PRIMARY KEY,
	agent TEXT NOT NULL,
	repo_id INTEGER NOT NULL,
	target TEXT NOT NULL,
	idem_key TEXT NOT NULL,
	spec TEXT NOT NULL,
	profile TEXT NOT NULL,
	session TEXT NOT NULL,
	cwd TEXT NOT NULL,
	revision INTEGER NOT NULL DEFAULT 0,
	stop_requested INTEGER NOT NULL DEFAULT 0,
	stop_epoch INTEGER NOT NULL DEFAULT 0,
	state TEXT NOT NULL,
	attempt TEXT NOT NULL,
	UNIQUE(agent, repo_id, target, idem_key)
);
CREATE INDEX IF NOT EXISTS land_queue ON land_requests(agent, state);
CREATE TABLE IF NOT EXISTS land_halt (agent TEXT PRIMARY KEY);
CREATE TABLE IF NOT EXISTS land_events (
	request_id TEXT NOT NULL REFERENCES land_requests(id),
	revision INTEGER NOT NULL,
	recorded_at INTEGER NOT NULL,
	state TEXT NOT NULL,
	attempt TEXT NOT NULL,
	PRIMARY KEY(request_id, revision)
);
`

// LandAttempt is the durable evidence and recovery cursor for a single integration.
type LandAttempt struct {
	CleanupPending bool   `json:"cleanup_pending,omitempty"`
	Number         int    `json:"number"`
	Ref            string `json:"ref,omitempty"`
	Base           string `json:"base,omitempty"`
	Head           string `json:"integration,omitempty"`
	Objects        string `json:"objects,omitempty"`
	Tree           string `json:"tree,omitempty"`
	Title          string `json:"title,omitempty"`
	Exit           *int   `json:"check_exit,omitempty"`
	Verify         *int   `json:"verify_exit,omitempty"`
	PushIndex      int    `json:"push_index,omitempty"`
	OwnedPushes    []int  `json:"owned_pushes,omitempty"`
	PR             int    `json:"pr,omitempty"`
	PRID           int64  `json:"pr_id,omitempty"`
	URL            string `json:"url,omitempty"`
	MergePending   bool   `json:"merge_pending,omitempty"`
	MergeActor     int64  `json:"merge_actor,omitempty"`
	MergeExit      *int   `json:"merge_exit,omitempty"`
	Merged         string `json:"merged_sha,omitempty"`
	Warning        string `json:"warning,omitempty"`
	Reason         string `json:"reason,omitempty"`
	Resume         string `json:"resume,omitempty"`
	JudgeRetry     string `json:"judge_retry,omitempty"`
	JudgeID        string `json:"judge_id,omitempty"`
	BaseMoved      int    `json:"base_rebuilds,omitempty"`
}

type LandRequest struct {
	ID        string          `json:"id"`
	Agent     string          `json:"-"`
	RepoID    int64           `json:"repository_id"`
	Target    string          `json:"target"`
	Key       string          `json:"key"`
	Spec      json.RawMessage `json:"request"`
	Profile   string          `json:"profile_fingerprint"`
	Session   string          `json:"-"`
	Cwd       string          `json:"-"`
	Revision  int             `json:"revision"`
	Stop      bool            `json:"stop_requested,omitempty"`
	StopEpoch int             `json:"-"`
	State     string          `json:"state"`
	LandAttempt
}

const landColumns = `id, agent, repo_id, target, idem_key, spec, profile, session, cwd, revision, stop_requested, stop_epoch, state, attempt`

func scanLand(row interface{ Scan(...any) error }) (LandRequest, error) {
	var r LandRequest
	var spec, attempt string
	if err := row.Scan(&r.ID, &r.Agent, &r.RepoID, &r.Target, &r.Key, &spec, &r.Profile,
		&r.Session, &r.Cwd, &r.Revision, &r.Stop, &r.StopEpoch, &r.State, &attempt); err != nil {
		return r, err
	}
	r.Spec = json.RawMessage(spec)
	return r, json.Unmarshal([]byte(attempt), &r.LandAttempt)
}

var ErrLandHalted = errors.New("land: agent is stopped; use land retry --all to resume admission")

func (s *Store) LandPut(r LandRequest) (LandRequest, error) {
	attempt, err := json.Marshal(r.LandAttempt)
	if err != nil {
		return r, err
	}
	_, err = s.db.Exec(`INSERT INTO land_requests (`+landColumns+`) SELECT ?,?,?,?,?,?,?,?,?,0,0,0,?,? WHERE NOT EXISTS (SELECT 1 FROM land_halt WHERE agent=?)
		ON CONFLICT(agent, repo_id, target, idem_key) DO NOTHING`,
		r.ID, r.Agent, r.RepoID, r.Target, r.Key, string(r.Spec), r.Profile, r.Session, r.Cwd, r.State, string(attempt), r.Agent)
	if err != nil {
		return r, err
	}
	got, err := s.LandByKey(r.Agent, r.RepoID, r.Target, r.Key)
	if errors.Is(err, sql.ErrNoRows) {
		return r, ErrLandHalted
	}
	return got, err
}

func (s *Store) LandByKey(agent string, repoID int64, target, key string) (LandRequest, error) {
	return scanLand(s.db.QueryRow(`SELECT `+landColumns+` FROM land_requests WHERE agent=? AND repo_id=? AND target=? AND idem_key=?`,
		agent, repoID, target, key))
}

func (s *Store) LandGet(agent, id string) (LandRequest, error) {
	return scanLand(s.db.QueryRow(`SELECT `+landColumns+` FROM land_requests WHERE agent=? AND id=?`, agent, id))
}

const landActive = `state IN ('queued','preparing','prepared','checking','checked','verifying','verified','accepting',
	'awaiting_evidence','accepted','pushing','pushed','creating_pr','pr_open','preflight','merge_ready','merging','reconciling','recording','rebuilding')`

func (s *Store) LandPending(agent string) ([]LandRequest, error) {
	rows, err := s.db.Query(`SELECT `+landColumns+` FROM land_requests WHERE agent=? AND (`+landActive+` OR (stop_requested AND state NOT IN ('done','ready','merged_unverified','stopped'))
		OR json_extract(attempt, '$.cleanup_pending') = 1)
		AND (state <> 'awaiting_evidence' OR stop_requested OR NOT EXISTS (
			SELECT 1 FROM jobs WHERE jobs.id=json_extract(land_requests.attempt, '$.judge_id')
			AND jobs.status IN ('queued','running'))) ORDER BY rowid`, agent)
	return landRows(rows, err)
}

// LandUnresolvedMerges returns earlier submissions that may still move the
// target even though their requests no longer hold the queue.
func (s *Store) LandUnresolvedMerges(r LandRequest) ([]LandRequest, error) {
	rows, err := s.db.Query(`SELECT `+landColumns+` FROM land_requests WHERE agent=? AND repo_id=? AND target=? AND id<>?
		AND (json_extract(attempt, '$.merge_pending') = 1 OR
			(state='stopped' AND json_extract(attempt, '$.resume') IN ('merging','reconciling')))`,
		r.Agent, r.RepoID, r.Target, r.ID)
	return landRows(rows, err)
}

func landRows(rows *sql.Rows, err error) ([]LandRequest, error) {
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []LandRequest
	for rows.Next() {
		r, err := scanLand(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// An unresolved check or mutation retains the target even when it needs owner input.
func (s *Store) LandNext(r LandRequest) (bool, error) {
	var id string
	err := s.db.QueryRow(`SELECT id FROM land_requests WHERE agent=? AND repo_id=? AND target=?
		AND (`+landActive+` OR state='paused_unknown')
		ORDER BY (state='queued') ASC, rowid LIMIT 1`, r.Agent, r.RepoID, r.Target).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	return id == r.ID, err
}

// LandSave commits the cursor, evidence and any session line together. A stop request
// wins over a transition that authorizes a new mutation.
func (s *Store) LandSave(ctx context.Context, r *LandRequest, next, line string, requireRunning, clearStop bool, now time.Time) error {
	attempt, err := json.Marshal(r.LandAttempt)
	if err != nil {
		return err
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	res, err := tx.ExecContext(ctx, `UPDATE land_requests SET revision=revision+1, state=?, attempt=?,
		stop_requested=CASE WHEN ? THEN 0 ELSE stop_requested END
		WHERE id=? AND agent=? AND revision=? AND state=? AND (NOT ? OR NOT stop_requested)
		AND (NOT ? OR (stop_epoch=? AND NOT EXISTS (SELECT 1 FROM land_halt WHERE agent=?)))`,
		next, string(attempt), clearStop, r.ID, r.Agent, r.Revision, r.State, requireRunning, clearStop, r.StopEpoch, r.Agent)
	if err != nil {
		return err
	}
	if n, err := res.RowsAffected(); err != nil || n != 1 {
		return errors.New("land: request changed or stopped")
	}
	revision := r.Revision + 1
	_, err = tx.ExecContext(ctx, `INSERT INTO land_events (request_id,revision,recorded_at,state,attempt) VALUES (?,?,?,?,?)`,
		r.ID, revision, now.Unix(), next, string(attempt))
	if err != nil {
		return err
	}
	if line != "" {
		_, err = tx.ExecContext(ctx, `INSERT INTO session_deliveries (job_id,session_id,cwd,recorded_at,line,due_at)
			VALUES (?,?,?,?,?,?) ON CONFLICT(job_id) DO NOTHING`,
			fmt.Sprintf("land:%s:%d", r.ID, revision), r.Session, r.Cwd, now.Unix(), line, now.Unix())
		if err != nil {
			return err
		}
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	r.Revision, r.State = revision, next
	if clearStop {
		r.Stop = false
	}
	return nil
}

// LandCleanupDone clears local housekeeping without publishing a state revision
// or a second session notice.
func (s *Store) LandCleanupDone(r *LandRequest) error {
	result, err := s.db.Exec(`UPDATE land_requests SET attempt=json_remove(attempt, '$.cleanup_pending')
		WHERE id=? AND agent=? AND revision=?`, r.ID, r.Agent, r.Revision)
	if err != nil {
		return err
	}
	if n, err := result.RowsAffected(); err != nil || n != 1 {
		return errors.New("land: request changed during attempt cleanup")
	}
	r.CleanupPending = false
	return nil
}

func (s *Store) LandStop(agent, id string) error {
	res, err := s.db.Exec(`UPDATE land_requests SET stop_requested=1, stop_epoch=stop_epoch+1 WHERE agent=? AND id=?
		AND state NOT IN ('done','ready','merged_unverified')`, agent, id)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return errors.New("land: unknown or completed request")
	}
	return nil
}

// LandStopAll atomically halts admission and requests a stop on every unfinished
// landing in this agent's queue. In-flight mutations still reconcile.
func (s *Store) LandStopAll(agent string) error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := tx.Exec(`INSERT INTO land_halt (agent) VALUES (?) ON CONFLICT(agent) DO NOTHING`, agent); err != nil {
		return err
	}
	if _, err := tx.Exec(`UPDATE land_requests SET stop_requested=1, stop_epoch=stop_epoch+1 WHERE agent=?
		AND state NOT IN ('done','ready','merged_unverified')`, agent); err != nil {
		return err
	}
	return tx.Commit()
}

// LandResumeAll reopens admission. Each stopped request still requires its own retry.
func (s *Store) LandResumeAll(agent string) error {
	_, err := s.db.Exec(`DELETE FROM land_halt WHERE agent=?`, agent)
	return err
}
