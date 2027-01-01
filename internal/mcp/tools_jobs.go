package mcp

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	sdk "github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/qwwiwi/agent-jobs/internal/jobs"
	"github.com/qwwiwi/agent-jobs/internal/store"
)

// Job list limits.
const (
	DefaultListLimit = 20
	MaxListLimit     = 200
)

// MaxReportBytes caps the report returned by job_result; the full file stays in the job dir.
const MaxReportBytes = 256 << 10

// job_result detail levels and the default caps of the text it returns (issue #167).
const (
	DetailSummary = "summary"
	DetailFull    = "full"
	// SummaryFieldBytes caps each of not_done, summary and forks of the summary view.
	SummaryFieldBytes = 8 << 10
	// SectionsBytes caps the report text of a sections request.
	SectionsBytes = 32 << 10
)

// artifactFiles are the files job_result points at when they exist (what the job changed). They are
// only listed (lstat, regular files only), never read; report.md is the one file read (ReadJobReport).
var artifactFiles = []string{"report.md", "diffstat.txt", "commits.patch", "staged.patch", "uncommitted.patch",
	"untracked.tar", "stream.jsonl", "stderr.log", jobs.PrepareLog, jobs.AcceptanceLog}

// JobView is one job row as the tools return it.
type JobView struct {
	ID         string `json:"id"`
	Title      string `json:"title"`
	Kind       string `json:"kind"`
	Status     string `json:"status"`
	Model      string `json:"model"`
	Complexity string `json:"complexity,omitempty"`
	Runner     string `json:"runner"`
	// Provider is who serves the model: anthropic (the subscription), openai (codex) or openrouter
	// (billing api: real money, issue #136).
	Provider string `json:"provider"`
	// ReasoningEffort is the job's reasoning effort (codex model_reasoning_effort or claude --effort);
	// empty for a claude job from before it was recorded.
	ReasoningEffort string  `json:"reasoning_effort,omitempty"`
	Billing         string  `json:"billing"`
	MaxTurns        int     `json:"max_turns"`
	MaxBudgetUSD    float64 `json:"max_budget_usd"`
	TimeoutMinutes  int     `json:"timeout_minutes"`
	Turns           int     `json:"turns"`
	CostUSD         float64 `json:"cost_usd"`
	// CostUnknown: the cost was never reported (a codex job, a killed attempt); cost_usd is not a cost then.
	CostUnknown bool `json:"cost_unknown"`
	// CostEstimateUSD is the current attempt's estimated cost when it was not reported (a stopped or
	// killed claude attempt): its token usage at list prices, what job_resume's limits count (#127).
	CostEstimateUSD *float64 `json:"cost_estimate_usd,omitempty"`
	// Limits is "n/a (codex)" for a codex job: max_turns and max_budget_usd (0) do not apply, the
	// timeout is the only limit.
	Limits      string `json:"limits,omitempty"`
	DurationSec int    `json:"duration_sec"`
	RepoPath    string `json:"repo_path,omitempty"`
	BaseCommit  string `json:"base_commit,omitempty"`
	CreatedAt   string `json:"created_at"`
	StartedAt   string `json:"started_at,omitempty"`
	FinishedAt  string `json:"finished_at,omitempty"`
	NotifiedAt  string `json:"notified_at,omitempty"`
	CleanedAt   string `json:"cleaned_at,omitempty"`
	OwnerWaits  bool   `json:"owner_waits"`
	ResumedFrom string `json:"resumed_from,omitempty"`
	ScheduleID  string `json:"schedule_id,omitempty"`
	Error       string `json:"error,omitempty"`
	// CommitSkipped is why the wrapper did not commit a codex write job's changes; it holds file names the
	// job chose.
	CommitSkipped string `json:"commit_skipped,omitempty"`
	JobDir        string `json:"job_dir"`
	SessionID     string `json:"session_id,omitempty"`
	Attempt       int    `json:"attempt"`
	RunMode       string `json:"run_mode,omitempty"`
	// SizeWarning (job_start only): the brief names many files or has many "## " headings, so it may
	// be more than one job.
	SizeWarning string `json:"size_warning,omitempty"`
	// SameRepoJobs (job_start only): the other queued or running jobs on the same repository, an
	// advisory (the job is queued anyway).
	SameRepoJobs string             `json:"same_repo_jobs,omitempty"`
	Paths        []string           `json:"paths,omitempty"`
	OnOverlap    string             `json:"on_overlap,omitempty"`
	Overlap      []store.JobOverlap `json:"overlap,omitempty"`
	WaitFor      []string           `json:"wait_for,omitempty"`
	Parent       string             `json:"parent,omitempty"`
	ParentBase   string             `json:"parent_base,omitempty"`
	// Review is the review job a fix job was started from; ReviewBlocking its blocking finding IDs;
	// ControlReview whether a control review is chained, ControlJob the one queued, ControlNote why none.
	Review         string   `json:"review,omitempty"`
	ReviewBlocking []string `json:"review_blocking,omitempty"`
	ControlReview  bool     `json:"control_review,omitempty"`
	ControlJob     string   `json:"control_job,omitempty"`
	ControlNote    string   `json:"control_note,omitempty"`
	// Design and LoopOverride are the fix-loop cap bypass the job was started with (v0.8.2 G05).
	Design       string `json:"design,omitempty"`
	LoopOverride string `json:"loop_override,omitempty"`
	// BaseBranch is the branch the job's commits are checked against at notify (merge check).
	BaseBranch      string `json:"base_branch,omitempty"`
	RequestedBranch string `json:"requested_branch,omitempty"`
	Branch          string `json:"branch,omitempty"`
	BranchNote      string `json:"branch_note,omitempty"`
	// MergeNote is that check, made when the job-done line was sent.
	MergeNote string `json:"merge_note,omitempty"`
	// Warnings (job_start only): this MCP server runs an older binary than the one installed, a changed
	// config.json did not load, the daemon runs another version, or the Codex brief conflicts with its sandbox.
	Warnings []string `json:"warnings,omitempty"`
	// Notes (judge_start only): information that needs no action, such as the judge sharing a coder's
	// model family (owner decision 2026-10-26: the family does not fail release_check).
	Notes []string `json:"notes,omitempty"`
	// ResumeBudget (job_stop only): the cost the job's attempts count against the budget ceiling and
	// what is left for job_resume, or "resume impossible: …" with what to do instead (issue #85).
	ResumeBudget string `json:"resume_budget,omitempty"`
	// CodexJobsToday (job_start of a codex job only): codex jobs of this agent in the last 24 hours
	// against the daily cap, "n/limit".
	CodexJobsToday string `json:"codex_jobs_today,omitempty"`
	// OpenRouterSpentToday (job_start of an openrouter job only): what this agent's openrouter jobs of the
	// last 24 hours spent or may still spend (this one included, at its budget) against the daily cap.
	OpenRouterSpentToday string `json:"openrouter_spent_today,omitempty"`
	// Containment: "scope <unit>" (", stop pending" while a failed stop is retried) or "session only"
	// (the weaker fallback); empty before launch.
	Containment string `json:"containment,omitempty"`
	// CodexSandbox (codex jobs) is the `codex exec --sandbox` value of the job's latest launch as the
	// daemon recorded it (read-only, workspace-write, danger-full-access under codex_sandbox
	// worktree-full-access); empty before launch.
	CodexSandbox string `json:"codex_sandbox,omitempty"`
	// Prepare is the repository's prepare step (config prepare) as the job's wrapper ran it before the
	// runner: command, dir, exit, timed_out, duration_sec, failure; output in <job_dir>/prepare.log.
	// Omitted when no prepare step ran (none configured, or not started yet).
	Prepare *jobs.PrepareResult `json:"prepare,omitempty"`
	// AcceptanceCmd is the command the job must pass after claude exits 0 (empty = none).
	AcceptanceCmd  string                     `json:"acceptance_cmd,omitempty"`
	AffectedChecks *jobs.AffectedChecksResult `json:"affected_checks,omitempty"`
	// Skills are the catalog skills selected at job_start; SkillsDelivered those linked into the work
	// dir for the current attempt; SkillsNote why a selected one was not (repository wins, codex).
	Skills          []string `json:"skills,omitempty"`
	SkillsDelivered []string `json:"skills_delivered,omitempty"`
	SkillsNote      string   `json:"skills_note,omitempty"`
	// Outcome is what the orchestrator recorded with job_outcome ("" = none yet).
	Outcome     string `json:"outcome,omitempty"`
	OutcomeNote string `json:"outcome_note,omitempty"`
	// Covers are the checklist requirement IDs the job works on (Wave F, F4); its report must carry a
	// "### Requirements" block in Findings / Changes.
	Covers []string `json:"covers,omitempty"`
	// Size is the size given at job_start (small, large; omitted when none was given; Wave F, F9 (a)).
	Size string `json:"size,omitempty"`
	// Milestone and Task are the milestone task the job works on (omitted for none).
	Milestone int64  `json:"milestone,omitempty"`
	Task      string `json:"task,omitempty"`
	// Waiting explains queued job dependencies, a parent stack, milestone dependencies/slots, the start
	// gate ("start gate: available memory ... is below start_min_free_mb ...; waiting since ...") and what
	// a requeued job's last attempt left that is still being ended.
	Waiting string `json:"waiting,omitempty"`
	// GateWait (running jobs, #208): the job's gates or acceptance step wait for the box-wide gate lock
	// ("waiting for gate lock, untrusted holder line: <holder>"), and how long this attempt waited so far; its deadline
	// moves by that wait.
	GateWait *jobs.GateWaitView `json:"gate_wait,omitempty"`
	// Sources are the origins of read-only file copies (or legacy repository clones).
	Sources []string `json:"sources,omitempty"`
	// Docs are the provider-documentation URLs the daemon fetches into sources/ (v0.8.2 G08).
	Docs []string `json:"docs,omitempty"`
	// Crew (crew jobs only, issue #169): the advisor setup, its calls as a timeline and the cost split
	// main / advisor; CrewError says why it could not be read.
	Crew      *jobs.CrewView `json:"crew,omitempty"`
	CrewError string         `json:"crew_error,omitempty"`
	// Plugins are the Claude Code plugins (config job_plugins) loaded into the job's latest launch, with
	// their version; PluginWarnings those that could not be loaded.
	Plugins        []jobs.PluginView `json:"plugins,omitempty"`
	PluginWarnings []string          `json:"plugin_warnings,omitempty"`
}

