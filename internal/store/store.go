// Package store keeps the jobs table in SQLite (one database per agent).
package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strings"
	"time"

	_ "modernc.org/sqlite" // pure-Go SQLite driver, no cgo
)

// Job statuses. Only queued and running are mutable; stopped, timeout and failed can be resumed
// (Requeue), which starts a new attempt of the same job; stopped can also be cancelled.
const (
	StatusQueued    = "queued"
	StatusRunning   = "running"
	StatusSucceeded = "succeeded"
	StatusFailed    = "failed"
	StatusTimeout   = "timeout"
	StatusCancelled = "cancelled"
	// StatusStopped is a job the orchestrator stopped on purpose (job_stop): its work dir and session
	// are kept, it is neither notified nor cleaned up, and it waits for job_resume or job_cancel.
	StatusStopped = "stopped"
)

// Run modes of an attempt: a new session, the same session resumed, or a fresh session that falls
// back to the brief plus a summary of the previous attempt (the session could not be resumed).
const (
	RunNew      = "new"
	RunResume   = "resume"
	RunFallback = "fallback"
)

// ErrNotFound is returned when a job id does not exist.
var ErrNotFound = errors.New("job not found")

// ErrImmutable is returned when trying to change a job in a terminal status.
var ErrImmutable = errors.New("job status is final and cannot change")

// ErrJobIDExists is returned when a new job's id is already taken (the insert's UNIQUE constraint
// on jobs.id): the caller can redraw the id's random part and retry (#129).
var ErrJobIDExists = errors.New("job id already exists")

// ErrIdemKeyExists is returned when a new job's idempotency key is already used by another job.
var ErrIdemKeyExists = errors.New("job idempotency key already exists")

// idemKeyTaken reports whether an insert error is the jobs.idem_key UNIQUE constraint.
func idemKeyTaken(err error) bool {
	return strings.Contains(err.Error(), "UNIQUE constraint failed: jobs.idem_key") ||
		strings.Contains(err.Error(), "UNIQUE constraint failed: index 'jobs_idem_key'")
}

// jobIDTaken reports whether an insert error is the jobs.id UNIQUE constraint: the id is taken.
func jobIDTaken(err error) bool {
	// "jobs.idem_key" also starts with "jobs.id": that constraint is the key's, not the id's.
	return strings.Contains(err.Error(), "UNIQUE constraint failed: jobs.id") && !idemKeyTaken(err)
}

// Job is one row of the jobs table.
type Job struct {
	ID             string
	Agent          string
	Title          string
	Kind           string
	Brief          string
	RepoPath       string
	BaseCommit     string
	Status         string
	Model          string
	MaxTurns       int
	MaxBudgetUSD   float64
	TimeoutMinutes int
	PID            int
	PGID           int
	CreatedAt      time.Time
	StartedAt      *time.Time
	FinishedAt     *time.Time
	NotifiedAt     *time.Time
	CleanedAt      *time.Time
	Turns          int
	CostUSD        float64
	DurationSec    int
	Error          string
	// CommitSkipped is why the wrapper did not commit the changes of this attempt of a codex write job (""
	// = it did, or there was nothing to commit). It holds names the job chose, so it is kept out of Error.
	CommitSkipped string
	// LaunchToken identifies the tick that claimed the job; only that launch may finish it.
	LaunchToken string
	// Complexity is the stated light|normal|hard (picks the model when none was given), empty when only a model was given.
	Complexity string
	// Runner is the program that runs the job: "claude" (claude -p) or "codex" (codex exec, S3-M1).
	Runner string
	// ReasoningEffort is the job's reasoning effort: low|medium|high on codex, low|medium|high|xhigh|max
	// on claude (passed as --effort); empty for claude rows from before it was recorded.
	ReasoningEffort string
	// OwnerWaits marks a job the owner asked for: its delivered job-done line records «owner reply
	// pending» (owner_pending), which holds the orchestrator's Stop hook until owner_replied.
	OwnerWaits bool
	// ResumedFrom is the id of the job this one continues (S2-M5), empty otherwise.
	ResumedFrom string
	// ScheduleID is the schedule that created the job (S2-M4), empty otherwise.
	ScheduleID string
	// Billing is how the run is paid: "subscription" (default) or "api" (real money: an OpenRouter job,
	// or the S3-M6 fallback).
	Billing string
	// Provider is the model provider a claude job is pointed at: "" = Anthropic (the subscription), or
	// ProviderOpenRouter (claude -p against OpenRouter's Anthropic-compatible endpoint, issue #136).
	Provider string
	// SessionID is the claude session id assigned before launch (--session-id), so the job can be
	// resumed in the same session (--resume). Empty for rows from before session resume.
	SessionID string
	// Attempt counts launches of this job: 1 for the first run, +1 for each resume.
	Attempt int
	// RunMode is how the current attempt runs: RunNew, RunResume or RunFallback.
	RunMode string
	// PendingContext is the orchestrator update the current (or next) attempt was resumed with.
	PendingContext string
	// CostUnknown marks an attempt that ran claude but ended without its result event (stopped or
	// killed): CostUSD is then 0 and the attempt counts at its whole budget against the limits, or at
	// CostEstimateUSD when it has one.
	CostUnknown bool
	// CostEstimateUSD is the list-price estimate of such an attempt's cost from its trusted token usage
	// (#127); nil = none (not estimated, no usage to price, or no price for its model).
	CostEstimateUSD *float64
	// SessionDigest is the digest of the session transcript recorded when the attempt ended; a resume
	// continues the session only while the transcript still has it.
	SessionDigest string
	// ScopeUnit is the transient systemd user scope the wrapper was launched in
	// (agent-jobs-<agent>-<id>.scope), empty when the job runs without one (session containment only).
	ScopeUnit string
	// ScopePending is set when stopping the job's scope failed: the row is terminal, but processes of
	// the job may live on; every tick retries the stop until the unit is gone.
	ScopePending bool
	// AcceptanceCmd is the orchestrator's shell command a job must pass after claude exits 0 (empty = none).
	AcceptanceCmd string
	// AffectedProfileVersion pins the hash of the job base commit's affected checks profile.
	AffectedProfileVersion string
	// AcceptanceStartedAt is when the wrapper started the acceptance command of the current attempt
	// (the daemon then allows it the acceptance timeout on top of the job's), nil before.
	AcceptanceStartedAt *time.Time
	// AcceptanceExit is the acceptance command's exit code of the current attempt (AcceptanceTimedOut for
	// a timeout), nil when it did not run.
	AcceptanceExit *int
	// AcceptanceDurationSec is how long the acceptance command ran.
	AcceptanceDurationSec int
	// AcceptanceDeadline is the daemon's deadline during post-runner acceptance or affected checks.
	AcceptanceDeadline *time.Time
	// AcceptancePGID is the process group of a running post-runner command (0 when none runs).
	// Cancel, stop and timeout kill it along with the wrapper.
	AcceptancePGID int
	// TimedOutAt is when the daemon decided to time the running attempt out (nil before). Set by
	// ClaimTimeout; once set, the acceptance command can no longer start.
	TimedOutAt *time.Time
	// PGIDSpawned marks a PGID the daemon recorded itself when it spawned the wrapper (SetSpawnedPID),
	// not one adopted from the job-writable wrapper.json (SetPID). Only such a group may be signalled
	// once its wrapper is gone, and only its members shown to be the job's: the id may have been reused.
	PGIDSpawned bool
	// DirBytes is the size of the job directory last measured (when the attempt ended, again after a
	// prune; the worktree of a repo job left out; symlinks not followed), 0 before. DirTmpBytes is the
	// part in its temp dir. DirPartial: the bounded walk stopped early, both are lower bounds.
	DirBytes    int64
	DirTmpBytes int64
	DirPartial  bool
	// GateWaitSec is how long the current attempt waited for the box-wide gate lock (#208): its gates and
	// its acceptance step, as the daemon read the job's gate-wait.json (capped at the job's timeout). The
	// job's deadline moves by it, so a lock wait does not eat the job's wall clock. Reset at each launch.
	GateWaitSec int64
	// StartWait is why the daemon's start gate keeps the queued job from starting (low memory, a long run
	// queue; "" = it does not), and StartWaitSince when that wait began: the gate's bounded wait counts
	// from it, so it survives a daemon restart. Both are cleared when the job is claimed.
	StartWait      string
	StartWaitSince *time.Time
	// PrepareDeadline is set while the attempt's wrapper waits for the prepare lock or runs the prepare
	// step: until then the attempt's deadline is this one, not the job's own. PrepareSec is how long that
	// phase took once it ended: the job's deadline moves by it, so a prepare step does not eat the job's
	// timeout. Both are reset at each launch.
	PrepareDeadline *time.Time
	PrepareSec      int64
	// Skills are the catalog skills selected for the job at job_start (E7), sorted by name.
	Skills []string
	// SkillsDelivered are the skills linked into the job's work dir for the current attempt (removed
	// when the attempt ends; the record stays). A selected skill the repository already has is not
	// linked (the repository wins); a codex job gets none.
	SkillsDelivered []string
	// SkillsManifest records the delivered links' targets and content digests for resume checks.
	SkillsManifest string
	// SkillsNote says why a selected skill was not delivered (repository wins, codex runner), "" otherwise.
	SkillsNote string
	// Outcome is what the orchestrator did with the result (job_outcome): accepted, extended, reworked,
	// rerun or discarded; "" until recorded. OutcomeNote is its optional note (at most 300 characters).
	Outcome     string
	OutcomeNote string
	OutcomeAt   *time.Time
	// BaseBranch is the branch the job's commits will be landed on: the full ref (refs/heads/<b> or
	// refs/remotes/<r>/<b>) the job was given, or the branch checked out in the repository when it was
	// queued; "" when the base was a tag, a commit or a detached HEAD.
	BaseBranch string
	// RequestedBranch is the optional result target supplied at start. Branch is the actual
	// published result (empty before publication or without commits), BranchNote its outcome.
	RequestedBranch string
	Branch          string
	BranchNote      string
	// MergeNote is the merge check of the job's commits onto BaseBranch, made when its job-done line
	// was sent ("" = none: no repository or no commits of its own).
	MergeNote string
	// Covers are the checklist requirement IDs the job works on (Wave F, F4), in the order given; empty
	// for a job without (its report contract is unchanged).
	Covers []string
	// CoverContract is the snapshot of the covered rows taken at job_start, which the daemon puts into
	// the job's prompt (nil for a job without covers).
	CoverContract *CoverContract
	// Size is the size the caller gave at job_start (Wave F, F9 (a)): small, large, or "" when none was
	// given.
	Size string
	// Gate is the input the daemon assembled for a gate job (Wave F: kind slicing, F3, or judge, F5);
	// nil for every other kind. The job's prompt is built from it, never from an orchestrator brief.
	Gate *GateInput
	// MilestoneID and TaskKey attach the job to a task of a milestone (0 and "" for none).
	MilestoneID int64
	TaskKey     string
	// Sources are the https git URLs cloned read-only into <jobdir>/sources before the job starts (G02).
	Sources []string
	// SourceFiles are absolute paths or job:<id> origins copied into <jobdir>/sources at enqueue.
	// Kept separate from the disabled repository clones in Sources.
	SourceFiles []string
	// Paths and OnOverlap record the declared repository scope and admission policy (#197).
	Paths     []string
	OnOverlap string
	Overlap   []JobOverlap
	// WaitFor are older overlapping jobs serialized ahead of this job, retained for the done line.
	WaitFor []string
	// Parent is an explicit stack edge; ParentBase freezes the parent's successful result at launch.
	Parent     string
	ParentBase string
	// Crew is the advisor setup of a crew job (issue #169); nil for a plain job.
	Crew *Crew
	// Review is the id of the finished review job a fix job was started from (#197 item 6):
	// ReviewBlocking are the blocking findings parsed from its report at start, each with its body.
	Review         string
	ReviewBlocking []BlockingFinding
	// ReviewUnlabelled is the text of that report's Blocking section that has no finding ID ("" = none).
	ReviewUnlabelled string
	// ControlReview asks for a control review to be queued when this fix job succeeds (#197 item 7).
	// ControlJob is the job queued, ControlNote why none was (a cap refused it, no result branch).
	ControlReview bool
	ControlJob    string
	ControlNote   string
	// IdemKey is a deterministic creation key, unique among the jobs that have one ("" = none): a retry
	// of the same creation finds the job it already made (GetByIdemKey, ErrIdemKeyExists).
	IdemKey string
	// AutoStart is set on a job the daemon starts by itself on a ready task (G03): its insert writes the
	// ledger row in the same transaction (ErrAutoStartExists when the task is already taken). Not stored
	// on the job row.
	AutoStart *AutoStartRef
	// LoopDesign and LoopOverride are the bypass of the fix-loop cap (v0.8.2 G05) a fix job started from
	// a review was given: the id of a succeeded research or general job of this agent, and the stated
	// reason. Either lets a fix past review_max_fix_loops; "" = not given.
	LoopDesign   string
	LoopOverride string
	// Docs are the https URLs of provider documentation (v0.8.2 G08) the daemon fetches into
	// <jobdir>/sources as text files before the job starts; their hosts are checked against the config
	// web_allow_hosts at enqueue and again at the fetch.
	Docs []string
}

