package store

import (
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"
	"unicode/utf8"
)

const watcherSchema = `
CREATE TABLE IF NOT EXISTS watcher_findings (
	id INTEGER PRIMARY KEY,
	source TEXT NOT NULL,
	word TEXT NOT NULL,
	key TEXT NOT NULL,
	status TEXT NOT NULL CHECK (status IN ('open','taken','kept','dismissed','resolved','baseline')),
	repo TEXT NOT NULL,
	job_id TEXT NOT NULL,
	commit_sha TEXT NOT NULL,
	row_id TEXT NOT NULL,
	milestone_id TEXT NOT NULL,
	checklist_id TEXT NOT NULL,
	checklist_version INTEGER NOT NULL,
	entry TEXT NOT NULL,
	side TEXT NOT NULL,
	quote TEXT NOT NULL,
	quote_start INTEGER NOT NULL,
	quote_end INTEGER NOT NULL,
	said_at INTEGER,
	who TEXT NOT NULL,
	"to" TEXT NOT NULL,
	what TEXT NOT NULL,
	due_at INTEGER,
	overdue_waked_at INTEGER,
	waked_at INTEGER,
	note TEXT NOT NULL,
	ref TEXT NOT NULL,
	exported_at INTEGER,
	export_tries INTEGER NOT NULL DEFAULT 0,
	created_at INTEGER NOT NULL,
	updated_at INTEGER NOT NULL,
	pass_id INTEGER NOT NULL,
	generation INTEGER NOT NULL DEFAULT 1,
	UNIQUE (source,key),
	CHECK ((source = 'dialogue' AND word IN ('request','promise','client-promise')) OR
	       (source = 'audit' AND word IN ('lost','unjudged','undeployed')) OR
	       (source = 'checklist' AND word IN ('uncovered','quiet')))
);
CREATE INDEX IF NOT EXISTS watcher_findings_status ON watcher_findings(status,id);
CREATE INDEX IF NOT EXISTS watcher_findings_entry ON watcher_findings(entry) WHERE source='dialogue';
CREATE INDEX IF NOT EXISTS watcher_findings_export ON watcher_findings(id) WHERE exported_at IS NULL;
CREATE TABLE IF NOT EXISTS watcher_read (
	entry_key TEXT PRIMARY KEY,
	day TEXT NOT NULL
);
CREATE INDEX IF NOT EXISTS watcher_read_day ON watcher_read(day);
CREATE TABLE IF NOT EXISTS watcher_passes (
	id INTEGER PRIMARY KEY,
	part TEXT NOT NULL,
	started_at INTEGER NOT NULL,
	finished_at INTEGER,
	result TEXT NOT NULL DEFAULT '',
	entries INTEGER NOT NULL DEFAULT 0,
	bytes INTEGER NOT NULL DEFAULT 0,
	cost_usd REAL NOT NULL DEFAULT 0,
	recorded INTEGER NOT NULL DEFAULT 0,
	refused INTEGER NOT NULL DEFAULT 0,
	error_class TEXT NOT NULL DEFAULT ''
);
CREATE INDEX IF NOT EXISTS watcher_passes_part ON watcher_passes(part,id);
CREATE TABLE IF NOT EXISTS watcher_audit (
	repo TEXT NOT NULL,
	job_id TEXT NOT NULL,
	verdict TEXT NOT NULL,
	main_sha TEXT NOT NULL,
	merged_seen_at INTEGER,
	checked_at INTEGER NOT NULL,
	PRIMARY KEY (repo,job_id)
);
`

const watcherWakeSchema = `CREATE TABLE IF NOT EXISTS watcher_wake_attempts (
	day INTEGER PRIMARY KEY,
	attempts INTEGER NOT NULL,
	failures INTEGER NOT NULL,
	next_at INTEGER NOT NULL
)`

