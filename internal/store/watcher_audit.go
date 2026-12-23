package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"time"
)

// The repo state is initialized when the audit first starts, including on databases from S1.
// Fetch reservations survive a killed pass. Findings and verdicts are committed together.
const watcherAuditRepoSchema = `CREATE TABLE IF NOT EXISTS watcher_audit_repos (
	repo TEXT PRIMARY KEY,
	name TEXT NOT NULL DEFAULT '',
	pass_id INTEGER NOT NULL DEFAULT 0,
	main_sha TEXT NOT NULL DEFAULT '',
	fresh INTEGER NOT NULL DEFAULT 0,
	fresh_until INTEGER,
	rewrite_day TEXT NOT NULL DEFAULT '',
	fetch_day TEXT NOT NULL DEFAULT '',
	fetched_at INTEGER,
	fetch_proof TEXT NOT NULL DEFAULT '',
	deploy_key TEXT NOT NULL DEFAULT '',
	deploy_sha TEXT NOT NULL DEFAULT '',
	deploy_at INTEGER
)`

type WatcherAuditRepo struct {
	Repo, Name, MainSHA  string
	Fresh                bool
	FreshUntil           *time.Time
	RewriteDay, FetchDay string
	FetchedAt            *time.Time
	FetchProof           WatcherAuditFetchProof
	DeployKey, DeploySHA string
	DeployAt             *time.Time
}

// A fetch proof binds the receipt to the configured origin and exact tracking tips.
type WatcherAuditFetchProof struct {
	Origin string
	Refs   map[string]string
}

type WatcherAuditVerdict struct {
	Repo, JobID, Verdict, MainSHA string
	MergedSeenAt                  *time.Time
	CheckedAt                     time.Time
}

// WatcherAuditJobs includes judged jobs even if they no longer qualify for a new finding.
// This lets the audit close an unjudged finding once an outcome is recorded.
func (s *Store) WatcherAuditJobs(ctx context.Context, agent string, since, now time.Time) ([]*Job, error) {
	return s.queryContext(ctx, `WHERE agent=? AND repo_path<>'' AND kind IN ('fix','general')
		AND finished_at>=? AND finished_at<=? AND status NOT IN ('queued','running','stopped')
		ORDER BY finished_at DESC, rowid DESC`, agent, since.Unix(), now.Unix())
}

// StartWatcherAudit counts unfinished starts too. The caller holds the shared watcher lock.
func (s *Store) StartWatcherAudit(ctx context.Context, now, dayStart, dayEnd time.Time, manual bool) (id int64, baseline bool, err error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return 0, false, err
	}
	defer tx.Rollback()
	var starts int
	var completed bool
	err = tx.QueryRowContext(ctx, `SELECT count(*), coalesce(max(result='ok'),0)
		FROM watcher_passes WHERE part='audit' AND started_at>=? AND started_at<?`,
		dayStart.Unix(), dayEnd.Unix()).Scan(&starts, &completed)
	if err != nil || starts >= 3 || (!manual && completed) {
		return 0, false, err
	}
	if _, err := tx.ExecContext(ctx, watcherAuditRepoSchema); err != nil {
		return 0, false, err
	}
	hasProof, err := watcherAuditHasFetchProof(ctx, tx)
	if err != nil {
		return 0, false, err
	}
	if !hasProof {
		if _, err := tx.ExecContext(ctx, `ALTER TABLE watcher_audit_repos ADD COLUMN fetch_proof TEXT NOT NULL DEFAULT ''`); err != nil {
			return 0, false, err
		}
	}
	err = tx.QueryRowContext(ctx, `SELECT NOT EXISTS (SELECT 1 FROM watcher_passes
		WHERE part='audit' AND result IN ('ok','partial'))`).Scan(&baseline)
	if err != nil {
		return 0, false, err
	}
	err = tx.QueryRowContext(ctx, `INSERT INTO watcher_passes (part,started_at) VALUES ('audit',?) RETURNING id`,
		now.Unix()).Scan(&id)
	if err != nil {
		return 0, false, err
	}
	return id, baseline, tx.Commit()
}

