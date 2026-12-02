package store

import (
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"
)

// GateRepo is what the merge hook (Wave F, F9 (b)) keeps of a repository with a stored checklist
// approval: the GitHub OWNER/REPO names of its remotes, stored by checklist_set at the approval, by
// release_check on a pass and by the daemon's backfill at its start (the hook opens the store read-only
// and only reads them), so a work tree that is gone or moved is still matched by name (and never makes
// merges elsewhere unreadable); the owner's retirement (`agent-jobs gate retire`): a repository is
// out of the gate while its latest approval is not newer than RetiredSeq; and the daemon's record that
// the approved checklist shipped (#99): release_check passed at approval ShippedSeq on ShippedSHA, a sha
// on the default branch of the repository's origin. The merge hook takes a shipped repository out of
// the gate while ShippedSeq is its latest approval, that approval is valid and the pass still counts.
type GateRepo struct {
	Repo string
	// Names are lower-cased OWNER/REPO names, sorted.
	Names []string
	// RetiredSeq is the seq of the latest approval when the owner retired the repository (0 = never).
	RetiredSeq int64
	// ShippedSeq is the seq of the approval whose release shipped (0 = none), ShippedSHA the sha
	// release_check passed on and ShippedAt when the daemon saw it on the default branch.
	ShippedSeq int64
	ShippedSHA string
	ShippedAt  time.Time
}

// mergeGateSchema is applied on every Open (a table added after the others: CREATE TABLE IF NOT EXISTS).
const mergeGateSchema = `
CREATE TABLE IF NOT EXISTS merge_gate_repos (
	repo        TEXT PRIMARY KEY,
	names       TEXT NOT NULL DEFAULT '',
	retired_seq INTEGER NOT NULL DEFAULT 0,
	updated_at  INTEGER NOT NULL,
	shipped_seq INTEGER NOT NULL DEFAULT 0,
	shipped_sha TEXT NOT NULL DEFAULT '',
	shipped_at  INTEGER NOT NULL DEFAULT 0
);
`

// mergeGateColumns add the shipped record (#99) to a merge_gate_repos table created before it.
var mergeGateColumns = []string{
	`ALTER TABLE merge_gate_repos ADD COLUMN shipped_seq INTEGER NOT NULL DEFAULT 0`,
	`ALTER TABLE merge_gate_repos ADD COLUMN shipped_sha TEXT NOT NULL DEFAULT ''`,
	`ALTER TABLE merge_gate_repos ADD COLUMN shipped_at INTEGER NOT NULL DEFAULT 0`,
}

// ErrNotGated is RetireGateRepo's error for a repository without a stored checklist approval.
var ErrNotGated = errors.New("the repository has no stored checklist approval, so it is not gated")

// GateRepoOf is the merge-gate record of repo (Repo "" and no names when there is none).
func (s *Store) GateRepoOf(repo string) (GateRepo, error) {
	var g GateRepo
	var names string
	var shippedAt int64
	err := s.db.QueryRow(`SELECT repo, names, retired_seq, shipped_seq, shipped_sha, shipped_at FROM merge_gate_repos WHERE repo=?`,
		repo).Scan(&g.Repo, &names, &g.RetiredSeq, &g.ShippedSeq, &g.ShippedSHA, &shippedAt)
	if err != nil && strings.Contains(err.Error(), "no such column: shipped_") {
		// A read-only store (the merge hook's) opened before a read-write Open added the shipped record:
		// nothing shipped.
		g, shippedAt = GateRepo{}, 0
		err = s.db.QueryRow(`SELECT repo, names, retired_seq FROM merge_gate_repos WHERE repo=?`, repo).Scan(&g.Repo, &names, &g.RetiredSeq)
	}
	// A read-only store opened before any read-write Open created the table has no record: nothing was
	// stored, nothing retired.
	if errors.Is(err, sql.ErrNoRows) || err != nil && strings.Contains(err.Error(), "no such table: merge_gate_repos") {
		return GateRepo{}, nil
	}
	if err != nil {
		return GateRepo{}, fmt.Errorf("merge gate repo: %w", err)
	}
	g.Names = SplitNames(names)
	if shippedAt != 0 {
		g.ShippedAt = time.Unix(shippedAt, 0).UTC()
	}
	return g, nil
}