// BlockingFinding is one blocking finding of a review report: its ID (H1, F2, …) and its whole text.
type BlockingFinding struct {
	ID   string `json:"id"`
	Body string `json:"body"`
}

// JobOverlap records the other job and both declarations of each intersecting scope.
type JobOverlap struct {
	ID         string   `json:"id"`
	Paths      []string `json:"paths"`
	OtherPaths []string `json:"other_paths"`
}

// CoverContract is what a covered job is told about its requirements: the covered rows of the
// repository's latest approved brief/CHECKLIST.md as they were at job_start (never the other rows,
// never BRIEF.md).
type CoverContract struct {
	ChecklistID string `json:"checklist_id"`
	Version     int    `json:"version"`
	// Source says where the checklist was read: "work tree <path>" (preferred) or "committed at <base>".
	Source string     `json:"source"`
	Rows   []CoverRow `json:"rows"`
}

// CoverRow is one covered checklist row: the ID, the owner's words verbatim and the contract.
type CoverRow struct {
	ID            string `json:"id"`
	Verbatim      string `json:"verbatim"`
	Contract      string `json:"contract"`
	PlaceholderOK bool   `json:"placeholder_ok,omitempty"`
}

// AcceptanceTimedOut is the AcceptanceExit of an acceptance command ended by its timeout.
const AcceptanceTimedOut = -1

// CostIsUnknown reports whether the job's cost is not known: a codex job always (codex reports no
// price, so even a queued or running one has no cost to show), a claude job when CostUnknown is set.
func (j *Job) CostIsUnknown() bool { return j.CostUnknown || j.Runner == RunnerCodex }

// Attempt is one earlier attempt of a resumed job (the current attempt is the job row itself).
type Attempt struct {
	JobID          string
	N              int
	Mode           string
	Status         string
	Model          string
	MaxTurns       int
	MaxBudgetUSD   float64
	TimeoutMinutes int
	Turns          int
	CostUSD        float64
	CostUnknown    bool
	// CostEstimateUSD: as Job.CostEstimateUSD, for this attempt.
	CostEstimateUSD *float64
	DurationSec     int
	Error           string
	CommitSkipped   string // as Job.CommitSkipped, for this attempt
	Context         string
	SessionID       string
	StartedAt       *time.Time
	FinishedAt      *time.Time
	// Branch and BranchNote: the result branch this attempt published and the outcome note, as on Job.
	Branch     string
	BranchNote string
}

// Runners and billing modes.
const (
	RunnerClaude        = "claude"
	RunnerCodex         = "codex"
	BillingSubscription = "subscription"
	BillingAPI          = "api"
	// ProviderOpenRouter is the Provider of a claude job that runs on an OpenRouter model.
	ProviderOpenRouter = "openrouter"
)

// Store wraps the SQLite handle.
type Store struct {
	db *sql.DB
}

const schema = `
CREATE TABLE IF NOT EXISTS jobs (
	id              TEXT PRIMARY KEY,
	agent           TEXT NOT NULL,
	title           TEXT NOT NULL,
	kind            TEXT NOT NULL CHECK (kind IN ('review','fix','research','general','slicing','judge','briefing')),
	brief           TEXT NOT NULL,
	repo_path       TEXT NOT NULL DEFAULT '',
	base_commit     TEXT NOT NULL DEFAULT '',
	status          TEXT NOT NULL CHECK (status IN ('queued','running','succeeded','failed','timeout','cancelled','stopped')),
	model           TEXT NOT NULL,
	max_turns       INTEGER NOT NULL,
	max_budget_usd  REAL NOT NULL,
	timeout_minutes INTEGER NOT NULL,
	pid             INTEGER NOT NULL DEFAULT 0,
	pgid            INTEGER NOT NULL DEFAULT 0,
	created_at      INTEGER NOT NULL,
	started_at      INTEGER,
	finished_at     INTEGER,
	notified_at     INTEGER,
	cleaned_at      INTEGER,
	turns           INTEGER NOT NULL DEFAULT 0,
	cost_usd        REAL NOT NULL DEFAULT 0,
	duration_sec    INTEGER NOT NULL DEFAULT 0,
	error           TEXT NOT NULL DEFAULT '',
	launch_token    TEXT NOT NULL DEFAULT ''
);
CREATE INDEX IF NOT EXISTS jobs_status ON jobs(status);
CREATE TABLE IF NOT EXISTS launch_authorizations (
	job_id TEXT PRIMARY KEY,
	attempt INTEGER NOT NULL,
	launch_token TEXT NOT NULL,
	codex_write_allowed INTEGER NOT NULL DEFAULT 0,
	acceptance_allowed INTEGER NOT NULL DEFAULT 0
);
CREATE TABLE IF NOT EXISTS attempts (
	job_id          TEXT NOT NULL,
	n               INTEGER NOT NULL,
	mode            TEXT NOT NULL,
	status          TEXT NOT NULL,
	model           TEXT NOT NULL,
	max_turns       INTEGER NOT NULL,
	max_budget_usd  REAL NOT NULL,
	timeout_minutes INTEGER NOT NULL,
	turns           INTEGER NOT NULL,
	cost_usd        REAL NOT NULL,
	duration_sec    INTEGER NOT NULL,
	error           TEXT NOT NULL,
	context         TEXT NOT NULL,
	session_id      TEXT NOT NULL,
	started_at      INTEGER,
	finished_at     INTEGER,
	PRIMARY KEY (job_id, n)
);
CREATE TABLE IF NOT EXISTS job_notes (
	path       TEXT PRIMARY KEY,
	job_id     TEXT NOT NULL,
	created_at INTEGER NOT NULL
);
`

// OpenReadOnly opens the existing database at path for reads only: it never creates the file, runs no
// migration, does not change the journal mode and never waits for a lock (a locked database fails at
// once with SQLITE_BUSY). For callers that must not change the state or block on it (the brief reminder
// hook); a database from an older version may then lack a table the caller reads.
func OpenReadOnly(path string) (*Store, error) {
	if _, err := os.Stat(path); err != nil {
		return nil, fmt.Errorf("open db: %w", err)
	}
	dsn := fmt.Sprintf("file:%s?mode=ro&_pragma=busy_timeout(0)&_pragma=query_only(1)", path)
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, fmt.Errorf("open db: %w", err)
	}
	db.SetMaxOpenConns(1)
	if err := db.Ping(); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("open db: %w", err)
	}
	return &Store{db: db}, nil
}

// Open opens (and migrates) the database at path.
func Open(path string) (*Store, error) {
	dsn := fmt.Sprintf("file:%s?_pragma=busy_timeout(10000)&_pragma=journal_mode(WAL)", path)
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, fmt.Errorf("open db: %w", err)
	}
	db.SetMaxOpenConns(1)
	if _, err := db.Exec(schema + statsSchema + dailySchema + landSchema); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("migrate db: %w", err)
	}
	// Tolerant migrations: databases created before a column existed get it with its default;
	// "duplicate column" means the column is already there.
	for _, alter := range migrations {
		if err := migrate(db, alter); err != nil {
			_ = db.Close()
			return nil, fmt.Errorf("migrate db: %w", err)
		}
	}
	if err := migrateStatusCheck(db); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("migrate db: %w", err)
	}
	if err := migrateKindCheck(db); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("migrate db: %w", err)
	}
	if _, err := db.Exec(idemKeyIndex); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("migrate db: idem key: %w", err)
	}
	if _, err := db.Exec(intentionsSchema); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("migrate db: intentions: %w", err)
	}
	if _, err := db.Exec(schedulesSchema); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("migrate db: schedules: %w", err)
	}
	for _, alter := range scheduleMigrations {
		if err := migrate(db, alter); err != nil {
			_ = db.Close()
			return nil, fmt.Errorf("migrate db: schedules: %w", err)
		}
	}
	if _, err := db.Exec(checksSchema); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("migrate db: checks: %w", err)
	}
	for _, alter := range checksMigrations {
		if err := migrate(db, alter); err != nil {
			_ = db.Close()
			return nil, fmt.Errorf("migrate db: checks: %w", err)
		}
	}
	if _, err := db.Exec(notificationsSchema); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("migrate db: owner notifications: %w", err)
	}
	if _, err := db.Exec(wakesSchema); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("migrate db: orchestrator wakes: %w", err)
	}
	if err := migrateOwnerPending(db); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("migrate db: owner pending: %w", err)
	}
	if _, err := db.Exec(ownerPendingSchema); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("migrate db: owner pending: %w", err)
	}
	if _, err := db.Exec(hookSessionsSchema); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("migrate db: hook sessions: %w", err)
	}
	for _, alter := range hookSessionsMigrations {
		if err := migrate(db, alter); err != nil {
			_ = db.Close()
			return nil, fmt.Errorf("migrate db: hook sessions: %w", err)
		}
	}
	if _, err := db.Exec(sessionDeliveriesSchema); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("migrate db: session deliveries: %w", err)
	}
	if _, err := db.Exec(sinkOutboxSchema); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("migrate db: notify sink outbox: %w", err)
	}
	if _, err := db.Exec(heartbeatsSchema); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("migrate db: heartbeats: %w", err)
	}
	if _, err := db.Exec(idlePickSchema); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("migrate db: idle pick: %w", err)
	}
	for _, alter := range idlePickMigrations {
		if err := migrate(db, alter); err != nil {
			_ = db.Close()
			return nil, fmt.Errorf("migrate db: idle pick: %w", err)
		}
	}
	if err := migrateIdlePickSeq(db); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("migrate db: idle pick: %w", err)
	}
	if _, err := db.Exec(waiversSchema); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("migrate db: checklist waivers: %w", err)
	}
	for _, alter := range waiversMigrations {
		if err := migrate(db, alter); err != nil {
			_ = db.Close()
			return nil, fmt.Errorf("migrate db: checklist waivers: %w", err)
		}
	}
	if err := migrateWaiversKey(db); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("migrate db: checklist waivers: %w", err)
	}
	if _, err := db.Exec(gateSchema); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("migrate db: gate results: %w", err)
	}
	for _, alter := range gateColumns {
		if err := migrate(db, alter); err != nil {
			_ = db.Close()
			return nil, fmt.Errorf("migrate db: gate results: %w", err)
		}
	}
	if _, err := db.Exec(manifestSchema); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("migrate db: manifest-check records: %w", err)
	}
	if _, err := db.Exec(releaseSchema); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("migrate db: release passes: %w", err)
	}
	for _, alter := range releaseColumns {
		if err := migrate(db, alter); err != nil {
			_ = db.Close()
			return nil, fmt.Errorf("migrate db: release passes: %w", err)
		}
	}
	if _, err := db.Exec(mergeGateSchema); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("migrate db: merge gate repos: %w", err)
	}
	for _, alter := range mergeGateColumns {
		if err := migrate(db, alter); err != nil {
			_ = db.Close()
			return nil, fmt.Errorf("migrate db: merge gate repos: %w", err)
		}
	}
	if _, err := db.Exec(mergeGateRetirementsSchema); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("migrate db: merge gate retirements: %w", err)
	}
	if err := migrate(db, mergeGateRetirementsSessionAlter); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("migrate db: merge gate retirements session: %w", err)
	}
	if _, err := db.Exec(milestonesSchema); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("migrate db: milestones: %w", err)
	}
	if err := migrateMilestoneTriggers(db); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("migrate db: milestone triggers: %w", err)
	}
	for _, alter := range milestoneMigrations {
		if err := migrate(db, alter); err != nil {
			_ = db.Close()
			return nil, fmt.Errorf("migrate db: milestones: %w", err)
		}
	}
	if _, err := db.Exec(autoStartSchema); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("migrate db: auto starts: %w", err)
	}
	for _, alter := range autoStartMigrations {
		if err := migrate(db, alter); err != nil {
			_ = db.Close()
			return nil, fmt.Errorf("migrate db: auto starts: %w", err)
		}
	}
	if err := migrateSources(db); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("migrate db: sources: %w", err)
	}
	if err := migrateCrew(db); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("migrate db: crew: %w", err)
	}
	return &Store{db: db}, nil
}

