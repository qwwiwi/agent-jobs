package jobs

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"golang.org/x/sys/unix"

	"github.com/qwwiwi/agent-jobs/internal/brain"
	"github.com/qwwiwi/agent-jobs/internal/checklist"
	"github.com/qwwiwi/agent-jobs/internal/skills"
	"github.com/qwwiwi/agent-jobs/internal/store"
)

// Manager runs the job lifecycle for one agent.
type Manager struct {
	// autoGate is what the gate command of the automatic starts said in this tick (autoStartGateStep).
	autoGate autoGateResult
	// autoStartLater are the automatic starts refused for now (a cap, the database), by milestone and
	// task, with the reason: logged when it changes, not at every tick.
	autoStartLater       map[string]string
	Agent                string
	StateDir             string
	Cfg                  Config
	runtimeConfig        atomic.Pointer[Config]
	configWatch          *ConfigReloader
	configPublishPending bool
	daemonLockHeld       bool
	Store                *store.Store
	// SelfBin is the agent-jobs binary used for run-wrapper and the guard hook.
	SelfBin string
	// Now is the clock (overridable in tests).
	Now func() time.Time
	// Loc is the time zone schedules are read in (nil = the local time zone; overridable in tests).
	Loc *time.Location
	// KillGrace is the wait between SIGTERM and SIGKILL of a job's process group.
	KillGrace time.Duration
	Log       *log.Logger
	// Brain is the shared brain from config (brain.Disabled when not configured).
	Brain brain.Brain
	// afterOutcome, when set (tests), runs in SetOutcomes right after an item's outcome was committed.
	afterOutcome func(id string)
	// MemoryTimeout bounds the memory notes lookup while a job is prepared.
	MemoryTimeout time.Duration

	memMu        sync.Mutex
	memDownUntil time.Time // memory lookups are skipped until then (MemoryBreaker)

	// forceHookSnapshot is set when a new context epoch could not be recorded: the next hook block is
	// injected whatever the stale emission state says.
	forceHookSnapshot atomic.Bool

	jobWritesOff atomic.Bool // set once a job's note could not be tracked (brain proxy fails closed)

	codexHomeLinkLogged atomic.Bool // a symlinked CODEX_HOME skipped by prune was logged (once)

	dailyMu      sync.Mutex     // held while a daily run is in progress (two never overlap)
	dailyNoteMu  sync.Mutex     // guards dailyHeld and dailySkipped
	dailyHeld    string         // the day whose run holds dailyMu
	dailySkipped string         // the day a skip was last logged (at most one line per day)
	dailyWG      sync.WaitGroup // the daily run goroutine (WaitDaily)
	dailyPruneFn func(context.Context) (PruneReport, error)
	dailyProcsFn func(context.Context) (ProcsReport, error)
	tmpPruneMu   sync.Mutex // held while a temp dir pass runs (StartTmpPrune); guards tmpPruneLast
	tmpPruneLast time.Time  // when the last temp dir pass was started

	noteMu       sync.Mutex     // guards noteUnmarked
	noteUnmarked map[int64]bool // SLO breaches a delivery carried whose noted mark failed (wakes.go)

	idleMu   sync.Mutex
	idleSent string // the ready list of the last idle-slot line (idleslots.go)

	mergeMu     sync.Mutex
	mergeChecks map[string]mergeCheck // job ID -> its last merge-tree result (MergeNote)

	watcherMu          sync.Mutex
	watcherWG          sync.WaitGroup
	watcherWakeRetryAt atomic.Int64 // Unix second before which a failed claim is not retried

	hbMu sync.Mutex     // held while a heartbeat started by StartHeartbeat runs
	hbWG sync.WaitGroup // that heartbeat's goroutine (WaitHeartbeat)

	cleanupFails map[string]cleanupFail // job ID -> its consecutive cleanup failures (under the lifecycle lock)

	// prefetching is set while the daemon's background clone run (prefetchInBackground) is on; prefetchWG
	// waits for it.
	prefetching atomic.Bool
	prefetchWG  sync.WaitGroup
	landWorkers sync.Map
	landWG      sync.WaitGroup
	// sinking is set while the daemon's background sink run (deliverSinksInBackground) is on; sinkWG
	// waits for it, sinkStop keeps it from claiming more lines (WaitNotifySinks).
	sinking  atomic.Bool
	sinkStop atomic.Bool
	sinkWG   sync.WaitGroup
	// sourcesRetryAt holds, per job id, when clones that could not record their outcome are tried again
	// (time.Time, sourcesRetryBackoff after the failure).
	sourcesRetryAt sync.Map
	// hostLoad (tests only) replaces the host values the start gate reads (startgate.go).
	hostLoad func() HostLoad
	// relaunched are the jobs this tick put back into the queue after a launch that never reached the
	// model (launchretry.go): they start in a later tick, never in the one that requeued them.
	relaunched map[string]bool
	// pendingRequeuesDone: the requeues an earlier daemon died in were looked for (finishPendingRequeues).
	pendingRequeuesDone bool
	// beforeClaim (tests only) runs between a queued job's launch check and its claim.
	beforeClaim func(*store.Job)
	// beforeAdvisorLaunch (tests only) runs between an advisor call's reservation and its launch.
	beforeAdvisorLaunch func(*store.Job)
	// afterAdvisorAdmit (tests only) runs between an advisor call's final liveness check and the start
	// of its process, under the advisor lock.
	afterAdvisorAdmit func(*store.Job)
	// closingLock (tests only) replaces admitLock for the transitions that close advisor admission
	// (closingAdmission): a test injects a lock failure there.
	closingLock func(dir string) (func(), error)

	codexProbeMu  sync.Mutex
	codexProbe    *CodexSandboxProbe // the cached native sandbox probe (codexSandboxProbe)
	codexProbeKey string             // the codex binary identity it ran on (codexBinKey)
	codexProbing  chan struct{}      // closed when the probe in flight ends (nil = none)
}

// Open creates the state dir, loads config, opens the DB and resolves the own binary.
func Open(agent string) (*Manager, error) {
	dir, err := StateDir(agent)
	if err != nil {
		return nil, err
	}
	if err := os.MkdirAll(filepath.Join(dir, "jobs"), 0o700); err != nil {
		return nil, fmt.Errorf("create state dir: %w", err)
	}
	cfg, err := LoadConfig(dir)
	if err != nil {
		return nil, err
	}
	st, err := store.Open(filepath.Join(dir, "jobs.db"))
	if err != nil {
		return nil, err
	}
	br, err := brain.New(cfg.Brain, agent)
	if err != nil {
		_ = st.Close()
		return nil, err
	}
	self, err := os.Executable()
	if err == nil {
		self, err = filepath.EvalSymlinks(self)
	}
	if err != nil {
		_ = st.Close()
		return nil, fmt.Errorf("resolve own binary: %w", err)
	}
	m := &Manager{
		Agent: agent, StateDir: dir, Cfg: cfg, Store: st, SelfBin: self,
		Now: time.Now, KillGrace: 10 * time.Second, Brain: br, MemoryTimeout: MemoryNotesTimeout,
		Log: log.New(os.Stderr, "agent-jobs["+agent+"] ", log.LstdFlags),
	}
	if cfg.Watcher.Enabled {
		if err := m.initWatcher(); err != nil {
			_ = m.Close()
			return nil, err
		}
	}
	return m, nil
}

// OpenReadOnly opens an existing state for reads only (store.OpenReadOnly): it creates no directory or
// file, runs no migration and never waits for the store's lock. The manager has no brain and no own
// binary; it serves read paths such as the brief reminder, never a job's lifecycle.
func OpenReadOnly(agent string) (*Manager, error) {
	dir, err := StateDir(agent)
	if err != nil {
		return nil, err
	}
	cfg, err := LoadConfig(dir)
	if err != nil {
		return nil, err
	}
	st, err := store.OpenReadOnly(filepath.Join(dir, "jobs.db"))
	if err != nil {
		return nil, err
	}
	return &Manager{
		Agent: agent, StateDir: dir, Cfg: cfg, Store: st, Now: time.Now, Brain: brain.Disabled{},
		Log: log.New(os.Stderr, "agent-jobs["+agent+"] ", log.LstdFlags),
	}, nil
}

// Close releases the DB.
func (m *Manager) Close() error { return m.Store.Close() }

// JobDir returns <state>/jobs/<id>.
func (m *Manager) JobDir(id string) string { return filepath.Join(m.StateDir, "jobs", id) }

// StartRequest is the input of `start` (job_start).
type StartRequest struct {
	Title          string
	Kind           string
	Brief          string
	RepoPath       string
	Base           string // ref in RepoPath; default HEAD
	Branch         string // optional result branch; default job/<id>, published only with commits
	Model          string // explicit model; else picked by kind × complexity
	Complexity     string // light|normal|hard; model or complexity is required (no default, no classifier)
	MaxTurns       int    // 0 = default
	MaxBudgetUSD   float64
	TimeoutMinutes int
	// Runner is claude or codex; empty = by model (gpt-* runs on codex, everything else on claude).
	Runner string
	// ReasoningEffort is the job's reasoning effort: low|medium|high on codex (empty = config, else high),
	// low|medium|high|xhigh|max on claude (empty = effort_by_kind, else the kind's default).
	ReasoningEffort string
	// ScheduleID is the schedule that starts the job (set by the daemon, never by a caller).
	ScheduleID string
	// AcceptanceCmd is a shell command the job must pass after claude exits 0 (fix and general jobs only).
	AcceptanceCmd string
	// Checks opts a repository fix or general job into affected checks.
	Checks string
	// OwnerWaits marks a job started at the owner's request: when its job-done line is delivered the
	// orchestrator's Stop hook holds the session until owner_replied (or the record expires).
	OwnerWaits bool
	// Skills are edits to the job's default skills (E7): "name" or "+name" adds, "-name" removes.
	Skills []string
	// Covers are the checklist requirement IDs the job works on (Wave F, F4): its report must then
	// carry a «### Requirements» block with one line per ID.
	Covers []string
	// Size is small or large (Wave F, F9 (a)); see checkSize.
	Size string
	// SizeRule is set by the callers that take a size (job_start, agent-jobs start): with config
	// size_required on, a fix or general job without one is refused. Schedules and gate jobs leave it off.
	SizeRule bool
	// Gate is the daemon's input of a gate job (StartGate only; Wave F, F3 / F5).
	Gate *store.GateInput
	// Milestone and Task attach the job to a task of a milestone (both or neither): the task must not
	// be blocked or dropped, and the milestone's branch is the default base. Without Skills (nil) the
	// job gets the task's planned skills (G01).
	Milestone int64
	Task      string
	// Docs are https URLs of provider documentation on config web_allow_hosts hosts, fetched by the daemon
	// into the job's sources/ as text files before it starts (v0.8.2 G08).
	Docs []string
	// Sources are absolute file paths or job:<id> report references copied before enqueue.
	// nil inherits a milestone's plan; legacy repository clone plans remain disabled.
	Sources []string
	// Crew makes a crew job (issue #169): an advisor model the job may consult with advisor_ask, its caps,
	// and an optional paired_with job to compare with in job_stats. Zero = a plain job.
	Crew CrewRequest
	// Paths are repository-relative paths/globs for overlap admission (fix/general only).
	Paths []string
	// OnOverlap is warn (default), serialize or refuse. Parent explicitly stacks on another job.
	OnOverlap string
	Parent    string
	// Review is the id of a finished review job of this agent a fix job is started from (#197 item 6):
	// its report becomes a source and its blocking findings the fix prompt. ControlReview (nil = true when
	// Review is set) chains a control review when the fix succeeds (item 7).
	Review        string
	ControlReview *bool
	// Design and LoopOverride bypass the fix-loop cap (review_max_fix_loops, v0.8.2 G05), only with
	// Review: Design is the id of a succeeded research or general job of this agent, LoopOverride a
	// non-empty reason (nil = not given; given empty is refused). Either is stored on the job.
	Design       string
	LoopOverride *string
	// IdemKey (internal, never set from a request) makes the creation idempotent: a start with a key an
	// existing job already has returns that job instead of queueing another (the control review chain).
	IdemKey string
	// plannedSkills is set when Skills are the task's planned ones (milestoneStart): a refusal names them.
	plannedSkills bool
	// plannedSources is set when Sources are the task's planned ones (milestoneStart).
	plannedSources bool
	// autoStart is set by the daemon on an automatic start of a ready task (autostart.go): the ledger row
	// written with the job. Never set from a request.
	autoStart *store.AutoStartRef
}

// DefaultTurns is the turn limit a job of this kind starts with: the explicit one when given, else
// DefaultCoderMaxTurns for a coder kind (#123); 0 for any other kind, which ValidateLimits makes
// DefaultMaxTurns.
func DefaultTurns(kind string, turns int) int {
	if turns == 0 && slices.Contains(CoderKinds, kind) {
		return DefaultCoderMaxTurns
	}
	return turns
}

// ValidateLimits applies defaults and rejects anything above a ceiling (never clamps).
func ValidateLimits(turns int, budget float64, timeout int) (int, float64, int, error) {
	if turns == 0 {
		turns = DefaultMaxTurns
	}
	if budget == 0 {
		budget = DefaultMaxBudgetUSD
	}
	if timeout == 0 {
		timeout = DefaultTimeoutMinutes
	}
	var errs []string
	if turns < 0 || turns > CeilingMaxTurns {
		errs = append(errs, fmt.Sprintf("max_turns %d is outside 1..%d", turns, CeilingMaxTurns))
	}
	if budget < 0 || budget > CeilingMaxBudgetUSD {
		errs = append(errs, fmt.Sprintf("max_budget_usd %.2f is outside 0..%.0f", budget, CeilingMaxBudgetUSD))
	}
	if timeout < 0 || timeout > CeilingTimeoutMinutes {
		errs = append(errs, fmt.Sprintf("timeout_minutes %d is outside 1..%d", timeout, CeilingTimeoutMinutes))
	}
	if len(errs) > 0 {
		return 0, 0, 0, fmt.Errorf("limits rejected (not clamped): %s", strings.Join(errs, "; "))
	}
	return turns, budget, timeout, nil
}