// MarkGateShipped records that approval seq of repo shipped (#99): release_check passed at it on sha, a
// sha the daemon found on the default branch of the repository's origin (or its exact tree there, a
// squash merge). A later approval replaces it when it ships in turn; the names and the retirement stay.
func (s *Store) MarkGateShipped(repo string, seq int64, sha string, at time.Time) error {
	if repo == "" || seq < 1 || sha == "" {
		return errors.New("merge gate shipped: needs repo, approval seq and sha")
	}
	if _, err := s.db.Exec(`INSERT INTO merge_gate_repos (repo, names, updated_at, shipped_seq, shipped_sha, shipped_at)
		VALUES (?, '', ?, ?, ?, ?) ON CONFLICT(repo) DO UPDATE SET shipped_seq=excluded.shipped_seq,
		shipped_sha=excluded.shipped_sha, shipped_at=excluded.shipped_at, updated_at=excluded.updated_at`, repo, at.Unix(),
		seq, sha, at.Unix()); err != nil {
		return fmt.Errorf("merge gate shipped: %w", err)
	}
	return nil
}

// AddGateRepoNames adds OWNER/REPO names to repo's record (created when missing); names already stored
// stay. A name holding a comma is refused (the column is comma-joined).
func (s *Store) AddGateRepoNames(repo string, names []string) error {
	if repo == "" {
		return errors.New("merge gate repo: no repository")
	}
	for _, n := range names {
		if n == "" || strings.Contains(n, ",") {
			return fmt.Errorf("merge gate repo: bad name %q", n)
		}
	}
	tx, err := s.db.Begin()
	if err != nil {
		return fmt.Errorf("merge gate repo: %w", err)
	}
	defer tx.Rollback() //nolint:errcheck // a no-op after Commit
	var stored string
	switch err := tx.QueryRow(`SELECT names FROM merge_gate_repos WHERE repo=?`, repo).Scan(&stored); {
	case errors.Is(err, sql.ErrNoRows):
	case err != nil:
		return fmt.Errorf("merge gate repo: %w", err)
	}
	all := SplitNames(stored)
	grown := false
	for _, n := range names {
		if !slices.Contains(all, n) {
			all, grown = append(all, n), true
		}
	}
	if !grown && stored != "" {
		return nil
	}
	slices.Sort(all)
	if _, err := tx.Exec(`INSERT INTO merge_gate_repos (repo, names, updated_at) VALUES (?,?,?)
		ON CONFLICT(repo) DO UPDATE SET names=excluded.names, updated_at=excluded.updated_at`, repo, JoinNames(all),
		time.Now().Unix()); err != nil {
		return fmt.Errorf("merge gate repo: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("merge gate repo: %w", err)
	}
	return nil
}

// Who retired a repository (GateRetirement.By).
const (
	// RetiredByOwner is the owner's own `agent-jobs gate retire` in a terminal.
	RetiredByOwner = "owner"
	// RetiredByAgent is the agent's `agent-jobs gate retire --owner-word …` on the owner's recorded word.
	RetiredByAgent = "agent"
)

// GateOwnerWord is the owner's word an agent retires a repository on: the agent that ran the command,
// the id of the owner's message and its verbatim quote, and the agent session the command ran in as
// the CLI found it ("" when it found none). The store cannot verify the message; it records what the
// agent stated.
type GateOwnerWord struct {
	Agent     string
	MessageID string
	Quote     string
	Session   string
}

// GateRetirement is one row of the retirement audit log (merge_gate_retirements, append-only): who took
// repo out of the gate and when, on which owner message, and the approval it retired (its seq,
// checklist id, version and hash).
type GateRetirement struct {
	ID              int64
	Repo            string
	ApprovalSeq     int64
	ChecklistID     string
	Version         int
	ChecklistSHA256 string
	// By is RetiredByOwner or RetiredByAgent; Agent, MessageID and Quote are set for the agent's.
	By        string
	Agent     string
	MessageID string
	Quote     string
	// Session is the agent session the retiring command ran in, as the CLI found it (runtime, process,
	// directory); "" for the owner's, and for an agent's whose session was not found.
	Session string
	At      time.Time
}

// mergeGateRetirementsSchema is applied on every Open.
const mergeGateRetirementsSchema = `
CREATE TABLE IF NOT EXISTS merge_gate_retirements (
	id               INTEGER PRIMARY KEY AUTOINCREMENT,
	repo             TEXT NOT NULL,
	approval_seq     INTEGER NOT NULL,
	checklist_id     TEXT NOT NULL,
	version          INTEGER NOT NULL,
	checklist_sha256 TEXT NOT NULL,
	retired_by       TEXT NOT NULL,
	agent            TEXT NOT NULL DEFAULT '',
	message_id       TEXT NOT NULL DEFAULT '',
	quote            TEXT NOT NULL DEFAULT '',
	retired_at       INTEGER NOT NULL,
	session          TEXT NOT NULL DEFAULT ''
);
CREATE INDEX IF NOT EXISTS merge_gate_retirements_repo ON merge_gate_retirements(repo, id);
`

// mergeGateRetirementsSessionAlter adds the session column to a table created before it had one.
const mergeGateRetirementsSessionAlter = `ALTER TABLE merge_gate_retirements ADD COLUMN session TEXT NOT NULL DEFAULT ''`

// RetireGateRepo takes repo out of the merge gate (the owner's `agent-jobs gate retire`): it records the
// seq of its latest approval, so a later approval gates it again, forgets its names and appends the
// retirement to the audit log as the owner's. It returns that seq; ErrNotGated when repo has no stored
// approval.
func (s *Store) RetireGateRepo(repo string) (int64, error) {
	return s.retireGateRepo(repo, GateRetirement{By: RetiredByOwner, At: time.Now()})
}

// RetireGateRepoOnOwnerWord is RetireGateRepo run by an agent on the owner's recorded word: the audit
// log row names the agent, the message id and the quote. A word without any of the three is refused.
func (s *Store) RetireGateRepoOnOwnerWord(repo string, w GateOwnerWord, at time.Time) (int64, error) {
	if strings.TrimSpace(w.Agent) == "" || strings.TrimSpace(w.MessageID) == "" || strings.TrimSpace(w.Quote) == "" {
		return 0, errors.New("retire merge gate repo: the owner's word needs the agent, the message id and the quote")
	}
	return s.retireGateRepo(repo, GateRetirement{By: RetiredByAgent, Agent: w.Agent, MessageID: w.MessageID, Quote: w.Quote,
		Session: w.Session, At: at})
}

// retireGateRepo retires repo and appends r (its By, Agent, MessageID, Quote, Session and At; the approval is
// read here) to the audit log, in one transaction.
func (s *Store) retireGateRepo(repo string, r GateRetirement) (int64, error) {
	tx, err := s.db.Begin()
	if err != nil {
		return 0, fmt.Errorf("retire merge gate repo: %w", err)
	}
	defer tx.Rollback() //nolint:errcheck // a no-op after Commit
	var seq int64
	var id, hash string
	var version int
	err = tx.QueryRow(`SELECT seq, checklist_id, version, checklist_sha256 FROM checklist_approvals WHERE repo=?
		ORDER BY seq DESC LIMIT 1`, repo).Scan(&seq, &id, &version, &hash)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, ErrNotGated
	}
	if err != nil {
		return 0, fmt.Errorf("retire merge gate repo: %w", err)
	}
	if _, err := tx.Exec(`INSERT INTO merge_gate_repos (repo, names, retired_seq, updated_at) VALUES (?, '', ?, ?)
		ON CONFLICT(repo) DO UPDATE SET names='', retired_seq=excluded.retired_seq, updated_at=excluded.updated_at`, repo,
		seq, r.At.Unix()); err != nil {
		return 0, fmt.Errorf("retire merge gate repo: %w", err)
	}
	if _, err := tx.Exec(`INSERT INTO merge_gate_retirements (repo, approval_seq, checklist_id, version, checklist_sha256,
		retired_by, agent, message_id, quote, session, retired_at) VALUES (?,?,?,?,?,?,?,?,?,?,?)`, repo, seq, id, version, hash, r.By,
		r.Agent, r.MessageID, r.Quote, r.Session, r.At.Unix()); err != nil {
		return 0, fmt.Errorf("retire merge gate repo: audit log: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return 0, fmt.Errorf("retire merge gate repo: %w", err)
	}
	return seq, nil
}

// GateRetirements is the retirement audit log of repo, oldest first (empty for a store opened read-only
// before any read-write Open created the table).
func (s *Store) GateRetirements(repo string) ([]GateRetirement, error) {
	rows, err := s.db.Query(`SELECT id, repo, approval_seq, checklist_id, version, checklist_sha256, retired_by, agent,
		message_id, quote, session, retired_at FROM merge_gate_retirements WHERE repo=? ORDER BY id`, repo)
	if err != nil && strings.Contains(err.Error(), "no such table: merge_gate_retirements") {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("merge gate retirements: %w", err)
	}
	defer rows.Close()
	var out []GateRetirement
	for rows.Next() {
		var r GateRetirement
		var at int64
		if err := rows.Scan(&r.ID, &r.Repo, &r.ApprovalSeq, &r.ChecklistID, &r.Version, &r.ChecklistSHA256, &r.By, &r.Agent,
			&r.MessageID, &r.Quote, &r.Session, &at); err != nil {
			return nil, fmt.Errorf("merge gate retirements: %w", err)
		}
		r.At = time.Unix(at, 0).UTC()
		out = append(out, r)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("merge gate retirements: %w", err)
	}
	return out, nil
}

// LatestGateRetirement is the newest audit log row of repo, nil when it has none (a repository retired
// before the log existed has none either).
func (s *Store) LatestGateRetirement(repo string) (*GateRetirement, error) {
	all, err := s.GateRetirements(repo)
	if err != nil || len(all) == 0 {
		return nil, err
	}
	return &all[len(all)-1], nil
}
