<p align="center"><picture><source media="(prefers-color-scheme: dark)" srcset="docs/images/banner-dark.png"><source media="(prefers-color-scheme: light)" srcset="docs/images/banner-light.png"><img src="docs/images/banner-dark.png" alt="agent jobs" width="100%"></picture></p>

# Agent Jobs

> **Read in your language:** English (this page) · [**Русская версия →**](README.ru.md)

[![Release](https://img.shields.io/github/v/release/qwwiwi/agent-jobs?include_prereleases&sort=semver&labelColor=1A1B18&color=696A61&style=flat-square)](https://github.com/qwwiwi/agent-jobs/releases)
[![License: MIT](https://img.shields.io/badge/License-MIT-696A61?labelColor=1A1B18&color=696A61&style=flat-square)](LICENSE)
[![Platform: Linux | macOS](https://img.shields.io/badge/platform-Linux_%7C_macOS-696A61?labelColor=1A1B18&color=696A61&style=flat-square)](#what-works-where)
[![PRs Welcome](https://img.shields.io/badge/PRs-welcome-696A61?labelColor=1A1B18&color=696A61&style=flat-square)](#contributing)

**Agent Jobs is a Claude Code plugin that runs long tasks in the background.** You ask Claude for something big: a code review, a fix, a piece of research. Claude hands it to a separate background run, a *job*, and stays free to talk to you. When the job ends, your session wakes up, reads the job's report and tells you the result.

It is for anyone who uses Claude Code and has work that takes longer than a few minutes. You do not need to know how background processes work. You ask in plain words.

- **Your session stays free.** Jobs run side by side, two at a time by default, and the rest wait in a queue. A job survives a restart of your session.
- **Your project stays safe from half-done work.** A job that works on your code gets its own copy of the project (a git worktree) and saves its changes there. It is told never to push or publish, and its guard blocks the usual ways to do so.
- **Every job has limits and ends with a report.** Time, turns and budget are capped. The report has a fixed form, with a section on what was not done.

## Where it fits

Part of a wider setup: content, funnel and sales run with the help of agents. Task here: do long work in the background and bring back a report, so the agent stays free to talk. The whole map (in Russian): [system map](https://github.com/qwwiwi/content-strategy/blob/main/SYSTEM.md).

## Quick start

You need Linux or macOS and Claude Code, logged in. You do not need Go, a clone of this repository, tmux or any config files.

**1. Install the plugin.** Type this in Claude Code:

```
/plugin install agent-jobs --marketplace qwwiwi/agent-jobs
```

If your version of Claude Code does not accept that form, these two commands do the same:

```
/plugin marketplace add qwwiwi/agent-jobs
/plugin install agent-jobs@agent-jobs
```

**2. Run setup once,** in the same session:

```
/agent-jobs:setup
```

Setup downloads the plugin's program, starts a small background service for your user and prints a short summary with the next step. If Claude Code does not know the command yet, start a new session and run it there.

**3. Start a new session, then ask for your first job.** Open a project that is a git repository and say:

> Run a background job: review this project for bugs and change nothing. When it is done, tell me the three most serious ones in plain words.

The job sees your last commit, not your unsaved or uncommitted changes.

**4. Keep the terminal or the app open and carry on.** When the job ends, the session wakes by itself with a line like this:

```
[jobs:job-done] job 261015-124136-70d3 review auth module succeeded · 3 turns · $0.25 · 0m · model sonnet · effort high
```

Claude then reads the report and answers you. If you closed the window, the line appears when you next open a session in that project.

Something not working? Run `/agent-jobs:doctor`: it checks each part and names the fix.

## What works where

| | Claude Code CLI | Claude desktop app | Background service |
|---|---|---|---|
| **Linux** (x86-64, ARM64) | yes | not tested | systemd, for your user only |
| **macOS** (Intel, Apple silicon) | yes | not tested | launchd, for your user only |

**Not supported:**

- **Windows.** There is no Windows build, and the plugin will not install its program there.
- **Claude Code in a browser** (cloud sessions). There is no background service on your machine for it to use.

On Linux without a systemd user session (a container, or WSL without systemd), setup cannot register the service. It prints a command that runs it in a terminal instead. The service may also stop when you log out of Linux; if so, setup prints the command that keeps it running.

## What the plugin does on your machine

**It downloads one program and checks it.** The program comes from this repository's GitHub releases over https. The plugin carries the exact size and SHA-256 hash of the file and refuses anything that does not match. The files are not signed or notarized, so that hash is the whole check, and you are trusting this repository. Details: [build, download, trust](docs/PLUGIN-BINARY.md).

**It runs a background service.** `/agent-jobs:setup` registers it for your user, without `sudo`. The service starts queued jobs, collects finished ones and cleans up. Jobs, reports and settings live in `~/.agent-jobs/`. After a plugin update, run `/agent-jobs:setup` again: it restarts the service on the new version, but never while jobs are running.

**It adds hooks,** small commands that Claude Code runs at set moments. All are on by default, and each has its own switch:

| Switch | What it does |
|---|---|
| `hook_bootstrap` | downloads the program when it is missing or the plugin was updated |
| `hook_bind` | records each session, so the plugin knows which ones to serve; the reminders and `hook_owner_waits` need it |
| `hook_wait` | wakes the session when its job ends; when off, the line waits for your next prompt |
| `hook_reminders` | before your prompt, reminds Claude of finished jobs nobody has judged yet and of a checklist that waits for a decision |
| `hook_owner_waits` | keeps Claude from ending its turn before it has told you the result you asked for |
| `hook_merge_gate` | refuses `gh pr merge` in a repository with an approved checklist until the release check has passed |
| `hook_skills_picker` | asks Claude to choose skills when it starts a job or a milestone without any |

To switch one off, set it to `false` in the plugin's options, stored in your Claude Code settings (`~/.claude/settings.json`):

```json
{ "pluginConfigs": { "agent-jobs@agent-jobs": { "options": { "hook_wait": false } } } }
```

A broken hook does not block your prompt or your tools. More in the [guide](docs/GUIDE.md#mcp-tools), under "Plugin hooks".

### Remove everything

Do it in this order, because the first step needs the program that comes with the plugin:

1. Let running jobs finish, then remove the service. `main` is the name setup gives by default:
   ```bash
   ~/.agent-jobs/bin/agent-jobs uninstall --agent main
   ```
   It deletes none of your data. Its `left:` line names what is still on disk and the command that removes it.
2. Remove the plugin in Claude Code, in the `/plugin` menu.
3. Your jobs, reports and settings stay in `~/.agent-jobs/`. Delete that folder yourself once you no longer need them. If `~/.claude/plugins/data/` still has a folder for agent-jobs, it holds the downloaded program and can go too.

Finished jobs that made commits also leave references named `refs/agent-jobs/jobs/<id>` in your project's git repository.

## How it works

<p align="center"><img src="docs/images/swarm-v2.png" alt="The main session hands work to many jobs and gets a report back from each" width="100%"></p>

Your session writes a brief, because a job sees none of your conversation. The service starts the job as its own Claude Code run (`claude -p`) with its own context. The job works alone and writes a report. Your session reads the report, checks the changes, and only then merges, pushes or publishes. A report is a claim, not a proof, so that check matters.

<p align="center"><img src="docs/images/lifecycle-v2.png" alt="Start, queued, running, report, job-done line, read result, review and push, cleanup" width="100%"></p>

Default limits for a job:

| | Default | Maximum |
|---|---|---|
| Time | 45 minutes | 180 minutes |
| Turns | 200 for fix and general jobs, 80 for the rest | 200 |
| Budget | $10 | $50 |

A Claude job stopped by its time or turn limit continues once by itself, with half of its first limits again. Thirty minutes after the job-done line, its copy of the project is removed and the work is kept as patches.

All parts and the full lifecycle: [guide, How it works](docs/GUIDE.md#how-it-works).

<p align="center"><img src="docs/images/architecture-v2.png" alt="Owner, main session, service, job, report and schedules" width="100%"></p>

## Honest limits

- **The guard is not a sandbox.** Jobs run without asking you for permission. The guard checks each tool call of a Claude job and blocks direct pushes, releases, pull request changes and messages. It does not inspect a script that the job writes and then runs. Run jobs as a user whose access you are willing to give them. On macOS a runaway process is contained less strictly than on Linux. See [Safety](docs/GUIDE.md#safety).
- **A small job is not cheaper or faster than a subagent.** In our [benchmark](docs/BENCHMARK.md) of 18 runs, jobs cost 28–35% more and took two to three times longer. For a few minutes of work, let Claude do it directly.
- **The gain is in long work.** A subagent's result stays in your session's context and is read again on every call; a job leaves one line and a report. On one working agent, moving from subagents to jobs took it from about 14 to about 146 delegated tasks a day at about twice the daily usage. Context per call in its main session fell from 390–560k to about 265k tokens. The tasks were smaller, and an earlier settings change also helped, so this is not a like-for-like comparison ([real usage](docs/BENCHMARK.md#real-usage)).
- **Jobs spend your Claude usage.** Claude jobs run on the account you are logged in with.
- **Very long jobs wake the session on the way.** About every two hours you see one short turn, then the waiting goes on. If it ever stops, nothing is lost: the line appears before your next prompt.

## Large tasks: one brief, checked at the end

For a large task, ask Claude to work from a brief and a checklist. It saves your words and turns them into a numbered checklist that you approve. Each job reports against its own rows. A separate job, the blind judge, then checks the code without seeing the reports. The release check passes only when every live requirement is met or you have waived it. Details: [guide, MCP tools](docs/GUIDE.md#mcp-tools).

## Milestones: stages, tasks, jobs

A large project is split into **milestones** (stages of work), a milestone into **tasks** that may depend on each other, and one or more **jobs** work on each task. The **checklist** (`brief/CHECKLIST.md`) stays the acceptance list, and a milestone works without one.

Independent tasks run in parallel, and a task whose dependency is not done waits. A task's status comes from its jobs and is never set by hand. A task becomes `done` (its job's outcome is `accepted`, `extended` or `reworked`) only after Claude has judged the result. With `auto_start: true` (off by default) the service itself starts each ready task that has a brief. Details and an example: [guide, Milestones](docs/GUIDE.md#milestones).

## Set up an autonomous agent

Jobs give the main agent hands. What it may decide alone is set by its rules file.

- **Rules:** [public-architecture-claude-code](https://github.com/qwwiwi/public-architecture-claude-code) (in Russian) installs a `CLAUDE.md` with rules, command checks and memory: what the agent does alone, what needs the owner's yes, how it checks work before saying "done".
- **Telegram:** [dashi-plugin-claude-code](https://github.com/qwwiwi/dashi-plugin-claude-code) lets you talk to the agent from your phone.
- **Heavy tests and builds:** [server-rent](https://github.com/qwwiwi/server-rent) rents a server for the length of one run.

**Keep the context small.** A long session re-reads its whole context on every step. Recent Claude Code versions already compact current 1M-window models [near 400K tokens](https://code.claude.com/docs/en/model-config#default-auto-compact-thresholds), with some exceptions. To fix the value yourself, run `/autocompact 400k` in the session, or add this to the agent's `.claude/settings.json` and restart. Our own agent runs with this value, and compaction starts at about 368,000 tokens.

```json
{ "env": { "CLAUDE_CODE_AUTO_COMPACT_WINDOW": "400000" } }
```

## More features

| Feature | What it gives you |
|---|---|
| [Stop, resume, amend](docs/GUIDE.md#change-course-amend-stop-and-resume) | change a job's course without losing what it already knows |
| [Schedules and checks](docs/GUIDE.md#mcp-tools) | recurring jobs, and an alert when something that should have run did not |
| [Watcher](docs/GUIDE.md#watcher) | finds forgotten requests and unfinished work; off by default |
| [Rules and skills for jobs](docs/GUIDE.md#skill-subagents-and-job-context) | your standing rules, project notes and skills in every job |
| [Codex and OpenRouter models](docs/GUIDE.md#limits) | run a job on another model family |
| [Heartbeat, shared memory, HTTP API](docs/GUIDE.md#install-and-configure) | for agents that work around the clock, for teams and for dashboards |

**Codex jobs** differ in important ways: they have no guard, only the Codex sandbox, and no turn or budget cap. They are read-only unless you set `codex_write_allowed: true`. To cap the tokens of one attempt, set `codex_max_tokens`; without it there is no cap.

## Install by hand

You can still build from source and connect the service, the tools and tmux yourself. This needs Go 1.27: see [guide, Install and configure](docs/GUIDE.md#install-and-configure).

Already have a hand install and added the plugin? Then the hooks run twice. `/agent-jobs:doctor` lists the duplicates and offers to remove them.

## The four repositories together

Our own Claude Code setup has four parts. Each one installs separately and works without the others.

| Repository | What it gives | When you need it |
|---|---|---|
| [public-architecture-claude-code](https://github.com/qwwiwi/public-architecture-claude-code) | The agent's rules, command checks and file memory (in Russian) | Start here: it works on its own |
| **agent-jobs** (you are here) | Long tasks in the background, with a report at the end | When waiting in the chat gets in the way |
| [dashi-plugin-claude-code](https://github.com/qwwiwi/dashi-plugin-claude-code) | Talking to the agent in Telegram | When you want to write from your phone |
| [public-gbrain-agentos](https://github.com/qwwiwi/public-gbrain-agentos) | Shared memory for several agents, on your own server (in Russian) | When you have more than one agent |

## Documentation

- [Guide](docs/GUIDE.md): everything in detail, including every setting and command
- [Workflow](docs/WORKFLOW.md): how to run daily work through jobs
- [Architecture](docs/ARCHITECTURE.md): internals and the full list of rules
- [Benchmark](docs/BENCHMARK.md): method and numbers
- [Plan](docs/PLAN.md), [decisions](docs/DECISIONS.md), [changelog](CHANGELOG.md)
- [Reference design](docs/REFERENCE.md) and [where we deviate from it](docs/DEVIATIONS.md)

## Contributing

Issues and pull requests are welcome. Add a [changelog fragment](changelog.d/README.md) and run `scripts/check.sh` before you push. Commit messages and pull request titles are in English. See also [Releasing](docs/RELEASING.md).

## License and author

MIT, see [LICENSE](LICENSE).

[@qwwiwi](https://github.com/qwwiwi) (Dashi Eshiev), Telegram channel «Записки AI-энтузиаста» · EdgeLab AI.

Built together with [@qdanik](https://github.com/qdanik) (Daniil Yankouski), whose design is the [reference](docs/REFERENCE.md) this project follows.