func fmtTS(t *time.Time) string {
	if t == nil {
		return ""
	}
	return t.UTC().Format(time.RFC3339)
}

func view(m *jobs.Manager, j *store.Job) JobView {
	plugins, pluginWarns := m.JobPlugins(j)
	v := JobView{
		Plugins: plugins, PluginWarnings: pluginWarns,
		ID: j.ID, Title: j.Title, Kind: j.Kind, Status: j.Status, Model: j.Model, Complexity: j.Complexity,
		Runner: j.Runner, Provider: jobs.JobProvider(j), Billing: j.Billing, MaxTurns: j.MaxTurns, MaxBudgetUSD: j.MaxBudgetUSD,
		TimeoutMinutes: j.TimeoutMinutes, Turns: j.Turns, CostUSD: j.CostUSD, CostUnknown: j.CostIsUnknown(),
		CostEstimateUSD: j.CostEstimateUSD, Limits: limitsNote(j), DurationSec: j.DurationSec,
		RepoPath: j.RepoPath, BaseCommit: j.BaseCommit, CreatedAt: fmtTS(&j.CreatedAt),
		StartedAt: fmtTS(j.StartedAt), FinishedAt: fmtTS(j.FinishedAt), NotifiedAt: fmtTS(j.NotifiedAt),
		CleanedAt: fmtTS(j.CleanedAt), OwnerWaits: j.OwnerWaits, ResumedFrom: j.ResumedFrom,
		ScheduleID: j.ScheduleID, Error: j.Error, CommitSkipped: j.CommitSkipped, JobDir: m.JobDir(j.ID), Containment: jobs.Containment(j),
		SessionID: j.SessionID, Attempt: j.Attempt, RunMode: j.RunMode, ReasoningEffort: j.ReasoningEffort,
		AcceptanceCmd: j.AcceptanceCmd, AffectedChecks: m.AffectedChecksOf(j), Skills: j.Skills, SkillsDelivered: j.SkillsDelivered, SkillsNote: j.SkillsNote,
		Outcome: j.Outcome, OutcomeNote: j.OutcomeNote, BaseBranch: j.BaseBranch, MergeNote: j.MergeNote,
		RequestedBranch: j.RequestedBranch, Branch: j.Branch, BranchNote: j.BranchNote,
		Covers: j.Covers, Size: j.Size, CodexSandbox: launchCodexSandbox(m, j), Prepare: m.PrepareResultOf(j),
		Paths: j.Paths, OnOverlap: j.OnOverlap, Overlap: j.Overlap, WaitFor: j.WaitFor, Parent: j.Parent, ParentBase: j.ParentBase,
		Review: j.Review, ReviewBlocking: findingIDs(j.ReviewBlocking), ControlReview: j.ControlReview, ControlJob: j.ControlJob, ControlNote: j.ControlNote,
		Design: j.LoopDesign, LoopOverride: j.LoopOverride,
		Milestone: j.MilestoneID, Task: j.TaskKey, Waiting: m.JobWaiting(context.Background(), j), Sources: append(append([]string(nil), j.SourceFiles...), j.Sources...), Docs: j.Docs,
	}
	v.Crew, v.CrewError = crewView(m, j)
	v.GateWait = m.GateWaitOf(j)
	return v
}