// InitWatcher installs the opt-in schema. An agent that has never used the watcher keeps its old schema.
func (s *Store) InitWatcher() error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := tx.Exec(watcherSchema + watcherDialogueCursorSchema + ";" + watcherDialogueRecoverySchema + ";" + watcherWakeSchema); err != nil {
		return err
	}
	// CREATE TABLE IF NOT EXISTS only installs the base schema. Migrate columns on existing tables too.
	var hasExportAfter bool
	if err := tx.QueryRow(`SELECT EXISTS (SELECT 1 FROM pragma_table_info('watcher_findings')
		WHERE name='export_after')`).Scan(&hasExportAfter); err != nil {
		return err
	}
	if !hasExportAfter {
		if _, err := tx.Exec(`ALTER TABLE watcher_findings ADD COLUMN export_after INTEGER NOT NULL DEFAULT 0`); err != nil {
			return err
		}
	}
	return tx.Commit()
}

func (s *Store) HasWatcher() (bool, error) {
	var present bool
	err := s.db.QueryRow(`SELECT EXISTS (SELECT 1 FROM sqlite_schema WHERE name='watcher_findings')`).Scan(&present)
	return present, err
}

// Finding is a watcher observation. Its quote and model text are untrusted in every public view.
type Finding struct {
	ID               int64      `json:"id"`
	Source           string     `json:"source"`
	Word             string     `json:"word"`
	Key              string     `json:"key"`
	Status           string     `json:"status"`
	Repo             string     `json:"repo,omitempty"`
	JobID            string     `json:"job_id,omitempty"`
	CommitSHA        string     `json:"commit_sha,omitempty"`
	RowID            string     `json:"row_id,omitempty"`
	MilestoneID      string     `json:"milestone_id,omitempty"`
	ChecklistID      string     `json:"checklist_id,omitempty"`
	ChecklistVersion int        `json:"checklist_version,omitempty"`
	Entry            string     `json:"entry,omitempty"`
	Side             string     `json:"side,omitempty"`
	Quote            string     `json:"untrusted_quote,omitempty"`
	QuoteStart       int        `json:"quote_start,omitempty"`
	QuoteEnd         int        `json:"quote_end,omitempty"`
	SaidAt           *time.Time `json:"said_at,omitempty"`
	Who              string     `json:"untrusted_model_who,omitempty"`
	To               string     `json:"untrusted_model_to,omitempty"`
	What             string     `json:"untrusted_model_what,omitempty"`
	DueAt            *time.Time `json:"due_at,omitempty"`
	OverdueWakedAt   *time.Time `json:"overdue_waked_at,omitempty"`
	WakedAt          *time.Time `json:"waked_at,omitempty"`
	Note             string     `json:"note,omitempty"`
	Ref              string     `json:"ref,omitempty"`
	ExportedAt       *time.Time `json:"exported_at,omitempty"`
	ExportTries      int        `json:"export_tries"`
	CreatedAt        time.Time  `json:"created_at"`
	UpdatedAt        time.Time  `json:"updated_at"`
	PassID           int64      `json:"pass_id,omitempty"`
	generation       int64
}

func (f Finding) IsPromise() bool { return f.Word == "promise" || f.Word == "client-promise" }

func (f Finding) Overdue(now time.Time) bool {
	return f.IsPromise() && f.DueAt != nil && !now.Before(*f.DueAt) &&
		(f.Status == "open" || f.Status == "taken")
}

func FindingSourceValid(source string) bool {
	switch source {
	case "dialogue", "audit", "checklist":
		return true
	}
	return false
}

func FindingStatusValid(status string) bool {
	switch status {
	case "open", "taken", "kept", "dismissed", "resolved", "baseline":
		return true
	}
	return false
}