// idRandom is the random source of the id's 16-bit suffix: crypto/rand, swapped only by tests that
// need to force a collision deterministically.
var idRandom = rand.Read

func newID(now time.Time) string {
	b := make([]byte, 2)
	_, _ = idRandom(b)
	return now.Format("060102-150405") + "-" + hex.EncodeToString(b)
}

// daemonGitEnv is the environment of the daemon's own git calls (worktree add/remove, diff,
// format-patch, update-ref): the job may have edited the repository config, so the same command-line
// overrides as in the job (no hooks, fsmonitor, ssh command, credential helper, pager, editor) win
// over it; diffs additionally pass --no-ext-diff --no-textconv. The owner's global config still applies; inherited GIT_* variables are dropped.
func daemonGitEnv() []string {
	return daemonGitEnvWithOverrides(gitOverrides(os.DevNull))
}

func daemonGitEnvWithOverrides(overrides [][2]string) []string {
	var out []string
	for _, kv := range os.Environ() {
		if k, _, _ := strings.Cut(kv, "="); !strings.HasPrefix(k, "GIT_") {
			out = append(out, kv)
		}
	}
	out = append(out, "GIT_TERMINAL_PROMPT=0", "GIT_PAGER=cat", "GIT_EDITOR=true",
		fmt.Sprintf("GIT_CONFIG_COUNT=%d", len(overrides)))
	for i, kv := range overrides {
		out = append(out, fmt.Sprintf("GIT_CONFIG_KEY_%d=%s", i, kv[0]), fmt.Sprintf("GIT_CONFIG_VALUE_%d=%s", i, kv[1]))
	}
	return out
}

// jobSpawnEnv is the daemon's environment without the brain token variable (brain.token_env): a job
// reaches the brain only through the daemon's proxy and never holds the credential.
func (m *Manager) jobSpawnEnv() []string {
	env := os.Environ()
	if name := m.Config().Brain.TokenEnv; name != "" {
		env = slices.DeleteFunc(env, func(kv string) bool {
			k, _, _ := strings.Cut(kv, "=")
			return k == name
		})
	}
	return env
}

// spawnEnv is the wrapper's start environment: jobSpawnEnv, plus the user bus fallback (userBusEnv)
// when it starts through `systemd-run --user --scope`. A scope unit runs no process of its own:
// systemd-run execs the wrapper with this environment, so the user manager's environment never
// reaches the job.
func (m *Manager) spawnEnv(unit string) []string {
	env := m.jobSpawnEnv()
	if unit != "" {
		env = userBusEnv(env)
	}
	return env
}

// gitTimeout bounds one of the daemon's git calls (git, gitEnv, gitHistory): a git that hangs (a lock,
// a stalled network file system, a prompt) fails with errGitTimeout and its process group is killed
// instead of stalling the tick (#100). gitLongTimeout is for the calls whose work grows with the work
// tree (gitLong: worktree add and remove, status, diff, apply). Variables only so that tests shorten them.
var (
	gitTimeout     = 30 * time.Second
	gitLongTimeout = 10 * time.Minute
)

// errGitTimeout is a git call that ran past its timeout.
var errGitTimeout = errors.New("git timed out")

func git(dir string, args ...string) (string, error) {
	return gitEnv(dir, daemonGitEnv(), args...)
}

// gitLong is git with gitLongTimeout.
func gitLong(dir string, args ...string) (string, error) {
	return gitEnvTimeout(gitLongTimeout, dir, daemonGitEnv(), args...)
}

// gitEnv is git with environment env.
func gitEnv(dir string, env []string, args ...string) (string, error) {
	return gitEnvTimeout(gitTimeout, dir, env, args...)
}

// gitEnvTimeout is gitEnv bounded by timeout, with stdout trimmed.
func gitEnvTimeout(timeout time.Duration, dir string, env []string, args ...string) (string, error) {
	out, err := gitBytes(timeout, dir, env, args...)
	return strings.TrimSpace(string(out)), err
}

// gitBytes runs git -C dir args bounded by timeout (runGit) and returns stdout as it is. Past the
// timeout git's whole process group is killed and the error wraps errGitTimeout; GIT_TERMINAL_PROMPT=0
// is set whatever env holds: git never waits on a prompt.
func gitBytes(timeout time.Duration, dir string, env []string, args ...string) ([]byte, error) {
	out, stderr, err := runGitFor(timeout, "", env, append([]string{"-C", dir}, args...)...)
	if errors.Is(err, errGitTimeout) {
		return nil, fmt.Errorf("git %s: %w after %s", strings.Join(args, " "), errGitTimeout, timeout)
	}
	var ee *exec.ExitError
	if errors.As(err, &ee) {
		return nil, fmt.Errorf("git %s: %w: %s", strings.Join(args, " "), err, strings.TrimSpace(string(stderr)))
	}
	if err != nil {
		return nil, fmt.Errorf("git %s: %w", strings.Join(args, " "), err)
	}
	return out, nil
}

// Enqueue validates the request and inserts a queued job. It returns immediately. A codex job past the
// codex daily cap (codex_jobs_per_day) is refused.
func (m *Manager) Enqueue(r StartRequest) (*store.Job, error) {
	// A request with a key a job already carries is a retry: that job is the answer.
	if r.IdemKey != "" {
		if have, err := m.Store.GetByIdemKey(r.IdemKey); err == nil {
			return have, nil
		} else if !errors.Is(err, store.ErrNotFound) {
			return nil, err
		}
	}
	j, err := m.newJob(r)
	if err != nil {
		return nil, err
	}
	inserted := false
	cleanup := func() {}
	defer func() {
		if !inserted {
			cleanup()
		}
	}()
	// The id's random part is 16 bits (newID), so two starts in the same second can draw the same
	// one: the insert's UNIQUE constraint is the atomic check, and a retry redraws only the random
	// part, at the job's own creation time, leaving the id format alone (#129). The source snapshots
	// are bound to each candidate id: a redraw removes only the folder this attempt created (never a
	// folder that was already there) and copies again under the next id, so an inserted job always
	// finds its own sources under its own id.
	for try := 0; ; try++ {
		c, cerr := m.copySourceFiles(j)
		if cerr != nil {
			// A candidate whose folder already exists on disk is as taken as its row: redraw, and
			// leave that folder alone (this attempt created nothing under it).
			if errors.Is(cerr, errJobDirExists) && try < idRedraws {
				j.ID = newID(j.CreatedAt)
				continue
			}
			return nil, cerr
		}
		cleanup = c
		// The insert is serialized with the final check of an idle note (#165): a note being typed
		// never lands after the job that should have cancelled it.
		var ok bool
		ierr := m.underIdleLock(func() (err error) {
			ok, err = m.insertQueued(j)
			return err
		})
		if errors.Is(ierr, store.ErrJobIDExists) && try < idRedraws {
			cleanup() // the folder of this attempt only; the next candidate owns the cleanup from here
			cleanup = func() {}
			j.ID = newID(j.CreatedAt)
			continue
		}
		if errors.Is(ierr, store.ErrIdemKeyExists) {
			// A concurrent start with the same key won the insert: this attempt's folder goes, its job is the answer.
			cleanup()
			cleanup = func() {}
			return m.Store.GetByIdemKey(j.IdemKey)
		}
		if ierr != nil {
			return nil, ierr
		}
		inserted = ok
		if ok {
			m.logSize(j)
			// The daemon starts the job at once, not at its next minute tick (G12).
			m.kickDaemon()
		}
		return j, nil
	}
}

// idRedraws is how many times an enqueue redraws the id's random part after the insert hit an
// existing id: with 16 bits of randomness, a handful of redraws clears any realistic collision
// (the frozen-clock test draws 2000 ids inside one second and needs a few); the bound keeps a
// full second from spinning forever.
const idRedraws = 64

// insertQueued inserts the queued row through the path its runner selects: the openrouter budget
// cap, the codex daily cap, else plain. It reports whether the row was inserted; a cap that
// refuses returns its error, so a false ok always comes with one.
func (m *Manager) insertQueued(j *store.Job) (bool, error) {
	var checks []store.JobAdmission
	if j.RepoPath != "" && coderJob(j.Kind) && (len(j.Paths) > 0 || j.Parent != "") {
		checks = append(checks, m.overlapAdmission(j))
	}
	if IsOpenRouterJob(j) {
		capUSD := m.Config().Providers.OpenRouter.DailyCap()
		since := j.CreatedAt.Add(-OpenRouterCapWindow)
		ok, err := m.Store.InsertBudgetCapped(j, since, capUSD, checks...)
		if err != nil {
			return false, err
		}
		if !ok {
			spent, _ := m.Store.ProviderSpendSince(m.Agent, store.ProviderOpenRouter, since)
			return false, laterError{fmt.Errorf("openrouter daily cap reached: the openrouter jobs of agent %s in the last 24 hours spent or "+
				"may still spend $%.2f (queued, running and stopped jobs count at their whole budget), this job's budget "+
				"$%.2f would pass the cap $%.2f (providers.openrouter.daily_cap_usd); give a smaller max_budget_usd or wait",
				m.Agent, spent, j.MaxBudgetUSD, capUSD)}
		}
		return true, nil
	}
	if limit := m.Config().CodexDailyCap(); j.Runner == store.RunnerCodex && limit > 0 {
		ok, err := m.Store.InsertCapped(j, j.CreatedAt.Add(-CodexCapWindow), limit, checks...)
		if err != nil {
			return false, err
		}
		if !ok {
			n, _ := m.Store.CountCodexSince(m.Agent, j.CreatedAt.Add(-CodexCapWindow))
			return false, laterError{fmt.Errorf("codex daily cap reached: %d codex jobs of agent %s in the last 24 hours, limit %d "+
				"(config codex_jobs_per_day, per agent; 0 turns it off); start a claude job or wait", n, m.Agent, limit)}
		}
		return true, nil
	}
	if err := m.Store.Insert(j, checks...); err != nil {
		return false, err
	}
	return true, nil
}

// CodexCapWindow is the window of the codex daily cap.
const CodexCapWindow = 24 * time.Hour

// CodexJobsToday is the codex daily cap's state: "n/limit" (codex jobs of the agent created in the last
// 24 hours), "n (cap off)" when codex_jobs_per_day is 0.
func (m *Manager) CodexJobsToday() (string, error) {
	n, err := m.Store.CountCodexSince(m.Agent, m.Now().Add(-CodexCapWindow))
	if err != nil {
		return "", err
	}
	if limit := m.Config().CodexDailyCap(); limit > 0 {
		return fmt.Sprintf("%d/%d", n, limit), nil
	}
	return fmt.Sprintf("%d (cap off)", n), nil
}