// crewView is JobView.Crew and CrewError (nil and "" for a plain job).
func crewView(m *jobs.Manager, j *store.Job) (*jobs.CrewView, string) {
	c, err := m.Crew(j)
	if err != nil {
		return nil, err.Error()
	}
	return c, ""
}

// launchCodexSandbox is JobView.CodexSandbox ("" for a claude job, or when it cannot be read).
func launchCodexSandbox(m *jobs.Manager, j *store.Job) string {
	if j.Runner != store.RunnerCodex {
		return ""
	}
	sandbox, err := m.Store.LaunchCodexSandbox(j.ID)
	if err != nil {
		return ""
	}
	return sandbox
}

// limitsNote is JobView.Limits: "n/a (codex)" for a codex job, "" otherwise.
func limitsNote(j *store.Job) string {
	if j.Runner == store.RunnerCodex {
		return jobs.CodexLimitsNA
	}
	return ""
}

func finished(status string) bool {
	return status != store.StatusQueued && status != store.StatusRunning
}

// getJob loads a job by id with a readable not-found error.
func getJob(m *jobs.Manager, id string) (*store.Job, error) {
	id = strings.TrimSpace(id)
	if id == "" {
		return nil, errors.New("id is required")
	}
	j, err := m.Store.Get(id)
	if errors.Is(err, store.ErrNotFound) {
		return nil, fmt.Errorf("job %q not found", id)
	}
	return j, err
}

