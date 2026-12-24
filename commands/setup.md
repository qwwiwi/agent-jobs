---
description: Set up agent-jobs on this machine with one command - the agent's state and the background service
argument-hint: "[agent-name]"
disable-model-invocation: true
---

# Set up agent-jobs

The person may be new to all of this: use plain words and show them what the commands print. Run only
the two commands written here: no `curl`, no `sudo`, no service files written by hand.

Agent name given with the command: `$ARGUMENTS`

## 1. Fetch the program when it is missing

```bash
sh "${CLAUDE_PLUGIN_ROOT}/scripts/plugin-fetch.sh" "${CLAUDE_PLUGIN_DATA}"
```

Run it exactly as written. It is the plugin's own script: when the agent-jobs program is not on this
machine yet, it downloads the one version the plugin pins and accepts the file only when its size and
SHA-256 match. When the program is already there (also one the person installed by hand) it prints
nothing and changes nothing.

- No output, or a line with `installed` or `switched to`: go on to step 2.
- `left untouched`: the person put their own program in that place and it does not start. Pass the
  line on and stop; do not replace it yourself.
- `No such file or directory` for the script itself, or a line that says to start a new session: this
  session cannot tell where the plugin lies. Ask the person to start a new Claude Code session (the
  plugin fetches the program in the background when a session starts) and to run `/agent-jobs:setup`
  there.
- Any other line (no network, a checksum that does not match): pass it on in plain words and stop.
  Running `/agent-jobs:setup` again tries again. Never fetch the program in another way.

## 2. Run setup

```bash
~/.agent-jobs/bin/agent-jobs setup
```

When a name was given with the command, add `--agent NAME`. Without a name setup takes the only agent
on this machine, or creates one called `main`.

This one command creates the agent's folder, registers the small background service that starts and
collects jobs (for this user only), waits until it answers and prints a short summary. It is safe to
run again: a second run changes nothing that is already right.

## 3. Show the summary and its next step

Show the summary as it is, then say the line after `Next step:` in your own plain words. Usually it is:
restart this session (or run `/mcp` and reconnect `agent-jobs`) so the job tools appear. After that
`/agent-jobs:doctor` checks everything.

When setup ends with an error instead, pass on what it says. The common ones:

- `No such file or directory`: the agent-jobs program is not on this machine. Go back to step 1 and
  pass on what it printed.
- `several agents exist here`: ask which agent this session is for, then run setup again with
  `--agent NAME`. This is the only question you may need to ask.
- `claude was not found`: Claude Code has to start for this user before jobs can run; the message says
  what to do.

A `warning:` line about the login is not an error: setup went on. Pass it on: jobs will fail until
Claude Code is logged in (start `claude` once and use `/login`). Over ssh on a Mac the answer can be
wrong, so a person who is already logged in can carry on.

The summary names the agent's folder. Its `orchestrator.md` holds this session's duties after a job
ends: read it once setup is done.

Two things to add in your own words when they apply:

- Reminders about finished jobs appear only in a session that started after setup: a new session or
  `/clear` is enough, `/mcp` alone is not.
- Several agents on this machine: this session's tools need `AGENT_JOBS_AGENT` with the agent's name in
  the `env` block of the Claude Code settings. Do not edit their settings without asking.