// newJob validates the request (the job_start rules: kind, limits, model, runner, codex rules,
// repo and base) and returns the queued job row it would insert, with defaults applied.
func (m *Manager) newJob(r StartRequest) (*store.Job, error) {
	m.milestoneDefaults(&r)
	if strings.TrimSpace(r.Title) == "" {
		return nil, errors.New("title is required")
	}
	if strings.TrimSpace(r.Brief) == "" {
		return nil, errors.New("brief is required")
	}
	if err := m.Config().checkBriefSize(r.Brief); err != nil {
		return nil, err
	}
	if !slices.Contains(Kinds, r.Kind) {
		return nil, fmt.Errorf("kind %q must be one of %s", r.Kind, strings.Join(Kinds, "|"))
	}
	if err := checkGateRequest(r); err != nil {
		return nil, err
	}
	if err := validateOverlapRequest(&r); err != nil {
		return nil, err
	}
	if err := m.milestoneStart(&r); err != nil {
		return nil, err
	}
	reviewFindings, reviewUnlabelled, controlReview, err := m.resolveReview(&r)
	if err != nil {
		return nil, err
	}
	m.attachGateArtifacts(&r)
	if err := checkFileSourceOrigins(r.Sources); err != nil {
		if r.plannedSources {
			return nil, fmt.Errorf("%w: task %s of milestone %d has sources planned (give job_start sources: [] to run "+
				"it without them, or clear them with milestone_set sources: [])", err, r.Task, r.Milestone)
		}
		return nil, err
	}
	if len(r.Sources) > 0 && r.Gate != nil {
		return nil, errors.New("a gate job gets nothing but its input: no sources")
	}
	if err := checkDocs(r.Docs, m.Config().WebAllowHosts); err != nil {
		return nil, err
	}
	if len(r.Docs) > 0 && r.Gate != nil {
		return nil, errors.New("a gate job gets nothing but its input: no docs")
	}
	turns, budget, timeout, err := ValidateLimits(DefaultTurns(r.Kind, r.MaxTurns), r.MaxBudgetUSD, r.TimeoutMinutes)
	if err != nil {
		return nil, err
	}
	model, err := resolveModel(m.Config().Models, r.Kind, strings.TrimSpace(r.Model), r.Complexity)
	if err != nil {
		return nil, err
	}
	runner, err := ResolveRunner(r.Runner, model)
	if err != nil {
		return nil, err
	}
	provider, billing := "", store.BillingSubscription
	orSlug, openRouter := OpenRouterSlug(model)
	if openRouter {
		if err := m.Config().checkOpenRouterJob(orSlug, r.Kind, runner, ""); err != nil {
			return nil, err
		}
		if len(r.Sources) > 0 { // before any snapshot is taken or budget reserved (#146)
			if r.plannedSources {
				return nil, fmt.Errorf("%w; task %s of milestone %d has sources planned (give job_start sources: [] to run it without them)",
					errOpenRouterSources, r.Task, r.Milestone)
			}
			return nil, errOpenRouterSources
		}
		if len(r.Docs) > 0 {
			return nil, errOpenRouterDocs
		}
		provider, billing = store.ProviderOpenRouter, store.BillingAPI
	}
	crew, err := m.validateCrew(r, runner)
	if err != nil {
		return nil, err
	}
	acceptance, err := ValidateAcceptanceCmd(r.Kind, r.AcceptanceCmd, m.Config().AcceptanceAllowed)
	if err != nil {
		return nil, err
	}
	effort := strings.TrimSpace(r.ReasoningEffort)
	if err := ValidateReasoningEffort(runner, effort); err != nil {
		return nil, err
	}
	if runner == store.RunnerCodex {
		if r.MaxTurns != 0 || r.MaxBudgetUSD != 0 {
			return nil, errors.New("max_turns and max_budget_usd do not apply to a codex job " +
				"(codex has no turn or budget caps; the timeout is the limit)")
		}
		if err := m.Config().checkCodexJob(r.Kind); err != nil {
			return nil, err
		}
		effort = m.Config().reasoningEffort(effort)
		turns, budget = 0, 0 // not enforced on codex: stored as 0, shown as n/a (codex)
	} else {
		// Passed as --effort, so a project effortLevel in the worktree cannot change it.
		effort = m.Config().claudeEffort(r.Kind, effort)
	}
	var repo, top, base, branch string
	if r.RepoPath != "" {
		if repo, err = filepath.Abs(r.RepoPath); err != nil {
			return nil, fmt.Errorf("repo path: %w", err)
		}
		if repo, err = git(repo, "rev-parse", "--show-toplevel"); err != nil {
			return nil, fmt.Errorf("repo %s is not a git repository: %w", r.RepoPath, err)
		}
		ref := r.Base
		if ref == "" {
			ref = "HEAD"
		}
		// The base is resolved in the worktree that was given (its HEAD, its branch).
		if base, err = git(repo, "rev-parse", "--verify", ref+"^{commit}"); err != nil {
			return nil, fmt.Errorf("base %q: %w", ref, err)
		}
		branch = baseBranch(repo, ref)
		top = repo
		// The job stores the main worktree: a linked one (e.g. an earlier job's) may be removed
		// before this job's cleanup, which then could not reach the repository (#57).
		repo = mainWorktree(repo)
	} else if r.Base != "" {
		return nil, errors.New("base given without repo")
	}
	profileBase := base
	if r.Parent != "" {
		profileBase = "" // overlap admission owns the stack's base
	}
	affectedVersion, err := admitAffectedChecks(r.Checks, r.Kind, repo, profileBase, m.Config().AcceptanceAllowed)
	if err != nil {
		return nil, err
	}
	if r.Branch != "" {
		if repo == "" {
			return nil, errors.New("branch given without repo")
		}
		if err := validateResultBranch(func(args ...string) (string, error) { return gitHistory(repo, args...) }, r.Branch); err != nil {
			return nil, err
		}
	}
	if openRouter && repo != "" {
		// Checked against both the path given and the main worktree it belongs to.
		for _, p := range []string{top, repo} {
			if err := m.Config().checkOpenRouterJob(orSlug, r.Kind, runner, p); err != nil {
				return nil, err
			}
		}
	}
	covers, err := ValidateCovers(r.Covers)
	if err != nil {
		return nil, err
	}
	// A covered job gets its rows in its prompt (F4): they are read now, from the work tree it was
	// started from, and kept with the job.
	var cover *store.CoverContract
	if len(covers) > 0 {
		if top == "" {
			return nil, errors.New("covers need a repo: the covered rows are read from its " + checklist.ChecklistRel)
		}
		if cover, err = m.coverContract(top, repo, base, covers); err != nil {
			return nil, err
		}
	}
	size, err := m.checkSize(r, covers, cover)
	if err != nil {
		return nil, err
	}
	var selected []string
	// A gate job gets nothing but its input: no catalog skills (checkGateRequest refused edits).
	if skills.BriefDeclinesSkills(r.Brief) {
		if len(r.Skills) > 0 {
			return nil, errors.New("skills: none conflicts with skills edits; omit the edits or remove the no-skills line")
		}
	} else if r.Gate == nil {
		selected, err = m.selectSkills(r.Kind, repo, r.Skills)
		if err != nil && r.plannedSkills {
			return nil, fmt.Errorf("%w (the skills planned for task %s of milestone %d: give job_start skills of its own, "+
				"or change the plan with milestone_set)", err, r.Task, r.Milestone)
		}
		if err != nil {
			return nil, err
		}
	}
	now := m.Now()
	j := &store.Job{
		ID: newID(now), Agent: m.Agent, Title: strings.TrimSpace(r.Title), Kind: r.Kind, Brief: r.Brief,
		RepoPath: repo, BaseCommit: base, Status: store.StatusQueued, Model: model,
		MaxTurns: turns, MaxBudgetUSD: budget, TimeoutMinutes: timeout, CreatedAt: now,
		Complexity: r.Complexity, Runner: runner, Billing: billing, Provider: provider, ReasoningEffort: effort,
		ScheduleID: r.ScheduleID, AcceptanceCmd: acceptance, AffectedProfileVersion: affectedVersion, OwnerWaits: r.OwnerWaits, Skills: selected,
		BaseBranch: branch, RequestedBranch: r.Branch, Covers: covers, CoverContract: cover, Gate: r.Gate, Size: size,
		MilestoneID: r.Milestone, TaskKey: r.Task, SourceFiles: slices.Clone(r.Sources), Docs: slices.Clone(r.Docs),
		Paths: r.Paths, OnOverlap: r.OnOverlap, Parent: r.Parent, Crew: crew,
		Review: r.Review, ReviewBlocking: reviewFindings, ReviewUnlabelled: reviewUnlabelled, ControlReview: controlReview,
		IdemKey:    r.IdemKey,
		AutoStart:  r.autoStart,
		LoopDesign: r.Design, LoopOverride: loopOverride(r.LoopOverride),
	}
	return j, nil
}

// Tick is one daemon pass: collect finished/timed-out jobs, retry scope stops and report redactions
// that failed, fire the schedules due this minute, judge the checks (dead-man's switch), queue the ready tasks of milestones with auto_start (autostart.go), start queued
// ones (at most max_running running, default 2), send job-done lines, and clean up worktrees whose
// notify is older than the cleanup delay; then, with the lifecycle lock released, deliver the checks' pending missed alerts.
func (m *Manager) Tick() error {
	m.RefreshDaemonConfig()
	// The owner's gate command of the automatic starts runs here, before the lifecycle lock is taken: a
	// slow command never holds up cancel or a manual tick.
	m.autoStartGateStep()
	// Sources are cloned outside the lifecycle lock (prefetchSources): in the background in the daemon,
	// inline in a manual tick (none while a daemon runs: it clones them).
	if m.daemonLockHeld {
		m.prefetchInBackground()
	} else if d, derr := m.ReadDaemonInfo(); derr != nil || !alive(d.PID) {
		m.prefetchQueued()
	}
	err := m.tickLocked()
	// The sinks of config notify get the lines this tick delivered outside the lifecycle lock (a slow
	// helper never holds up cancel or the next tick's tmux lines): in the background in the daemon,
	// inline in a manual tick, which waits for them before it exits.
	if m.daemonLockHeld {
		m.deliverSinksInBackground()
	} else {
		m.deliverSinks()
	}
	// Sandbox containers of ended jobs (containers.pending) are removed outside the lifecycle lock: each
	// docker call may take up to containerCmdTimeout.
	m.retryContainerCleanups()
	// A checklist whose release shipped stops gating merges (#99): recorded here for the merge hook,
	// which opens the store read-only.
	if serr := m.MarkShippedGates(); serr != nil {
		err = errors.Join(err, fmt.Errorf("merge gate shipped: %w", serr))
	}
	// The checks' missed alerts are typed after the lifecycle lock is released: a stalled tmux
	// holds only tmux.lock, never the lifecycle (cancel, a manual tick, the other daemon).
	if derr := m.deliverCheckAlerts(); derr != nil {
		err = errors.Join(err, fmt.Errorf("check alerts: %w", derr))
	}
	return err
}

// tickLocked is the part of Tick that runs under the lifecycle lock.
func (m *Manager) tickLocked() error {
	unlock, err := m.lock()
	if err != nil {
		return err
	}
	defer unlock()
	m.relaunched = nil // what an earlier tick put back may start in this one
	if !m.daemonLockHeld {
		unlockLauncher, err := m.lockLauncher()
		if err != nil {
			return err
		}
		defer unlockLauncher()
	}
	var errs []error
	if err := m.collect(); err != nil {
		errs = append(errs, fmt.Errorf("collect: %w", err))
	}
	if err := m.retryScopeStops(); err != nil {
		errs = append(errs, fmt.Errorf("scope stop: %w", err))
	}
	if err := m.retryAdvisorEnds(); err != nil {
		errs = append(errs, fmt.Errorf("advisor calls: %w", err))
	}
	if err := m.retryRedactions(); err != nil {
		errs = append(errs, fmt.Errorf("redaction: %w", err))
	}
	if err := m.fireSchedules(); err != nil {
		errs = append(errs, fmt.Errorf("schedules: %w", err))
	}
	if err := m.watchChecks(); err != nil {
		errs = append(errs, fmt.Errorf("checks: %w", err))
	}
	// The ready tasks of the milestones with auto_start are queued first (autostart.go), so the launch
	// below starts them in this same tick.
	if err := m.autoStart(); err != nil {
		errs = append(errs, fmt.Errorf("auto start: %w", err))
	}
	if err := m.launchQueued(); err != nil {
		errs = append(errs, fmt.Errorf("launch: %w", err))
	}
	if err := m.notifyPending(); err != nil {
		errs = append(errs, fmt.Errorf("notify: %w", err))
	}
	if err := m.nudgeIdleSlots(); err != nil {
		errs = append(errs, fmt.Errorf("idle slots: %w", err))
	}
	if err := m.cleanupDue(); err != nil {
		errs = append(errs, fmt.Errorf("cleanup: %w", err))
	}
	if err := m.sloInvestigate(); err != nil {
		errs = append(errs, fmt.Errorf("slo investigate: %w", err))
	}
	return errors.Join(errs...)
}

// LaunchGrace is how long a claimed job may wait for its wrapper to register (wrapper.json)
// before it is failed: a daemon that died between claim and spawn must not leave a ghost row.
const LaunchGrace = time.Minute

// lock takes the per-agent lifecycle lock (flock on <state>/tick.lock), so two daemons,
// a manual `tick` and `cancel` never interleave. Released by the returned func or on exit.
func (m *Manager) lock() (func(), error) {
	f, err := os.OpenFile(filepath.Join(m.StateDir, "tick.lock"), os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, fmt.Errorf("open lock: %w", err)
	}
	for {
		err = syscall.Flock(int(f.Fd()), syscall.LOCK_EX)
		if !errors.Is(err, syscall.EINTR) {
			break
		}
	}
	if err != nil {
		_ = f.Close()
		return nil, fmt.Errorf("flock: %w", err)
	}
	return func() {
		_ = syscall.Flock(int(f.Fd()), syscall.LOCK_UN)
		_ = f.Close()
	}, nil
}

