---
description: Check that agent-jobs works here - the binary, the agent's state, the background service, the tools, a double install
argument-hint: "[agent-name]"
---

# Check agent-jobs

Go through the checks below in order and report each one as `ok` or `problem`, with the fix for every
problem in plain words. This command only looks: change nothing, stop nothing and delete nothing unless
the person asks for it after reading your report.

The binary's fixed place is `~/.agent-jobs/bin/agent-jobs`; always call it by that full path.

Agent name given with the command: `$ARGUMENTS`. Without one, use `AGENT_JOBS_AGENT` when it is set,
else the only folder under `~/.agent-jobs/` that has `orchestrator.md` in it. If you still cannot tell
which agent is meant, ask.

## 1. The binary

```bash
~/.agent-jobs/bin/agent-jobs version
```

- A version is printed: ok. Say which one.
- "No such file or directory": problem. The fix is `/agent-jobs:setup`. The other checks need the
  binary, so stop here.

## 2. The agent's state

`~/.agent-jobs/NAME/` exists and has `orchestrator.md` and `owner-rules.md` (`ls ~/.agent-jobs/NAME`).
Missing: problem, the fix is `/agent-jobs:setup NAME`.

## 3. The background service (the daemon)

- Linux: `systemctl --user is-active agent-jobs@NAME.service`
- macOS: `launchctl print gui/$(id -u)/com.agent-jobs.NAME`

Not running: problem. Jobs wait in the queue until it runs. The fix is step 4 of `/agent-jobs:setup`.

## 4. The tools

If this session has the agent-jobs tools, call `system_doctor` and report what it found: disk space,
the queue, leftover processes, hooks. If the tools are not there: problem. Ask the person to run `/mcp`
and look at the `agent-jobs` server; its last line of output says what is missing.

## 5. Leftover processes

```bash
~/.agent-jobs/bin/agent-jobs doctor procs --agent NAME
```

This only lists processes that outlived their job. Do not add `--kill` unless the person asks you to.

## 6. Installed twice

Someone who set agent-jobs up by hand before installing this plugin has the hooks, the tools' server
and the skill twice, and the hooks then run twice.

```bash
~/.agent-jobs/bin/agent-jobs doctor --agent NAME
```

This only lists; it changes nothing.

- `remove` lines: problem. Each is a hand-installed entry the plugin now provides, with its file and
  place. The fix is the same command with `--fix`. Run it only when the person says yes: it first
  writes a backup next to every file it changes and prints the backup's path.
- `review` lines: not removed by `--fix`. Tell the person which entry it is and the reason printed
  under it (a wrapper script, a rule that names the old server's tools, a copied skill). Do not edit
  these files yourself.
- `plugin: not proven installed and enabled`: `--fix` will refuse, so that no one is left without
  hooks. Say the reason that is printed.
- Old versions of the binary listed as `keep`: ok, the note says what still uses them.

## 7. How a job's result reaches this session

```bash
~/.agent-jobs/bin/agent-jobs doctor delivery --agent NAME
```

It says in plain words which path is active for this session; repeat its first line in your report.

- "tmux": the result line is typed into the tmux pane. ok.
- "the plugin's Stop hook": the session wakes by itself when a job it started ends. ok. "has not
  waited in this session yet" is normal until a turn ends while a job is running.
- "a background agent-jobs wait is waiting now": the fallback is in use. ok.
- "not recorded": problem. This session started before the setup, or the plugin's hooks are off.
  The fix: start a new session (or `/clear`). Until then results are read with `job_status`.
- "lines waiting to be shown": not a problem, they appear before the next prompt.

## Report

End with one line per check and then the single most useful next step.
