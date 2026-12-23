# #286: the watcher – nothing gets forgotten (dialogue, tasks, brief)

Status: proposal (design only, no product code). Base: `5b881d6`. Author: research job 261223-103640-6b5a.

## 1. Goal and the three things it follows

An agent that installs agent-jobs gets a backstop «so that nothing gets forgotten». The watcher follows
three things and puts what it finds into one list:

| Part | Follows | Finds (fixed words) | Model |
|---|---|---|---|
| A `dialogue` | the owner–agent dialogue | `request` (an owner request nothing took up), `promise` (the agent's promise with a time or a condition and no result), `client-promise` (a promise to a third person in the owner's name) | one cheap call per batch |
| B `audit` | job, outcome and milestone records against git | `lost`, `unjudged`, `undeployed` | none |
| C `checklist` | rows of the approved `brief/CHECKLIST.md` against the jobs that cover them | `uncovered`, `quiet` | none |

One setting switches it on, one table holds the findings of all three parts, one wake line tells the
orchestrator session. A finding never closes, approves or starts anything.

It replaces a private Python implementation (a watcher script of about 900 lines and a register audit of
about 1 700) that works in production. Its guarantees are kept; section 7 lists what is ported and dropped.

## 2. The design in one page

- **Everything runs in the daemon (Go). No job is started.** The model pass of part A is one `claude -p`
  call with no tools and one turn, the pattern of the heartbeat decision call (`HeartbeatArgs`,
  `internal/jobs/heartbeat.go:490`): the batch goes in on stdin, one JSON object comes back on stdout. The
  private version started an agent-jobs job that read one file and wrote one file; a tool-less call does the
  same with no job start cost, no findings file to authenticate, and nothing an injected instruction could
  use.
- **Findings live in a new table `watcher_findings`** of the agent's own job database, next to
  `intentions` and `checks`. They are read and judged with two MCP tools, `finding_list` and `finding_set`.
- **Reminders reuse the two existing channels**: a `[jobs:watcher]` block in the orchestrator's prompt hook
  (built with `planHook`, `internal/jobs/hooks.go:411`, so it obeys `hooks.repeat_after_seconds` and
  `hooks.max_bytes`), and one `[jobs:watcher]` line typed into the session through `sendCounted`
  (`internal/jobs/wakes.go:275`) with a retry modelled on `deliverCheckAlerts` (`internal/jobs/checks.go:805`).
  Both carry ids and fixed words only.
- **An external register stays possible**: config `watcher.command` runs a program once per new finding with
  the finding as JSON on stdin (the rules of `notify.command`: an argv, no shell, 10 s, process group killed).
- **Config**: `{"watcher": {"enabled": true}}` and nothing else for the defaults.

```
transcripts / journal ──► batch (redacted) ──► claude -p, no tools ──► proposals
                                                                          │ every quote checked against the entry
job rows, refs, git ─────► audit verdicts ───────────────────────────────┤
approved checklist rows ─► cover check ──────────────────────────────────┤
                                                                          ▼
                                                          watcher_findings (SQLite)
                                 ┌────────────────────────────┬───────────┴───────────┐
                     hook block [jobs:watcher]      wake line [jobs:watcher]    watcher.command (optional)
```

## 3. Input of part A: where the dialogue comes from

### 3.1 Comparison

| Source | Exists without setup | Who said it | Weak point | Verdict |
|---|---|---|---|---|
| Claude Code session transcripts (`<claude config>/projects/<project>/<session>.jsonl`; the path rule is already in `internal/jobs/resume.go:78`) | yes, for every agent that runs in Claude Code | a field of the JSONL record (`type` / `message.role`), never text | everything typed at the prompt is `user`: lines the daemon types, schedule prompts, and, behind a chat bridge, messages of whoever the bridge lets in. Replies sent through a tool (a chat reply tool) are tool input, not assistant text | **default** |
| A journal in a documented line format (3.3) | no: the agent's channel must write it | the `role` field the exporter sets from the channel's own sender id | one more moving part; the exporter is trusted | **option**, the right one behind a chat bridge |
| What agent-jobs records today | yes | – | it records no dialogue: briefs and titles are the orchestrator's words to jobs, `brief/BRIEF.md` is one order, the `UserPromptSubmit` hook sees a `prompt` but nothing of the agent's side, and no hook reads `transcript_path` (`hookInput`, `internal/jobs/ownerwaits.go:48`) | not a source of dialogue; used as **context** (3.4) |

### 3.2 Default: transcripts of the orchestrator directory

With `watcher.journal_dir` empty the daemon reads the `*.jsonl` files directly inside the Claude Code
project directory of config `orchestrator_dir` (the key the owner-waits hook already needs). Sub-directories
(subagent transcripts, tool results) are not entered. A file must be a regular file owned by the daemon's
user, opened without following a link. With `orchestrator_dir` empty and no `journal_dir`, part A is off and
says so in `status` (`dialogue: off, set orchestrator_dir or watcher.journal_dir`); parts B and C still run.