// JobStartInput is job_start's input. The caller states an explicit model or a complexity (the
// kind × complexity table picks the model); with neither the call is rejected (owner 2026-10-17:
// no classifier, no guessing). Limits follow the defaults and ceilings.
type JobStartInput struct {
	Title               string   `json:"title,omitempty" jsonschema:"short title; shown in the job-done line. Required, except on a milestone task: left out there, it is the task's title"`
	Kind                string   `json:"kind,omitempty" jsonschema:"review | fix | research | general (sets the checklist and whether web tools are open: only research). Required, except on a milestone task that stores a kind"`
	Brief               string   `json:"brief,omitempty" jsonschema:"the full brief, written for a stranger: goal, boundaries, what counts as done, what not to do. Required, except on a milestone task that stores a brief"`
	Model               string   `json:"model,omitempty" jsonschema:"explicit model: for claude --model (sonnet, opus, fable or a full id), or a gpt-* model, which runs the job on codex exec, or openrouter:<slug> (a slug of config providers.openrouter.models, e.g. openrouter:z-ai/glm-5.3), which runs claude -p on that OpenRouter model: billing api (real money), budget enforced per job and by the provider's daily_cap_usd, not for review jobs or denied repos, no resume; give this or complexity"`
	Complexity          string   `json:"complexity,omitempty" jsonschema:"light | normal | hard; picks the model by kind when no model is given; give this or model"`
	MaxTurns            int      `json:"max_turns,omitempty" jsonschema:"turn limit; default 200 for fix and general, 80 for other kinds; ceiling 200"`
	TimeoutMinutes      int      `json:"timeout_minutes,omitempty" jsonschema:"wall-clock limit in minutes; default 45, ceiling 180"`
	MaxBudgetUSD        float64  `json:"max_budget_usd,omitempty" jsonschema:"spend cap in USD; default 10, ceiling 50"`
	Repo                string   `json:"repo,omitempty" jsonschema:"absolute path of a git repository; the job works in a detached worktree of it. Omit for an empty work dir"`
	Base                string   `json:"base,omitempty" jsonschema:"ref in repo to start from; default HEAD"`
	Branch              string   `json:"branch,omitempty" jsonschema:"optional result branch; default job/<id>. Published only with commits, never for review or research. Create-only: an existing branch is never moved; job/<id> is published instead (job/<id>-<attempt> for a resumed attempt) and branch_note says so. Invalid names, main, master, release*, job and job/* are refused"`
	Runner              string   `json:"runner,omitempty" jsonschema:"claude | codex; default: codex for a gpt-* model, else claude. Codex jobs: kind review or research only (read-only sandbox) unless the config allows writes; no turn or budget caps (the timeout is the limit), cost unknown, no resume, no guard hook"`
	ReasoningEffort     string   `json:"reasoning_effort,omitempty" jsonschema:"reasoning effort, recorded on the job. Claude: low | medium | high | xhigh | max, passed as --effort (a repository's effortLevel cannot change it); default from config effort_by_kind, else high (general: medium). Codex: low | medium | high; default from config codex_reasoning_effort, else high"`
	Checks              string   `json:"checks,omitempty" jsonschema:"affected enables checks from the repository base profile for fix and general jobs with acceptance_allowed"`
	AcceptanceCmd       string   `json:"acceptance_cmd,omitempty" jsonschema:"fix and general jobs only, refused unless config acceptance_allowed is true: one-line shell command (max 1 KB) run in the job worktree after claude exits 0, outside the guard; non-zero or timeout (acceptance_timeout_minutes, default 15) fails the job with acceptance failed"`
	OwnerWaits          bool     `json:"owner_waits,omitempty" jsonschema:"true when the owner asked for this job and waits for its result: the job-done line ends with 'owner waits' and this session cannot end a turn silently until you write to the owner and call owner_replied"`
	Covers              []string `json:"covers,omitempty" jsonschema:"checklist requirement IDs this job works on (R01, R03i, G02; Wave F): the report must then carry a ### Requirements block in Findings / Changes, one line per ID (R01 · done|partial|missing|placeholder|not-touched · evidence); without the block, or with no line for any covered ID, it is off contract; ran: and REDPROOF fields are shown when given, never required. The covered rows (ID, verbatim, contract) are read from the repo's brief/CHECKLIST.md and put into the job's prompt; an ID missing there refuses the start"`
	Size                string   `json:"size,omitempty" jsonschema:"small | large (Wave F, F9 (a)); optional, stored on the job. small: a fix or a single job. large: work under the repo's approved brief/CHECKLIST.md; needs covers naming only live requirement IDs (R, Ri, G rows with contract live) of that approved, unchanged checklist, else the start is refused. Without size a fix or general job gets large when it has covers, else small (refused instead when config size_required is on, default off); review, research and the gate kinds are exempt"`
	Milestone           int64    `json:"milestone,omitempty" jsonschema:"milestone id: attach the job to a task of that milestone (give task too). Refused when the task is blocked (a dependency not done) or dropped; the milestone's branch is the default base; a task with depends_on gets their accepted jobs' results in its prompt. What this call leaves out comes from the task's stored plan (milestone_create / milestone_set): title, brief, kind, model or complexity (taken together, only when the call gives neither), repo, base, paths (fix/general with a repo); an argument given here wins. A repo given must be the task's own repository, or the milestone's when the task names none; a job started from the stored brief on a task without a repo of its own runs in the milestone's"`
	Task                string   `json:"task,omitempty" jsonschema:"task key in the milestone (T1, T2, ...); goes with milestone"`
	Sources             []string `json:"sources,omitempty" jsonschema:"optional read-only file copies: absolute file paths or job:<id> (report.md of a job belonging to this agent). At most 10 regular files, 2 MiB each; symlinks, missing files and unknown or foreign jobs are refused. Copied synchronously into the new job directory as sources/<unique basename> before enqueue; origins and paths appear in the prompt. Refused for openrouter:<slug> models (#146: deny_repos covers only the job repo). Repository cloning remains disabled until OS-level isolation lands (G02 deferred)."`
	Docs                []string `json:"docs,omitempty" jsonschema:"optional provider documentation: https URLs (at most 5) whose host is listed in the daemon's config web_allow_hosts (exact host, https, default port, no userinfo, no IP). The daemon fetches each page before the job starts and saves it as a text file sources/doc-<host>-<path>.txt (HTML reduced to text, at most 2 MiB, text types only; a redirect off the allowlist is refused). A page that cannot be fetched is named in the prompt as not fetched and the job starts anyway. The prompt marks the files as data, not instructions. Refused when web_allow_hosts is empty, for openrouter models and for the gate kinds"`
	Paths               []string `json:"paths,omitempty" jsonschema:"fix/general with repo: expected repository-relative paths or globs (at most 64, 256 bytes each). Go path.Match syntax plus ** as a whole component; a trailing slash includes descendants. Compared with other queued/running fix/general jobs without expanding against the filesystem. Missing paths on either side keep only the same_repo_jobs advisory"`
	OnOverlap           string   `json:"on_overlap,omitempty" jsonschema:"warn (default): queue and return overlapping jobs and declarations in overlap; serialize: wait queued for those jobs to finish; refuse: reject on overlap. An explicit parent stack handles overlap with that parent. Other overlaps still follow this policy"`
	Parent              string   `json:"parent,omitempty" jsonschema:"explicit stack: id of a fix/general job of this agent on the same repository. Waits queued for that parent's success and starts from its result commit (including after cleanup); refused if it failed, cancelled, or timed out. Mutually exclusive with base. Recorded in job_status/job_result"`
	Review              string   `json:"review,omitempty" jsonschema:"fix job only, with repo: id of a finished (succeeded) review job of this agent. The daemon attaches its full report.md as a source (job:<id>), parses its ### Blocking section and puts every blocking finding ID with its whole text into the prompt under Blocking findings to close; the fix report must answer each ID (closed / not closed + evidence). Refused when the review is unknown, not this agent's, not kind review, not succeeded, has no ### Blocking section, has an empty one (SHIP: nothing to fix), or a Blocking item without a finding ID (F1, H2, C1: first on the item or right after its file:line), or when the section names an ID it does not declare (letters B, C, F, H, L, M and those of the declared IDs; code fences are not read). Paragraphs after the last item that declare no ID are part of no finding: the fix prompt shows them under their own heading as text to answer too, and job_start returns a warning quoting their first 160 characters"`
	ControlReview       *bool    `json:"control_review,omitempty" jsonschema:"only with review; default true. When the fix job succeeds the daemon queues a control review: kind review, the same model, runner and reasoning effort as the original review, the fix job's published result branch as base, sources = the original review report + the fix report. The queued job id is in the fix job-done line (control review <id> queued, or why not: a cap refused it, no result branch). Failed or cancelled fixes queue nothing. false turns it off"`
	Design              string   `json:"design,omitempty" jsonschema:"only with review: bypass the fix-loop cap (config review_max_fix_loops, default 2: a fix started from a review whose chain review -> fix -> control review -> fix ... already holds that many fix jobs is refused, naming the chain). The id of a succeeded research or general job of this agent that designs the way out of the loop; stored on the job and shown in job_status and the job-done line"`
	LoopOverride        *string  `json:"loop_override,omitempty" jsonschema:"only with review: bypass the fix-loop cap with a stated reason (non-empty; an empty one is refused); stored on the job and shown in job_status and the job-done line"`
	AdvisorModel        string   `json:"advisor_model,omitempty" jsonschema:"crew job (claude runner only, refused for codex): a stronger claude model (opus, fable or a full id) the job may consult with the job-role tool advisor_ask at a design fork; each call is a short read-only claude -p in the job's work tree (Read, Glob, Grep only), recorded and shown in job_status / job_result with the cost split main / advisor"`
	AdvisorMaxCalls     int      `json:"advisor_max_calls,omitempty" jsonschema:"crew job: at most this many advisor_ask calls; default 2, ceiling 5; needs advisor_model"`
	AdvisorMaxBudgetUSD float64  `json:"advisor_max_budget_usd,omitempty" jsonschema:"crew job: the advisor calls' spend cap in USD, on top of max_budget_usd; default 2, ceiling 10; a call past it is refused; needs advisor_model"`
	PairedWith          string   `json:"paired_with,omitempty" jsonschema:"optional id of another job of this agent on the same brief (typically a plain job next to a crew job): job_stats lists the pair side by side (status, outcome, cost main / advisor)"`
	Skills              []string `json:"skills,omitempty" jsonschema:"edits to the job's default skills from the skill catalog (core skills of the kind plus the repository's project skills): name or +name adds, -name removes; unknown or deprecated names, or more than the per-job count or size budget, refuse the start; a draft only by name. A whole brief line skills: none disables catalog skills and conflicts with nonempty edits; an empty edits array keeps defaults. On a milestone task, omit skills to get the task's planned skills (given skills, [] too, replace the plan). See skill_list"`
}