// DeriveKey uses the source's stable identifiers. The JSON tuple preserves field boundaries.
func (f Finding) DeriveKey() (string, error) {
	var tuple []any
	switch {
	case f.Source == "dialogue" && f.Entry != "" && f.QuoteStart >= 0 && f.QuoteEnd > f.QuoteStart:
		tuple = []any{f.Entry, f.QuoteStart, f.QuoteEnd}
	case f.Source == "dialogue" && f.Entry != "" && f.Quote != "" && f.QuoteStart == 0 && f.QuoteEnd == 0:
		// Older exports may have the quote but no span. Preserve that identity without inventing offsets.
		tuple = []any{f.Entry, fmt.Sprintf("%x", sha256.Sum256([]byte(f.Quote)))}
	case f.Source == "audit" && f.Repo != "":
		switch {
		case f.Word == "undeployed" && f.CommitSHA != "":
			tuple = []any{f.Word, f.Repo, "commit", f.CommitSHA}
		case f.JobID != "":
			tuple = []any{f.Word, f.Repo, "job", f.JobID}
		case f.MilestoneID != "":
			tuple = []any{f.Word, f.Repo, "milestone", f.MilestoneID}
		case f.CommitSHA != "":
			tuple = []any{f.Word, f.Repo, "commit", f.CommitSHA}
		}
	case f.Source == "checklist" && f.Repo != "" && f.ChecklistID != "" && f.ChecklistVersion > 0 && f.RowID != "":
		tuple = []any{f.Word, f.Repo, f.ChecklistID, f.ChecklistVersion, f.RowID}
	}
	if len(tuple) == 0 {
		return "", errors.New("finding lacks stable source references")
	}
	key, err := json.Marshal(tuple)
	return string(key), err
}

const findingCols = `id,source,word,key,status,repo,job_id,commit_sha,row_id,milestone_id,
	checklist_id,checklist_version,entry,side,quote,quote_start,quote_end,said_at,who,"to",what,due_at,
	overdue_waked_at,waked_at,note,ref,exported_at,export_tries,created_at,updated_at,pass_id,generation`

func scanFinding(row interface{ Scan(...any) error }) (Finding, error) {
	var f Finding
	var said, due, overdueWaked, waked, exported sql.NullInt64
	var created, updated int64
	err := row.Scan(&f.ID, &f.Source, &f.Word, &f.Key, &f.Status, &f.Repo, &f.JobID, &f.CommitSHA,
		&f.RowID, &f.MilestoneID, &f.ChecklistID, &f.ChecklistVersion, &f.Entry, &f.Side, &f.Quote,
		&f.QuoteStart, &f.QuoteEnd, &said, &f.Who, &f.To, &f.What, &due, &overdueWaked, &waked,
		&f.Note, &f.Ref, &exported, &f.ExportTries, &created, &updated, &f.PassID, &f.generation)
	f.SaidAt, f.DueAt, f.OverdueWakedAt, f.WakedAt, f.ExportedAt = convTS(said), convTS(due),
		convTS(overdueWaked), convTS(waked), convTS(exported)
	f.CreatedAt, f.UpdatedAt = time.Unix(created, 0), time.Unix(updated, 0)
	return f, err
}

type findingQuery interface {
	QueryRow(string, ...any) *sql.Row
}

func writeFinding(q findingQuery, f Finding, now time.Time, reopen bool) (int64, error) {
	if f.Status == "" {
		f.Status = "open"
	}
	if f.Key == "" {
		key, err := f.DeriveKey()
		if err != nil {
			return 0, err
		}
		f.Key = key
	}
	if f.CreatedAt.IsZero() {
		f.CreatedAt = now
	}
	if f.UpdatedAt.IsZero() {
		f.UpdatedAt = now
	}
	if f.Source != "dialogue" {
		f.Quote, f.Who, f.To, f.What = "", "", "", ""
	}
	// A legacy quote without offsets matches a later finding on the same entry and quote.
	// Keep distinct, verified spans when both rows have offsets.
	matchLegacy := f.Source == "dialogue" && f.Entry != "" && f.Quote != ""
	var id int64
	err := q.QueryRow(`INSERT INTO watcher_findings (
		source,word,key,status,repo,job_id,commit_sha,row_id,milestone_id,checklist_id,checklist_version,
		entry,side,quote,quote_start,quote_end,said_at,who,"to",what,due_at,overdue_waked_at,waked_at,note,
		ref,exported_at,export_tries,created_at,updated_at,pass_id)
		SELECT ?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?
		WHERE NOT ? OR NOT EXISTS (
			SELECT 1 FROM watcher_findings
			WHERE source='dialogue' AND entry=? AND quote=? AND (quote_end=0 OR ?=0))
		ON CONFLICT (source,key) DO UPDATE SET status='open', updated_at=excluded.updated_at,
			waked_at=NULL, overdue_waked_at=NULL, pass_id=excluded.pass_id, generation=watcher_findings.generation+1
		WHERE ? AND watcher_findings.status='resolved' AND excluded.status='open' AND excluded.source <> 'dialogue'
		RETURNING id`,
		f.Source, f.Word, f.Key, f.Status, f.Repo, f.JobID, f.CommitSHA, f.RowID, f.MilestoneID,
		f.ChecklistID, f.ChecklistVersion, f.Entry, f.Side, f.Quote, f.QuoteStart, f.QuoteEnd,
		ts(f.SaidAt), f.Who, f.To, f.What, ts(f.DueAt), ts(f.OverdueWakedAt), ts(f.WakedAt),
		f.Note, f.Ref, ts(f.ExportedAt), f.ExportTries, f.CreatedAt.Unix(), f.UpdatedAt.Unix(), f.PassID,
		matchLegacy, f.Entry, f.Quote, f.QuoteEnd, reopen).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, nil
	}
	return id, err
}