// statusCheckOld / statusCheckNew are the status CHECK of the jobs table before and after the
// stopped status. SQLite cannot alter a CHECK, so migrateStatusCheck rebuilds the table once.
const (
	statusCheckOld = "'timeout','cancelled'))"
	statusCheckNew = "'timeout','cancelled','stopped'))"
)

// migrateStatusCheck rebuilds a jobs table whose status CHECK predates the stopped status (rebuildCheck).
func migrateStatusCheck(db *sql.DB) error {
	return rebuildCheck(db, "status", statusCheckOld, statusCheckNew)
}

// kindCheckOld / kindCheckGate / kindCheckNew are the kind CHECK of the jobs table before the gate
// kinds, with the first two (Wave F: slicing, judge) and with briefing (F8).
const (
	kindCheckOld  = "('review','fix','research','general'))"
	kindCheckGate = "('review','fix','research','general','slicing','judge'))"
	kindCheckNew  = "('review','fix','research','general','slicing','judge','briefing'))"
)

// migrateKindCheck rebuilds a jobs table whose kind CHECK predates a gate kind (rebuildCheck), from
// whichever earlier CHECK it has.
func migrateKindCheck(db *sql.DB) error {
	var q string
	if err := db.QueryRow(`SELECT sql FROM sqlite_master WHERE type='table' AND name='jobs'`).Scan(&q); err != nil {
		return err
	}
	old := kindCheckGate
	if strings.Contains(q, kindCheckOld) {
		old = kindCheckOld
	}
	return rebuildCheck(db, "kind", old, kindCheckNew)
}

// rebuildCheck rebuilds a jobs table whose what CHECK is still old: same definition (all columns, in
// order) with the new CHECK, rows copied, index recreated, all in one IMMEDIATE transaction that
// re-checks the definition (several processes open the database). SQLite cannot alter a CHECK.
func rebuildCheck(db *sql.DB, what, old, new string) error {
	def := func() (string, error) {
		var q string
		err := db.QueryRow(`SELECT sql FROM sqlite_master WHERE type='table' AND name='jobs'`).Scan(&q)
		return q, err
	}
	q, err := def()
	if err != nil || strings.Contains(q, new) {
		return err
	}
	// One connection (SetMaxOpenConns(1)): the statements below run inside this transaction.
	if _, err := db.Exec(`BEGIN IMMEDIATE`); err != nil {
		return err
	}
	rollback := func(err error) error {
		_, _ = db.Exec(`ROLLBACK`)
		return err
	}
	if q, err = def(); err != nil {
		return rollback(err)
	}
	if strings.Contains(q, new) {
		return rollback(nil)
	}
	if strings.Count(q, old) != 1 {
		return rollback(fmt.Errorf("jobs table: unexpected %s check in %q", what, q))
	}
	head, rest, ok := strings.Cut(q, "(")
	if !ok || !strings.Contains(head, "jobs") {
		return rollback(fmt.Errorf("jobs table: unexpected definition %q", q))
	}
	newDef := "CREATE TABLE jobs_rebuild (" + strings.Replace(rest, old, new, 1)
	for _, stmt := range []string{newDef, `INSERT INTO jobs_rebuild SELECT * FROM jobs`, `DROP TABLE jobs`,
		`ALTER TABLE jobs_rebuild RENAME TO jobs`, `CREATE INDEX IF NOT EXISTS jobs_status ON jobs(status)`} {
		if _, err := db.Exec(stmt); err != nil {
			return rollback(fmt.Errorf("rebuild jobs table: %w", err))
		}
	}
	_, err = db.Exec(`COMMIT`)
	return err
}