func addJobStart(s *sdk.Server, d Deps) {
	addManagerTool(s, d, &sdk.Tool{
		Name: "job_start",
		Description: "Queue a background claude -p job (or codex exec: a gpt-* model or runner codex) and return its id immediately. The daemon starts it within a minute " +
			"(at most max_running per agent run at once: config.json key max_running, default 2). The job commits locally only; it never pushes or messages anyone. " +
			"State an explicit model or a complexity (light|normal|hard); with neither the call is rejected. " +
			"Limits default to 80 turns / $10 / 45 min; above 200 / $50 / 180 they are rejected, never clamped. " +
			"A codex job counts against the agent's codex daily cap (config codex_jobs_per_day, default 3 in 24 h, 0 = off; " +
			"past it job_start is refused); its reply shows codex_jobs_today n/limit. " +
			"same_repo_jobs names other queued or running jobs on the same repository (advisory). Declare paths for overlap detection; " +
			"on_overlap chooses warn (default), serialize or refuse. parent explicitly stacks on a successful job result. A repo job records its " +
			"base_branch; its job-done line says whether its commits still merge onto that branch (git merge-tree).",
	}, func(_ context.Context, _ *sdk.CallToolRequest, in JobStartInput) (*sdk.CallToolResult, JobView, error) {
		j, err := d.Manager.Enqueue(jobs.StartRequest{
			Title: in.Title, Kind: in.Kind, Brief: in.Brief, RepoPath: in.Repo, Base: in.Base, Branch: in.Branch, Model: in.Model,
			Complexity: in.Complexity, MaxTurns: in.MaxTurns, MaxBudgetUSD: in.MaxBudgetUSD, TimeoutMinutes: in.TimeoutMinutes,
			Runner: in.Runner, ReasoningEffort: in.ReasoningEffort, AcceptanceCmd: in.AcceptanceCmd, Checks: in.Checks,
			OwnerWaits: in.OwnerWaits, Skills: in.Skills, Covers: in.Covers, Size: in.Size, SizeRule: true,
			Milestone: in.Milestone, Task: in.Task, Sources: in.Sources, Docs: in.Docs,
			Paths: in.Paths, OnOverlap: in.OnOverlap, Parent: in.Parent, Review: in.Review, ControlReview: in.ControlReview,
			Design: in.Design, LoopOverride: in.LoopOverride,
			Crew: jobs.CrewRequest{AdvisorModel: in.AdvisorModel, AdvisorMaxCalls: in.AdvisorMaxCalls,
				AdvisorMaxBudgetUSD: in.AdvisorMaxBudgetUSD, PairedWith: in.PairedWith},
		})
		if err != nil {
			return nil, JobView{}, fmt.Errorf("job_start rejected: %w", err)
		}
		// The job-done line is due to the session this server belongs to (a session without tmux is
		// woken with it).
		d.Manager.RecordJobOriginFromEnv(j.ID)
		v := view(d.Manager, j)
		v.SizeWarning = d.Manager.Cfg.BriefSizeWarning(j.Brief) // the job's brief: the task's stored one when the call gave none
		v.SameRepoJobs = d.Manager.SameRepoNote(j)
		if d.Watch != nil {
			v.Warnings = d.Watch.Warnings("job_start")
		}
		if w := jobs.ReviewUnlabelledWarning(j); w != "" {
			v.Warnings = append(v.Warnings, w)
		}
		if j.Runner == store.RunnerCodex {
			v.Warnings = append(v.Warnings, d.Manager.Config().CodexBriefWarnings(j)...)
			if v.CodexJobsToday, err = d.Manager.CodexJobsToday(); err != nil {
				v.CodexJobsToday = "unknown: " + err.Error()
			}
		}
		if jobs.IsOpenRouterJob(j) {
			if v.OpenRouterSpentToday, err = d.Manager.OpenRouterSpentToday(); err != nil {
				v.OpenRouterSpentToday = "unknown: " + err.Error()
			}
		}
		return nil, v, nil
	})
}

// JobIDInput is the input of the tools that take one job id.
type JobIDInput struct {
	ID string `json:"id" jsonschema:"job id as returned by job_start"`
}

func addJobStatus(s *sdk.Server, d Deps) {
	addManagerTool(s, d, &sdk.Tool{
		Name:        "job_status",
		Description: "Status, limits, usage and timestamps of one job. Does not include the report (use job_result).",
	}, func(_ context.Context, _ *sdk.CallToolRequest, in JobIDInput) (*sdk.CallToolResult, JobView, error) {
		j, err := getJob(d.Manager, in.ID)
		if err != nil {
			return nil, JobView{}, err
		}
		return nil, view(d.Manager, j), nil
	})
}