// PutFinding inserts a new key or reopens a resolved audit/checklist key. Zero means no change.
func (s *Store) PutFinding(f Finding, now time.Time) (int64, error) {
	return writeFinding(s.db, f, now, true)
}

// ResolveFinding closes an active audit/checklist finding, preserving a human judgement.
func (s *Store) ResolveFinding(source, key string, now time.Time) error {
	_, err := s.db.Exec(`UPDATE watcher_findings SET status='resolved', updated_at=?
		WHERE source=? AND key=? AND source IN ('audit','checklist') AND status IN ('open','taken')`, now.Unix(), source, key)
	return err
}

func (s *Store) SetFinding(id int64, status string, note, ref *string, now time.Time) (Finding, error) {
	switch status {
	case "open", "taken", "kept", "dismissed":
	default:
		return Finding{}, errors.New("finding status must be open, taken, kept or dismissed")
	}
	if status == "dismissed" && note != nil && strings.TrimSpace(*note) == "" {
		return Finding{}, errors.New("dismissed findings require a note")
	}
	if note != nil && utf8.RuneCountInString(*note) > 300 {
		return Finding{}, errors.New("finding note must be at most 300 characters")
	}
	f, err := scanFinding(s.db.QueryRow(`UPDATE watcher_findings
		SET status=:status, note=coalesce(:note,note), ref=coalesce(:ref,ref), updated_at=:now
		WHERE id=:id AND status NOT IN ('resolved','baseline')
		AND (:status <> 'dismissed' OR coalesce(:note,note) <> '') RETURNING `+findingCols,
		sql.Named("status", status), sql.Named("note", note), sql.Named("ref", ref), sql.Named("now", now.Unix()), sql.Named("id", id)))
	if errors.Is(err, sql.ErrNoRows) {
		if status == "dismissed" && note == nil {
			return Finding{}, fmt.Errorf("finding F%d is missing, cannot be set, or needs a dismissal note", id)
		}
		return Finding{}, fmt.Errorf("finding F%d is missing or cannot be set", id)
	}
	return f, err
}

// Findings lists visible rows. An empty status selects all visible statuses.
func (s *Store) Findings(status, source string) ([]Finding, error) {
	return s.queryFindings(`status <> 'baseline' AND (?='' OR status=?) AND (?='' OR source=?) ORDER BY id`,
		status, status, source, source)
}