// migrations add columns introduced after the first schema, in order. Never edit or reorder a row.
var migrations = []string{
	`ALTER TABLE jobs ADD COLUMN launch_token TEXT NOT NULL DEFAULT ''`,
	`ALTER TABLE jobs ADD COLUMN complexity TEXT NOT NULL DEFAULT ''`,
	`ALTER TABLE jobs ADD COLUMN runner TEXT NOT NULL DEFAULT 'claude'`,
	`ALTER TABLE jobs ADD COLUMN owner_waits INTEGER NOT NULL DEFAULT 0`,
	`ALTER TABLE jobs ADD COLUMN resumed_from TEXT NOT NULL DEFAULT ''`,
	`ALTER TABLE jobs ADD COLUMN schedule_id TEXT NOT NULL DEFAULT ''`,
	`ALTER TABLE jobs ADD COLUMN billing TEXT NOT NULL DEFAULT 'subscription'`,
	`ALTER TABLE jobs ADD COLUMN subagents INTEGER NOT NULL DEFAULT 0`,
	`ALTER TABLE jobs ADD COLUMN scope_unit TEXT NOT NULL DEFAULT ''`,
	`ALTER TABLE jobs ADD COLUMN scope_pending INTEGER NOT NULL DEFAULT 0`,
	`ALTER TABLE jobs ADD COLUMN session_id TEXT NOT NULL DEFAULT ''`,
	`ALTER TABLE jobs ADD COLUMN attempt INTEGER NOT NULL DEFAULT 0`,
	`ALTER TABLE jobs ADD COLUMN run_mode TEXT NOT NULL DEFAULT ''`,
	`ALTER TABLE jobs ADD COLUMN pending_context TEXT NOT NULL DEFAULT ''`,
	`ALTER TABLE jobs ADD COLUMN cost_unknown INTEGER NOT NULL DEFAULT 0`,
	`ALTER TABLE jobs ADD COLUMN session_digest TEXT NOT NULL DEFAULT ''`,
	`ALTER TABLE attempts ADD COLUMN cost_unknown INTEGER NOT NULL DEFAULT 0`,
	`ALTER TABLE jobs ADD COLUMN reasoning_effort TEXT NOT NULL DEFAULT ''`,
	`ALTER TABLE job_stats ADD COLUMN cost_unknown INTEGER NOT NULL DEFAULT 0`,
	`ALTER TABLE jobs ADD COLUMN redaction_pending INTEGER NOT NULL DEFAULT 0`,
	`ALTER TABLE jobs ADD COLUMN skills TEXT NOT NULL DEFAULT ''`,
	`ALTER TABLE jobs ADD COLUMN skills_delivered TEXT NOT NULL DEFAULT ''`,
	`ALTER TABLE jobs ADD COLUMN skills_note TEXT NOT NULL DEFAULT ''`,
	`ALTER TABLE job_stats ADD COLUMN skills_delivered TEXT NOT NULL DEFAULT ''`,
	`ALTER TABLE jobs ADD COLUMN acceptance_cmd TEXT NOT NULL DEFAULT ''`,
	`ALTER TABLE jobs ADD COLUMN acceptance_started_at INTEGER`,
	`ALTER TABLE jobs ADD COLUMN acceptance_exit INTEGER`,
	`ALTER TABLE jobs ADD COLUMN acceptance_duration_sec INTEGER NOT NULL DEFAULT 0`,
	`ALTER TABLE jobs ADD COLUMN acceptance_deadline INTEGER`,
	`ALTER TABLE jobs ADD COLUMN acceptance_pgid INTEGER NOT NULL DEFAULT 0`,
	`ALTER TABLE jobs ADD COLUMN timed_out_at INTEGER`,
	jobStatsEffortAlter,
	`ALTER TABLE job_stats ADD COLUMN report_off_contract INTEGER NOT NULL DEFAULT 0`,
	`ALTER TABLE jobs ADD COLUMN pgid_spawned INTEGER NOT NULL DEFAULT 0`,
	`ALTER TABLE jobs ADD COLUMN dir_bytes INTEGER NOT NULL DEFAULT 0`,
	`ALTER TABLE job_stats ADD COLUMN dir_bytes INTEGER NOT NULL DEFAULT 0`,
	`ALTER TABLE jobs ADD COLUMN dir_tmp_bytes INTEGER NOT NULL DEFAULT 0`,
	`ALTER TABLE jobs ADD COLUMN dir_partial INTEGER NOT NULL DEFAULT 0`,
	`ALTER TABLE jobs ADD COLUMN outcome TEXT NOT NULL DEFAULT ''`,
	`ALTER TABLE jobs ADD COLUMN outcome_note TEXT NOT NULL DEFAULT ''`,
	`ALTER TABLE jobs ADD COLUMN outcome_at INTEGER`,
	`ALTER TABLE job_stats ADD COLUMN outcome TEXT NOT NULL DEFAULT ''`,
	`ALTER TABLE job_stats ADD COLUMN outcome_note TEXT NOT NULL DEFAULT ''`,
	`ALTER TABLE job_stats ADD COLUMN cost_estimated_usd REAL NOT NULL DEFAULT 0`,
	`ALTER TABLE job_stats ADD COLUMN cost_source TEXT NOT NULL DEFAULT ''`,
	`ALTER TABLE job_stats ADD COLUMN input_tokens INTEGER NOT NULL DEFAULT 0`,
	`ALTER TABLE job_stats ADD COLUMN output_tokens INTEGER NOT NULL DEFAULT 0`,
	`ALTER TABLE job_stats ADD COLUMN cache_read_tokens INTEGER NOT NULL DEFAULT 0`,
	`ALTER TABLE job_stats ADD COLUMN cache_write_tokens INTEGER NOT NULL DEFAULT 0`,
	`ALTER TABLE jobs ADD COLUMN base_branch TEXT NOT NULL DEFAULT ''`,
	`ALTER TABLE jobs ADD COLUMN merge_note TEXT NOT NULL DEFAULT ''`,
	`ALTER TABLE jobs ADD COLUMN cleanup_skipped_at INTEGER`,
	`ALTER TABLE jobs ADD COLUMN fallback_session TEXT NOT NULL DEFAULT ''`,
	`ALTER TABLE jobs ADD COLUMN wrapper_result TEXT NOT NULL DEFAULT ''`,
	`ALTER TABLE jobs ADD COLUMN wrapper_token TEXT NOT NULL DEFAULT ''`,
	`ALTER TABLE attempts ADD COLUMN wrapper_result TEXT NOT NULL DEFAULT ''`,
	`ALTER TABLE jobs ADD COLUMN covers TEXT NOT NULL DEFAULT ''`,
	`ALTER TABLE job_stats ADD COLUMN requirements_claimed INTEGER NOT NULL DEFAULT 0`,
	`ALTER TABLE jobs ADD COLUMN cover_contract TEXT NOT NULL DEFAULT ''`,
	`ALTER TABLE jobs ADD COLUMN gate_input TEXT NOT NULL DEFAULT ''`,
	`ALTER TABLE jobs ADD COLUMN size TEXT NOT NULL DEFAULT ''`,
	`ALTER TABLE launch_authorizations ADD COLUMN codex_sandbox TEXT NOT NULL DEFAULT ''`,
	`ALTER TABLE jobs ADD COLUMN milestone_id INTEGER`,
	`ALTER TABLE jobs ADD COLUMN task_key TEXT NOT NULL DEFAULT ''`,
	`ALTER TABLE launch_authorizations ADD COLUMN codex_network INTEGER NOT NULL DEFAULT 0`,
	`ALTER TABLE jobs ADD COLUMN cost_estimate_usd REAL`,
	`ALTER TABLE attempts ADD COLUMN cost_estimate_usd REAL`,
	`ALTER TABLE jobs ADD COLUMN provider TEXT NOT NULL DEFAULT ''`,
	`ALTER TABLE job_stats ADD COLUMN provider TEXT NOT NULL DEFAULT ''`,
	`ALTER TABLE jobs ADD COLUMN skills_manifest TEXT NOT NULL DEFAULT ''`,
	`ALTER TABLE jobs ADD COLUMN requested_branch TEXT NOT NULL DEFAULT ''`,
	`ALTER TABLE jobs ADD COLUMN branch TEXT NOT NULL DEFAULT ''`,
	`ALTER TABLE jobs ADD COLUMN branch_note TEXT NOT NULL DEFAULT ''`,
	`ALTER TABLE attempts ADD COLUMN branch TEXT NOT NULL DEFAULT ''`,
	`ALTER TABLE attempts ADD COLUMN branch_note TEXT NOT NULL DEFAULT ''`,
	`ALTER TABLE jobs ADD COLUMN paths TEXT NOT NULL DEFAULT '[]'`,
	`ALTER TABLE jobs ADD COLUMN on_overlap TEXT NOT NULL DEFAULT ''`,
	`ALTER TABLE jobs ADD COLUMN overlap TEXT NOT NULL DEFAULT '[]'`,
	`ALTER TABLE jobs ADD COLUMN wait_for TEXT NOT NULL DEFAULT '[]'`,
	`ALTER TABLE jobs ADD COLUMN parent TEXT NOT NULL DEFAULT ''`,
	`ALTER TABLE jobs ADD COLUMN parent_base TEXT NOT NULL DEFAULT ''`,
	`ALTER TABLE jobs ADD COLUMN review TEXT NOT NULL DEFAULT ''`,
	`ALTER TABLE jobs ADD COLUMN review_blocking TEXT NOT NULL DEFAULT '[]'`,
	`ALTER TABLE jobs ADD COLUMN control_review INTEGER NOT NULL DEFAULT 0`,
	`ALTER TABLE jobs ADD COLUMN control_job TEXT NOT NULL DEFAULT ''`,
	`ALTER TABLE jobs ADD COLUMN control_note TEXT NOT NULL DEFAULT ''`,
	`ALTER TABLE jobs ADD COLUMN idem_key TEXT NOT NULL DEFAULT ''`,
	`ALTER TABLE jobs ADD COLUMN gate_wait_sec INTEGER NOT NULL DEFAULT 0`,
	`ALTER TABLE jobs ADD COLUMN loop_design TEXT NOT NULL DEFAULT ''`,
	`ALTER TABLE jobs ADD COLUMN loop_override TEXT NOT NULL DEFAULT ''`,
	`ALTER TABLE jobs ADD COLUMN docs TEXT NOT NULL DEFAULT '[]'`,
	`ALTER TABLE jobs ADD COLUMN start_wait TEXT NOT NULL DEFAULT ''`,
	`ALTER TABLE jobs ADD COLUMN start_wait_since INTEGER`,
	`ALTER TABLE jobs ADD COLUMN prepare_deadline INTEGER`,
	`ALTER TABLE jobs ADD COLUMN prepare_sec INTEGER NOT NULL DEFAULT 0`,
	uiNoteAlter,
	`ALTER TABLE jobs ADD COLUMN review_unlabelled TEXT NOT NULL DEFAULT ''`,
	`ALTER TABLE jobs ADD COLUMN commit_skipped TEXT NOT NULL DEFAULT ''`,
	`ALTER TABLE attempts ADD COLUMN commit_skipped TEXT NOT NULL DEFAULT ''`,
}

// idemKeyIndex makes idem_key unique among the jobs that have one: a retried creation (the control review
// of a fix, #197 item 7) finds its job by key instead of queueing a second. It is created after the table
// rebuilds (rebuildCheck drops every index but jobs_status) and is idempotent.
const idemKeyIndex = `CREATE UNIQUE INDEX IF NOT EXISTS jobs_idem_key ON jobs(idem_key) WHERE idem_key != ''`

const jobStatsEffortAlter = `ALTER TABLE job_stats ADD COLUMN effort TEXT NOT NULL DEFAULT ''`

// migrationBackfills fill a column added by a migration (the key) for the rows that existed before it:
// they run in the same transaction as the ALTER, so only once, by the process that added the column.
var migrationBackfills = map[string]string{
	// The stats of a finished job whose cost is unknown (a codex job, or a job whose attempts all ended
	// without a cost, as RecordStats computes it) must not count as a known $0.00. A stats row whose
	// job was pruned keeps the default.
	`ALTER TABLE job_stats ADD COLUMN cost_unknown INTEGER NOT NULL DEFAULT 0`: `UPDATE job_stats SET cost_unknown=1
		WHERE id IN (SELECT j.id FROM jobs j WHERE j.runner='codex' OR (j.cost_unknown=1 AND NOT EXISTS
			(SELECT 1 FROM attempts a WHERE a.job_id=j.id AND a.cost_unknown=0)))`,
	// Every job that existed before the column may hold an unredacted report: a queued or running
	// attempt writes one later, a finished one was settled by a build that did not redact (or did
	// and died before the rewrite). All are marked; redaction is idempotent, and a job without a
	// regular report.md is just cleared on the next tick.
	`ALTER TABLE jobs ADD COLUMN redaction_pending INTEGER NOT NULL DEFAULT 0`: `UPDATE jobs SET redaction_pending=1`,
	// Existing stats rows take the effort recorded on their job (codex jobs; claude rows from before the
	// effort was recorded stay empty). A stats row whose job was pruned keeps the default.
	jobStatsEffortAlter: `UPDATE job_stats SET effort = COALESCE((SELECT j.reasoning_effort FROM jobs j
		WHERE j.id = job_stats.id), '')`,
	checksAlertStateAlter:   checksAlertStateFill,
	checksAlertsMoved:       checksAlertsFill,
	checksMarkerPolicyAlter: checksMarkerProvenanceFill,
}

// migrate runs one migration and its backfill, if any, in one transaction; a column that is already
// there ("duplicate column") is no error and is not backfilled again.
func migrate(db *sql.DB, alter string) error {
	tx, err := db.Begin()
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	if _, err := tx.Exec(alter); err != nil {
		if strings.Contains(err.Error(), "duplicate column") {
			return nil
		}
		return err
	}
	if fill, ok := migrationBackfills[alter]; ok {
		if _, err := tx.Exec(fill); err != nil {
			return fmt.Errorf("backfill: %w", err)
		}
	}
	return tx.Commit()
}

// ReserveSubagent counts one more subagent for running job id unless max are already used. It
// returns the count before this call and whether the call is allowed. The count only ever grows
// (one UPDATE, guarded by the WHERE clause), so it is the job's monotonic subagent counter: the
// guard compares its own log with it and refuses when the log was shortened.
func (s *Store) ReserveSubagent(id string, max int) (prev int, allowed bool, err error) {
	var cur int
	err = s.db.QueryRow(`UPDATE jobs SET subagents = subagents + 1 WHERE id = ? AND status = ? AND subagents < ?
		RETURNING subagents`, id, StatusRunning, max).Scan(&cur)
	if err == nil {
		return cur - 1, true, nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return 0, false, fmt.Errorf("reserve subagent: %w", err)
	}
	var status string
	if err := s.db.QueryRow(`SELECT subagents, status FROM jobs WHERE id = ?`, id).Scan(&cur, &status); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return 0, false, ErrNotFound
		}
		return 0, false, fmt.Errorf("reserve subagent: %w", err)
	}
	if status != StatusRunning {
		return cur, false, fmt.Errorf("job %s is %s, not running", id, status)
	}
	return cur, false, nil
}

// SubagentCount returns how many subagents job id has used.
func (s *Store) SubagentCount(id string) (int, error) {
	var n int
	err := s.db.QueryRow(`SELECT subagents FROM jobs WHERE id = ?`, id).Scan(&n)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, ErrNotFound
	}
	return n, err
}

// AddJobNote records that job jobID wrote the shared-memory note at path (written through the
// daemon's brain proxy), so the note is never taken for the agent's own.
func (s *Store) AddJobNote(path, jobID string, now time.Time) error {
	if _, err := s.db.Exec(`INSERT INTO job_notes(path, job_id, created_at) VALUES(?, ?, ?)
		ON CONFLICT(path) DO NOTHING`, path, jobID, now.Unix()); err != nil {
		return fmt.Errorf("record job note: %w", err)
	}
	return nil
}

// DeleteJobNote forgets that a job wrote the note at path (the orchestrator wrote it again).
func (s *Store) DeleteJobNote(path string) error {
	if _, err := s.db.Exec(`DELETE FROM job_notes WHERE path = ?`, path); err != nil {
		return fmt.Errorf("forget job note: %w", err)
	}
	return nil
}

// JobNotes returns, for those of paths a job wrote, the job's id by path.
func (s *Store) JobNotes(paths []string) (map[string]string, error) {
	out := map[string]string{}
	for _, p := range paths {
		var id string
		err := s.db.QueryRow(`SELECT job_id FROM job_notes WHERE path = ?`, p).Scan(&id)
		if errors.Is(err, sql.ErrNoRows) {
			continue
		}
		if err != nil {
			return nil, fmt.Errorf("job notes: %w", err)
		}
		out[p] = id
	}
	return out, nil
}