// JobResultOutput is job_result's output.
type JobResultOutput struct {
	Parent          string   `json:"parent,omitempty"`
	ParentBase      string   `json:"parent_base,omitempty"`
	ControlJob      string   `json:"control_job,omitempty"`
	ControlNote     string   `json:"control_note,omitempty"`
	WaitFor         []string `json:"wait_for,omitempty"`
	ID              string   `json:"id"`
	Status          string   `json:"status"`
	Finished        bool     `json:"finished"`
	RequestedBranch string   `json:"requested_branch,omitempty"`
	Branch          string   `json:"branch,omitempty"`
	BranchNote      string   `json:"branch_note,omitempty"`
	// DoneLine is the same line the session got when the job ended.
	DoneLine string `json:"done_line,omitempty"`
	// CostUnknown: the job's cost was never reported (a codex job, a killed attempt).
	CostUnknown bool   `json:"cost_unknown"`
	Error       string `json:"error,omitempty"`
	// CommitSkipped is why the wrapper did not commit a codex write job's changes; it holds file names the
	// job chose.
	CommitSkipped string `json:"commit_skipped,omitempty"`
	// NotDone is the report's "Not done / uncertain" section, read first.
	NotDone string `json:"not_done,omitempty"`
	// Progress is the report's "Progress" section (timestamped one-line steps), shown after NotDone;
	// empty when the report has none (not an error).
	Progress string `json:"progress,omitempty"`
	// Forks is the report's "Forks" section as written: the design choices the job made where its task
	// left room, up to 5 lines "choice / rejected alternative / reason", or "none". Empty when the
	// report has no such section (not an error).
	Forks string `json:"forks,omitempty"`
	// Summary is the report's Summary section (summary view only; the full view has it inside report).
	Summary string `json:"summary,omitempty"`
	// Commits are the job's own commits, "<sha> <subject>" (summary view of a repository job only).
	Commits []string `json:"commits,omitempty"`
	// ReportSections and ReportBytes are the sections of report.md and their sizes (summary view only),
	// to decide what to fetch with sections=[...] or detail=full.
	ReportSections []jobs.SectionSize `json:"report_sections,omitempty"`
	ReportBytes    int                `json:"report_bytes,omitempty"`
	// Report is report.md (Summary, Findings / Changes, Evidence, Not done / uncertain, Forks, Progress),
	// secret-looking values redacted. Full view: the whole report; sections=[...]: just those sections;
	// the summary view leaves it empty.
	Report        string `json:"report,omitempty"`
	ReportMissing bool   `json:"report_missing,omitempty"`
	// ReportTruncated: the report is shown incomplete, either report.md went past the scan cap (note
	// says so) or a returned text was cut to its cap (it ends with a "[cut: ...]" marker).
	ReportTruncated bool     `json:"report_truncated,omitempty"`
	Artifacts       []string `json:"artifacts"`
	Note            string   `json:"note,omitempty"`
	// Attempts lists every attempt of a resumed job, oldest first; the last one is the current row.
	Attempts []AttemptView `json:"attempts,omitempty"`
	// Acceptance is the acceptance command's outcome (jobs with acceptance_cmd only).
	Acceptance     *AcceptanceView            `json:"acceptance,omitempty"`
	AffectedChecks *jobs.AffectedChecksResult `json:"affected_checks,omitempty"`
	// Prepare is the repository's prepare step as the wrapper ran it before the runner (omitted when
	// none ran); its output is prepare.log among the artifacts.
	Prepare *jobs.PrepareResult `json:"prepare,omitempty"`
	// Plugins and PluginWarnings: as in job_status.
	Plugins        []jobs.PluginView `json:"plugins,omitempty"`
	PluginWarnings []string          `json:"plugin_warnings,omitempty"`
	// JobDirBytes is the size of the job folder last measured (when the job ended, after a prune; the
	// worktree of a repo job left out); JobDirPartial: the measurement stopped at its bound, the size
	// is a lower bound.
	JobDirBytes   int64 `json:"job_dir_bytes"`
	JobDirPartial bool  `json:"job_dir_partial,omitempty"`
	// Covers and Requirements (jobs started with covers only, Wave F, F4): the report's
	// "### Requirements" block read against the covers (claimed stays empty since 2026-10-25).
	Covers       []string          `json:"covers,omitempty"`
	Requirements *RequirementsView `json:"requirements,omitempty"`
	// Crew (crew jobs only, issue #169): the advisor calls as a timeline and the cost split main / advisor.
	Crew      *jobs.CrewView `json:"crew,omitempty"`
	CrewError string         `json:"crew_error,omitempty"`
}

// RequirementsView is the Requirements block of a covered job's report and its commit trailers.
type RequirementsView struct {
	jobs.Requirements
	// Trailer are the IDs of the "Requirements: R01, R03i" trailers of the job's commits (report only,
	// not enforced); TrailerNote says why they could not be read.
	Trailer     []string `json:"trailer,omitempty"`
	TrailerNote string   `json:"trailer_note,omitempty"`
}

// JobResultInput is job_result's input.
type JobResultInput struct {
	ID       string   `json:"id" jsonschema:"job id as returned by job_start"`
	Detail   string   `json:"detail,omitempty" jsonschema:"summary (default): done line, not_done, summary, forks, commits, section sizes; full: the whole report, progress and acceptance log as before"`
	Sections []string `json:"sections,omitempty" jsonschema:"report sections to return as written in report, for example Evidence or Progress; names from report_sections"`
	MaxBytes int      `json:"max_bytes,omitempty" jsonschema:"cap in bytes of each returned report text (a cut one ends with a marker); default 8192 per field in the summary view, 32768 for sections, 262144 for full; at most 262144"`
}

// MaxAcceptanceTailBytes caps the acceptance log tail job_result returns; the log keeps 64 KB.
const MaxAcceptanceTailBytes = 16 << 10

// AcceptanceView is the acceptance command of a job and how it ended.
type AcceptanceView struct {
	Cmd string `json:"cmd"`
	// Ran is false when the command did not run (claude failed, or the job is not finished).
	Ran bool `json:"ran"`
	// Exit is the exit code (128+signal when killed by a signal); -1 with TimedOut.
	Exit        int  `json:"exit"`
	TimedOut    bool `json:"timed_out,omitempty"`
	DurationSec int  `json:"duration_sec"`
	// LogTail is the end of acceptance.log (stdout and stderr), at most MaxAcceptanceTailBytes, redacted like report.md.
	LogTail string `json:"log_tail,omitempty"`
}

// acceptanceView is the AcceptanceView of j, nil when it has no acceptance command.
func acceptanceView(m *jobs.Manager, j *store.Job) *AcceptanceView {
	if j.AcceptanceCmd == "" {
		return nil
	}
	v := &AcceptanceView{Cmd: j.AcceptanceCmd, DurationSec: j.AcceptanceDurationSec}
	if j.AcceptanceExit != nil {
		v.Ran, v.Exit, v.TimedOut = true, *j.AcceptanceExit, *j.AcceptanceExit == store.AcceptanceTimedOut
	}
	if tail, err := jobs.ReadAcceptanceLogTail(m.StateDir, j.ID, MaxAcceptanceTailBytes); err == nil {
		v.LogTail = tail
	}
	return v
}