func (s *Store) queryFindings(where string, args ...any) ([]Finding, error) {
	rows, err := s.db.Query(`SELECT `+findingCols+` FROM watcher_findings WHERE `+where, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []Finding{}
	for rows.Next() {
		f, err := scanFinding(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, f)
	}
	return out, rows.Err()
}

type WatcherReadEntry struct {
	Key string
	Day string
}

func (s *Store) WatcherEntryRead(key string) (bool, error) {
	var read bool
	err := s.db.QueryRow(`SELECT EXISTS (SELECT 1 FROM watcher_read WHERE entry_key=?)`, key).Scan(&read)
	return read, err
}

// ImportWatcher commits imported findings with the corresponding read marks, or neither.
func (s *Store) ImportWatcher(findings []Finding, read []WatcherReadEntry, now time.Time) (int, error) {
	tx, err := s.db.Begin()
	if err != nil {
		return 0, err
	}
	defer tx.Rollback()
	count := 0
	for _, f := range findings {
		f.WakedAt = &now
		f.ExportTries = 0
		f.OverdueWakedAt = nil
		if f.IsPromise() && f.DueAt != nil && !now.Before(*f.DueAt) {
			f.OverdueWakedAt = &now
		}
		id, err := writeFinding(tx, f, now, false)
		if err != nil {
			return 0, err
		}
		if id != 0 {
			count++
		}
	}
	for _, entry := range read {
		if _, err := tx.Exec(`INSERT INTO watcher_read (entry_key,day) VALUES (?,?) ON CONFLICT DO NOTHING`, entry.Key, entry.Day); err != nil {
			return 0, err
		}
	}
	return count, tx.Commit()
}

// WatcherHookFindings returns the hook's visible set, including taken promises that became overdue.
func (s *Store) WatcherHookFindings(now time.Time) ([]Finding, error) {
	rows, err := s.db.Query(`SELECT id,word,status,due_at FROM watcher_findings
		WHERE status='open' OR (status='taken' AND word IN ('promise','client-promise') AND due_at <= ?)
		ORDER BY CASE WHEN word IN ('promise','client-promise') AND due_at <= ? THEN 0
		WHEN source='audit' THEN 1 WHEN source='checklist' THEN 2 WHEN updated_at <= ? THEN 3 ELSE 4 END,id`,
		now.Unix(), now.Unix(), now.Add(-24*time.Hour).Unix())
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var findings []Finding
	for rows.Next() {
		var f Finding
		var due sql.NullInt64
		if err := rows.Scan(&f.ID, &f.Word, &f.Status, &due); err != nil {
			return nil, err
		}
		f.DueAt = convTS(due)
		findings = append(findings, f)
	}
	return findings, rows.Err()
}

const watcherWakeEligible = `((status='open' AND source IN ('audit','checklist')) OR
	(status IN ('open','taken') AND word IN ('promise','client-promise') AND due_at <= ?))`

// WatcherWakeFindings selects new wake candidates first and, if space remains, old riders.
func (s *Store) WatcherWakeFindings(now time.Time, limit int) (fresh, riders []Finding, err error) {
	fresh, err = s.queryFindings(watcherWakeEligible+` AND
		((source <> 'dialogue' AND waked_at IS NULL) OR (source='dialogue' AND overdue_waked_at IS NULL))
		ORDER BY CASE source WHEN 'dialogue' THEN 0 WHEN 'audit' THEN 1 ELSE 2 END,id LIMIT ?`, now.Unix(), limit)
	if err != nil || len(fresh) == 0 || len(fresh) == limit {
		return fresh, nil, err
	}
	riders, err = s.queryFindings(watcherWakeEligible+` AND waked_at <= ? AND
		(source <> 'dialogue' OR overdue_waked_at IS NOT NULL) ORDER BY waked_at,id LIMIT ?`,
		now.Unix(), now.Add(-24*time.Hour).Unix(), limit-len(fresh))
	return fresh, riders, err
}

// ClaimWatcherWake reserves a daily slot before typing. The first claim also counts receipts
// from before the migration. Subsequent claims back off until a receipt clears the failure streak.
func (s *Store) ClaimWatcherWake(category string, day, now time.Time, limit int) (bool, error) {
	res, err := s.db.Exec(`INSERT INTO watcher_wake_attempts (day,attempts,failures,next_at)
		SELECT :day, prior+1, 1, :now+60 FROM (
			SELECT count(*) AS prior FROM orchestrator_wakes
			WHERE kind='delivery' AND category=:category AND at>=:day AND at<:tomorrow
		) WHERE prior<:limit
		ON CONFLICT(day) DO UPDATE SET attempts=attempts+1, failures=failures+1,
			next_at=:now+(60 << failures)
		WHERE attempts<:limit AND next_at<=:now`,
		sql.Named("day", day.Unix()), sql.Named("tomorrow", day.AddDate(0, 0, 1).Unix()),
		sql.Named("now", now.Unix()), sql.Named("category", category), sql.Named("limit", limit))
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	return n == 1, err
}

// RecordWatcherWake commits the count and all acknowledgement marks together after tmux accepts the line.
func (s *Store) RecordWatcherWake(w Wake, day time.Time, findings []Finding) error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	res, err := tx.Exec(`INSERT INTO orchestrator_wakes (at,kind,category,bytes,batch_size,members,ref)
		VALUES (?,'delivery',?,?,?,?,?) ON CONFLICT DO NOTHING`, w.At.Unix(), w.Category, w.Bytes,
		len(findings), w.Members, w.Ref)
	if err != nil {
		return err
	}
	n, err := res.RowsAffected()
	if err != nil || n == 0 {
		return err
	}
	for _, f := range findings {
		// A resolved key may have reopened during delivery. Leave its new occurrence pending.
		_, err := tx.Exec(`UPDATE watcher_findings SET waked_at=?,
			overdue_waked_at=CASE WHEN ? THEN coalesce(overdue_waked_at,?) ELSE overdue_waked_at END
			WHERE id=? AND generation=?`,
			w.At.Unix(), f.Overdue(w.At), w.At.Unix(), f.ID, f.generation)
		if err != nil {
			return err
		}
	}
	if _, err := tx.Exec(`UPDATE watcher_wake_attempts SET failures=0, next_at=0 WHERE day=?`, day.Unix()); err != nil {
		return err
	}
	return tx.Commit()
}