func watcherAuditHasFetchProof(ctx context.Context, q interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}) (bool, error) {
	var present bool
	err := q.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM pragma_table_info('watcher_audit_repos')
		WHERE name='fetch_proof')`).Scan(&present)
	return present, err
}

func (s *Store) WatcherAuditRepos(ctx context.Context, latest bool) (map[string]WatcherAuditRepo, error) {
	repos := make(map[string]WatcherAuditRepo)
	var present bool
	if err := s.db.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM sqlite_schema WHERE name='watcher_audit_repos')`).Scan(&present); err != nil || !present {
		return repos, err
	}
	hasProof, err := watcherAuditHasFetchProof(ctx, s.db)
	if err != nil {
		return nil, err
	}
	proof := "''"
	if hasProof {
		proof = "fetch_proof"
	}
	query := `SELECT repo,name,main_sha,fresh,fresh_until,rewrite_day,fetch_day,fetched_at,deploy_key,deploy_sha,deploy_at,` +
		proof + ` FROM watcher_audit_repos`
	if latest {
		query += ` WHERE pass_id=(SELECT max(id) FROM watcher_passes WHERE part='audit' AND result IN ('ok','partial'))`
	}
	rows, err := s.db.QueryContext(ctx, query)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var r WatcherAuditRepo
		var freshness, fetched, deployed sql.NullInt64
		var proof string
		if err := rows.Scan(&r.Repo, &r.Name, &r.MainSHA, &r.Fresh, &freshness, &r.RewriteDay,
			&r.FetchDay, &fetched, &r.DeployKey, &r.DeploySHA, &deployed, &proof); err != nil {
			return nil, err
		}
		r.FreshUntil, r.DeployAt = convTS(freshness), convTS(deployed)
		r.FetchedAt = convTS(fetched)
		if proof != "" {
			if err := json.Unmarshal([]byte(proof), &r.FetchProof); err != nil {
				return nil, err
			}
		}
		repos[r.Repo] = r
	}
	return repos, rows.Err()
}