An entry is one JSONL record:

- speaker `agent`: record type `assistant`, only its `text` content blocks (no thinking, no tool input);
- speaker `owner`: record type `user` whose content is a string or `text` blocks; records that carry a
  `tool_result` block, meta records, compaction summaries and sidechain records are skipped;
- speaker `system`: a `user` record whose text starts with a tag the daemon itself types (`[jobs:`,
  `[agent-jobs]`, a schedule tag `[<agent>:`). Such an entry is shown to the model as context and can never
  carry a finding. Text can only move itself from `owner` down to `system`, never up.
- key: the record's `uuid` (a resumed session that copies history keeps the uuids, so nothing is read twice);
  time: its `timestamp`.

What «owner» means here is «whoever can type into the orchestrator's prompt». For a session the owner types
into, that is the owner. Behind a bridge that types other people's messages into the prompt it is not, and
the agent's replies are tool calls the transcript reader does not treat as speech: such an installation
uses the journal.

### 3.3 Option: a journal in a documented format

`watcher.journal_dir` (absolute) holds one file per UTC day, `YYYY-MM-DD.jsonl`, one entry per line:

```json
{"id": "12345", "ts": "2027-01-15T20:10:00Z", "role": "owner", "text": "…", "edit": false}
```

`id`: 1 to 80 printable characters, unique within the directory (a message id of the channel); `ts`: RFC 3339
with a zone; `role`: `owner`, `agent` or `other` (anybody else: shown as context, never the side of a
finding); `text`: at most 256 KB; `edit` optional. Unknown keys are ignored, a malformed line is skipped and
counted in `status`. The directory must not be writable by group or others (the rule of `notify.inbox_dir`).

### 3.4 Why the speaker cannot be faked by text

- The speaker is always a field of the record (transcript: the record type; journal: `role`), never a
  header-looking line inside text. Quoted or forwarded words stay inside the `text` of the entry that
  carries them.
- The batch the model reads is built by the daemon: every entry is one JSON string value inside a JSON
  array, so text cannot open a new entry. The model's answer names an entry by `entry` id and `side`; the
  daemon compares both with the record and refuses a finding whose side is not the record's (`bad side`).
- A finding of kind `request` needs side `owner`, `promise` needs `agent`, `client-promise` either.

### 3.5 The batch

Entries no pass has read, oldest first, at most `max_batch_kb` (120) of text; an entry younger than 60
minutes waits (the agent may still take a request up). The text passes `Redact`
(`internal/jobs/redact.go:79`) before anything else sees it; quotes are checked against the redacted text, so
a secret can never be a quote. The batch ends with a `RECORDS` block the model uses to leave out what was
taken up: titles of jobs queued since the oldest entry of the batch, open intentions, open milestone task
titles (at most 60 lines, each cut to 80 characters). The prompt says all of it is data.

The model answers `{"findings": [{"kind", "entry", "side", "quote", "who", "to", "what", "due"}], "notes": []}`;
the brief of the private version is ported with kinds reduced to three and language-neutral examples.

## 4. Output: one place for findings

### 4.1 What already exists and why findings are not put there

| Existing | Reused as | Why not the store of findings |
|---|---|---|
| intentions (`intention_add`, table `intentions`) | where the orchestrator puts a finding it takes: `finding_set` `taken` with `ref: "intention 7"` | an intention is the agent's own goal in its own words, and `idle_pick` types its text into the session; a model-read quote must never be typed |
| shared-brain notes and tasks (`memory_write`, `task_create`) | the orchestrator may create a task from a finding by hand | remote, optional («brain not configured»), no job or commit fields, no state the daemon can close |
| checks (`check_add`, `check_mark`) | the delivery code is the template for the wake line | a check is a cron with a mark, not a list of items |
| `notify_owner` | not used | its line is meant to be relayed to the owner; a watcher line is for the orchestrator and must not be relayed. The private version sent its wake through `notify-owner` with a text saying «not for the owner»: a tag of its own says it by construction |
| `[jobs:pending-outcome]` hook block | the block next to which `[jobs:watcher]` is emitted, same code path | it drops a job silently after 7 days (`Store.PendingOutcomes`, `internal/store/store.go:1208`); `unjudged` starts exactly there |
| wake statistics (`WakeCategories`, `InjectionCategories`, `internal/jobs/wakes.go:44`) | new categories `watcher` and `hook:watcher`, so `wake_stats` measures the watcher's own noise | – |

The brief of this design names a «PROMISES line of the start hook». No such line exists in this repository
at the base commit (no file contains the word); the SessionStart hook is `hook bind`, which prints
`[jobs:pending-outcome]`. The design adds the `[jobs:watcher]` block there and in `hook brief-reminder`.

### 4.2 Table `watcher_findings`