// Close closes the database.
func (s *Store) Close() error { return s.db.Close() }

const cols = `id, agent, title, kind, brief, repo_path, base_commit, status, model,
	max_turns, max_budget_usd, timeout_minutes, pid, pgid, created_at, started_at,
	finished_at, notified_at, cleaned_at, turns, cost_usd, duration_sec, error, launch_token,
	complexity, runner, owner_waits, resumed_from, schedule_id, billing, session_id, attempt, run_mode,
	pending_context, cost_unknown, session_digest, scope_unit, scope_pending, reasoning_effort,
	skills, skills_delivered, skills_note, skills_manifest,
	acceptance_cmd, acceptance_started_at, acceptance_exit, acceptance_duration_sec, acceptance_deadline,
	acceptance_pgid, timed_out_at, pgid_spawned, dir_bytes, dir_tmp_bytes, dir_partial, outcome, outcome_note, outcome_at,
	base_branch, merge_note, covers, cover_contract, gate_input, size, milestone_id, task_key, sources,
	cost_estimate_usd, provider, source_files, requested_branch, branch, branch_note, paths, on_overlap, overlap, wait_for, parent, parent_base,
	crew, review, review_blocking, control_review, control_job, control_note, idem_key, gate_wait_sec,
	loop_design, loop_override, docs, review_unlabelled, commit_skipped,
	start_wait, start_wait_since, prepare_deadline, prepare_sec`

func ts(t *time.Time) any {
	if t == nil {
		return nil
	}
	return t.Unix()
}

// Insert adds a new job row. Empty Runner / Billing get their defaults.
func (s *Store) Insert(j *Job, checks ...JobAdmission) error {
	_, err := s.insertAdmitted(j, checks, func(q querier) (sql.Result, error) {
		return q.ExecContext(context.Background(), `INSERT INTO jobs (`+cols+`) VALUES (`+insertMarks+`)`, insertArgs(j)...)
	})
	return err
}

// InsertCapped applies the codex daily cap atomically with any overlap admission check.
func (s *Store) InsertCapped(j *Job, since time.Time, limit int, checks ...JobAdmission) (bool, error) {
	return s.insertAdmitted(j, checks, func(q querier) (sql.Result, error) {
		args := append(insertArgs(j), j.Agent, RunnerCodex, since.Unix(), limit)
		return q.ExecContext(context.Background(), `INSERT INTO jobs (`+cols+`) SELECT `+insertMarks+` WHERE (SELECT COUNT(*) FROM jobs
			WHERE agent = ? AND runner = ? AND created_at >= ?) < ?`, args...)
	})
}

// InsertBudgetCapped applies the provider budget cap atomically with any overlap admission check.
func (s *Store) InsertBudgetCapped(j *Job, since time.Time, capUSD float64, checks ...JobAdmission) (bool, error) {
	return s.insertAdmitted(j, checks, func(q querier) (sql.Result, error) {
		args := append(insertArgs(j), j.Agent, j.Provider, since.Unix(), j.MaxBudgetUSD, capUSD)
		return q.ExecContext(context.Background(), `INSERT INTO jobs (`+cols+`) SELECT `+insertMarks+` WHERE (`+providerSpendSQL+`) + ? <= ?`, args...)
	})
}

// providerSpendSQL sums, over the jobs of an agent and provider created at or after a time (three
// parameters), what they spent or may still spend: the recorded cost of a finished attempt whose cost
// is known, else the whole budget (queued, running, stopped, or ended without a known cost).
const providerSpendSQL = `SELECT COALESCE(SUM(CASE WHEN status IN ('queued','running','stopped') OR cost_unknown = 1
	THEN max_budget_usd ELSE cost_usd END), 0) FROM jobs WHERE agent = ? AND provider = ? AND created_at >= ?`

// ProviderSpendSince returns what the provider's jobs of agent created at or after since have spent or
// may still spend (see InsertBudgetCapped).
func (s *Store) ProviderSpendSince(agent, provider string, since time.Time) (float64, error) {
	var v float64
	if err := s.db.QueryRow(providerSpendSQL, agent, provider, since.Unix()).Scan(&v); err != nil {
		return 0, fmt.Errorf("provider spend: %w", err)
	}
	return v, nil
}

// CountCodexSince returns how many codex jobs of agent were created at or after since, whatever became
// of them.
func (s *Store) CountCodexSince(agent string, since time.Time) (int, error) {
	var n int
	err := s.db.QueryRow(`SELECT COUNT(*) FROM jobs WHERE agent = ? AND runner = ? AND created_at >= ?`,
		agent, RunnerCodex, since.Unix()).Scan(&n)
	if err != nil {
		return 0, fmt.Errorf("count codex jobs: %w", err)
	}
	return n, nil
}

// insertMarks are the placeholders of one jobs row (one per column of cols).
var insertMarks = strings.TrimSuffix(strings.Repeat("?,", strings.Count(cols, ",")+1), ",")

// A plain acceptance command is one line. The multi-line representation also
// holds the pinned profile. An older wrapper would exit 125 if it ran this as shell.
const affectedAcceptancePrefix = "exit 125\n"

func acceptanceSpec(command, profile string) string {
	if profile == "" {
		return command
	}
	return affectedAcceptancePrefix + profile + "\n" + command
}

// insertArgs are the values of j for cols; empty Runner / Billing get their defaults.
func insertArgs(j *Job) []any {
	if j.Runner == "" {
		j.Runner = RunnerClaude
	}
	if j.Billing == "" {
		j.Billing = BillingSubscription
	}
	return []any{j.ID, j.Agent, j.Title, j.Kind, j.Brief, j.RepoPath, j.BaseCommit, j.Status, j.Model,
		j.MaxTurns, j.MaxBudgetUSD, j.TimeoutMinutes, j.PID, j.PGID, j.CreatedAt.Unix(),
		ts(j.StartedAt), ts(j.FinishedAt), ts(j.NotifiedAt), ts(j.CleanedAt),
		j.Turns, j.CostUSD, j.DurationSec, j.Error, j.LaunchToken,
		j.Complexity, j.Runner, j.OwnerWaits, j.ResumedFrom, j.ScheduleID, j.Billing, j.SessionID, j.Attempt,
		j.RunMode, j.PendingContext, j.CostUnknown, j.SessionDigest, j.ScopeUnit, j.ScopePending, j.ReasoningEffort,
		JoinNames(j.Skills), JoinNames(j.SkillsDelivered), j.SkillsNote, j.SkillsManifest,
		acceptanceSpec(j.AcceptanceCmd, j.AffectedProfileVersion), ts(j.AcceptanceStartedAt), j.AcceptanceExit, j.AcceptanceDurationSec, ts(j.AcceptanceDeadline),
		j.AcceptancePGID, ts(j.TimedOutAt), j.PGIDSpawned, j.DirBytes, j.DirTmpBytes, j.DirPartial,
		j.Outcome, j.OutcomeNote, ts(j.OutcomeAt), j.BaseBranch, j.MergeNote, JoinNames(j.Covers), coverContractJSON(j.CoverContract), gateInputJSON(j.Gate), j.Size,
		nullID(j.MilestoneID), j.TaskKey, JoinNames(j.Sources), j.CostEstimateUSD, j.Provider, sourceFilesJSON(j.SourceFiles),
		j.RequestedBranch, j.Branch, j.BranchNote,
		sourceFilesJSON(j.Paths), j.OnOverlap, overlapJSON(j.Overlap), sourceFilesJSON(j.WaitFor), j.Parent, j.ParentBase,
		crewJSON(j.Crew), j.Review, blockingJSON(j.ReviewBlocking), j.ControlReview, j.ControlJob, j.ControlNote, j.IdemKey,
		j.GateWaitSec, j.LoopDesign, j.LoopOverride, sourceFilesJSON(j.Docs), j.ReviewUnlabelled, j.CommitSkipped,
		j.StartWait, ts(j.StartWaitSince), ts(j.PrepareDeadline), j.PrepareSec}
}

// blockingJSON is the review_blocking column: "[]" for none.
func blockingJSON(f []BlockingFinding) string {
	if len(f) == 0 {
		return "[]"
	}
	b, err := json.Marshal(f)
	if err != nil {
		return "[]" // a struct of strings always marshals
	}
	return string(b)
}

// coverContractJSON is the cover_contract column: "" for none.
func coverContractJSON(c *CoverContract) string {
	if c == nil {
		return ""
	}
	b, err := json.Marshal(c)
	if err != nil {
		return "" // a struct of strings, ints and bools always marshals
	}
	return string(b)
}

type scanner interface{ Scan(dest ...any) error }

func scanJob(r scanner) (*Job, error) {
	var j Job
	var created int64
	var started, finished, notified, cleaned, accStarted, accExit, accDeadline, timedOut, outcomeAt sql.NullInt64
	var startWaitSince, prepareDeadline sql.NullInt64
	var skills, delivered, covers, coverContract, gate, sources, sourceFiles, paths, overlaps, waitFor, crew, reviewBlocking, docs, acceptance string
	var milestone sql.NullInt64
	var estimate sql.NullFloat64
	err := r.Scan(&j.ID, &j.Agent, &j.Title, &j.Kind, &j.Brief, &j.RepoPath, &j.BaseCommit, &j.Status,
		&j.Model, &j.MaxTurns, &j.MaxBudgetUSD, &j.TimeoutMinutes, &j.PID, &j.PGID, &created,
		&started, &finished, &notified, &cleaned, &j.Turns, &j.CostUSD, &j.DurationSec, &j.Error, &j.LaunchToken,
		&j.Complexity, &j.Runner, &j.OwnerWaits, &j.ResumedFrom, &j.ScheduleID, &j.Billing, &j.SessionID, &j.Attempt,
		&j.RunMode, &j.PendingContext, &j.CostUnknown, &j.SessionDigest, &j.ScopeUnit, &j.ScopePending, &j.ReasoningEffort,
		&skills, &delivered, &j.SkillsNote, &j.SkillsManifest,
		&acceptance, &accStarted, &accExit, &j.AcceptanceDurationSec, &accDeadline, &j.AcceptancePGID, &timedOut,
		&j.PGIDSpawned, &j.DirBytes, &j.DirTmpBytes, &j.DirPartial,
		&j.Outcome, &j.OutcomeNote, &outcomeAt, &j.BaseBranch, &j.MergeNote, &covers, &coverContract, &gate, &j.Size,
		&milestone, &j.TaskKey, &sources, &estimate, &j.Provider, &sourceFiles,
		&j.RequestedBranch, &j.Branch, &j.BranchNote,
		&paths, &j.OnOverlap, &overlaps, &waitFor, &j.Parent, &j.ParentBase, &crew,
		&j.Review, &reviewBlocking, &j.ControlReview, &j.ControlJob, &j.ControlNote, &j.IdemKey,
		&j.GateWaitSec, &j.LoopDesign, &j.LoopOverride, &docs, &j.ReviewUnlabelled, &j.CommitSkipped,
		&j.StartWait, &startWaitSince, &prepareDeadline, &j.PrepareSec)
	if err != nil {
		return nil, err
	}
	j.AcceptanceCmd = acceptance
	if spec, ok := strings.CutPrefix(acceptance, affectedAcceptancePrefix); ok {
		version, command, ok := strings.Cut(spec, "\n")
		if !ok || version == "" {
			return nil, fmt.Errorf("job %s: invalid affected acceptance settings", j.ID)
		}
		j.AcceptanceCmd, j.AffectedProfileVersion = command, version
	}
	j.StartWaitSince, j.PrepareDeadline = convTS(startWaitSince), convTS(prepareDeadline)
	if err := json.Unmarshal([]byte(sourceFiles), &j.SourceFiles); err != nil {
		return nil, fmt.Errorf("job %s: source_files: %w", j.ID, err)
	}
	if err := json.Unmarshal([]byte(docs), &j.Docs); err != nil {
		return nil, fmt.Errorf("job %s: docs: %w", j.ID, err)
	}
	if j.Crew, err = parseCrew(crew); err != nil {
		return nil, fmt.Errorf("job %s: crew: %w", j.ID, err)
	}
	if err := json.Unmarshal([]byte(paths), &j.Paths); err != nil {
		return nil, fmt.Errorf("job %s: paths: %w", j.ID, err)
	}
	if err := json.Unmarshal([]byte(overlaps), &j.Overlap); err != nil {
		return nil, fmt.Errorf("job %s: overlap: %w", j.ID, err)
	}
	if err := json.Unmarshal([]byte(waitFor), &j.WaitFor); err != nil {
		return nil, fmt.Errorf("job %s: wait_for: %w", j.ID, err)
	}
	if err := json.Unmarshal([]byte(reviewBlocking), &j.ReviewBlocking); err != nil {
		return nil, fmt.Errorf("job %s: review_blocking: %w", j.ID, err)
	}
	if coverContract != "" {
		j.CoverContract = &CoverContract{}
		if err := json.Unmarshal([]byte(coverContract), j.CoverContract); err != nil {
			return nil, fmt.Errorf("job %s: cover_contract: %w", j.ID, err)
		}
	}
	if gate != "" {
		j.Gate = &GateInput{}
		if err := json.Unmarshal([]byte(gate), j.Gate); err != nil {
			return nil, fmt.Errorf("job %s: gate_input: %w", j.ID, err)
		}
	}
	j.Skills, j.SkillsDelivered, j.Covers = SplitNames(skills), SplitNames(delivered), SplitNames(covers)
	j.MilestoneID, j.Sources, j.CostEstimateUSD = milestone.Int64, SplitNames(sources), nullFloat(estimate)
	j.OutcomeAt = convTS(outcomeAt)
	j.AcceptanceStartedAt, j.AcceptanceDeadline, j.TimedOutAt = convTS(accStarted), convTS(accDeadline), convTS(timedOut)
	if accExit.Valid {
		e := int(accExit.Int64)
		j.AcceptanceExit = &e
	}
	j.CreatedAt = time.Unix(created, 0)
	j.StartedAt, j.FinishedAt, j.NotifiedAt, j.CleanedAt = convTS(started), convTS(finished), convTS(notified), convTS(cleaned)
	return &j, nil
}