func (s *Store) WatcherAuditVerdicts(ctx context.Context, since time.Time) (map[[2]string]WatcherAuditVerdict, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT repo,job_id,verdict,main_sha,merged_seen_at,checked_at
		FROM watcher_audit WHERE checked_at>=?`, since.Unix())
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	verdicts := make(map[[2]string]WatcherAuditVerdict)
	for rows.Next() {
		var v WatcherAuditVerdict
		var merged sql.NullInt64
		var checked int64
		if err := rows.Scan(&v.Repo, &v.JobID, &v.Verdict, &v.MainSHA, &merged, &checked); err != nil {
			return nil, err
		}
		v.MergedSeenAt, v.CheckedAt = convTS(merged), time.Unix(checked, 0)
		verdicts[[2]string{v.Repo, v.JobID}] = v
	}
	return verdicts, rows.Err()
}

func (s *Store) ReserveWatcherAuditFetch(ctx context.Context, repo, day string) error {
	_, err := s.db.ExecContext(ctx, `INSERT INTO watcher_audit_repos (repo,fetch_day) VALUES (?,?)
		ON CONFLICT (repo) DO UPDATE SET fetch_day=excluded.fetch_day`, repo, day)
	return err
}

func (s *Store) MarkWatcherAuditFetched(ctx context.Context, repo, day string, at time.Time, proof WatcherAuditFetchProof) error {
	encoded, err := json.Marshal(proof)
	if err != nil {
		return err
	}
	_, err = s.db.ExecContext(ctx, `UPDATE watcher_audit_repos SET fetched_at=?, fetch_proof=? WHERE repo=? AND fetch_day=?`,
		at.Unix(), string(encoded), repo, day)
	return err
}

type WatcherAuditChange struct {
	Finding   Finding
	Resolve   bool
	Job       *Job
	Milestone *Milestone
}

type WatcherAuditResult struct {
	Repos    []WatcherAuditRepo
	Verdicts []WatcherAuditVerdict
	Changes  []WatcherAuditChange
	Partial  bool
}

// FinishWatcherAudit applies all observations and completes the pass in one transaction.
func (s *Store) FinishWatcherAudit(ctx context.Context, id int64, now time.Time, result WatcherAuditResult) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	for _, r := range result.Repos {
		_, err := tx.ExecContext(ctx, `INSERT INTO watcher_audit_repos
			(repo,name,pass_id,main_sha,fresh,fresh_until,rewrite_day,deploy_key,deploy_sha,deploy_at) VALUES (?,?,?,?,?,?,?,?,?,?)
			ON CONFLICT (repo) DO UPDATE SET name=excluded.name,pass_id=excluded.pass_id,
			main_sha=excluded.main_sha,fresh=excluded.fresh,fresh_until=excluded.fresh_until,rewrite_day=excluded.rewrite_day,
			deploy_key=excluded.deploy_key,deploy_sha=excluded.deploy_sha,deploy_at=excluded.deploy_at`,
			r.Repo, r.Name, id, r.MainSHA, r.Fresh, ts(r.FreshUntil), r.RewriteDay, r.DeployKey, r.DeploySHA, ts(r.DeployAt))
		if err != nil {
			return err
		}
	}
	for _, v := range result.Verdicts {
		_, err := tx.ExecContext(ctx, `INSERT INTO watcher_audit (repo,job_id,verdict,main_sha,merged_seen_at,checked_at)
			VALUES (?,?,?,?,?,?) ON CONFLICT (repo,job_id) DO UPDATE SET verdict=excluded.verdict,
			main_sha=excluded.main_sha,merged_seen_at=excluded.merged_seen_at,checked_at=excluded.checked_at`,
			v.Repo, v.JobID, v.Verdict, v.MainSHA, ts(v.MergedSeenAt), v.CheckedAt.Unix())
		if err != nil {
			return err
		}
	}
	recorded := 0
	for _, c := range result.Changes {
		current, err := auditSubjectCurrent(ctx, tx, c)
		if err != nil {
			return err
		}
		if !current {
			continue
		}
		f := c.Finding
		if c.Resolve {
			key, err := f.DeriveKey()
			if err != nil {
				return err
			}
			_, err = tx.ExecContext(ctx, `UPDATE watcher_findings SET status='resolved',updated_at=?
				WHERE source='audit' AND key=? AND status IN ('open','taken')`, now.Unix(), key)
			if err != nil {
				return err
			}
			continue
		}
		f.PassID = id
		findingID, err := writeFinding(tx, f, now, true)
		if err != nil {
			return err
		}
		if findingID != 0 {
			recorded++
		}
	}
	status, class := "ok", ""
	if result.Partial {
		status, class = "partial", "git"
	}
	if _, err := tx.ExecContext(ctx, `UPDATE watcher_passes SET finished_at=?,result=?,entries=?,recorded=?,error_class=? WHERE id=?`,
		now.Unix(), status, len(result.Verdicts), recorded, class, id); err != nil {
		return err
	}
	return tx.Commit()
}

// Owner actions and job completions can occur while Git is running, outside the pass lock.
func auditSubjectCurrent(ctx context.Context, tx *sql.Tx, c WatcherAuditChange) (bool, error) {
	var current bool
	switch {
	case c.Job != nil:
		j := c.Job
		err := tx.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM jobs WHERE id=? AND repo_path=?
			AND base_commit=? AND finished_at=? AND status=? AND outcome=?)`,
			j.ID, j.RepoPath, j.BaseCommit, ts(j.FinishedAt), j.Status, j.Outcome).Scan(&current)
		return current, err
	case c.Milestone != nil:
		ms := c.Milestone
		err := tx.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM milestones WHERE id=? AND repo=?
			AND branch=? AND status=? AND closed_at IS ?)`,
			ms.ID, ms.Repo, ms.Branch, ms.Status, ts(ms.ClosedAt)).Scan(&current)
		return current, err
	}
	return false, nil
}

func (s *Store) FailWatcherAudit(id int64, now time.Time, class string) error {
	_, err := s.db.Exec(`UPDATE watcher_passes SET finished_at=?,result='failed',error_class=? WHERE id=? AND finished_at IS NULL`,
		now.Unix(), class, id)
	return err
}