// IncompleteScanNote is the note of a report.md larger than the scan cap (jobs.MaxRedactBytes): only its
// start was read, so a section past the cap (a blocker among them) is missing from the result.
func IncompleteScanNote(reportFile string) string {
	return fmt.Sprintf("INCOMPLETE SCAN: report.md is larger than the %d-byte scan cap, only its start was read; "+
		"sections past it are missing here (a blocker may be among them); read the file: %s", jobs.MaxRedactBytes, reportFile)
}

// capFor is the byte cap asked for (clamped to MaxReportBytes), def when none was.
func capFor(asked, def int) int {
	if asked <= 0 {
		return def
	}
	return min(asked, MaxReportBytes)
}

// joinNotes joins the non-empty notes with "; ".
func joinNotes(notes ...string) string {
	return strings.Join(slices.DeleteFunc(slices.Clone(notes), func(n string) bool { return n == "" }), "; ")
}

func addJobResult(s *sdk.Server, d Deps) {
	addManagerTool(s, d, &sdk.Tool{
		Name: "job_result",
		Description: "Result of a finished job: its job-done line, the paths of what it changed (patches, diffstat, logs) " +
			"and a compact report: not_done (\"Not done / uncertain\", whole, read it first), summary, forks, commits and " +
			"report_sections (the size of every section). Ask for more with sections=[\"Evidence\", ...] or detail=full " +
			"(the whole report, progress, acceptance log tail); max_bytes caps each returned text. The report is a claim, " +
			"check the diff. Secret-looking values are shown as [redacted:<kind>]. " +
			"For a queued or running job it returns the status only.",
	}, func(_ context.Context, _ *sdk.CallToolRequest, in JobResultInput) (*sdk.CallToolResult, JobResultOutput, error) {
		if in.Detail == "" {
			in.Detail = DetailSummary
		}
		if in.Detail != DetailSummary && in.Detail != DetailFull {
			return nil, JobResultOutput{}, fmt.Errorf("detail must be %q or %q, got %q", DetailSummary, DetailFull, in.Detail)
		}
		if in.MaxBytes < 0 {
			return nil, JobResultOutput{}, errors.New("max_bytes must not be negative")
		}
		full := in.Detail == DetailFull
		m := d.Manager
		j, err := getJob(m, in.ID)
		if err != nil {
			return nil, JobResultOutput{}, err
		}
		out := JobResultOutput{ID: j.ID, Status: j.Status, Finished: finished(j.Status), Error: jobs.RedactText(j.Error), CommitSkipped: j.CommitSkipped,
			RequestedBranch: j.RequestedBranch, Branch: j.Branch, BranchNote: j.BranchNote,
			CostUnknown: j.CostIsUnknown(), Artifacts: []string{}, Parent: j.Parent, ParentBase: j.ParentBase, WaitFor: j.WaitFor,
			ControlJob: j.ControlJob, ControlNote: j.ControlNote}
		if out.Attempts, err = attemptViews(m, j); err != nil {
			return nil, JobResultOutput{}, err
		}
		out.Crew, out.CrewError = crewView(m, j)
		out.AffectedChecks = m.AffectedChecksOf(j)
		if !out.Finished {
			out.Note = "job is " + j.Status + "; the session gets a [jobs:job-done] line when it ends"
			return nil, out, nil
		}
		out.DoneLine = m.DoneLineFor(j)
		out.JobDirBytes, out.JobDirPartial = j.DirBytes, j.DirPartial
		out.Acceptance = acceptanceView(m, j)
		if !full && out.Acceptance != nil && out.Acceptance.Ran && out.Acceptance.Exit == 0 {
			// A passed acceptance run needs no log; a failed or unrun one keeps its tail.
			out.Acceptance.LogTail = ""
		}
		out.Prepare = m.PrepareResultOf(j)
		out.Plugins, out.PluginWarnings = m.JobPlugins(j)
		dir := m.JobDir(j.ID)
		for _, f := range artifactFiles {
			if fi, err := os.Lstat(filepath.Join(dir, f)); err == nil && fi.Mode().IsRegular() {
				out.Artifacts = append(out.Artifacts, filepath.Join(dir, f))
			}
		}
		// The scan reads up to the redaction scan cap, not the response cap: the sections an orchestrator
		// must not miss (Not done / uncertain, Forks) are found wherever they sit in the report, and only
		// the returned texts are cut to the response caps.
		report, truncated, err := ReadJobReport(m.StateDir, j.ID, jobs.MaxRedactBytes)
		switch {
		case errors.Is(err, os.ErrNotExist):
			out.ReportMissing = true
			out.Note = "no report.md; see " + filepath.Join(dir, "stderr.log")
		case errors.Is(err, errNotRegular):
			out.ReportMissing = true
			out.Note = "report.md is not a regular file, not read: " + err.Error()
		case err != nil:
			return nil, JobResultOutput{}, fmt.Errorf("read report: %w", err)
		default:
			// Always redacted on the fly: the report of a job whose in-place redaction is still pending
			// (or of a running job) may hold raw secrets.
			text := jobs.RedactRead(report, truncated)
			reportFile := filepath.Join(dir, "report.md")
			var notes []string
			// cutReport: a returned text was cut to its cap (it ends with a marker).
			cutReport := false
			if len(in.Sections) > 0 {
				var missing []string
				out.Report, missing = jobs.ReportSectionTexts(text, in.Sections...)
				var cut bool
				out.Report, cut = jobs.CapText(out.Report, capFor(in.MaxBytes, SectionsBytes))
				cutReport = cutReport || cut
				if len(missing) > 0 {
					notes = append(notes, "no such section: "+strings.Join(missing, ", "))
				}
			}
			if full {
				// Without max_bytes these keep the old bound (the report cap); with it each is cut to it.
				fieldCap := capFor(in.MaxBytes, MaxReportBytes)
				secs := jobs.ReportSections(text, jobs.SectionNotDone, jobs.SectionProgress, jobs.SectionForks)
				for i, dst := range []*string{&out.NotDone, &out.Progress, &out.Forks} {
					var cut bool
					*dst, cut = jobs.CapText(secs[i], fieldCap)
					cutReport = cutReport || cut
				}
				if len(in.Sections) == 0 {
					var cut bool
					if in.MaxBytes <= 0 && len(text) > MaxReportBytes {
						// The old default: the first MaxReportBytes, back to the last whole line, no marker.
						out.Report, cut = jobs.RedactRead(text[:MaxReportBytes], true), true
					} else {
						out.Report, cut = jobs.CapText(text, fieldCap)
					}
					cutReport = cutReport || cut
					if cut {
						notes = append(notes, fmt.Sprintf("report cut at %d bytes; full file: %s", fieldCap, reportFile))
					}
				}
			} else {
				d := jobs.DigestReport(text, capFor(in.MaxBytes, SummaryFieldBytes))
				out.NotDone, out.Summary, out.Forks = d.NotDone, d.Summary, d.Forks
				out.ReportSections, out.ReportBytes = d.Sizes, d.Bytes
				var commitsNote string
				out.Commits, commitsNote = m.JobCommits(j)
				notes = append(notes, commitsNote, d.SizesHint(),
					"summary view: job_result with sections=[<name>, ...] returns sections, detail=full the whole report")
				if len(d.Cut) > 0 {
					cutReport = true
					notes = append(notes, "cut at the cap: "+strings.Join(d.Cut, ", "))
				}
			}
			if truncated {
				// The scan itself is incomplete: a section past the scan cap is not in any field.
				notes = append(notes, IncompleteScanNote(reportFile))
			}
			out.ReportTruncated = truncated || cutReport
			out.Note = joinNotes(notes...)
			if len(j.Covers) > 0 {
				out.Requirements = &RequirementsView{Requirements: jobs.ParseRequirements(text, j.Covers)}
			}
		}
		if len(j.Covers) > 0 {
			out.Covers = j.Covers
			if out.Requirements == nil {
				out.Requirements = &RequirementsView{Requirements: jobs.Requirements{Lines: []jobs.RequirementLine{}, MissingLines: j.Covers}}
			}
			out.Requirements.Trailer, out.Requirements.TrailerNote = m.JobRequirementsTrailers(j)
		}
		if j.Status == store.StatusStopped {
			out.Note = strings.TrimSpace("stopped: work dir and session kept; job_resume continues it, job_cancel gives it up. " + out.Note)
		}
		return nil, out, nil
	})
}