// nullFloat is the value of a nullable REAL column, nil for NULL.
func nullFloat(n sql.NullFloat64) *float64 {
	if !n.Valid {
		return nil
	}
	v := n.Float64
	return &v
}

func convTS(n sql.NullInt64) *time.Time {
	if !n.Valid {
		return nil
	}
	t := time.Unix(n.Int64, 0)
	return &t
}

// Get returns one job by id.
func (s *Store) Get(id string) (*Job, error) { return s.GetContext(context.Background(), id) }

// GetContext is Get, given up when ctx ends.
func (s *Store) GetContext(ctx context.Context, id string) (*Job, error) {
	j, err := scanJob(s.db.QueryRowContext(ctx, `SELECT `+cols+` FROM jobs WHERE id = ?`, id))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("get job: %w", err)
	}
	return j, nil
}

// GetByIdemKey returns the job created with the idempotency key, ErrNotFound if there is none.
func (s *Store) GetByIdemKey(key string) (*Job, error) {
	if key == "" {
		return nil, ErrNotFound
	}
	j, err := scanJob(s.db.QueryRow(`SELECT `+cols+` FROM jobs WHERE idem_key = ?`, key))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("get job by key: %w", err)
	}
	return j, nil
}

func (s *Store) query(q string, args ...any) ([]*Job, error) {
	return s.queryContext(context.Background(), q, args...)
}

func (s *Store) queryContext(ctx context.Context, q string, args ...any) ([]*Job, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT `+cols+` FROM jobs `+q, args...)
	if err != nil {
		return nil, fmt.Errorf("query jobs: %w", err)
	}
	defer rows.Close()
	var out []*Job
	for rows.Next() {
		j, err := scanJob(rows)
		if err != nil {
			return nil, fmt.Errorf("scan job: %w", err)
		}
		out = append(out, j)
	}
	return out, rows.Err()
}

// ListByStatus returns jobs with the given status, oldest first.
func (s *Store) ListByStatus(status string) ([]*Job, error) {
	return s.query(`WHERE status = ? ORDER BY created_at, rowid`, status)
}

// List returns the most recent jobs, newest first.
func (s *Store) List(limit int) ([]*Job, error) { return s.ListContext(context.Background(), limit) }

// ListContext is List, given up when ctx ends.
func (s *Store) ListContext(ctx context.Context, limit int) ([]*Job, error) {
	return s.queryContext(ctx, `ORDER BY created_at DESC, rowid DESC LIMIT ?`, limit)
}

// ListRecentByStatus returns the most recent jobs with the given status, newest first.
func (s *Store) ListRecentByStatus(status string, limit int) ([]*Job, error) {
	return s.ListRecentByStatusContext(context.Background(), status, limit)
}

// ListRecentByStatusContext is ListRecentByStatus, given up when ctx ends.
func (s *Store) ListRecentByStatusContext(ctx context.Context, status string, limit int) ([]*Job, error) {
	return s.queryContext(ctx, `WHERE status = ? ORDER BY created_at DESC, rowid DESC LIMIT ?`, status, limit)
}

// CountByStatusContext returns the number of jobs of agent with the given status.
func (s *Store) CountByStatusContext(ctx context.Context, agent, status string) (int, error) {
	var n int
	err := s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM jobs WHERE agent = ? AND status = ?`, agent, status).Scan(&n)
	if err != nil {
		return 0, fmt.Errorf("count jobs: %w", err)
	}
	return n, nil
}

// ListActivity returns jobs created or finished at or after since, plus every queued and running
// job, newest first, at most limit rows.
func (s *Store) ListActivity(since time.Time, limit int) ([]*Job, error) {
	return s.query(`WHERE created_at >= ? OR finished_at >= ? OR status IN ('queued','running','stopped')
		ORDER BY created_at DESC, rowid DESC LIMIT ?`, since.Unix(), since.Unix(), limit)
}

// PendingCleanup returns finished, notified, not yet cleaned jobs (a stopped job keeps its work dir)
// whose cleanup was not given up (MarkCleanupSkipped).
func (s *Store) PendingCleanup() ([]*Job, error) {
	return s.query(`WHERE status NOT IN ('queued','running','stopped') AND notified_at IS NOT NULL AND cleaned_at IS NULL AND cleanup_skipped_at IS NULL ORDER BY finished_at`)
}

// PendingNotify returns finished jobs whose notification was not sent yet. A stopped job is not
// notified: the orchestrator stopped it itself.
func (s *Store) PendingNotify() ([]*Job, error) {
	return s.query(`WHERE status NOT IN ('queued','running','stopped') AND notified_at IS NULL ORDER BY finished_at`)
}

// PendingOutcomes returns this agent's succeeded, failed and timed-out jobs finished at or after
// since without a recorded outcome, newest first, whether their job-done line was delivered or not.
func (s *Store) PendingOutcomes(agent string, since time.Time) ([]*Job, error) {
	return s.query(`WHERE agent = ? AND status IN ('succeeded','failed','timeout')
		AND outcome = '' AND finished_at >= ? ORDER BY finished_at DESC, rowid DESC`, agent, since.Unix())
}

// ListActiveOnRepo returns the queued and running jobs on repository repo other than id, oldest first.
func (s *Store) ListActiveOnRepo(repo, id string) ([]*Job, error) {
	return s.query(`WHERE repo_path = ? AND id != ? AND status IN ('queued','running') ORDER BY created_at, rowid`, repo, id)
}

// CountRunning returns the number of running jobs.
func (s *Store) CountRunning() (int, error) {
	var n int
	err := s.db.QueryRow(`SELECT COUNT(*) FROM jobs WHERE status = 'running'`).Scan(&n)
	return n, err
}