| Column | Meaning |
|---|---|
| `id` | number, shown as `F<id>` |
| `source` | `dialogue` \| `audit` \| `checklist` |
| `word` | one of the fixed words of section 1 |
| `key` | what the finding stands on: dialogue `entry id + quote span`; audit `word + repo id + job id or commit`; checklist `word + repo id + checklist id + version + row id`. An open, taken, kept or dismissed key is never written again |
| `status` | `open`, `taken`, `kept`, `dismissed` (set by the orchestrator), `resolved` (set by the daemon for its own audit and checklist findings), `baseline` (recorded by the first audit run, never shown) |
| `repo`, `job_id`, `commit_sha`, `row_id`, `milestone_id` | references of an audit or checklist finding: a repository folder name, ids, a commit. No title, no commit message |
| `entry`, `side`, `quote`, `quote_start`, `quote_end`, `said_at` | the verified words of a dialogue finding |
| `who`, `to`, `what` | written by the model: one line each, control characters removed, 40 / 40 / 160 characters |
| `due_at`, `overdue_waked_at`, `waked_at` | time of a promise; when the wake line named it |
| `note`, `ref` | the orchestrator's note (at most 300 characters) and what it was taken into |
| `exported_at`, `export_tries` | `watcher.command` delivery |
| `created_at`, `updated_at`, `pass_id` | bookkeeping |

Two small tables beside it: `watcher_read(entry_key, day)` (entries a pass has read; rows older than 35 days
are removed) and `watcher_passes(id, part, started_at, finished_at, result, entries, bytes, cost_usd,
recorded, refused, error_class)`. The audit keeps what it settled in `watcher_audit(repo, job_id, verdict,
main_sha, merged_seen_at, checked_at)`.

### 4.3 What the orchestrator sees and does

- Hook block, at most one line inside `hooks.max_bytes`:
  `[jobs:watcher] 4 open findings: F12 promise overdue 01-15T09:30Z, F14 lost, F15 uncovered, F9 request (+1 more) · finding_list`.
  Order: overdue promises, audit, checklist, then findings untouched for 24 hours. Emitted on a change of the
  set and otherwise once per `hooks.repeat_after_seconds`.
- Wake line, at most 300 characters, at most 8 ids, at most 6 a day:
  `[jobs:watcher] 2 new: F12 overdue, F14 lost · act on it yourself, not a message for the owner · finding_list`.
  Typed only when something is **new**: a promise that became overdue, or a new audit or checklist finding.
  A finding named before rides along only next to a new one and only 24 hours later. A new dialogue finding
  without a time does not wake; the hook block shows it at the next prompt. Only a line tmux accepted is
  remembered; a failed send is tried again at the next tick. With `notify_tmux_target` empty there is no
  wake line and the hook block is the channel.
- `finding_list` returns the quote and the model's line as `untrusted_quote` and `untrusted_model_what`
  (the naming of `heartbeat_get`'s `untrusted_model_reason`). `finding_set` moves a finding to `taken`
  (optional `ref`), `kept` (the promise was kept or the thing is fine; optional `note` as evidence),
  `dismissed` (a `note` is required) or back to `open`. A `resolved` or `baseline` finding cannot be set.
- A promise with a time is watched by itself: when `due_at` passes and the finding is still `open` or
  `taken`, it becomes overdue in the hook block and in one wake line.
- The daemon resolves its own findings: an audit finding when the verdict is definite and good, a checklist
  finding when the row is covered, done or the checklist was replaced. `unknown` resolves nothing.

## 5. What runs where, when, and what it costs

| Step | Where | When |
|---|---|---|
| Read new entries, build the batch | daemon, `StartWatcher(ctx)` on the minute tick beside `StartHeartbeat` (`cmd/agent-jobs/main.go:1566`), in the background, one run at a time under a lock file | at least `interval_minutes` (240) since the last pass start, and at least 100 bytes unread or unread text older than 24 hours |
| Model call | daemon: `claude -p --output-format json --model M --max-turns 1 --max-budget-usd B --tools "" --setting-sources project --strict-mcp-config --no-session-persistence` in `<state>/watcher/` with a deny-all `settings.json`, the jobs' scrubbed environment and, where available, a transient scope | per batch; at most `daily_max_passes` (6) in 24 hours |
| Check and store proposals | daemon | after the call |
| Audit and checklist | daemon, same runner | once a local day after `daily_hour`; a run that failed or was killed is started again by a later tick, at most 3 starts a day; git work has a 200 s budget and a lowered priority |
| Hook block | `agent-jobs hook bind` and `hook brief-reminder` (read-only store, 2 s) | at a prompt |
| Wake line, `watcher.command` | daemon, after the tick lock is released | when something is new |

**A job does nothing.** No watcher tool is in the job role's allowlist (`JobAllowed`,
`internal/mcp/registry.go:114`); `finding_list` and `finding_set` are orchestrator-only, and the CLI commands
that write refuse when `AGENT_JOBS_JOB` is set.