func newToken() string {
	b := make([]byte, 16)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

// launchRefusedPrefix starts the error of an attempt refused at launch: no wrapper was started for it
// (prepareAgain skips such an attempt).
const launchRefusedPrefix = "refused to start: "

func (m *Manager) launchQueued() error {
	running, err := m.Store.CountRunning()
	if err != nil {
		return err
	}
	queued, err := m.Store.ListByStatus(store.StatusQueued)
	if err != nil {
		return err
	}
	limit := m.Config().MaxRunningJobs()
	var host *HostLoad // read once per tick, and only when a job is about to start
	for _, j := range queued {
		if err := refuseSources(j.Sources); err != nil {
			// G02 is deferred: a stored job with sources never starts and nothing clones them.
			m.cancelQueued(j, "cancelled before start: "+err.Error())
			continue
		}
		if m.autoStartHolds(j) != "" {
			continue // queued by the daemon itself, and auto-start is switched off: held until it is on again
		}
		if running >= limit {
			return nil
		}
		if wait, cancel, err := m.jobDependencies(j, true); err != nil {
			m.Log.Printf("job %s: dependency check: %v", j.ID, err)
			continue
		} else if cancel != "" {
			m.cancelQueued(j, "cancelled before start: "+cancel)
			continue
		} else if wait != "" {
			continue
		}
		if j.MilestoneID != 0 {
			// A job on a task is checked again: its milestone may have changed since job_start. It waits for
			// its dependencies and a slot of the milestone (max_parallel); one that can no longer run (the
			// milestone closed, the task dropped) is cancelled with the reason.
			wait, cancel, err := m.milestoneLaunch(context.Background(), j)
			if err != nil {
				m.Log.Printf("job %s: milestone check: %v", j.ID, err)
				continue
			}
			if cancel != "" {
				m.cancelQueued(j, "cancelled before start: "+cancel)
				continue
			}
			if wait != "" {
				continue
			}
		}
		if needsClone(j) && !m.sourcesCloned(j) {
			continue // its sources are cloned outside the lifecycle lock (prefetchSources); it starts once they are
		}
		if needsDocs(j) && !m.docsFetched(j) {
			continue // its docs are fetched outside the lifecycle lock (prefetchDocs); it starts once they are
		}
		if m.relaunched[j.ID] {
			continue // put back by this tick after a launch that never reached the model: it starts in a later one
		}
		if j.Attempt > 0 && m.lifecycleHoldKind(j) != holdNone {
			// What its last attempt left (a scope being stopped, a live group) is still being ended: it waits
			// for that (JobWaiting says so) instead of being refused at launch.
			continue
		}
		// The start gate (startgate.go): the host is short of memory or its run queue is long.
		if m.Config().StartGateOn() || j.StartWait != "" {
			if host == nil {
				h := m.hostLoadNow()
				host = &h
			}
			if m.startGateHolds(j, *host, running, m.Now()) {
				continue
			}
		}
		if m.beforeClaim != nil {
			m.beforeClaim(j)
		}
		token := newToken()
		// The row is ours (running + token) before anything is created or spawned.
		if err := m.claim(j, token); err != nil {
			if errors.Is(err, store.ErrImmutable) {
				continue // cancelled or taken meanwhile
			}
			if errors.Is(err, errMilestoneChanged) {
				m.Log.Printf("job %s: its milestone changed before the claim; checked again next tick", j.ID)
				continue
			}
			return err
		}
		running++
		j.Attempt++ // as Claim counted it
		if err := m.launch(j, token); errors.Is(err, errScopeRetry) {
			m.Log.Printf("job %s: %s", j.ID, RedactText(err.Error()))
			// With the start gate wait it had (the claim cleared it): it does not wait the bound again.
			if uerr := m.Store.UnclaimWaiting(j.ID, token, j.StartWait, j.StartWaitSince); uerr != nil {
				m.Log.Printf("job %s: requeue: %v", j.ID, uerr)
			}
			return nil // the next queued jobs would meet the same user manager
		} else if errors.Is(err, errRunnerMissing) && m.lostAtLaunch(j, token, err) {
			running-- // back in the queue (or failed after the last retry): it no longer occupies a slot
		} else if err != nil {
			m.Log.Printf("job %s refused to start: %s", j.ID, RedactText(err.Error()))
			m.removeSkills(j)
			if ferr := m.Store.Finish(j.ID, token, store.StatusFailed, 0, 0, 0, launchRefusedPrefix+err.Error(), m.Now()); ferr != nil {
				m.Log.Printf("job %s: mark failed: %v", j.ID, ferr)
			} else {
				running-- // the failed launch no longer occupies a slot
				m.settled(j.ID)
			}
		}
	}
	return nil
}

// errMilestoneChanged: the launch check, taken again inside the claim, no longer lets the job start.
var errMilestoneChanged = errors.New("the milestone changed since the launch check")

// claim moves queued job j to running under token. A job on a task is claimed with its launch check taken
// again inside the claim's write transaction (launchVerdict): a milestone edit, a job or an outcome
// committed after launchQueued's check (a dependency added, the task dropped, the milestone closed)
// cannot let it start. It stays queued (errMilestoneChanged); the next tick waits or cancels.
func (m *Manager) claim(j *store.Job, token string) error {
	if j.MilestoneID == 0 {
		return m.Store.Claim(j.ID, token, m.Now())
	}
	return m.Store.ClaimOnMilestone(j.ID, token, m.Now(), j.MilestoneID,
		func(ms *store.Milestone, tasks []store.MilestoneTask, jobs []*store.Job) error {
			if wait, cancel := launchVerdict(j, ms, tasks, jobs); wait != "" || cancel != "" {
				return errMilestoneChanged
			}
			return nil
		})
}

// cancelQueued ends a queued job that may not start (launchQueued holds the lifecycle lock) as
// cancelled with reason, as Cancel would.
func (m *Manager) cancelQueued(j *store.Job, reason string) {
	unlockAdmit, err := lockAdmitIfExists(m.JobDir(j.ID))
	if err != nil {
		m.Log.Printf("job %s: cancel: %v", j.ID, err)
		return
	}
	defer unlockAdmit()
	if err := m.Store.Finish(j.ID, "", store.StatusCancelled, 0, 0, 0, RedactPrintable(reason, 300), m.Now()); err != nil {
		if !errors.Is(err, store.ErrImmutable) {
			m.Log.Printf("job %s: cancel: %v", j.ID, err)
		}
		return
	}
	m.Log.Printf("job %s %s", j.ID, RedactText(reason))
	m.settled(j.ID)
}

// ClaudeArgs is the reference command line (prompt.md arrives on stdin) with a pre-assigned session
// id instead of --no-session-persistence (DEVIATIONS #15): the session stays on disk so the job can
// be resumed in it.
func ClaudeArgs(j *store.Job, jobDir string) []string {
	return append(claudeBaseArgs(j, jobDir), "--session-id", j.SessionID)
}

// ResumeClaudeArgs continues the job's session: the same command line with --resume <session id>.
func ResumeClaudeArgs(j *store.Job, jobDir string) []string {
	return append(claudeBaseArgs(j, jobDir), "--resume", j.SessionID)
}

// claudeSettingSources is the --setting-sources value of a job: project (the work dir's settings, as a
// repository has them; the job's own settings.json outranks them), none for a gate job (Wave F), which
// gets only the daemon-written settings.json: no settings, hooks, skills or CLAUDE.md of the code it
// checks reach it (the copy at the sha holds none either, checkGateWork).
func claudeSettingSources(kind string) string {
	if IsGateKind(kind) {
		return ""
	}
	return "project"
}

func claudeBaseArgs(j *store.Job, jobDir string) []string {
	model := j.Model
	budget := []string{"--max-budget-usd", fmt.Sprintf("%g", j.MaxBudgetUSD)}
	if slug, ok := OpenRouterSlug(model); ok {
		model = slug // the wrapper points claude at OpenRouter (openRouterEnv)
		// No --max-budget-usd for an OpenRouter job (issue #148): claude does not know the slug's price
		// and counts its tokens at a fallback Claude price, many times the real one, so its own cap would
		// stop the job first. Any finite value can still bind first (the price ratio is unknown), so the
		// flag is left out rather than raised. The budget is not lost: every request of the job goes
		// through the job's proxy (orproxy.go), which counts it at OpenRouter's real price and refuses
		// the request past max_budget_usd (the job fails with "openrouter budget reached"); --max-turns
		// and the timeout still apply. Both fresh and resume argv come from here, as does the wrapper's
		// fresh-session fallback (it reuses this argv); an openrouter job is never resumed anyway.
		budget = nil
	}
	args := []string{
		"-p", "--output-format", "stream-json", "--verbose", "--model", model,
		"--max-turns", fmt.Sprint(j.MaxTurns),
	}
	args = append(args, budget...)
	args = append(args,
		"--permission-mode", "bypassPermissions",
		"--settings", filepath.Join(jobDir, "settings.json"), "--setting-sources", claudeSettingSources(j.Kind),
		"--mcp-config", filepath.Join(jobDir, "mcp.json"), "--strict-mcp-config",
		"--add-dir", jobDir,
	)
	// The plugins the daemon resolved for this job (plugins.go); none for a gate job or a job with no match.
	args = append(args, claudePluginArgs(jobDir)...)
	// The flag outranks an effortLevel in the worktree's project settings; a row from before the effort
	// was recorded has none and runs at the CLI default.
	if j.ReasoningEffort != "" {
		args = append(args, "--effort", j.ReasoningEffort)
	}
	return args
}

// launchPlan is what one launch runs: the program (empty = claude), its arguments and the wrapper's
// options.
type launchPlan struct {
	bin     string
	args    []string
	wrapper []string // run-wrapper options before "--" (--prompt, --fallback-prompt, --fallback-session)
	// codexFullAccess: a codex job without the codex sandbox (codex_sandbox worktree-full-access); its
	// environment loses the credentials of codexFullAccessDroppedEnv.
	codexFullAccess bool
}

func (m *Manager) launch(j *store.Job, token string) error {
	// Containment first: a requeued job (errScopeRetry) has nothing prepared yet (no session, no
	// archived attempt), so Unclaim can put it back as it was.
	unit, err := m.scopeFor(j.ID)
	if err != nil {
		return err
	}
	var plan launchPlan
	var codexSandbox string // a codex job's `codex exec --sandbox` value
	var codexNetwork bool   // a codex write job's network (CodexNetworkOverride)
	launchCfg := m.Config()
	if j.Runner == store.RunnerCodex || j.AcceptanceCmd != "" || j.AffectedProfileVersion != "" || j.Kind == KindJudge {
		launchCfg, err = m.authorizedLaunchConfig()
		if err != nil {
			return err
		}
	}
	if j.AcceptanceCmd != "" && !launchCfg.AcceptanceAllowed {
		return errors.New("acceptance_allowed is off in active daemon config or config.json; acceptance job not launched")
	}
	if j.AffectedProfileVersion != "" && !launchCfg.AcceptanceAllowed {
		return errors.New("acceptance_allowed is off in active daemon config or config.json; affected checks job not launched")
	}
	if j.Kind == KindJudge && !launchCfg.AcceptanceAllowed {
		// The judge's manifest-check step (F5) runs repository code the way acceptance_cmd does.
		return errors.New("acceptance_allowed is off in active daemon config or config.json: the judge's manifest-check " +
			"(scripts/manifest-check.sh) cannot run, so the judge is not launched")
	}
	var codex *codexLaunch // a codex job's launch settings (nil = a claude job)
	if j.Runner == store.RunnerCodex {
		if err := launchCfg.checkCodexJob(j.Kind); err != nil {
			return err
		}
		if codexSandbox, err = m.codexLaunchSandbox(launchCfg, j.Kind); err != nil {
			return err
		}
		codexNetwork = codexSandbox == CodexSandboxWrite && launchCfg.CodexWriteNetworkOn()
		codex = &codexLaunch{cfg: launchCfg, sandbox: codexSandbox, network: codexNetwork}
	}
	if j.Attempt > 1 {
		p, err := m.prepareResume(j, token, codex)
		if err != nil {
			return err
		}
		plan = p
	} else {
		if j.Runner == store.RunnerCodex {
			j.SessionID = "" // codex names its thread itself: recorded when the attempt ends (noteCodexThread)
		} else if j.SessionID == "" {
			j.SessionID = NewSessionID()
		}
		if err := m.Store.SetSession(j.ID, token, j.SessionID, store.RunNew); err != nil {
			return fmt.Errorf("record session: %w", err)
		}
		if err := m.prepare(j, token, m.JobDir(j.ID), launchCfg); err != nil {
			return err
		}
		plan = launchPlan{args: ClaudeArgs(j, m.JobDir(j.ID))}
		if codex != nil {
			plan = codex.plan(m, j, codexSession{ephemeral: !launchCfg.codexResumableJob(j)})
		}
	}
	if codex != nil {
		// Fail closed on system/managed config layers and on MCP servers codex would load, read where
		// and how the job would run; before every launch, a resumed one too.
		if err := checkCodexSystemConfig(codexSystemConfigDir); err != nil {
			return err
		}
		if err := checkCodexMCP(launchCfg.codexBin(), filepath.Join(m.JobDir(j.ID), "work"), m.jobSpawnEnv()); err != nil {
			return err
		}
		if err := checkCodexIdentity(m.JobDir(j.ID), j.RepoPath, m.jobSpawnEnv(), launchCfg.OwnerNames); err != nil {
			return err
		}
	}
	if j.RepoPath != "" && !IsGateKind(j.Kind) && launchCfg.PrepareFor(j.RepoPath) != nil {
		// A resumed attempt keeps the worktree an earlier attempt is known to have prepared; else (that
		// prepare did not pass, or nothing shows it ran) the step runs before the runner.
		again := j.Attempt == 1
		if !again {
			if again, err = m.prepareAgain(j); err != nil {
				return err
			}
		}
		if again {
			plan.wrapper = append(plan.wrapper, "--prepare")
		}
	}
	if j.AffectedProfileVersion != "" {
		pin := affectedSettings{Base: j.BaseCommit, Version: j.AffectedProfileVersion}
		if err := writeJSON(filepath.Join(m.JobDir(j.ID), affectedSettingsFile), pin); err != nil {
			return fmt.Errorf("write affected checks settings: %w", err)
		}
	}
	if err := m.Store.SetLaunchAuthorization(j.ID, token, j.Attempt, store.LaunchAuthorization{
		CodexWriteAllowed: j.Runner == store.RunnerCodex && launchCfg.CodexWriteAllowed,
		AcceptanceAllowed: (j.AcceptanceCmd != "" || j.AffectedProfileVersion != "" || j.Kind == KindJudge) && launchCfg.AcceptanceAllowed,
		CodexSandbox:      codexSandbox,
		CodexNetwork:      codexNetwork,
	}); err != nil {
		return fmt.Errorf("record launch authorization: %w", err)
	}
	if unit != "" || j.ScopeUnit != "" {
		// Recorded before the spawn: a daemon that dies right after it still stops the scope later. A
		// resumed attempt runs in a new scope (same unit name) or, with cgroup_scope off, in none: the
		// previous attempt's unit is never taken for this one's.
		if err := m.Store.SetScope(j.ID, token, unit); err != nil {
			return fmt.Errorf("record scope: %w", err)
		}
		j.ScopeUnit = unit
	}
	pid, err := m.spawn(j, token, unit, plan)
	if err != nil {
		return err
	}
	// If the daemon dies before this line, the next tick adopts the wrapper via wrapper.json.
	if err := m.Store.SetSpawnedPID(j.ID, token, pid); err != nil {
		m.Log.Printf("job %s: record pid %d: %v (adopted next tick via wrapper.json)", j.ID, pid, err)
	}
	containment := "session only"
	if unit != "" {
		containment = "scope " + unit
	}
	if codexSandbox != "" {
		containment += ", codex sandbox " + codexSandbox
	}
	m.Log.Printf("job %s started pid=%d runner=%s model=%s containment=%s", j.ID, pid, j.Runner, j.Model, containment)
	return nil
}

// buildWrapperArgv is the run-wrapper command line of j's launch, before "--" and the runner's argv.
func (m *Manager) buildWrapperArgv(j *store.Job, token string, plan launchPlan) []string {
	argv := append([]string{m.SelfBin, "run-wrapper", m.JobDir(j.ID), "--token", token}, plan.wrapper...)
	if IsGateKind(j.Kind) {
		// The wrapper stores a slicing result under the checklist lock: told where the locks are, never
		// deriving it from the job dir's layout.
		argv = append(argv, "--checklist-lock-dir", m.ChecklistLockDir())
	}
	if j.Kind == KindJudge {
		// The judge's manifest-check step (F5) is decided here, at launch, from the job the daemon claimed.
		argv = append(argv, "--manifest-check")
	}
	return argv
}

// spawn starts the detached wrapper; the wrapper registers itself in wrapper.json before claude runs.
// With a scope unit the wrapper is started through `systemd-run --user --scope`, which execs it inside
// the new scope (same pid).
func (m *Manager) spawn(j *store.Job, token, unit string, plan launchPlan) (int, error) {
	dir := m.JobDir(j.ID)
	argv := m.buildWrapperArgv(j, token, plan)
	bin := plan.bin
	if bin == "" {
		bin = m.Config().claudeBin()
	}
	argv = append(append(argv, "--", bin), plan.args...)
	if unit != "" {
		argv = append(m.Config().jobScopeArgv(unit, fmt.Sprintf("agent-jobs job %s (agent %s)", j.ID, m.Agent), m.KillGrace), argv...)
	}
	cmd := exec.Command(argv[0], argv[1:]...)
	cmd.Dir = filepath.Join(dir, "work")
	cmd.Env = m.spawnEnv(unit)
	if plan.codexFullAccess {
		cmd.Env = codexFullAccessEnv(cmd.Env, dir)
	}
	if IsGateKind(j.Kind) {
		// claude loads CLAUDE.md from the --add-dir directories (the job dir) with this set, whatever
		// --setting-sources says: a gate job gets no instructions but its prompt.
		cmd.Env = slices.DeleteFunc(cmd.Env, func(kv string) bool {
			return strings.HasPrefix(kv, "CLAUDE_CODE_ADDITIONAL_DIRECTORIES_CLAUDE_MD=")
		})
	}
	// Own session => own process group, detached from the daemon: a daemon restart neither kills nor loses it.
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	if err := cmd.Start(); err != nil {
		return 0, fmt.Errorf("start wrapper: %w", err)
	}
	// Reap the wrapper if it finishes while this process is alive; otherwise it is re-parented to launchd/init.
	go func() { _ = cmd.Wait() }()
	return cmd.Process.Pid, nil
}

// alive reports whether a process exists (EPERM counts as alive).
func alive(pid int) bool {
	if pid <= 0 {
		return false
	}
	err := syscall.Kill(pid, 0)
	return err == nil || errors.Is(err, syscall.EPERM)
}

// groupExists is groupAlive for the kill paths: the kernel's word that process group pgid has a
// process (kill(-pgid, 0) not ESRCH); a variable so tests with a fake /proc can stand in for it.
var groupExists = groupAlive

func groupAlive(pgid int) bool {
	if pgid <= 0 {
		return false
	}
	err := syscall.Kill(-pgid, 0)
	return err == nil || errors.Is(err, syscall.EPERM)
}

// liveSpawnedGroup reports whether the job's process group as the daemon recorded it at the spawn
// (PGIDSpawned; never a group adopted from the job-writable wrapper.json) still has members. That
// proves past ownership only: once the group emptied (unseen, say while the daemon was down) the id may
// be a stranger's group, so nothing is signalled on it before ownership is proven again
// (endSpawnedGroup). Holding up cleanup, prune or resume on a live group is the safe side.
func liveSpawnedGroup(j *store.Job) bool {
	return j.PGIDSpawned && plausibleGroup(j.PGID) == nil && groupAlive(j.PGID)
}

// holdKind is why a job that is no longer running must not have its files touched yet.
type holdKind int

const (
	holdNone            holdKind = iota
	holdScope                    // the cgroup scope stop of its last attempt is pending
	holdAdvisor                  // advisor calls of its last attempt are not ended
	holdSpawnedGroup             // its spawned process group is alive
	holdAcceptanceGroup          // its acceptance process group is alive
)

// lifecycleHoldKind is the one rule behind "may the daemon touch this finished job's files?": cleanup,
// resume and prune all ask it, so none of them can miss a condition the others wait for. The checks
// run in the order of the constants; the first that holds is returned.
func (m *Manager) lifecycleHoldKind(j *store.Job) holdKind {
	switch {
	case j.ScopePending:
		return holdScope
	case m.advisorPending(j):
		return holdAdvisor
	case m.spawnedGroupAlive(j):
		return holdSpawnedGroup
	case m.acceptanceGroupAlive(j):
		return holdAcceptanceGroup
	}
	return holdNone
}

// lifecycleHold says why the files of a job that is no longer running must not be touched yet
// ("" = free): processes of the job may still be alive.
func (m *Manager) lifecycleHold(j *store.Job) string {
	return holdText(m.lifecycleHoldKind(j), j)
}

// holdText is the reason of a hold in words.
func holdText(k holdKind, j *store.Job) string {
	switch k {
	case holdScope:
		return "the cgroup scope of the job is not stopped yet (retried every tick)"
	case holdAdvisor:
		return "advisor calls of the job are not ended yet (retried every tick)"
	case holdSpawnedGroup:
		return fmt.Sprintf("process group %d of the job is still alive", j.PGID)
	case holdAcceptanceGroup:
		return fmt.Sprintf("acceptance process group %d of the job is still alive", j.AcceptancePGID)
	}
	return ""
}

// spawnedGroupAlive is liveSpawnedGroup for a job that is no longer running: once its group is gone
// the mark is cleared, so a later group that reuses the id never holds up its cleanup, prune or resume.
func (m *Manager) spawnedGroupAlive(j *store.Job) bool {
	if liveSpawnedGroup(j) {
		return true
	}
	if j.PGIDSpawned && finished(j.Status) {
		if err := m.Store.ClearPGIDSpawned(j.ID); err != nil {
			m.Log.Printf("job %s: forget spawned process group: %v", j.ID, err)
		} else {
			j.PGIDSpawned = false
		}
	}
	return false
}

// acceptanceGroupAlive holds lifecycle operations even if every survivor dropped the marker.
// Once a terminal attempt's group is gone, forget it before its id can be reused.
func (m *Manager) acceptanceGroupAlive(j *store.Job) bool {
	if j.AcceptancePGID == 0 || plausibleGroup(j.AcceptancePGID) != nil {
		return false
	}
	if groupExists(j.AcceptancePGID) {
		return true
	}
	if finished(j.Status) {
		if err := m.Store.ClearAcceptancePGID(j.ID, j.LaunchToken, j.AcceptancePGID); err != nil {
			m.Log.Printf("job %s: forget acceptance process group: %v", j.ID, err)
		} else {
			j.AcceptancePGID = 0
		}
	}
	return false
}

// killFn sends a signal (syscall.Kill); a variable so tests can see every kill without risking one.
var killFn = syscall.Kill

// plausibleGroup rejects a pgid that must never be signalled whatever wrapper.json says: 0 and 1
// (kill(-1) reaches every process of the user), negative values and the daemon's own group.
func plausibleGroup(pgid int) error {
	if pgid <= 1 {
		return fmt.Errorf("pgid %d is not a job's process group", pgid)
	}
	if own, err := syscall.Getpgid(0); err != nil || own == pgid {
		return fmt.Errorf("pgid %d is the daemon's own process group (or it is unknown: %v)", pgid, err)
	}
	return nil
}

// verifyGroup proves that pgid is the live wrapper's process group right before a kill.
func verifyGroup(pid, pgid int) error {
	if err := plausibleGroup(pgid); err != nil {
		return err
	}
	got, err := syscall.Getpgid(pid)
	if err != nil {
		return fmt.Errorf("wrapper pid %d: %w", pid, err)
	}
	if got != pgid {
		return fmt.Errorf("wrapper pid %d is in process group %d, not %d", pid, got, pgid)
	}
	return nil
}

// beforeTimeoutClaim runs between collect's timeout preselection and its ClaimTimeout; a variable so
// tests can interleave the wrapper's acceptance start.
var beforeTimeoutClaim = func(string) {}

// killJob ends a running job (timeout, cancel, stop): its whole scope when it has one, else (or when
// the stop fails) its wrapper's process group, then the process group of a running acceptance command
// (a group of its own, which neither a session-only job's group kill nor a dead wrapper ends). It
// returns a note for the row when a dead wrapper's group was not signalled or members survived.
// Survivors carry ReasonSurvivors: the job is not auto-continued, and while the recorded group lives
// its cleanup, prune and resume stay held up. Otherwise it returns "".
func (m *Manager) killJob(j *store.Job, pid, pgid int) (note string) {
	defer func() { note = joinGroupNotes(note, m.killAcceptance(j.ID)) }()
	if j.ScopeUnit != "" {
		err := m.stopScope(j.ID)
		if err == nil {
			return ""
		}
		m.Log.Printf("job %s: stop scope: %v; falling back to the process group", j.ID, err)
	}
	if pgid == 0 {
		return ""
	}
	if j.PGIDSpawned && pgid == j.PGID && !alive(pid) {
		// The wrapper is gone: prove current ownership before ending the recorded group.
		note := m.endSpawnedGroup(j)
		if note != "" {
			m.Log.Printf("job %s: %s", j.ID, note)
		}
		if strings.Contains(note, "not signalled:") || strings.Contains(note, ReasonSurvivors) {
			return note
		}
		return ""
	}
	if res, why := m.killGroup(j, pid, pgid); res == groupSurvived {
		if why != "" {
			why = " (" + why + ")"
		}
		return fmt.Sprintf("process group %d survived SIGKILL%s; %s", pgid, why, ReasonSurvivors)
	}
	return ""
}

// killAcceptance ends the acceptance command's process group recorded in the job row (read now: it is
// recorded after the caller's row was read). The row is written by the wrapper, not the job. While the
// group's leader is alive and leads it, the group is ended only if the leader carries this job's
// marker (killLedAcceptance). Once the leader is gone (the shell died on SIGTERM while a child that
// ignores it keeps running, and the wrapper was killed before its own grace ended the group), the
// surviving members are checked by killLeaderlessGroup. Linux pins each process with a pidfd; Darwin
// signals the group only while a live member carries the job marker (endMarkedGroupBySysctl).
func (m *Manager) killAcceptance(id string) string {
	j, err := m.Store.Get(id)
	if err != nil || j.AcceptancePGID == 0 {
		return ""
	}
	g := j.AcceptancePGID
	if err := plausibleGroup(g); err != nil {
		m.Log.Printf("job %s: refusing to kill acceptance process group %d: %v", id, g, err)
		return acceptanceGroupNote(g, groupRefused, err.Error())
	}
	res, why := m.killAcceptanceGroup(id, g)
	// Linux's leaderless path tracks marked members; their disappearance can mean marker loss.
	// Preserve its signal decisions, but never report a live group as ended.
	if (res == groupGone || res == groupEnded) && groupExists(g) {
		res, why = groupSurvived, "group still exists after termination"
	}
	return acceptanceGroupNote(g, res, why)
}

// acceptanceGroupNote uses the same refusal and survival wording as the main process group.
func acceptanceGroupNote(g int, res groupEnd, why string) string {
	switch res {
	case groupRefused:
		return fmt.Sprintf("acceptance process group %d not signalled: %s", g, why)
	case groupSurvived:
		if why != "" {
			why = " (" + why + ")"
		}
		return fmt.Sprintf("acceptance process group %d survived SIGKILL%s; %s", g, why, ReasonSurvivors)
	}
	return ""
}

func joinGroupNotes(main, acceptance string) string {
	if main == "" {
		return acceptance
	}
	if acceptance == "" {
		return main
	}
	return main + "; " + acceptance
}

// killLedAcceptance ends acceptance process group g of job id while its leader looks alive: the leader
// is pinned by a pidfd, its marker and group are checked after that, and the group is ended through
// pidfds (endLedGroup). A leader that died in between leaves a leaderless group (killLeaderlessGroup).
func (m *Manager) killLedAcceptance(id string, g int) (groupEnd, string) {
	fd, err := pidfdOpen(g)
	if errors.Is(err, unix.ESRCH) {
		return m.killLeaderlessGroup(id, g)
	}
	if err != nil {
		m.Log.Printf("job %s: refusing to kill acceptance process group %d: pidfd_open %d: %v", id, g, g, err)
		return groupRefused, fmt.Sprintf("pidfd_open %d: %v", g, err)
	}
	defer unix.Close(fd)
	if p, err := procStatFull(g); err != nil || p.state == "Z" || p.pgid != g || pidfdSend(fd, 0) != nil {
		return m.killLeaderlessGroup(id, g)
	}
	if procMarker(g) != id {
		m.Log.Printf("job %s: refusing to kill acceptance process group %d: its leader carries no marker of the job", id, g)
		return groupRefused, "its leader carries no marker of the job"
	}
	return m.endLedGroup(id, fmt.Sprintf("acceptance process group %d", g), g, fd, acceptanceMember(id, g))
}

// killLeaderlessGroup ends acceptance process group g whose leader is gone, after proving current
// ownership with the job marker (endMarkedGroup).
func (m *Manager) killLeaderlessGroup(id string, g int) (groupEnd, string) {
	return m.endMarkedGroup(id, fmt.Sprintf("acceptance process group %d", g), g, acceptanceMember(id, g))
}

// groupEnd is what endMarkedGroup did.
type groupEnd int

const (
	groupGone     groupEnd = iota // no live member was left
	groupRefused                  // ownership is not proven, or the group could not be read: nothing signalled
	groupEnded                    // every member was ended
	groupSurvived                 // members survived SIGKILL (or could not be signalled)
)

// endScope stops a scoped job's unit before its row turns terminal (a no-op for an already collected
// scope and for jobs without one). An error means the unit could still hold live processes: the stop is
// then recorded as pending (before the row turns terminal) and retried every tick (retryScopeStops).
func (m *Manager) endScope(j *store.Job) error {
	if j.ScopeUnit == "" {
		return nil
	}
	err := m.stopScope(j.ID)
	if err != nil {
		if perr := m.Store.SetScopePending(j.ID, true); perr != nil {
			m.Log.Printf("job %s: record pending scope stop: %v", j.ID, perr)
		}
	}
	return err
}

// retryScopeStops retries every pending scope stop (a stop that failed when the job ended) until the
// unit is gone; only then is the pending mark cleared.
func (m *Manager) retryScopeStops() error {
	pending, err := m.Store.ScopePending()
	if err != nil {
		return err
	}
	for _, j := range pending {
		if err := m.stopScope(j.ID); err != nil {
			m.Log.Printf("job %s: scope stop still failing (retry next tick): %v", j.ID, err)
			continue
		}
		if err := m.Store.SetScopePending(j.ID, false); err != nil {
			return err
		}
		m.Log.Printf("job %s: scope stopped on retry", j.ID)
	}
	return nil
}

// killGroup ends the wrapper's process group: SIGTERM, up to KillGrace, then SIGKILL. It refuses (and
// logs) unless pgid is plausible, is the live wrapper pid's group and that pid is shown to be this
// job's wrapper (jobWrapper), since a live pid alone proves nothing: the wrapper may have died and its
// pid and group id been reused by an unrelated group. The path is chosen by OS, never by whether /proc
// happens to be readable. On Linux the leader is pinned by a pidfd while it is checked, an unreadable
// /proc refuses, and the group is ended member by member through pidfds (endLedGroup), never by a
// numeric kill(-pgid). Elsewhere (macOS) the identity is read through sysctl (killGroupBySysctl).
func (m *Manager) killGroup(j *store.Job, pid, pgid int) (res groupEnd, why string) {
	refuse := func(why string) (groupEnd, string) {
		m.Log.Printf("job %s: refusing to kill process group %d: %s", j.ID, pgid, why)
		return groupRefused, why
	}
	if err := verifyGroup(pid, pgid); err != nil {
		return refuse(err.Error())
	}
	if runtime.GOOS != "linux" {
		return m.killGroupBySysctl(j, pid, pgid)
	}
	if !procAvailable() {
		return refuse(fmt.Sprintf("/proc (%s) is unreadable, the wrapper's identity cannot be checked", procRoot))
	}
	fd, err := pidfdOpen(pid)
	if err != nil {
		return refuse(fmt.Sprintf("pidfd_open %d: %v", pid, err))
	}
	defer unix.Close(fd)
	// Checked only now: the descriptor pins one process, so these reads are of that process (or, if it
	// died meanwhile, of a stranger, and then the liveness check below fails).
	if err := verifyGroup(pid, pgid); err != nil {
		return refuse(err.Error())
	}
	if !jobWrapper(j, m.JobDir(j.ID))(pid) {
		return refuse(fmt.Sprintf("pid %d is not proven to be the job's wrapper (a recycled pid?)", pid))
	}
	if err := pidfdSend(fd, 0); err != nil {
		return refuse(fmt.Sprintf("wrapper pid %d: %v", pid, err))
	}
	return m.endLedGroup(j.ID, fmt.Sprintf("process group %d", pgid), pgid, fd, jobGroupMember(j, pgid))
}

// heldProc is a process shown to be the job's while a pidfd held it; later signals go through fd.
// sent is the last signal it got (0: none yet).
type heldProc struct {
	pid, fd int
	sent    syscall.Signal
}

// endLedGroup ends process group g of job id (named what in the log) whose leader is held by the pidfd
// leaderFD and was shown to be the job's: SIGTERM, KillGrace, then SIGKILL, every signal through a
// pidfd and none by number. Only the process with pid g can create a group g, so while the held leader
// still exists (its pid is not free, even as a zombie) the id cannot be a stranger's group. A member is
// therefore the job's when its pidfd is open, /proc then shows it in g, and the leader still exists
// after that read; once the leader is gone a new member must pass isMember (the job's marker, its
// scope) instead, and one that does not is never signalled. A member proven once stays held by its
// descriptor and gets each later signal through it, wherever it moved. Unproven members count as
// survivors. why says what kept the group from being ended.
func (m *Manager) endLedGroup(id, what string, g, leaderFD int, isMember func(int) bool) (res groupEnd, why string) {
	var held []heldProc
	isHeld := map[int]bool{}
	defer func() {
		for _, p := range held {
			if p.fd >= 0 {
				_ = unix.Close(p.fd)
			}
		}
	}()
	leaderAlive := func() bool { return pidfdSend(leaderFD, 0) == nil }
	// heldAlive reads the stat first and confirms the descriptor after it, so the stat was of the held
	// process (a reaped pid may already belong to another).
	heldAlive := func(p heldProc) bool {
		st, err := procStatFull(p.pid)
		return pidfdSend(p.fd, 0) == nil && err == nil && st.state != "Z"
	}
	// round first holds every new member of g shown to be the job's (all of them before any signal, so
	// the leader is not yet signalled while they are proven), then sends sig to every live held process
	// that has not had it yet (a member found during the grace still gets SIGTERM, one found after the
	// SIGKILL round still gets SIGKILL). It returns how many processes of the group are left (unproven
	// ones included).
	scan := func(sig syscall.Signal) (left int, retired bool) {
		unproven := 0
		members, err := groupMembers(g)
		if err != nil {
			why = "members not checked: " + err.Error()
			m.Log.Printf("job %s: %s: %s", id, what, why)
			unproven++ // not enumerable: never taken for an ended group
		}
		for _, pid := range members {
			if isHeld[pid] {
				continue
			}
			fd, err := pidfdOpen(pid)
			if errors.Is(err, unix.ESRCH) {
				continue
			}
			if err != nil {
				why = fmt.Sprintf("pidfd_open %d: %v", pid, err)
				m.Log.Printf("job %s: %s: %s", id, what, why)
				unproven++
				continue
			}
			// Read only now that the descriptor pins the process; the leader is checked after the read.
			st, err := procStatFull(pid)
			if err != nil || st.state == "Z" || st.pgid != g {
				_ = unix.Close(fd)
				continue
			}
			if !leaderAlive() && !isMember(pid) {
				_ = unix.Close(fd)
				why = fmt.Sprintf("member %d is not proven to be the job's (leader gone, no marker of the job, or outside its scope)", pid)
				m.Log.Printf("job %s: not signalling a member of %s: %s", id, what, why)
				unproven++
				continue
			}
			held = append(held, heldProc{pid: pid, fd: fd})
			isHeld[pid] = true
		}
		left = unproven
		for i := range held {
			p := &held[i]
			if p.fd < 0 {
				continue
			}
			if !heldAlive(*p) {
				// Retire it and forget the pid: a new member that reuses it must be proven afresh.
				_ = unix.Close(p.fd)
				p.fd = -1
				delete(isHeld, p.pid)
				retired = true
				continue
			}
			left++
			if p.sent == sig {
				continue
			}
			p.sent = sig
			if err := pidfdSend(p.fd, sig); err != nil && !errors.Is(err, unix.ESRCH) {
				why = fmt.Sprintf("pidfd_send_signal %d: %v", p.pid, err)
				m.Log.Printf("job %s: %s: %s", id, what, why)
			}
		}
		return left, retired
	}
	// round is scan until a scan finds the group empty with no process retired in it and the kernel
	// then has no process in g (groupExists). A listing alone proves nothing: a member can fork a child
	// after it was listed (or after the listing passed the child's pid) and exit before it is checked,
	// two generations deep as well, so the child appears in no listing of this scan. Only kill(-g, 0)
	// failing with ESRCH shows no process is left in g; while one is, g is listed again. A group that
	// is still there after maxRescans (a missed member that keeps forking, or members not yet reaped)
	// is not taken for an ended one.
	const maxRescans = 10
	round := func(sig syscall.Signal) int {
		for range maxRescans {
			left, retired := scan(sig)
			if left > 0 {
				return left
			}
			if !retired && !groupExists(g) {
				return 0
			}
		}
		why = fmt.Sprintf("process group %d still exists though no member of it was listed (not reaped yet, or a member forking faster than the listing)", g)
		return 1
	}
	round(syscall.SIGTERM)
	deadline := time.Now().Add(m.KillGrace)
	for time.Now().Before(deadline) {
		if round(syscall.SIGTERM) == 0 {
			return groupEnded, ""
		}
		time.Sleep(100 * time.Millisecond)
	}
	round(syscall.SIGKILL)
	for i := 0; i < 20; i++ {
		if round(syscall.SIGKILL) == 0 {
			return groupEnded, ""
		}
		time.Sleep(50 * time.Millisecond)
	}
	m.Log.Printf("job %s: %s: members survived SIGKILL", id, what)
	return groupSurvived, why
}

// killGroupBySysctl is killGroup where there are no pidfds and no /proc (macOS). The wrapper's
// identity (argv `run-wrapper <jobDir> --token <the job's token>`, not a zombie, leading pgid) is read
// through sysctl (kern.procargs2) right before each group signal, and the group is signalled by number
// only while that holds: a group id is not reused while its leader lives. Without a descriptor to pin
// a process, nothing is ever signalled by pid: one checked and then reused before the kill would be
// hit. Once the wrapper is gone (it exits on SIGTERM) the group is still signalled as a whole, but only
// right after a live member of it is shown, through sysctl, to carry the job's marker (owned): a group
// id is not reused while the group has a process, and a process can join only a group of its own
// session, so a group holding a marked member is the job's. A group without one gets no signal; the
// ones still there at the deadline are reported as survivors. Residual: the marked member and every
// other one exiting, and the id going to a new group, between that read and the kill (a few syscalls).
func (m *Manager) killGroupBySysctl(j *store.Job, pid, pgid int) (res groupEnd, why string) {
	proven := func() error {
		if err := verifyGroup(pid, pgid); err != nil {
			return err
		}
		if j.ScopeUnit != "" {
			return fmt.Errorf("scope %s cannot be checked here", j.ScopeUnit)
		}
		info, err := sysctlProc(pid)
		if err != nil {
			return fmt.Errorf("wrapper pid %d: %w", pid, err)
		}
		if info.zombie || info.pgid != pgid || !wrapperArgv(j, m.JobDir(j.ID), info.argv) {
			return fmt.Errorf("pid %d is not proven to be the job's wrapper (a recycled pid?)", pid)
		}
		return nil
	}
	owned := func() error {
		werr := proven()
		if werr == nil {
			return nil
		}
		pids, err := sysctlGroup(pgid)
		if err != nil {
			return fmt.Errorf("wrapper not proven (%v), members not listed: %w", werr, err)
		}
		for _, p := range pids {
			info, err := sysctlProc(p)
			if err == nil && !info.zombie && info.pgid == pgid && envMarker(info.env) == j.ID {
				return nil
			}
		}
		return fmt.Errorf("wrapper not proven (%v) and no live member carries the job's marker", werr)
	}
	if err := proven(); err != nil {
		m.Log.Printf("job %s: refusing to kill process group %d: %v", j.ID, pgid, err)
		return groupRefused, err.Error()
	}
	_ = killFn(-pgid, syscall.SIGTERM)
	deadline := time.Now().Add(m.KillGrace)
	for time.Now().Before(deadline) {
		if !groupAlive(pgid) {
			return groupEnded, ""
		}
		time.Sleep(100 * time.Millisecond)
	}
	// SIGKILL goes to the group, again each round while it is still shown to be the job's (so a member
	// that joined since gets it too), and never once it is not.
	for i := 0; i < 20; i++ {
		if !groupAlive(pgid) {
			return groupEnded, ""
		}
		if err := owned(); err == nil {
			why = ""
			_ = killFn(-pgid, syscall.SIGKILL)
		} else {
			why = fmt.Sprintf("group not signalled: %v", err)
		}
		time.Sleep(50 * time.Millisecond)
	}
	if !groupAlive(pgid) {
		return groupEnded, ""
	}
	left, err := sysctlGroup(pgid)
	if err != nil {
		m.Log.Printf("job %s: process group %d: members survived (not listed: %v); %s", j.ID, pgid, err, why)
	} else {
		m.Log.Printf("job %s: process group %d: members survived: %v; %s", j.ID, pgid, left, why)
	}
	if why == "" {
		why = "members survived SIGKILL"
	}
	return groupSurvived, why
}

// procAvailable reports whether process identities can be read from /proc (Linux).
func procAvailable() bool {
	if runtime.GOOS != "linux" {
		return false
	}
	_, err := os.Stat(filepath.Join(procRoot, "self", "stat"))
	return err == nil
}

// jobWrapper reports whether pid is the wrapper of job j: a live (non-zombie) process whose argv is
// `run-wrapper <jobDir> --token <the job's launch token>` and, for a job run in a scope, which lives in
// that scope's cgroup.
func jobWrapper(j *store.Job, jobDir string) func(int) bool {
	return func(pid int) bool {
		if j.LaunchToken == "" {
			return false
		}
		if p, err := procStatFull(pid); err != nil || p.state == "Z" {
			return false
		}
		argv, err := procCmdline(pid)
		if err != nil || !wrapperArgv(j, jobDir, argv) {
			return false
		}
		if j.ScopeUnit == "" {
			return true
		}
		b, err := os.ReadFile(filepath.Join(procRoot, strconv.Itoa(pid), "cgroup"))
		return err == nil && jobScopeIn(string(b)) == j.ScopeUnit
	}
}

// wrapperArgv reports whether argv is that of job j's wrapper: `run-wrapper <jobDir> --token <the
// job's launch token>`.
func wrapperArgv(j *store.Job, jobDir string, argv []string) bool {
	if j.LaunchToken == "" || !IsWrapperCmdline(argv) {
		return false
	}
	i := slices.Index(argv, "run-wrapper")
	return i >= 0 && len(argv) >= i+4 && argv[i+1] == jobDir && argv[i+3] == j.LaunchToken
}

// endOrphanedGroup ends what is left of a job whose wrapper died without trusted completion: its
// process group as recorded at the spawn (liveSpawnedGroup; a group adopted from wrapper.json is never
// signalled here) and its acceptance command. It returns a note for the row, "" when no group was left.
func (m *Manager) endOrphanedGroup(j *store.Job) (note string) {
	defer func() { note = joinGroupNotes(note, m.killAcceptance(j.ID)) }()
	if !liveSpawnedGroup(j) {
		return ""
	}
	m.Log.Printf("job %s: wrapper died, its process group %d is still alive; ending it", j.ID, j.PGID)
	return m.endSpawnedGroup(j)
}

// endSpawnedGroup ends the group recorded at the job's spawn once its wrapper is gone: on Linux, each
// member must be proven and pinned; on Darwin, a live marked member must prove ownership before each
// group signal (endMarkedGroup). The id alone proves nothing once the group may have emptied and
// the id been reused. It fails closed (nothing signalled)
// and returns a note for the row, "" when no member was left.
func (m *Manager) endSpawnedGroup(j *store.Job) string {
	g := j.PGID
	if err := plausibleGroup(g); err != nil {
		return fmt.Sprintf("leftover process group %d not signalled: %v", g, err)
	}
	res, why := m.endMarkedGroup(j.ID, fmt.Sprintf("process group %d", g), g, jobGroupMember(j, g))
	switch res {
	case groupRefused:
		return fmt.Sprintf("leftover process group %d not signalled: %s", g, why)
	case groupSurvived:
		if why != "" {
			why = " (" + why + ")"
		}
		return fmt.Sprintf("leftover process group %d survived SIGKILL%s; %s", g, why, ReasonSurvivors)
	case groupEnded:
		return fmt.Sprintf("leftover process group %d killed", g)
	}
	return ""
}

func readExitCode(dir string) (int, bool) {
	b, err := os.ReadFile(filepath.Join(dir, "exit_code"))
	if err != nil {
		return 0, false
	}
	var code int
	if _, err := fmt.Sscan(strings.TrimSpace(string(b)), &code); err != nil {
		return 0, false
	}
	return code, true
}

// adopt fills in the pid of a claimed job from wrapper.json. It returns false when the job
// must be skipped this tick (wrapper not registered yet) or was failed (never registered).
func (m *Manager) adopt(j *store.Job, now time.Time) bool {
	// Same lock as the wrapper's admission: it either registered already or will see the failed row.
	unlock, err := lockAdmitIfExists(m.JobDir(j.ID))
	if err != nil {
		m.Log.Printf("job %s: %s", j.ID, RedactText(err.Error()))
		return false
	}
	defer unlock()
	w, err := ReadWrapperInfo(m.JobDir(j.ID))
	if err == nil && w.Token == j.LaunchToken {
		// wrapper.json lies in the job dir, which the job can write: never adopt an implausible group.
		// A live wrapper must really lead it; a dead one is only collected, never signalled (killGroup re-checks).
		if gerr := plausibleGroup(w.PGID); gerr != nil || (alive(w.PID) && verifyGroup(w.PID, w.PGID) != nil) {
			m.Log.Printf("job %s: refusing to adopt wrapper.json pid=%d pgid=%d: %v", j.ID, w.PID, w.PGID,
				errors.Join(gerr, verifyGroup(w.PID, w.PGID)))
			return false
		}
		if err := m.Store.SetPID(j.ID, j.LaunchToken, w.PID, w.PGID); err != nil {
			m.Log.Printf("job %s: adopt pid %d: %v", j.ID, w.PID, err)
			return false
		}
		j.PID, j.PGID = w.PID, w.PGID
		m.Log.Printf("job %s: adopted wrapper pid=%d", j.ID, w.PID)
		return true
	}
	if j.StartedAt != nil && now.Sub(*j.StartedAt) > LaunchGrace {
		m.finish(j, store.StatusFailed, StreamResult{}, false, 0,
			"launch interrupted: the wrapper never registered (no valid wrapper.json); work dir kept", now)
	}
	return false
}

func (m *Manager) collect() error {
	running, err := m.Store.ListByStatus(store.StatusRunning)
	if err != nil {
		return err
	}
	m.finishPendingRequeues()
	now := m.Now()
	for _, j := range running {
		if j.PID == 0 && !m.adopt(j, now) {
			continue
		}
		dir := m.JobDir(j.ID)
		dur := attemptSeconds(j, now)
		// Use token-bound completion when available. The exit_code file is diagnostic.
		if code, ok := m.completedCode(j); ok {
			m.collectExited(j, code, dur, now)
			continue
		}
		if j.ScopeUnit != "" && !alive(j.PID) {
			// A dead wrapper can leave its counter in a scope held alive by descendants.
			if limit := exitedWrapperProcessLimit(j.PID, j.ScopeUnit); limit != nil {
				res, killed := m.killedResult(j)
				if res.Completed {
					m.collectExited(j, res.ExitCode, dur, now)
				} else {
					res.ProcessLimit = limit
					m.finish(j, store.StatusFailed, res, killed, dur, "", now)
				}
				continue
			}
		}
		if j.StartedAt != nil && now.After(jobDeadline(j)) {
			// Time the job spent waiting for the gate lock is not its own (#208): credit it first.
			m.creditGateWait(j, now)
		}
		if j.StartedAt != nil && now.After(jobDeadline(j)) {
			// j was read at the start of the tick: the wrapper may have started the acceptance command
			// since. The decision is a conditional update against the row as it is now; it also closes
			// the start of an acceptance command from here on.
			beforeTimeoutClaim(j.ID)
			var claimed bool
			err := m.closingAdmission(j, func() (err error) {
				claimed, err = m.Store.ClaimTimeout(j.ID, j.LaunchToken, now)
				return err
			})
			if err != nil {
				m.Log.Printf("job %s: claim timeout: %v", j.ID, err)
				continue
			}
			if !claimed {
				continue // the acceptance command started meanwhile: its deadline counts from the next tick
			}
			// Read before the kill: the waits of dead processes drop out (#208).
			gateWait := m.GateWaitOf(j)
			survivors := m.killJob(j, j.PID, j.PGID)
			res, killed := m.killedResult(j)
			if !killed {
				// The wrapper recorded completion since the check above: the attempt ended by itself, so its
				// own verdict is recorded (and auto-continued only as such), not a timeout.
				if code, ok := m.completedCode(j); ok {
					m.collectExited(j, code, dur, now)
					continue
				}
			}
			if reason := launchNeverReached(res); reason != "" && survivors == "" {
				// Killed at the deadline of its prepare phase: the runner never started.
				m.finishLostLaunch(j, res, dur, reason+"; ended at the deadline of the prepare phase", now)
				continue
			}
			if j.Runner != store.RunnerCodex {
				m.writeStopReport(j, dir, stopTimeout, res.Turns)
			}
			msg := fmt.Sprintf("timeout after %d minutes", j.TimeoutMinutes)
			if gateWait != nil && gateWait.Waiting {
				msg += fmt.Sprintf("; %s (this attempt waited %ds for the gate lock, deadline moved by %ds)",
					gateWait.Note, gateWait.WaitedSec, j.GateWaitSec)
			}
			if survivors != "" {
				msg += "; " + survivors
			}
			if st, got, ok := m.finish(j, store.StatusTimeout, res, killed, dur, msg, now); ok && st == store.StatusTimeout && got == msg {
				m.autoContinue(j.ID, stopTimeout)
			}
			continue
		}
		if !alive(j.PID) {
			// Re-check: the wrapper may have recorded completion right before exiting.
			if code, ok := m.completedCode(j); ok {
				m.collectExited(j, code, dur, now)
				continue
			}
			// Nothing of the job may outlive the row: claude would spend on, write the worktree that
			// cleanup removes, and race a resume in the same session.
			msg := "wrapper died without trusted completion (see stderr.log)"
			note := m.endOrphanedGroup(j)
			if note != "" {
				msg += "; " + note
			}
			res, killed := m.killedResult(j)
			if reason := launchNeverReached(res); reason != "" && note == "" {
				m.finishLostLaunch(j, res, dur, reason, now) // its wrapper died in the prepare phase
				continue
			}
			m.finish(j, store.StatusFailed, res, killed, dur, msg, now)
		}
	}
	return nil
}

// collectExited finishes an attempt whose wrapper recorded trusted completion. An attempt stopped at its turn
// limit gets a stop report when it wrote none and is then continued once (autoContinue); so is an attempt
// that ended its turn without a report (midTaskEnd, #126).
func (m *Manager) collectExited(j *store.Job, code, dur int, now time.Time) {
	dir := m.JobDir(j.ID)
	res := m.endedResult(j)
	if !res.Completed {
		return
	}
	code = res.ExitCode
	status, msg := m.verdict(j, code, res, dir)
	if status == store.StatusFailed && (res.ProcessLimit != nil || res.ProcessLimitHit) {
		m.finish(j, status, res, false, dur, msg, now)
		return
	}
	if said := notLoggedIn(j, res); said != "" && status == store.StatusFailed {
		m.finishNoLogin(j, res, dur, said, now)
		return
	}
	if reason := launchNeverReached(res); reason != "" && status == store.StatusFailed {
		m.finishLostLaunch(j, res, dur, reason, now)
		return
	}
	// Written after the verdict: the stop report must never make the attempt count as reported.
	turnLimit := turnLimitStop(j, res) && status == store.StatusFailed
	if turnLimit {
		m.writeStopReport(j, dir, stopTurnLimit, res.Turns)
	}
	why := ""
	switch {
	case turnLimit:
		why = stopTurnLimit
	case midTaskEnd(j, status, msg, res):
		why = stopMidTask
	}
	// Continued only when finish recorded the verdict as it was (not a failed scope stop or skill-link check).
	if st, got, ok := m.finish(j, status, res, false, dur, msg, now); why != "" && ok && st == status && got == msg {
		m.autoContinue(j.ID, why)
	}
}

// midTaskEnd reports whether a claude attempt failed only because it ended its turn without a report: a
// final message without a Summary section (NoteNoSummary) or a clean result with an empty final message
// and no report file (reasonNoReport). Runner failures (an error or non-success result, a non-zero
// exit) are not, nor are gate jobs: their stored result is what they deliver, and their input is the
// daemon's (job_resume refuses them too).
func midTaskEnd(j *store.Job, status, msg string, res StreamResult) bool {
	if status != store.StatusFailed || IsGateKind(j.Kind) {
		return false
	}
	return OffContractNote(msg) == NoteNoSummary ||
		(msg == reasonNoReport && res.Found && !res.IsError && res.Subtype == "success")
}

// killedResult reads the latest trusted progress snapshot. A result already observed by the wrapper
// keeps its usage, while any attempt without completion still has unknown final cost.
func (m *Manager) killedResult(j *store.Job) (res StreamResult, killed bool) {
	res = m.endedResult(j)
	return res, !res.Completed
}

// completedCode distinguishes progress snapshots from a fully completed wrapper attempt.
func (m *Manager) completedCode(j *store.Job) (int, bool) {
	res := m.endedResult(j)
	return res.ExitCode, res.Completed
}

// endedResult reads only the wrapper's DB record for this launch, for either runner. A missing
// record (including attempts run by an older wrapper) is no trusted result; stream.jsonl is diagnostic.
func (m *Manager) endedResult(j *store.Job) StreamResult {
	raw, ok, err := m.Store.WrapperResult(j.ID, j.LaunchToken)
	if err != nil {
		m.Log.Printf("job %s: read the wrapper's result: %v", j.ID, err)
	}
	if !ok {
		return StreamResult{Runner: j.Runner}
	}
	var res StreamResult
	if err := json.Unmarshal([]byte(raw), &res); err != nil {
		m.Log.Printf("job %s: the wrapper's result is unreadable: %v", j.ID, err)
		return StreamResult{Runner: j.Runner}
	}
	res.Runner = j.Runner // runner identity belongs to the daemon's job row
	if j.Runner == store.RunnerCodex {
		res.CodexRepo = j.RepoPath != "" // so does the repo, as the wrapper read it (codexRepoJob)
	}
	return res
}

// finish ends a running attempt; killed marks one ended by a kill (see killedResult). A timed-out or
// failed attempt can be resumed, so what it left outside its process group is swept first. It returns
// the status and message recorded (a failed scope stop or skill-link check changes them; ok is false
// when the row was not finished).
func (m *Manager) finish(j *store.Job, status string, res StreamResult, killed bool, dur int, msg string, now time.Time) (string, string, bool) {
	m.noteFallback(j)
	m.noteCodexThread(j, res)
	delivered := slices.Clone(j.SkillsDelivered)
	m.removeSkills(j)
	// Whatever ended the job, nothing of it may outlive the row turning terminal.
	if err := m.endScope(j); err != nil {
		// Fail closed: the job is over for the daemon, but it must not count as a clean finish.
		m.Log.Printf("job %s: %s", j.ID, RedactText(err.Error()))
		status, msg = scopeStopFailed(status, msg, err)
	} else if err := m.checkSkillLinks(j, delivered); err != nil {
		// Checked once nothing of the job runs any more.
		m.Log.Printf("job %s: %s", j.ID, RedactText(err.Error()))
		if status == store.StatusTimeout {
			msg = RedactPrintable(msg+"; "+err.Error(), 300)
		} else {
			status, msg = store.StatusFailed, RedactPrintable(err.Error(), 300)
		}
	}
	// The job-done note is worked out here, once, with the work tree quiet (nothing of the job runs any
	// more) and before the row turns terminal, so that no delivery can build the line without it. The
	// line only reads the stored value (uiEvidenceNote).
	m.recordUINote(j, status)
	unknown, estimate := m.attemptCost(j, res, killed)
	// Admission is closed for the transition: the running advisor calls end first, and one that cannot be
	// ended (kept registered, retried every tick) keeps the attempt from counting as a clean finish.
	if err := m.closingAdmission(j, func() error {
		if note := m.endAdvisorsHeld(j.ID); note != "" {
			status, msg = advisorsNotEnded(status, msg, note)
		}
		if note := processLimitNote(status, res); note != "" {
			if msg == "" {
				msg = note
			} else {
				msg = note + "; " + msg
			}
		}
		// Before the row turns terminal, so that no job-done line is built without it.
		if err := m.Store.SetCommitSkipped(j.ID, j.LaunchToken, res.CommitSkipped); err != nil {
			return fmt.Errorf("record the skipped commit: %w", err)
		}
		return m.Store.FinishAttempt(j.ID, j.LaunchToken, status, res.Turns, res.CostUSD, unknown, estimate, dur, msg, now)
	}); err != nil {
		m.Log.Printf("job %s: finish %s: %v", j.ID, status, err)
		return status, msg, false
	}
	// A crew job's advisor calls run in sessions of their own, outside the wrapper's session sweep: what
	// they left outside their group is swept after any finish, a successful one too (issue #190).
	if status == store.StatusTimeout || status == store.StatusFailed || j.Crew.HasAdvisor() {
		m.noteSweep(j.ID, m.sweepEscaped(j.ID))
	}
	m.noteReviewChanges(j)
	m.recordAttemptEnd(j)
	m.Log.Printf("job %s %s (%s)", j.ID, status, RedactText(msg)) // msg can carry the job's own text
	m.settled(j.ID)
	return status, msg, true
}

// scopeStopFailed is the status and message of an attempt whose scope could not be stopped: a timeout
// stays a timeout, anything else fails. The message (the job's own text, the error) is redacted
// before it is cut.
func scopeStopFailed(status, msg string, err error) (string, string) {
	note := ReasonSurvivors + " (scope not stopped, retried every tick: " + err.Error() + ")"
	if status == store.StatusTimeout {
		return status, RedactPrintable(msg+"; "+note, 300)
	}
	return store.StatusFailed, RedactPrintable(note, 300)
}

// noteSweep appends the sweep's note (if any) to a job that is no longer running.
func (m *Manager) noteSweep(id, note string) {
	if note == "" {
		return
	}
	m.Log.Printf("job %s: %s", id, RedactText(note)) // command lines of processes the job left
	if err := m.Store.AppendError(id, note); err != nil {
		m.Log.Printf("job %s: record note: %v", id, err)
	}
}

// attemptCost is whether a finished attempt's cost is unknown (killed, or claude ran but no result event
// came; for an openrouter job, also a request without its final usage) and, for a claude attempt, the
// list-price estimate of its trusted token usage (#127; nil = none). The caller writes both with the
// attempt's terminal status in one update (Store.FinishAttempt).
func (m *Manager) attemptCost(j *store.Job, res StreamResult, killed bool) (bool, *float64) {
	if res.uncharged {
		return false, nil
	}
	// Codex reports no price: a codex attempt's cost is always unknown.
	unknown := killed || j.Runner == store.RunnerCodex || (!res.Found && j.LaunchToken != "")
	if IsOpenRouterJob(j) {
		// The wrapper's proxy saw every request of a completed attempt (also one that failed before claude
		// started: $0); a killed one may have had requests in flight, and a request that ended without its
		// final usage counts at its reservation, not at a known figure.
		unknown = killed || !res.Completed || res.ProviderCostUncertain
	}
	if !unknown || j.Runner == store.RunnerCodex {
		return unknown, nil
	}
	// A claude attempt has a budget the limits would otherwise count whole (#127): its trusted token
	// usage so far, at list prices, is recorded as an estimate instead.
	if est, ok := m.estimateTokenCost(j.Model, res.Tokens, res.TokensInvalid); ok {
		return true, &est
	}
	return true, nil
}

// recordAttemptEnd records, for a finished attempt, the digest of its session transcript (checked
// before the session is resumed). Call it after the sweep: nothing of the job may change the transcript
// after the digest.
func (m *Manager) recordAttemptEnd(j *store.Job) {
	digest := ""
	if p := m.transcriptPath(j); p != "" {
		d, err := sessionDigest(p, j.SessionID)
		if err != nil {
			m.Log.Printf("job %s: session digest: %v", j.ID, err)
		}
		digest = d
	}
	if err := m.Store.SetSessionDigest(j.ID, digest); err != nil {
		m.Log.Printf("job %s: record session digest: %v", j.ID, err)
	}
}

// sweepEscaped ends what a stopped, cancelled, timed-out or failed job left outside its process group (a process that
// called setpgid, found by the job marker or the job's session, as doctor procs --kill does) and
// returns a note for the job: what was killed, what was left running (a process leading its own
// session may host other work and is never killed), or that it could not be checked.
func (m *Manager) sweepEscaped(id string) string {
	rep, err := m.doctorProcs(true, id)
	if err != nil {
		return "processes outside the job's process group not checked: " + err.Error()
	}
	if !rep.Supported {
		return "processes outside the job's process group not checked (needs Linux /proc)"
	}
	var notes, left []string
	if rep.Killed > 0 {
		notes = append(notes, fmt.Sprintf("%d process(es) outside the job's process group killed", rep.Killed))
	}
	for _, g := range rep.Ghosts {
		if g.Killed {
			continue
		}
		why := "leads its own session, never killed"
		if g.Kind == GhostSuspect {
			why = "runs a binary from the job's temp dir, never killed"
		}
		if g.KillError != "" {
			why = g.KillError
		}
		// The job chose its command line, and this note goes into the job's error (see spellsNote).
		cmd := RedactPrintable(g.Cmdline, 80)
		if spellsNote(cmd) {
			cmd = "[command line spells a note of agent-jobs, left out]"
		}
		left = append(left, fmt.Sprintf("pid %d %s (%s)", g.PID, cmd, why))
	}
	if len(left) > 0 {
		notes = append(notes, "left running: "+strings.Join(left, ", ")+"; see doctor procs")
	}
	return strings.Join(notes, "; ")
}

// killRunning ends a running job (cancel, stop): its whole scope when it has one, else its wrapper's
// process group (SIGTERM, KillGrace, SIGKILL). Callers hold the lifecycle lock and the job's admit lock.
// It returns killJob's note on survivors ("" when none).
func (m *Manager) killRunning(j *store.Job) string {
	pid, pgid := j.PID, j.PGID
	if pgid == 0 { // claimed, pid not recorded: the wrapper may still have registered
		if w, err := ReadWrapperInfo(m.JobDir(j.ID)); err == nil && w.Token == j.LaunchToken {
			pid, pgid = w.PID, w.PGID
		}
	}
	return m.killJob(j, pid, pgid)
}

// Verdict maps the wrapper's exit code and stream result to a terminal status.
// exit 0 without a report is a failure; so is a codex exit 0 whose stream has no terminal turn.completed.
// A trusted incomplete sweep fails the job whatever the runner's exit was.
func Verdict(code int, res StreamResult, dir string) (string, string) {
	if res.SweepFailure != "" {
		return store.StatusFailed, res.SweepFailure
	}
	if res.PrepareFailure != "" {
		return store.StatusFailed, res.PrepareFailure
	}
	if res.ProviderFailure != "" {
		return store.StatusFailed, res.ProviderFailure
	}
	if res.CodexStop != "" {
		// The wrapper ended codex itself: its exit code says nothing.
		return store.StatusFailed, res.CodexStop
	}
	// A natural failed exit retains its diagnostic reason; idle closure uses its trusted provenance.
	if code != 0 && res.IdleReason == "" {
		return store.StatusFailed, fmt.Sprintf("%s exited with code %d", res.program(), code)
	}
	// Runner-specific terminal validation always precedes idle-close handling.
	if res.Runner == store.RunnerCodex {
		if reason := codexStreamFailure(res); reason != "" {
			return store.StatusFailed, reason
		}
	} else if !res.Found {
		return store.StatusFailed, "claude ended without a trusted result"
	}
	reported := res.ReportPresent
	if !res.Completed {
		reported = hasReport(dir)
	} // standalone verdict callers
	if res.IdleReason != "" {
		if code != 0 || res.IsError || res.Subtype != "success" || !reported {
			return store.StatusFailed, res.IdleReason
		}
		return store.StatusSucceeded, res.IdleReason
	}
	if res.IsError {
		return store.StatusFailed, res.program() + " result is an error: " + res.Subtype
	}
	if !reported {
		return store.StatusFailed, reasonNoReport
	}
	if res.Runner != store.RunnerCodex && res.Subtype != "success" {
		return store.StatusFailed, res.program() + " result is an error: " + res.Subtype
	}
	return store.StatusSucceeded, ""
}

// reasonNoReport is Verdict's reason for a clean exit that left no report.
const reasonNoReport = "exit 0 without a report"

func hasReport(dir string) bool {
	b, err := os.ReadFile(filepath.Join(dir, "report.md"))
	return err == nil && strings.TrimSpace(string(b)) != ""
}

// Cancel stops a queued or running job, or gives up a stopped one (its work dir is then cleaned up
// like any finished job's). Final statuses cannot be cancelled.
func (m *Manager) Cancel(id string) error {
	unlock, err := m.lock()
	if err != nil {
		return err
	}
	defer unlock()
	j, err := m.Store.Get(id)
	if err != nil {
		return err
	}
	// Same lock as the wrapper's admission: a wrapper registered before this point is killed below,
	// one that comes later sees the cancelled row and does not start claude.
	unlockAdmit, err := lockAdmitIfExists(m.JobDir(id))
	if err != nil {
		return err
	}
	defer unlockAdmit()
	survivors := ""
	switch j.Status {
	case store.StatusQueued:
	case store.StatusStopped:
		// Nothing runs; keep the turns, cost and duration recorded at the stop.
		if err := m.Store.Finish(id, "", store.StatusCancelled, j.Turns, j.CostUSD, j.DurationSec, "cancelled after stop", m.Now()); err != nil {
			return err
		}
		m.settled(id) // the job's stats row turns from stopped into cancelled
		return nil
	case store.StatusRunning:
		survivors = m.killRunning(j)
		m.removeSkills(j)
	default:
		return fmt.Errorf("job %s is %s: %w", id, j.Status, store.ErrImmutable)
	}
	now := m.Now()
	if j.Status == store.StatusQueued {
		// Never ran: stream.jsonl, if any, is the previous attempt's, already in the attempts table.
		if err := m.Store.Finish(id, "", store.StatusCancelled, 0, 0, 0, "cancelled", now); err != nil {
			return err
		}
		m.settled(id)
		return nil
	}
	dur := attemptSeconds(j, now)
	// Like a stop: a killed attempt's result event, if any, was written by the job, not by claude.
	res, killed := m.killedResult(j)
	msg := "cancelled"
	if survivors != "" {
		msg = RedactPrintable(msg+"; "+survivors, 300)
	}
	if err := m.endScope(j); err != nil {
		m.Log.Printf("job %s: %s", id, RedactText(err.Error()))
		msg = RedactPrintable(msg+"; "+ReasonSurvivors+" (scope not stopped, retried every tick: "+err.Error()+")", 300)
	}
	// Admission is closed for the transition; the running advisor calls end first (finish).
	if err := m.closingAdmission(j, func() error {
		if note := m.endAdvisorsHeld(id); note != "" {
			_, msg = advisorsNotEnded(store.StatusCancelled, msg, note)
		}
		return m.Store.FinishAttempt(id, "", store.StatusCancelled, res.Turns, res.CostUSD, killed, nil, dur, msg, now)
	}); err != nil {
		return err
	}
	m.noteSweep(id, m.sweepEscaped(id))
	m.settled(id)
	return nil
}