func (s *Store) UnexportedFindings(now time.Time, limit int) ([]Finding, error) {
	return s.queryFindings(`exported_at IS NULL AND status <> 'baseline' AND export_after <= ?
		ORDER BY export_tries,id LIMIT ?`, now.Unix(), limit)
}

func (s *Store) StartFindingExport(id int64, next time.Time) error {
	_, err := s.db.Exec(`UPDATE watcher_findings SET export_tries=export_tries+1, export_after=?
		WHERE id=? AND exported_at IS NULL`, next.Unix(), id)
	return err
}

func (s *Store) MarkFindingExported(id int64, now time.Time) error {
	_, err := s.db.Exec(`UPDATE watcher_findings SET exported_at=? WHERE id=? AND exported_at IS NULL`, now.Unix(), id)
	return err
}

// WatcherPass is the stored summary of a watcher part's run.
type WatcherPass struct {
	ID         int64      `json:"id"`
	Part       string     `json:"part"`
	StartedAt  time.Time  `json:"started_at"`
	FinishedAt *time.Time `json:"finished_at,omitempty"`
	Result     string     `json:"result"`
	Entries    int        `json:"entries"`
	Bytes      int        `json:"bytes"`
	CostUSD    float64    `json:"cost_usd"`
	Recorded   int        `json:"recorded"`
	Refused    int        `json:"refused"`
	ErrorClass string     `json:"error_class,omitempty"`
}

func (s *Store) LastWatcherPass(part string) (*WatcherPass, error) {
	var p WatcherPass
	var start int64
	var finish sql.NullInt64
	err := s.db.QueryRow(`SELECT id,part,started_at,finished_at,result,entries,bytes,cost_usd,recorded,refused,error_class
		FROM watcher_passes WHERE part=? ORDER BY id DESC LIMIT 1`, part).Scan(&p.ID, &p.Part, &start,
		&finish, &p.Result, &p.Entries, &p.Bytes, &p.CostUSD, &p.Recorded, &p.Refused, &p.ErrorClass)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	p.StartedAt, p.FinishedAt = time.Unix(start, 0), convTS(finish)
	return &p, err
}

func (s *Store) OpenFindingCounts() (map[string]int, error) {
	rows, err := s.db.Query(`SELECT word, count(*) FROM watcher_findings WHERE status='open' GROUP BY word`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	counts := make(map[string]int)
	for rows.Next() {
		var word string
		var n int
		if err := rows.Scan(&word, &n); err != nil {
			return nil, err
		}
		counts[word] = n
	}
	return counts, rows.Err()
}