**Retries.** A failed pass (non-zero exit, timeout, not a claude JSON result, an answer that is not the
expected object, more than 256 KB) marks nothing as read. It is tried once more at the next tick, then the
batch waits for the next interval. Entries are marked read only together with the stored findings, in one
transaction, so a crash repeats the pass and the repeats are refused by key.

**No subscription left** (or `claude` missing, or logged out): the call fails like any other. The same two
tries per interval apply; after three failed intervals in a row the watcher shows `dialogue: stalled since
<time> (<error class>)` in `status` and `system_doctor` and tries once a day until a call succeeds. Nothing
is lost: unread text stays unread and is read later, oldest first, at the normal rate of at most 6 batches a
day. Parts B and C use no model and go on. The error text of the call is never stored, only a class
(`timeout`, `exit`, `not-json`, `bad-answer`). How Claude Code words a used-up limit was not examined, so no
special case is built on it.

**Cost caps.** Per call `max_budget_usd` (default 0.5, at most 2) and `timeout_seconds` (default 300, at most
900); per day `daily_max_passes`. One call is at most 120 KB of dialogue plus the brief. Measured for the
private version on three real days (860 KB of journal, a job-based pass on a mid-size model): 92 000 to
194 000 tokens a day, about 0.45 token per journal byte. The tool-less call drops the per-job start cost; its
own token use is to be measured in slice 2.

