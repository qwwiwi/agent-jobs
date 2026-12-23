package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"time"
)

const watcherDialogueCursorSchema = `CREATE TABLE IF NOT EXISTS watcher_dialogue_cursor (
	id INTEGER PRIMARY KEY CHECK (id = 1),
	read_from INTEGER NOT NULL
)`

const watcherDialogueRecoverySchema = `
CREATE TABLE IF NOT EXISTS watcher_dialogue_progress (
	entry_key TEXT PRIMARY KEY,
	day TEXT NOT NULL,
	digest TEXT NOT NULL,
	byte_offset INTEGER NOT NULL
);
CREATE TABLE IF NOT EXISTS watcher_dialogue_recovery (
	id INTEGER PRIMARY KEY CHECK (id = 1),
	digest TEXT NOT NULL,
	day TEXT NOT NULL,
	days INTEGER NOT NULL,
	single_entry INTEGER NOT NULL,
	skipped INTEGER NOT NULL
)`

type WatcherDialogueProgress struct {
	WatcherReadEntry
	Digest string
	Offset int
}

func (s *Store) WatcherDialogueProgress() (map[string]WatcherDialogueProgress, error) {
	rows, err := s.db.Query(`SELECT entry_key, digest, byte_offset FROM watcher_dialogue_progress`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	progress := make(map[string]WatcherDialogueProgress)
	for rows.Next() {
		var p WatcherDialogueProgress
		if err := rows.Scan(&p.Key, &p.Digest, &p.Offset); err != nil {
			return nil, err
		}
		progress[p.Key] = p
	}
	return progress, rows.Err()
}

type WatcherDialogueRecovery struct {
	Digest      string
	Day         string
	Days        int
	SingleEntry bool
	Skipped     int
}

func (s *Store) WatcherDialogueRecovery() (WatcherDialogueRecovery, error) {
	var r WatcherDialogueRecovery
	err := s.db.QueryRow(`SELECT digest,day,days,single_entry,skipped FROM watcher_dialogue_recovery WHERE id=1`).
		Scan(&r.Digest, &r.Day, &r.Days, &r.SingleEntry, &r.Skipped)
	if errors.Is(err, sql.ErrNoRows) {
		err = nil
	}
	return r, err
}

func (s *Store) FinishWatcherDialogueBadAnswer(p WatcherPass, r WatcherDialogueRecovery, skip *WatcherReadEntry) error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if skip != nil {
		if err := markWatcherDialogueRead(tx, *skip); err != nil {
			return err
		}
		r = WatcherDialogueRecovery{Skipped: r.Skipped + 1}
	}
	if _, err := tx.Exec(`INSERT INTO watcher_dialogue_recovery (id,digest,day,days,single_entry,skipped)
		VALUES (1,?,?,?,?,?) ON CONFLICT (id) DO UPDATE SET digest=excluded.digest, day=excluded.day,
		days=excluded.days, single_entry=excluded.single_entry, skipped=excluded.skipped`,
		r.Digest, r.Day, r.Days, r.SingleEntry, r.Skipped); err != nil {
		return err
	}
	if err := finishWatcherDialogueAttempt(tx, p); err != nil {
		return err
	}
	return tx.Commit()
}

func (s *Store) WatcherDialogueReadFrom() (time.Time, error) {
	var unix int64
	err := s.db.QueryRow(`SELECT read_from FROM watcher_dialogue_cursor WHERE id=1`).Scan(&unix)
	if errors.Is(err, sql.ErrNoRows) {
		return time.Time{}, nil
	}
	return time.Unix(unix, 0), err
}

func (s *Store) StartWatcherDialogueReading(from time.Time) error {
	_, err := s.db.Exec(`INSERT INTO watcher_dialogue_cursor (id,read_from) VALUES (1,?)
		ON CONFLICT DO NOTHING`, from.Unix())
	return err
}