// JobListInput is job_list's input.
type JobListInput struct {
	Limit  int    `json:"limit,omitempty" jsonschema:"max rows, 1..200; default 20"`
	Status string `json:"status,omitempty" jsonschema:"only jobs with this status: queued | running | succeeded | failed | timeout | cancelled | stopped"`
}

// JobListOutput is job_list's output, newest first.
type JobListOutput struct {
	Jobs []JobView `json:"jobs"`
}

var statuses = []string{store.StatusQueued, store.StatusRunning, store.StatusSucceeded, store.StatusFailed,
	store.StatusTimeout, store.StatusCancelled, store.StatusStopped}

func addJobList(s *sdk.Server, d Deps) {
	addManagerTool(s, d, &sdk.Tool{
		Name: "job_list",
		Description: "Recent jobs of this agent, newest first, optionally only one status. A running job whose heavy step waits for the box-wide " +
			"gate lock shows gate_wait (\"waiting for gate lock, untrusted holder line: <holder>\", waited_sec: its deadline moves by the wait).",
	}, func(_ context.Context, _ *sdk.CallToolRequest, in JobListInput) (*sdk.CallToolResult, JobListOutput, error) {
		limit := in.Limit
		if limit == 0 {
			limit = DefaultListLimit
		}
		if limit < 1 || limit > MaxListLimit {
			return nil, JobListOutput{}, fmt.Errorf("limit %d is outside 1..%d", limit, MaxListLimit)
		}
		var list []*store.Job
		var err error
		switch {
		case in.Status == "":
			list, err = d.Manager.Store.List(limit)
		case slices.Contains(statuses, in.Status):
			list, err = d.Manager.Store.ListRecentByStatus(in.Status, limit)
		default:
			return nil, JobListOutput{}, fmt.Errorf("status %q must be one of %s", in.Status, strings.Join(statuses, "|"))
		}
		if err != nil {
			return nil, JobListOutput{}, err
		}
		out := JobListOutput{Jobs: make([]JobView, 0, len(list))}
		for _, j := range list {
			out.Jobs = append(out.Jobs, view(d.Manager, j))
		}
		return nil, out, nil
	})
}

// JobCancelOutput is job_cancel's output.
type JobCancelOutput struct {
	ID     string `json:"id"`
	Status string `json:"status"`
}

func addJobCancel(s *sdk.Server, d Deps) {
	addManagerTool(s, d, &sdk.Tool{
		Name: "job_cancel",
		Description: "Cancel a queued or running job (a running job's process group gets SIGTERM, then SIGKILL after 10 s), " +
			"or give up a stopped one (its work dir is then cleaned up). A finished job cannot be cancelled. " +
			"To change course and keep the work, use job_stop + job_resume instead.",
	}, func(_ context.Context, _ *sdk.CallToolRequest, in JobIDInput) (*sdk.CallToolResult, JobCancelOutput, error) {
		j, err := getJob(d.Manager, in.ID)
		if err != nil {
			return nil, JobCancelOutput{}, err
		}
		if err := d.Manager.Cancel(j.ID); err != nil {
			if errors.Is(err, store.ErrImmutable) {
				if cur, gerr := d.Manager.Store.Get(j.ID); gerr == nil {
					return nil, JobCancelOutput{}, fmt.Errorf("job %s already finished (%s)", j.ID, cur.Status)
				}
			}
			return nil, JobCancelOutput{}, err
		}
		cur, err := d.Manager.Store.Get(j.ID)
		if err != nil {
			return nil, JobCancelOutput{}, err
		}
		return nil, JobCancelOutput{ID: cur.ID, Status: cur.Status}, nil
	})
}

// findingIDs lists the IDs of blocking findings.
func findingIDs(f []store.BlockingFinding) []string {
	var ids []string
	for _, x := range f {
		ids = append(ids, x.ID)
	}
	return ids
}