**Model.** `watcher.model`, default `sonnet`, any claude alias or id; an `openrouter:` model is refused at
config load (the dialogue goes only where the session's own model already runs).

**Off by default**, like `heartbeat` and `idle_pick`: the feature reads private text and spends model quota.

**First run.** Part A starts at entries of the last 24 hours. Part B's first run is a baseline: every key
that exists is stored as `baseline` and opens nothing; `agent-jobs watcher run-now --part audit --dry-run`
prints them. Part C looks only at checklists approved in the last 45 days.

## 6. Parts B and C

### 6.1 B: records against code (no model)

Subject: a job of this agent with a repository, kind `fix` or `general`, finished in the last 45 days, whose
saved result (`refs/agent-jobs/jobs/<id>`, read with `jobHead`, `internal/jobs/requirements.go:442`) exists and
differs from `base_commit`.

| Word | When | Finding |
|---|---|---|
| `lost` | outcome `accepted` or `extended`, finished over 48 hours ago, not in the main branch, not on any remote branch, main is fresh | yes |
| `lost` (milestone) | a milestone closed as `done` whose branch is not in main 48 hours after `closed_at` | yes, names the milestone |
| `unjudged` | status `succeeded`, no outcome, finished over 7 days ago | yes |
| `undeployed` | in main for over 24 hours (first seen there by the audit), not in the deployed commit; only for a repository with a `watcher.deployed` entry | yes |
| `wip` | finished under 48 hours ago; on a remote branch other than main (a pull request holds it); on the branch of an open milestone | no |
| `unknown` | anything in doubt: no result ref, git failed, main not fresh, a partial match | no |

Rules kept from the private audit:

- **Never «lost» on a doubt.** «In main» is asked in this order: ancestry or an equal tree (`shippedOn`,
  `internal/jobs/mergegate_shipped.go:287`); every commit patch-equivalent in main (`git cherry`); the lines
  the job adds against main's current text of the same files: at least 90 % present is «yes», at most 10 %
  is «no», anything between, or a job of fewer than 10 added lines, is `unknown`.
- **A fresh main.** Main is `originDefaultRef` (`mergegate_shipped.go:260`); a repository without a remote
  uses its local default branch and is always fresh. With a remote, main is fresh when the daemon fetched
  it in this run (`watcher.fetch: true`) or when `FETCH_HEAD` is under 24 hours old. Otherwise `unknown`,
  and `status` counts the repositories that are not fresh. The daemon does not fetch today
  (`mergegate_shipped.go:23`) and its git environment disables ssh and credential helpers
  (`gitOverrides`, `internal/jobs/wrapper.go:1480`), so the opt-in fetch is one separate command with hooks
  off, prompts off and a 40 s limit, once a day per repository.
- **Never for an earlier attempt.** When a later accepted job of the same milestone task, or a job resumed
  from it (`parent`), is in main, the earlier one is `unknown`.
- **Never for `research`, `review` or gate kinds**: their commit is a report.
- **Closes by itself** when the verdict becomes merged, deployed or `wip` again; a key a human kept or
  dismissed never returns; a key the daemon resolved may open again when it happens anew.
- **Fixed words only**: a finding holds the word, the repository's folder name, a job id or commit, a
  milestone id.

`watcher.deployed` is a list of `{"repo_glob": "...", "ref": "origin/production"}` or
`{"repo_glob": "...", "command": ["/path/to/print-deployed-commit"]}` (`repo_glob` as in `prepare`; the
command prints one commit on stdout, argv only, 20 s; its last good answer is believed for 36 hours). No
entry: no `undeployed`, never an alarm.

Dropped from B: `claims-prod` (it compared a free-text «next» field of a private register; agent-jobs has no
such claim, and its closest form, a milestone closed as done, is the milestone `lost` above), pull-request
lookups through `gh` (replaced by «is on a remote branch», which needs no network API), the deploy snapshot
over ssh and the page reader (both become a user's `command`), the revert reader, the multi-clone logic and
the row-priority scheduler (open decisions 5 and 6).

### 6.2 C: the brief against the jobs (no model)

Subject: every repository whose latest approval (`Store.LatestApproval`,
`internal/store/checklist_waivers.go:233`) is at most 45 days old, still valid for the file
(`Manager.ChecklistStatus`, `internal/jobs/gate.go:1439`) and neither shipped nor retired
(`merge_gate_repos`). Rows are the approved rows with `Row.Live()` (`internal/checklist/checklist.go:82`).

| Word | When |
|---|---|
| `uncovered` | 48 hours after the approval no job that is queued, running, stopped or finished with an outcome other than `discarded` has the row in its `covers` |
| `quiet` | the row is covered, nothing that covers it is queued, running or stopped, the last covering job finished over `quiet_days` (7) ago, and the row is not done |

A row is done when a covering job with outcome `accepted`, `extended` or `reworked` reports it `done` in its
`### Requirements` block (`ParseRequirements`, `internal/jobs/requirements.go:327`), or the latest judge
verdict says `met`, or the owner waived it (`checklist_waivers`). `Store.CoverJobs`
(`internal/store/gate.go:606`) gains the timestamps and the outcome it lacks. A finding holds the word, the
repository's folder name, the row id (`R03`) and the checklist version; never the brief quote. It resolves
itself when the row is covered or done, or when a new approval replaces the checklist. At most 20 new
checklist findings a run.

## 7. Privacy and safety

- **Journal text is data.** The prompt says so, and nothing relies on it: the call has no tools, no MCP
  server and no hooks, and whatever it answers, only the columns of a finding are written. No intention,
  outcome, milestone, checklist row, approval, waiver or job can come out of a pass.
- **A finding is never consent.** `finding_set` changes only the finding. Nothing reads a finding as the
  owner's word; the merge gate, waivers and checklist approval keep their own evidence rules.
- **Nothing in privileged context but ids and fixed words.** The hook block and the wake line never carry a
  quote, a title or model text, so journal text cannot become an order by passing through the watcher. The
  quote is shown only on request and labelled untrusted.
- **Secrets.** Entry text is redacted before batching (`Redact`); the batch exists only in memory and on the
  child's stdin; no batch file is written. `watcher_findings` is in the agent's job database, in the state
  directory that already holds the briefs and reports of its jobs (slice 1 checks the file's mode). Why a proposal was refused is one of a fixed list of texts; nothing a model wrote reaches a log.
- **Nothing is sent outside.** The watcher has no network code. Its only outbound paths are the model call
  through the user's own `claude`, the opt-in `git fetch`, and the user's own `watcher.command` and
  `deployed` commands. The read-only HTTP API does not serve findings.
- **Checks of a proposal** (all kept from the private version): the entry is one of this batch; the quote is
  12 to 400 characters and present in that one entry (tags, emphasis marks and spacing aside); the side is
  the record's and allowed for the kind; no earlier finding stands on overlapping words of the same entry;
  a time counts only after the entry (a `client-promise` up to a week before) and within 30 days, and when
  the quote names exactly one clock time the model's time must show that clock in UTC or in the daemon's
  local zone, else the finding is stored without a time; at most 20 findings a pass, only the first 60
  proposals are looked at.
- **Files.** Transcript and journal files are opened without following links and must be regular files of
  the daemon's user; a line over 1 MiB is skipped.

## 8. Porting

| Python version | General feature |
|---|---|
| quote, side, repeat, flood and due-window checks | ported as they are |
| batch of 120 KB, oldest first, each entry read once, small text waits | ported |
| pass retried once, then waits; state lost means re-read and refuse repeats | ported |
| wake line: only when new, riders after 24 h, 8 ids, 300 characters, only a successful send is remembered | ported, with its own tag instead of `notify-owner` |
| hook lines with ids and fixed words | ported as one block |
| audit: `lost` rules, 48 h, baseline, self-close, fixed words, `unknown` on doubt, 45 days | ported in the reduced form of 6.1 |
| model pass as a job with a findings file, batch id with a random part, checks of whose file it is | dropped: the daemon reads the answer of the process it started |
| kinds b and c decided by the register | merged into `request`; the `RECORDS` block stands in for the register |
| kind e (unanswered questions) and kind f (an open row the dialogue shows as done) | dropped: e needs a second input section and was the least precise kind; f is what parts B and C now answer from records |
| fixed UTC slots, the nightly pass | dropped for an interval and a daily cap |
| clock-time conversion for one language and one zone | dropped for the language-neutral check of section 7 |
| backfill of 14 to 30 days | dropped; `watcher import --read-through` covers the move (open decision 7) |
| `claims-prod`, `gh`, deploy snapshot, reverts, several clones | dropped or left to a user command (6.1) |

**Moving the existing installation without losing findings**

1. The private exporter writes (or a ten-line converter copies) its entries into the documented journal
   format with the same message ids; `watcher.journal_dir` points there.
2. `agent-jobs watcher import --agent A --input findings.jsonl --read-through <RFC 3339>`: one finding per
   line with its source, word, entry id, quote, times, status and note. Each is stored with its own status
   (so a dismissed one still refuses its repeat), marked as named already (no wake), and every journal entry
   up to `--read-through` counts as read. The command is idempotent by key and refuses inside a job.
3. `watcher.command` points at a script that appends each new finding to the private register, if that
   register stays the place of triage; otherwise it is left empty and triage moves to `finding_set`.
4. The old timer is stopped, then `watcher.enabled` is set. The first audit run is a baseline, so the old
   audit's open findings (imported in step 2) are not opened twice.
5. For a few days `agent-jobs watcher run-now --agent A --dry-run` can be compared with the old output
   before step 4.

## 9. Names

**Config** (`watcher`, all optional, restart-only):

| Key | Default | Meaning |
|---|---|---|
| `enabled` | `false` | the one setting |
| `parts` | `["dialogue", "audit", "checklist"]` | which parts run |
| `journal_dir` | `""` | a documented journal instead of the transcripts of `orchestrator_dir` |
| `model` | `"sonnet"` | claude only |
| `max_budget_usd` / `timeout_seconds` | `0.5` (≤ 2) / `300` (≤ 900) | one model call |
| `interval_minutes` / `daily_max_passes` | `240` (≥ 30) / `6` (≤ 24) | pace of part A |
| `max_batch_kb` | `120` (16..512) | text of one batch |
| `quiet_days` | `7` (1..60) | part C |
| `fetch` | `false` | part B may fetch main once a day |
| `deployed` | `[]` | how the deployed commit of a repository is read |
| `command` | `[]` | external register hook |

**MCP tools** (orchestrator only): `finding_list` (`status`, `source` filters; default `open`),
`finding_set` (`id`, `status`, `note`, `ref`).

**CLI**: `agent-jobs findings --agent A [--status S] [--source P] [--json]`;
`agent-jobs finding set --agent A <id> taken|kept|dismissed|open [--note T] [--ref R]`;
`agent-jobs watcher run-now --agent A [--part dialogue|audit|checklist] [--dry-run]`;
`agent-jobs watcher import --agent A --input FILE [--read-through T]`.
`agent-jobs status --agent A` and `system_doctor` gain a `watcher` block (enabled parts, last pass and its
result, unread bytes, stalled, repositories not fresh, open findings by word).

**Lines and categories**: tag `[jobs:watcher]`; delivery category `watcher`, injection category
`hook:watcher`.

## 10. Slices

S1 goes first. S2, S3 and S4 then run **in parallel**: S1 leaves the runner with one registered function per
part and one file per part, so the three touch different files. S5 is last.

| # | Slice | After | Size (product / tests) |
|---|---|---|---|
| S1 | Findings store, tools, reminders, config, the empty runner | – | about 900 / 800 lines |
| S2 | Part A: readers, batch, model call, checks, failure handling | S1 | about 1 100 / 1 100 |
| S3 | Part B: audit | S1 | about 800 / 900 |
| S4 | Part C: checklist | S1 | about 350 / 450 |
| S5 | Release v0.9.0 | S2–S4 | docs only, about 250 lines |

**S1.** Tables, `finding_list`, `finding_set`, `findings`, `finding set`, `watcher import`, the hook block,
the wake line with its retry, `watcher.command`, config validation, the `watcher` block of `status` and
`system_doctor`, `StartWatcher` with no parts. Findings are created only by `watcher import` and by tests.
Acceptance: `go test ./internal/store ./internal/jobs ./internal/mcp ./cmd/agent-jobs -run 'Watcher|Finding' -count=1 && scripts/check.sh`.
Failing tests first:
`TestFindingKeyWrittenOnce` (open, kept and dismissed keys refuse a repeat; a resolved one may return);
`TestFindingSetRefusesResolvedAndBaseline`; `TestFindingSetDismissNeedsNote`;
`TestFindingToolsOrchestratorOnly` (the job role refuses both; the registry test lists them);
`TestWatcherHookBlockIdsAndWordsOnly` (a quote full of tags and an instruction never appears in the block);
`TestWatcherHookBlockObeysRepeatAndMaxBytes`; `TestWatcherWakeOnlyWhenNew`;
`TestWatcherWakeRidersAfter24h`; `TestWatcherWakeRetriedAfterTmuxRefusal`; `TestWatcherWakeDailyCap`;
`TestPromiseBecomesOverdueOnce`; `TestWatcherCommandGetsJSONOnStdinNeverArgv`;
`TestWatcherImportKeepsStatusAndIsIdempotent`; `TestWatcherImportRefusedInsideJob`;
`TestWatcherConfigDefaultsAndBounds` (an `openrouter:` model is refused);
`TestWatcherOffChangesNothing` (with `enabled: false` no table is read by a hook and no line is typed).

**S2.** Transcript reader, journal reader, batch, the call, proposal checks, pass bookkeeping, stalled state,
`watcher run-now --part dialogue`. A fixture transcript recorded from the supported Claude Code version pins
the record shapes section 3.2 assumes.
Acceptance: `go test ./internal/jobs -run 'WatcherDialogue|WatcherTranscript|WatcherJournal|WatcherPass' -count=1 && scripts/check.sh`,
then by hand `agent-jobs watcher run-now --agent A --part dialogue --dry-run` on a real session.
Failing tests first:
`TestWatcherTranscriptSpeakerFromRecordNotText` (a user text holding a forged assistant header stays `owner`);
`TestWatcherTranscriptSkipsToolResultsMetaSidechainsSummaries`; `TestWatcherTranscriptDaemonLinesAreSystem`;
`TestWatcherTranscriptRefusesSymlinkAndForeignFile`; `TestWatcherJournalFormat` (bad lines skipped and counted);
`TestWatcherBatchOldestFirstCapAndSettleHour`; `TestWatcherBatchIsRedacted` (a token in an entry is neither
in the prompt nor quotable); `TestWatcherCallArgsNoToolsOneTurn`;
`TestWatcherProposalChecks` (table: unknown entry, short and long quote, quote not in the entry, quote joined
from two entries, wrong side, kind not allowed for the side, overlap with an earlier finding, due before the
entry, due past 30 days, clock mismatch drops the time);
`TestWatcherFloodCaps` (20 stored, 60 looked at); `TestWatcherRefusalReasonsAreFixedTexts`;
`TestWatcherPassFailureMarksNothingRead`; `TestWatcherPassRetriedOnceThenWaits`;
`TestWatcherStalledAfterThreeIntervals` (and parts B and C still run);
`TestWatcherCrashBetweenStoreAndReadMarkRepeatsSafely`; `TestWatcherDailyPassCap`;
`TestWatcherAnswerCannotWriteAnythingButFindings`.

**S3.** The audit with `fetch` and `deployed`.
Acceptance: `go test ./internal/jobs -run 'WatcherAudit' -count=1 && scripts/check.sh` (the tests build
scratch repositories as the existing merge tests do).
Failing tests first:
`TestWatcherAuditLostAfter48hOnly`; `TestWatcherAuditMergedByAncestry`, `…BySquashSameTree`,
`…ByCherryPick`, `…BySquashWithEdits` (90 % of lines); `TestWatcherAuditPartialIsUnknown`;
`TestWatcherAuditSmallJobIsUnknownByLinesAlone`; `TestWatcherAuditStaleMainIsUnknown`;
`TestWatcherAuditNoRemoteIsFresh`; `TestWatcherAuditOnRemoteBranchIsWip`;
`TestWatcherAuditResearchAndReviewNeverLost`; `TestWatcherAuditEarlierAttemptIsUnknown`;
`TestWatcherAuditUnjudgedAfter7Days`; `TestWatcherAuditMilestoneDoneBranchNotInMain`;
`TestWatcherAuditBaselineOpensNothing`; `TestWatcherAuditResolvesItselfWhenLanded`;
`TestWatcherAuditUnknownResolvesNothing`; `TestWatcherAuditDismissedKeyNeverReturns`;
`TestWatcherAuditUndeployedNeedsConfigAnd24h`; `TestWatcherAuditDeployedCommandArgvOnly`;
`TestWatcherAuditFetchOffByDefault`; `TestWatcherAuditFindingHoldsNoTitle`;
`TestWatcherAuditRetriedAtMostThreeTimesADay`.

**S4.** The checklist part.
Acceptance: `go test ./internal/jobs ./internal/store -run 'WatcherChecklist|CoverJobs' -count=1 && scripts/check.sh`.
Failing tests first:
`TestWatcherChecklistUncoveredAfter48h`; `TestWatcherChecklistDiscardedJobDoesNotCover`;
`TestWatcherChecklistQuietAfterQuietDays`; `TestWatcherChecklistRunningJobIsNotQuiet`;
`TestWatcherChecklistDoneByReportVerdictOrWaiver`; `TestWatcherChecklistOnlyLiveRows`;
`TestWatcherChecklistSkipsUnapprovedVoidedShippedRetired`; `TestWatcherChecklistResolvedByNewApproval`;
`TestWatcherChecklistFindingHoldsNoQuote`; `TestWatcherChecklistCapPerRun`.

**S5.** Release **v0.9.0**: a minor version, because it adds features and the eleven commits since v0.8.2
add more (Codex job resume, job-done sinks, merge gate retirement, temp dir reclaim). Contents: the
changelog assembled with `go run ./cmd/changelog` and moved under `## [0.9.0]`; a README section «The
watcher: nothing gets forgotten» for a beginner (what it does in three sentences, the one setting, what it
costs: one small model call every four hours while there is new dialogue, nothing for the two record
checks, how to see and close a finding, that it is off until switched on); GUIDE entries for the config
block, the two tools, the commands and the hook block; the orchestrator skill and `prompts/orchestrator.md`
gain the duty «act on `[jobs:watcher]`»; `docs/release-notes/v0.9.0.md`. The two changelog entries that cite
the placeholder `(#9999)` get their real issue numbers before assembly.
Acceptance: `go run ./cmd/changelog --check && PR_TITLE='Release v0.9.0' scripts/check.sh && scripts/acceptance-clean-clone.sh --from . HEAD`.
Tests first: the existing docs tests extended, `TestGuideListsWatcherConfigKeys` and
`TestReadmeWatcherSectionNamesTheSetting` (each key of section 9 and the tool names appear in GUIDE; the
README section contains `"watcher": {"enabled": true}`).

## 11. Verified and inferred

Verified in this repository at `5b881d6` (opened or found by search): the heartbeat call and its arguments
(`heartbeat.go:490-574`); `notify_owner` limits and tag (`notifyowner.go:24-37`); `hookInput` has no
`transcript_path` (`ownerwaits.go:48-58`); wake and injection categories (`wakes.go:44-47`); `planHook`,
`sendCounted`, `deliverCheckAlerts`, `shippedOn`, `originDefaultRef`, `jobHead`, `CoverJobs`,
`LatestApproval`, `Row.Live`, `ParseRequirements`, `Redact`, `PendingOutcomes` at the lines cited; the
result ref `refs/agent-jobs/jobs/<id>` (`finish.go:972`); «the daemon does not fetch»
(`mergegate_shipped.go:23`) and the disabled ssh command and credential helper (`wrapper.go:1480`); the
minute-tick callers (`cmd/agent-jobs/main.go:1560-1566`); no occurrence of «PROMISES» anywhere; no handling
of a used-up subscription anywhere; the release procedure (`docs/RELEASING.md`, `changelog.d/README.md`).
Read in the private sources: the design, the model brief, the timer and the core of the watcher script.

Reported by two read-only search subagents and only spot-checked: field and column names of the job row,
milestone task statuses, gate tables, the checklist row format, the schedule fields.

Inferred, to be pinned by tests or measurement in the slices: the record shapes of a Claude Code transcript
(3.2; the session files could not be opened from the design job); that a resumed session keeps record
uuids; the token use of the tool-less call; that a 120 KB batch in one turn finds as well as the job-based
pass did; the line counts of section 10.

## 12. Open decisions

1. **Model pass as a daemon call or as a job.** Recommendation: the daemon call (section 2). Take the job
   only if slice 2's measurement shows one turn misses what the multi-turn pass found.
2. **Default model.** Recommendation: `sonnet`, as the heartbeat uses and the private version measured;
   try the smallest model in slice 2 on the same three days and switch the default only if precision holds.
3. **Replies sent through a tool.** A bridged agent promises in tool calls. Recommendation: not in v0.9.0;
   such an installation writes a journal. A later key `watcher.reply_tools` could name tools whose text
   input counts as agent speech.
4. **Fetch.** Recommendation: off by default with the `FETCH_HEAD` freshness rule; the existing
   installation sets `fetch: true`. Without either, a repository nobody fetches is `unknown` for ever, and
   `status` says so.
5. **Work pushed and never merged.** In v0.9.0 a result on a remote branch is `wip` without limit, since no
   pull-request API is asked. Recommendation: accept; add a word `unmerged` after 14 days if real cases show.
6. **Reverts and several clones of one repository.** Recommendation: leave out; a reverted merge reads as
   merged, and each clone is its own repository. Both were late additions of the private audit.
7. **Backfill.** Recommendation: none; a new installation reads the last 24 hours, a moved one imports.
8. **Baseline for part C.** Recommendation: no baseline, but only checklists approved in the last 45 days
   and 20 findings a run; a baseline would hide the uncovered rows the part exists for.
9. **Wake when there is no tmux target.** Recommendation: the hook block only in v0.9.0; carrying
   `[jobs:watcher]` through `notify.command` / `notify.inbox_dir` belongs with the other non-job-done lines
   those sinks do not carry yet.
10. **Version.** Recommendation: v0.9.0.
