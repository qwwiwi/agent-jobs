package store

import (
	"context"
	"database/sql"
	"errors"
	"time"
)

const (
	watcherChecklistPart = "checklist"
	// ChecklistFindingLimit is the maximum number of findings one pass opens or reopens.
	ChecklistFindingLimit = 20
)

// StartChecklistPass claims an attempt for the local day. A pass left unfinished by a crash counts
// toward the three starts for that day. A zero ID means there is no attempt due.
func (s *Store) StartChecklistPass(ctx context.Context, now, day, nextDay time.Time, manual bool) (int64, error) {
	var id int64
	err := s.db.QueryRowContext(ctx, `INSERT INTO watcher_passes (part, started_at)
		SELECT ?, ? WHERE ? OR (
			SELECT COUNT(*) < 3 AND COUNT(CASE WHEN result='ok' THEN 1 END)=0
			FROM watcher_passes WHERE part=? AND started_at>=? AND started_at<?
		) RETURNING id`, watcherChecklistPart, now.Unix(), manual, watcherChecklistPart, day.Unix(), nextDay.Unix()).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, nil
	}
	return id, err
}

// FailChecklistPass records a failed attempt with a fixed error class.
func (s *Store) FailChecklistPass(id int64, now time.Time) error {
	_, err := s.db.Exec(`UPDATE watcher_passes SET finished_at=?, result='failed', error_class='checklist'
		WHERE id=? AND part=? AND finished_at IS NULL`, now.Unix(), id, watcherChecklistPart)
	return err
}

// CompleteChecklistPass commits all resolutions and at most twenty new or reopened findings
// together with the pass receipt. A retry after a crash can still use the full budget.
func (s *Store) CompleteChecklistPass(ctx context.Context, id int64, entries int, candidates []Finding, resolved []string, now time.Time) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	for _, key := range resolved {
		if _, err := tx.ExecContext(ctx, `UPDATE watcher_findings SET status='resolved', updated_at=?
			WHERE source=? AND key=? AND status IN ('open','taken')`, now.Unix(), watcherChecklistPart, key); err != nil {
			return err
		}
	}
	recorded := 0
	for _, f := range candidates {
		f.PassID = id
		findingID, err := writeFinding(tx, f, now, true)
		if err != nil {
			return err
		}
		if findingID != 0 {
			recorded++
			if recorded == ChecklistFindingLimit {
				break
			}
		}
	}
	if err := affected(tx.ExecContext(ctx, `UPDATE watcher_passes SET finished_at=?, result='ok', entries=?, recorded=?
		WHERE id=? AND part=? AND finished_at IS NULL`, now.Unix(), entries, recorded, id, watcherChecklistPart)); err != nil {
		return err
	}
	return tx.Commit()
}