func (s *Store) WatcherReadKeys() (map[string]bool, error) {
	rows, err := s.db.Query(`SELECT entry_key FROM watcher_read`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	keys := make(map[string]bool)
	for rows.Next() {
		var key string
		if err := rows.Scan(&key); err != nil {
			return nil, err
		}
		keys[key] = true
	}
	return keys, rows.Err()
}

func (s *Store) WatcherDialogueFindings(keys []string) ([]Finding, error) {
	encoded, err := json.Marshal(keys)
	if err != nil {
		return nil, err
	}
	return s.queryFindings(`source='dialogue' AND entry IN (SELECT value FROM json_each(?))`, string(encoded))
}

func (s *Store) WatcherDialoguePassCount(since time.Time) (int, error) {
	var count int
	err := s.db.QueryRow(`SELECT count(*) FROM watcher_passes WHERE part='dialogue' AND started_at>?`,
		since.Unix()).Scan(&count)
	return count, err
}

// WatcherDialogueHistory includes the last successful pass and later attempts. Previews spend quota
// but have no effect on the daemon's cadence or consecutive failure history.
func (s *Store) WatcherDialogueHistory() ([]WatcherPass, error) {
	rows, err := s.db.Query(`SELECT id,started_at,finished_at,result,error_class
		FROM watcher_passes WHERE part='dialogue' AND result NOT LIKE 'preview%'
		AND id >= coalesce((SELECT max(id) FROM watcher_passes WHERE part='dialogue' AND result='ok'),0)
		ORDER BY id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []WatcherPass
	for rows.Next() {
		p := WatcherPass{Part: "dialogue"}
		var start int64
		var finish sql.NullInt64
		if err := rows.Scan(&p.ID, &start, &finish, &p.Result, &p.ErrorClass); err != nil {
			return nil, err
		}
		p.StartedAt, p.FinishedAt = time.Unix(start, 0), convTS(finish)
		out = append(out, p)
	}
	return out, rows.Err()
}

// StartWatcherDialoguePass accounts for the call before the process starts, including a daemon crash.
func (s *Store) StartWatcherDialoguePass(p WatcherPass) (int64, error) {
	res, err := s.db.Exec(`INSERT INTO watcher_passes (part,started_at,result,entries,bytes)
		VALUES ('dialogue',?,?,?,?)`, p.StartedAt.Unix(), p.Result, p.Entries, p.Bytes)
	if err != nil {
		return 0, err
	}
	return res.LastInsertId()
}

func (s *Store) FinishWatcherDialogueAttempt(p WatcherPass) error {
	return finishWatcherDialogueAttempt(s.db, p)
}

type watcherDialogueExecutor interface {
	Exec(string, ...any) (sql.Result, error)
}

func finishWatcherDialogueAttempt(q watcherDialogueExecutor, p WatcherPass) error {
	_, err := q.Exec(`UPDATE watcher_passes SET finished_at=?,result=?,cost_usd=?,recorded=?,refused=?,error_class=?
		WHERE id=? AND part='dialogue'`, ts(p.FinishedAt), p.Result, p.CostUSD, p.Recorded, p.Refused, p.ErrorClass, p.ID)
	return err
}

func (s *Store) FinishWatcherDialoguePass(p WatcherPass, findings []Finding, marks []WatcherReadEntry, progress *WatcherDialogueProgress, readFrom time.Time) (int, error) {
	tx, err := s.db.Begin()
	if err != nil {
		return 0, err
	}
	defer tx.Rollback()
	for _, f := range findings {
		f.PassID = p.ID
		id, err := writeFinding(tx, f, *p.FinishedAt, false)
		if err != nil {
			return 0, err
		}
		if id != 0 {
			p.Recorded++
		} else {
			p.Refused++
		}
	}
	for _, mark := range marks {
		if err := markWatcherDialogueRead(tx, mark); err != nil {
			return 0, err
		}
	}
	if progress != nil {
		if _, err := tx.Exec(`INSERT INTO watcher_dialogue_progress (entry_key,day,digest,byte_offset) VALUES (?,?,?,?)
			ON CONFLICT (entry_key) DO UPDATE SET day=excluded.day,digest=excluded.digest,byte_offset=excluded.byte_offset`,
			progress.Key, progress.Day, progress.Digest, progress.Offset); err != nil {
			return 0, err
		}
	}
	if _, err := tx.Exec(`UPDATE watcher_dialogue_recovery SET digest='',day='',days=0,single_entry=0 WHERE id=1 AND days<>0`); err != nil {
		return 0, err
	}
	if !readFrom.IsZero() {
		if err := pruneWatcherDialogueMarks(tx, readFrom); err != nil {
			return 0, err
		}
	}
	if err := finishWatcherDialogueAttempt(tx, p); err != nil {
		return 0, err
	}
	if err := tx.Commit(); err != nil {
		return 0, err
	}
	return p.Recorded, nil
}

func markWatcherDialogueRead(tx *sql.Tx, mark WatcherReadEntry) error {
	if _, err := tx.Exec(`INSERT INTO watcher_read (entry_key,day) VALUES (?,?) ON CONFLICT DO NOTHING`,
		mark.Key, mark.Day); err != nil {
		return err
	}
	_, err := tx.Exec(`DELETE FROM watcher_dialogue_progress WHERE entry_key=?`, mark.Key)
	return err
}

func (s *Store) PruneWatcherDialogueMarks(readFrom time.Time) error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := pruneWatcherDialogueMarks(tx, readFrom); err != nil {
		return err
	}
	return tx.Commit()
}

func pruneWatcherDialogueMarks(tx *sql.Tx, readFrom time.Time) error {
	if _, err := tx.Exec(`UPDATE watcher_dialogue_cursor SET read_from=max(read_from,?) WHERE id=1`, readFrom.Unix()); err != nil {
		return err
	}
	if _, err := tx.Exec(`DELETE FROM watcher_read WHERE day < (SELECT date(read_from,'unixepoch') FROM watcher_dialogue_cursor WHERE id=1)`); err != nil {
		return err
	}
	_, err := tx.Exec(`DELETE FROM watcher_dialogue_progress WHERE day < (SELECT date(read_from,'unixepoch') FROM watcher_dialogue_cursor WHERE id=1)`)
	return err
}

func (s *Store) WatcherDialogueJobTitles(ctx context.Context, since time.Time, limit int) ([]string, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT title FROM jobs WHERE created_at>=? AND title<>''
		ORDER BY created_at DESC,rowid DESC LIMIT ?`, since.Unix(), limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var title string
		if err := rows.Scan(&title); err != nil {
			return nil, err
		}
		out = append(out, title)
	}
	return out, rows.Err()
}