func affected(res sql.Result, err error) error {
	if err != nil {
		return err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if n == 0 {
		return ErrImmutable
	}
	return nil
}

// Claim atomically moves a queued job to running under a launch token, BEFORE anything is
// spawned, and counts the attempt. Exactly one claimer wins; the others get ErrImmutable.
func (s *Store) Claim(id, token string, now time.Time) error {
	if token == "" {
		return errors.New("claim: empty launch token")
	}
	// redaction_pending: from now on the attempt may write report.md; it is cleared only once the
	// report of the ended attempt has been redacted (ClearRedactionPending).
	return affected(s.db.Exec(claimSQL, token, now.Unix(), id))
}

// claimSQL moves a queued job to running (Claim, ClaimOnMilestone): launch token, started_at, id.
const claimSQL = `UPDATE jobs SET status='running', pid=0, pgid=0, pgid_spawned=0, launch_token=?, started_at=?,
	gate_wait_sec=0, start_wait='', start_wait_since=NULL, prepare_deadline=NULL, prepare_sec=0, attempt=attempt+1, redaction_pending=1, fallback_session='', wrapper_result='', wrapper_token='' WHERE id=? AND status='queued'` + jobDependenciesSQL

// RedactionPending returns the ids of the jobs that are no longer queued or running and whose
// report.md has not been redacted yet (the rewrite failed, or the daemon died before it), oldest first.
func (s *Store) RedactionPending() ([]string, error) {
	rows, err := s.db.Query(`SELECT id FROM jobs WHERE redaction_pending != 0 AND status NOT IN ('queued','running')
		ORDER BY created_at, rowid`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		ids = append(ids, id)
	}
	return ids, rows.Err()
}

// ClearRedactionPending records that the report of the ended attempt is redacted. A job that was
// requeued or claimed again meanwhile keeps the mark (its new attempt may write a new report).
func (s *Store) ClearRedactionPending(id string) error {
	_, err := s.db.Exec(`UPDATE jobs SET redaction_pending=0 WHERE id=? AND status NOT IN ('queued','running')`, id)
	return err
}

// SetSession records the claude session id and run mode of the running launch that owns the job.
// It clears the launch's fallback session (SetFallbackSession sets it again for a resume launch).
func (s *Store) SetSession(id, token, sessionID, mode string) error {
	return affected(s.db.Exec(`UPDATE jobs SET session_id=?, run_mode=?, fallback_session='' WHERE id=? AND status='running'
		AND launch_token=?`, sessionID, mode, id, token))
}

// SetFallbackSession records the fresh session id the daemon generated for a resume launch's
// fallback: the only one the wrapper's fallback marker may name.
func (s *Store) SetFallbackSession(id, token, sessionID string) error {
	return affected(s.db.Exec(`UPDATE jobs SET fallback_session=? WHERE id=? AND status='running' AND run_mode='resume'
		AND launch_token=? AND launch_token!=''`,
		sessionID, id, token))
}

// FallbackSession returns the fallback session id recorded for the launch with token ("" if none).
func (s *Store) FallbackSession(id, token string) (string, error) {
	var sid string
	err := s.db.QueryRow(`SELECT fallback_session FROM jobs WHERE id=? AND launch_token=?`, id, token).Scan(&sid)
	if errors.Is(err, sql.ErrNoRows) {
		return "", ErrNotFound
	}
	return sid, err
}

// SetWrapperResult records, for the running launch with token, the result the wrapper read from
// the runner's stdout itself (an opaque JSON text): the daemon trusts it, not stream.jsonl in the job dir.
func (s *Store) SetWrapperResult(id, token, result string) error {
	return affected(s.db.Exec(`UPDATE jobs SET wrapper_result=?, wrapper_token=? WHERE id=? AND status='running'
		AND launch_token=? AND launch_token!=''`, result, token, id, token))
}

// RaiseGateWait records how long the running launch with token waited for the box-wide gate lock
// (#208), keeping the larger value; the job's deadline moves by it (ClaimTimeout).
func (s *Store) RaiseGateWait(id, token string, sec int64) error {
	return affected(s.db.Exec(`UPDATE jobs SET gate_wait_sec=MAX(gate_wait_sec, ?) WHERE id=? AND status='running'
		AND launch_token=? AND launch_token!=''`, sec, id, token))
}

// SetStartWait records why the start gate keeps a queued job waiting and since when (SetStartWait with
// an empty reason clears both). Only a queued row changes.
func (s *Store) SetStartWait(id, reason string, since time.Time) error {
	if reason == "" {
		return affected(s.db.Exec(`UPDATE jobs SET start_wait='', start_wait_since=NULL WHERE id=? AND status='queued'`, id))
	}
	return affected(s.db.Exec(`UPDATE jobs SET start_wait=?, start_wait_since=? WHERE id=? AND status='queued'`,
		reason, since.Unix(), id))
}

// SetPrepareStarted records, for the running launch with token, that its prepare phase (the wait for
// the prepare lock, then the step) runs and must be over by deadline: until SetPrepareDone the attempt
// times out at that deadline instead of the job's own. It fails (ErrImmutable) once the attempt was
// claimed as timed out.
func (s *Store) SetPrepareStarted(id, token string, deadline time.Time) error {
	return affected(s.db.Exec(`UPDATE jobs SET prepare_deadline=? WHERE id=? AND status='running' AND launch_token=?
		AND launch_token!='' AND timed_out_at IS NULL`, deadline.Unix(), id, token))
}

// SetPrepareDone records that the prepare phase of the running launch with token is over and took sec
// seconds: the job's own deadline applies again, moved by sec.
func (s *Store) SetPrepareDone(id, token string, sec int64) error {
	return affected(s.db.Exec(`UPDATE jobs SET prepare_deadline=NULL, prepare_sec=MAX(?, 0) WHERE id=? AND status='running'
		AND launch_token=? AND launch_token!=''`, sec, id, token))
}

// WrapperResult returns the result the wrapper of the launch with token recorded; ok is false when
// that wrapper recorded none.
func (s *Store) WrapperResult(id, token string) (result string, ok bool, err error) {
	var tok, current string
	err = s.db.QueryRow(`SELECT wrapper_result, wrapper_token, launch_token FROM jobs WHERE id=?`, id).Scan(&result, &tok, &current)
	if errors.Is(err, sql.ErrNoRows) {
		return "", false, ErrNotFound
	}
	if err != nil || token == "" || tok != token || current != token {
		return "", false, err
	}
	return result, true, nil
}

// AttemptWrapperResult is the trusted wrapper snapshot archived transactionally at requeue.
func (s *Store) AttemptWrapperResult(id string, n int) (string, error) {
	var raw string
	err := s.db.QueryRow(`SELECT wrapper_result FROM attempts WHERE job_id=? AND n=?`, id, n).Scan(&raw)
	if errors.Is(err, sql.ErrNoRows) {
		return "", ErrNotFound
	}
	return raw, err
}

// Amend appends text to the brief of a queued job. The queue position (created_at, rowid) is kept.
func (s *Store) Amend(id, text string) error {
	return affected(s.db.Exec(`UPDATE jobs SET brief = brief || ? WHERE id=? AND status='queued'`, text, id))
}

// AmendContext appends text to the pending update of a queued resume (what the resumed session gets).
func (s *Store) AmendContext(id, text string) error {
	return affected(s.db.Exec(`UPDATE jobs SET pending_context = pending_context || ? WHERE id=? AND status='queued'
		AND attempt > 0`, text, id))
}

// SetCostUnknown marks the cost of a finished attempt as unknown (it ended without a result event).
func (s *Store) SetCostUnknown(id string) error {
	return affected(s.db.Exec(`UPDATE jobs SET cost_unknown=1 WHERE id=? AND status NOT IN ('queued','running')`, id))
}

// SetCostEstimate records the list-price estimate of a finished attempt whose cost is unknown (#127).
func (s *Store) SetCostEstimate(id string, usd float64) error {
	return affected(s.db.Exec(`UPDATE jobs SET cost_estimate_usd=? WHERE id=? AND cost_unknown=1
		AND status NOT IN ('queued','running')`, usd, id))
}

// SetSessionDigest records the digest of the job's session transcript.
func (s *Store) SetSessionDigest(id, digest string) error {
	return affected(s.db.Exec(`UPDATE jobs SET session_digest=? WHERE id=?`, digest, id))
}

// SetMergeNote records the merge check of a job that is no longer queued or running.
func (s *Store) SetMergeNote(id, note string) error {
	return affected(s.db.Exec(`UPDATE jobs SET merge_note=? WHERE id=? AND status NOT IN ('queued','running')`, note, id))
}

// AppendError appends a note to the error of a job that is no longer running.
func (s *Store) AppendError(id, note string) error {
	return affected(s.db.Exec(`UPDATE jobs SET error = CASE error WHEN '' THEN ? ELSE error || '; ' || ? END
		WHERE id=? AND status NOT IN ('queued','running')`, note, note, id))
}

// AttemptTotals sums the archived attempts that finished at or after since: how many, their turns,
// cost and duration (the current attempt of each job is its row).
func (s *Store) AttemptTotals(since time.Time) (n, turns int, cost float64, durationSec int, err error) {
	err = s.db.QueryRow(`SELECT COUNT(*), COALESCE(SUM(turns),0), COALESCE(SUM(cost_usd),0), COALESCE(SUM(duration_sec),0)
		FROM attempts WHERE finished_at >= ?`, since.Unix()).Scan(&n, &turns, &cost, &durationSec)
	return n, turns, cost, durationSec, err
}

// ResumeLimits are the limits of the next attempt.
type ResumeLimits struct {
	MaxTurns       int
	MaxBudgetUSD   float64
	TimeoutMinutes int
}

// Requeue queues the next attempt of a stopped, timed-out or failed job: the current attempt is
// archived in the attempts table when it ran (started_at set: a resume stopped while still queued
// never ran, and its attempt number is already archived), then the row goes back to queued with the new limits
// and context, its run fields reset (notify and cleanup start over). brief, when not empty, replaces
// the brief (a job stopped before it ever ran gets the update appended to its brief instead).
// It keeps created_at, so the job keeps its original queue position. A recorded outcome (job_outcome)
// was about the previous attempt's result and is cleared.
//
// The admissions, when given, run in the same BEGIN IMMEDIATE transaction as the requeue: they see
// the job as it was stopped and the complete dependency graph, and the wait_for and overlap they
// return are stored with the requeue, so no claim can slip between the check and the status change.
func (s *Store) Requeue(id string, l ResumeLimits, context, brief string, admit ...ResumeAdmission) error {
	return s.immediate(func(q querier) error { return requeueTx(q, id, l, context, brief, admit) })
}

func requeueTx(q querier, id string, l ResumeLimits, context, brief string, admit []ResumeAdmission) error {
	ctx := bgContext()
	const resumable = `status IN ('stopped','timeout','failed')`
	var waitFor, overlap *string
	if len(admit) > 0 {
		j, err := scanJob(q.QueryRowContext(ctx, `SELECT `+cols+` FROM jobs WHERE id=? AND `+resumable, id))
		if errors.Is(err, sql.ErrNoRows) {
			return ErrImmutable
		}
		if err != nil {
			return err
		}
		g, err := loadAdmissionGraph(ctx, q, j.MilestoneID)
		if err != nil {
			return err
		}
		for _, a := range admit {
			w, o, err := a(j, g)
			if err != nil {
				return err
			}
			ws, os := sourceFilesJSON(w), overlapJSON(o)
			waitFor, overlap = &ws, &os
		}
	}
	if _, err := q.ExecContext(ctx, `INSERT INTO attempts (job_id, n, mode, status, model, max_turns, max_budget_usd,
		timeout_minutes, turns, cost_usd, cost_unknown, cost_estimate_usd, duration_sec, error, context, session_id, started_at,
		finished_at, wrapper_result, branch, branch_note, commit_skipped)
		SELECT id, attempt, CASE run_mode WHEN '' THEN 'new' ELSE run_mode END, status, model, max_turns,
		max_budget_usd, timeout_minutes, turns, cost_usd, cost_unknown, cost_estimate_usd, duration_sec, error, pending_context, session_id,
		started_at, finished_at, CASE WHEN wrapper_token=launch_token AND launch_token!='' THEN wrapper_result ELSE '' END,
		branch, branch_note, commit_skipped FROM jobs WHERE id=? AND attempt > 0 AND started_at IS NOT NULL AND `+resumable, id); err != nil {
		return fmt.Errorf("archive attempt: %w", err)
	}
	query := `UPDATE jobs SET status='queued', pid=0, pgid=0, pgid_spawned=0, launch_token='', started_at=NULL, finished_at=NULL, notified_at=NULL,
		merge_note='', branch='', branch_note='', cleaned_at=NULL, cleanup_skipped_at=NULL, turns=0, cost_usd=0, cost_unknown=0, cost_estimate_usd=NULL, duration_sec=0, dir_bytes=0, dir_tmp_bytes=0, dir_partial=0, error='', commit_skipped='',
		acceptance_started_at=NULL,
		acceptance_exit=NULL, acceptance_duration_sec=0, acceptance_deadline=NULL, acceptance_pgid=0, timed_out_at=NULL, max_turns=?, max_budget_usd=?,
		timeout_minutes=?, pending_context=?, outcome='', outcome_note='', outcome_at=NULL`
	args := []any{l.MaxTurns, l.MaxBudgetUSD, l.TimeoutMinutes, context}
	if brief != "" {
		query += `, brief=?`
		args = append(args, brief)
	}
	if waitFor != nil {
		query += `, wait_for=?, overlap=?`
		args = append(args, *waitFor, *overlap)
	}
	args = append(args, id)
	return affected(q.ExecContext(ctx, query+` WHERE id=? AND `+resumable, args...))
}

// Attempts returns the archived attempts of a job, oldest first (the current one is the job row).
func (s *Store) Attempts(id string) ([]Attempt, error) {
	rows, err := s.db.Query(`SELECT job_id, n, mode, status, model, max_turns, max_budget_usd, timeout_minutes,
		turns, cost_usd, cost_unknown, cost_estimate_usd, duration_sec, error, context, session_id, started_at, finished_at,
		branch, branch_note, commit_skipped FROM attempts WHERE job_id=? ORDER BY n`, id)
	if err != nil {
		return nil, fmt.Errorf("query attempts: %w", err)
	}
	defer rows.Close()
	var out []Attempt
	for rows.Next() {
		var a Attempt
		var started, finished sql.NullInt64
		var estimate sql.NullFloat64
		if err := rows.Scan(&a.JobID, &a.N, &a.Mode, &a.Status, &a.Model, &a.MaxTurns, &a.MaxBudgetUSD,
			&a.TimeoutMinutes, &a.Turns, &a.CostUSD, &a.CostUnknown, &estimate, &a.DurationSec, &a.Error, &a.Context, &a.SessionID,
			&started, &finished, &a.Branch, &a.BranchNote, &a.CommitSkipped); err != nil {
			return nil, fmt.Errorf("scan attempt: %w", err)
		}
		a.StartedAt, a.FinishedAt, a.CostEstimateUSD = convTS(started), convTS(finished), nullFloat(estimate)
		out = append(out, a)
	}
	return out, rows.Err()
}

// Unclaim puts a claimed job that was never spawned back into the queue (the launch that owns it found
// no cgroup scope right now and retries next tick). The attempt Claim counted is taken back.
func (s *Store) Unclaim(id, token string) error {
	return s.UnclaimWaiting(id, token, "", nil)
}

// UnclaimWaiting is Unclaim for a job that had waited for the start gate before its claim: the claim
// cleared that wait (startWait, since), and the job gets it back, so that it does not wait the whole
// bound again.
func (s *Store) UnclaimWaiting(id, token, startWait string, since *time.Time) error {
	return affected(s.db.Exec(`UPDATE jobs SET status='queued', pid=0, pgid=0, pgid_spawned=0, launch_token='', started_at=NULL,
		scope_unit='', attempt=MAX(attempt-1, 0), start_wait=?, start_wait_since=? WHERE id=? AND status='running' AND launch_token=?`,
		startWait, ts(since), id, token))
}

// SetAcceptanceStarted records the explicit acceptance command's start and deadline.
func (s *Store) SetAcceptanceStarted(id, token string, now, deadline time.Time) error {
	return s.SetAcceptanceDeadline(id, token, &now, deadline)
}

// SetAcceptanceDeadline sets the deadline for a post-runner command. A nil start
// preserves the explicit acceptance command's start time. The update fails if
// ClaimTimeout already claimed the attempt.
func (s *Store) SetAcceptanceDeadline(id, token string, start *time.Time, deadline time.Time) error {
	return affected(s.db.Exec(`UPDATE jobs SET acceptance_started_at=COALESCE(?,acceptance_started_at), acceptance_deadline=?
		WHERE id=? AND status='running' AND launch_token=? AND launch_token!='' AND timed_out_at IS NULL`,
		ts(start), deadline.Unix(), id, token))
}

// SetAcceptancePGID records the process group of the running acceptance command (0 = it ended).
func (s *Store) SetAcceptancePGID(id, token string, pgid int) error {
	return affected(s.db.Exec(`UPDATE jobs SET acceptance_pgid=? WHERE id=? AND status='running' AND launch_token=?`,
		pgid, id, token))
}

// ClearAcceptancePGID forgets a finished attempt's acceptance group once it is gone. Match the
// launch and group so a stale row cannot clear a later attempt's group.
func (s *Store) ClearAcceptancePGID(id, token string, pgid int) error {
	return affected(s.db.Exec(`UPDATE jobs SET acceptance_pgid=0 WHERE id=? AND launch_token=? AND acceptance_pgid=?
		AND status NOT IN ('queued','running')`, id, token, pgid))
}

// SetAcceptanceResult records the acceptance command's exit code (AcceptanceTimedOut for a timeout)
// and duration for the running launch that owns the job; the command's process group is gone by then.
func (s *Store) SetAcceptanceResult(id, token string, exit, durationSec int) error {
	return affected(s.db.Exec(`UPDATE jobs SET acceptance_exit=?, acceptance_duration_sec=?, acceptance_pgid=0 WHERE id=?
		AND status='running' AND launch_token=?`, exit, durationSec, id, token))
}

// ClaimTimeout decides, in one conditional update, that the running attempt under token has timed out
// at now: past started_at + timeout_minutes (moved by its gate lock wait and its prepare phase; while the
// prepare phase runs, past that phase's own deadline instead) and, when its acceptance command started,
// past the recorded acceptance deadline. It returns false when the attempt has not timed out by the row as it
// is now (the acceptance command started after the caller read the row) or is no longer running under
// token. A claim already made stays (true again): the daemon may have died before finishing the row.
func (s *Store) ClaimTimeout(id, token string, now time.Time) (bool, error) {
	res, err := s.db.Exec(`UPDATE jobs SET timed_out_at=COALESCE(timed_out_at, ?) WHERE id=? AND status='running'
		AND launch_token=? AND (timed_out_at IS NOT NULL OR (started_at IS NOT NULL AND
		((prepare_deadline IS NOT NULL AND ? > prepare_deadline) OR
		(prepare_deadline IS NULL AND ? > started_at + timeout_minutes*60 + gate_wait_sec + prepare_sec))
		AND (acceptance_deadline IS NULL OR ? > acceptance_deadline)))`, now.Unix(), id, token, now.Unix(), now.Unix(), now.Unix())
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	return n > 0, err
}

// SetPID records the wrapper's pid/pgid, adopted from wrapper.json, for the launch that owns the job.
func (s *Store) SetPID(id, token string, pid, pgid int) error {
	return affected(s.db.Exec(`UPDATE jobs SET pid=?, pgid=?, pgid_spawned=0 WHERE id=? AND status='running' AND launch_token=?`,
		pid, pgid, id, token))
}

// SetSpawnedPID records the pid of the wrapper the daemon itself just spawned (in a new session, so
// its process group is its pid) for the launch that owns the job; the group is marked PGIDSpawned.
func (s *Store) SetSpawnedPID(id, token string, pid int) error {
	return affected(s.db.Exec(`UPDATE jobs SET pid=?, pgid=?, pgid_spawned=1 WHERE id=? AND status='running' AND launch_token=?`,
		pid, pid, id, token))
}

// ClearPGIDSpawned forgets that a finished job's recorded pgid is the one its wrapper was spawned
// with: called once that group is gone, after which the id may be reused by an unrelated group.
func (s *Store) ClearPGIDSpawned(id string) error {
	return affected(s.db.Exec(`UPDATE jobs SET pgid_spawned=0 WHERE id=? AND status NOT IN ('queued','running')`, id))
}

// SetDirBytes records the size of the job directory as just measured: total bytes, the part in its
// temp dir, and whether the bounded walk stopped early (both then lower bounds).
func (s *Store) SetDirBytes(id string, n, tmp int64, partial bool) error {
	return affected(s.db.Exec(`UPDATE jobs SET dir_bytes=?, dir_tmp_bytes=?, dir_partial=? WHERE id=?`, n, tmp, partial, id))
}

// SetScope records the systemd scope unit of the launch that owns the job, before the wrapper is spawned.
func (s *Store) SetScope(id, token, unit string) error {
	return affected(s.db.Exec(`UPDATE jobs SET scope_unit=? WHERE id=? AND status='running' AND launch_token=?`,
		unit, id, token))
}

// SetSkillsDelivered records the skills linked into the work dir of the running attempt (token) and
// why a selected one was not (note).
func (s *Store) SetSkillsDelivered(id, token string, delivered []string, note string) error {
	return s.SetSkillsDelivery(id, token, delivered, note, "")
}

// SetSkillsDelivery atomically records the daemon's delivery manifest with the delivered names.
func (s *Store) SetSkillsDelivery(id, token string, delivered []string, note, manifest string) error {
	return affected(s.db.Exec(`UPDATE jobs SET skills_delivered=?, skills_note=?, skills_manifest=? WHERE id=? AND status='running' AND launch_token=?`,
		JoinNames(delivered), note, manifest, id, token))
}

// JoinNames stores a list of skill names (names never contain a comma) as one column.
func JoinNames(names []string) string { return strings.Join(names, ",") }

// SplitNames is the inverse of JoinNames ("" = none).
func SplitNames(s string) []string {
	if s == "" {
		return nil
	}
	return strings.Split(s, ",")
}

// SetScopePending records whether the job's scope still has to be stopped (a failed stop is retried
// every tick until the unit is gone).
func (s *Store) SetScopePending(id string, pending bool) error {
	return affected(s.db.Exec(`UPDATE jobs SET scope_pending=? WHERE id=?`, pending, id))
}

// ScopePending returns the jobs whose scope stop is still pending, oldest first.
func (s *Store) ScopePending() ([]*Job, error) {
	return s.query(`WHERE scope_pending != 0 ORDER BY created_at, rowid`)
}

// Finish moves a job to a terminal status. With a launch token, only the running job owned by
// that launch can be finished (a tick never finishes another tick's job); with an empty token
// (explicit cancel or stop) any queued, running or stopped job can. Other terminal rows never change
// status again (only Requeue starts a new attempt).
func (s *Store) Finish(id, token, status string, turns int, cost float64, durationSec int, errMsg string, now time.Time) error {
	return s.FinishAttempt(id, token, status, turns, cost, false, nil, durationSec, errMsg, now)
}

// FinishAttempt is Finish for the end of an attempt: costUnknown (with its estimate, nil = none) is set
// in the same update as the terminal status and the cost, so no reader (the provider daily cap) ever
// sees the ended attempt at a known cost it does not have. A false costUnknown leaves the flags as they are.
func (s *Store) FinishAttempt(id, token, status string, turns int, cost float64, costUnknown bool, estimate *float64,
	durationSec int, errMsg string, now time.Time) error {
	if status == StatusQueued || status == StatusRunning {
		return fmt.Errorf("finish: %q is not a terminal status", status)
	}
	// redaction_pending is set in the same update: the report of the ended attempt counts as
	// unredacted until it was redacted (ClearRedactionPending), whatever set or cleared it before.
	q := `UPDATE jobs SET status=?, turns=?, cost_usd=?, duration_sec=?, error=?, finished_at=?, redaction_pending=1,
		cost_unknown = CASE WHEN ? THEN 1 ELSE cost_unknown END,
		cost_estimate_usd = CASE WHEN ? THEN ? ELSE cost_estimate_usd END
		WHERE id=? AND `
	var est any
	if estimate != nil {
		est = *estimate
	}
	args := []any{status, turns, cost, durationSec, errMsg, now.Unix(), costUnknown, costUnknown && estimate != nil, est, id}
	if token == "" {
		q += `status IN ('queued','running','stopped')`
	} else {
		q += `status='running' AND launch_token=?`
		args = append(args, token)
	}
	return affected(s.db.Exec(q, args...))
}

// SetCommitSkipped records why the changes of the attempt that is about to finish were not committed ("" =
// no commit was skipped). It only writes to an attempt that has not ended (token as in FinishAttempt).
func (s *Store) SetCommitSkipped(id, token, reason string) error {
	live, args := uiNoteLive(token)
	return affected(s.db.Exec(`UPDATE jobs SET commit_skipped=? WHERE id=? AND `+live, append([]any{reason, id}, args...)...))
}

// MarkCleanupSkipped records that the worktree cleanup was given up (its repository is gone): the
// job leaves PendingCleanup, and its folder stays (cleaned_at stays NULL, so prune keeps it).
func (s *Store) MarkCleanupSkipped(id string, now time.Time) error {
	_, err := s.db.Exec(`UPDATE jobs SET cleanup_skipped_at=? WHERE id=?`, now.Unix(), id)
	return err
}

// MarkCleaned records that the worktree cleanup ran.
func (s *Store) MarkCleaned(id string, now time.Time) error {
	_, err := s.db.Exec(`UPDATE jobs SET cleaned_at=? WHERE id=?`, now.Unix(), id)
	return err
}
