#!/bin/sh
# Hook launcher of the agent-jobs plugin (hooks/hooks.json): plugin-hook.sh <event>
#
#   session-start   SessionStart      agent-jobs hook bind            switch hook_bind
#   prompt          UserPromptSubmit  agent-jobs hook brief-reminder  switch hook_reminders
#   stop            Stop              agent-jobs hook stop            switch hook_owner_waits
#   wait            Stop (asyncRewake) agent-jobs hook wait           switch hook_wait
#   session-end     SessionEnd        agent-jobs hook session-end     switch hook_bind
#   merge-gate      PreToolUse        agent-jobs hook merge-gate      switch hook_merge_gate
#   skills-picker   PreToolUse        agent-jobs hook skills-picker   switch hook_skills_picker
#   bootstrap       SessionStart      scripts/plugin-bootstrap.sh     switch hook_bootstrap
#
# Every hook runs with --source plugin and the agent ($AGENT_JOBS_AGENT when set, else the only agent
# that was set up, as for the plugin's MCP server), from the stable launcher path
# ~/.agent-jobs/bin/agent-jobs. The hook JSON on stdin goes to the binary untouched.
#
# Rules this script keeps, whatever happens:
#   - It always ends with exit 0. An exit code never blocks a prompt, a stop or a tool call: the binary
#     says «block» or «deny» as JSON on stdout when it means it, and a crash (a Go panic exits 2, which
#     Claude Code would read as «block») is not a decision. The one exception is wait: there exit 2 is
#     the binary's «wake the session», and the binary itself turns a crash into exit 0.
#   - A switch that is off (userConfig of the plugin, exported as CLAUDE_PLUGIN_OPTION_<KEY>: false, 0,
#     off or no) ends the hook before anything is started. Unset or anything else is the default, on.
#   - Without the binary, or without an agent, every hook is a silent no-op. Only session-start then
#     prints one line that says what to do, once per install.
#   - With several agents and no AGENT_JOBS_AGENT the hooks are no-ops too, with two exceptions: the
#     merge gate still runs, without an agent (a merge it cannot check then runs with a warning, never
#     in silence), and session-start names the cause, once in every session.
#   - Inside a job (AGENT_JOBS_JOB is set) it does nothing: a job never gets these hooks.
set -u

event="${1:-}"

[ -z "${AGENT_JOBS_JOB:-}" ] || exit 0

is_off() {
  case "$1" in
    false | False | FALSE | 0 | off | Off | OFF | no | No | NO) return 0 ;;
  esac
  return 1
}

# The option's name is tried in upper case and as written in plugin.json.
case "$event" in
  session-start)
    sub="bind"
    switch="${CLAUDE_PLUGIN_OPTION_HOOK_BIND:-${CLAUDE_PLUGIN_OPTION_hook_bind:-}}"
    ;;
  session-end)
    sub="session-end"
    switch="${CLAUDE_PLUGIN_OPTION_HOOK_BIND:-${CLAUDE_PLUGIN_OPTION_hook_bind:-}}"
    ;;
  prompt)
    sub="brief-reminder"
    switch="${CLAUDE_PLUGIN_OPTION_HOOK_REMINDERS:-${CLAUDE_PLUGIN_OPTION_hook_reminders:-}}"
    ;;
  stop)
    sub="stop"
    switch="${CLAUDE_PLUGIN_OPTION_HOOK_OWNER_WAITS:-${CLAUDE_PLUGIN_OPTION_hook_owner_waits:-}}"
    ;;
  wait)
    sub="wait"
    switch="${CLAUDE_PLUGIN_OPTION_HOOK_WAIT:-${CLAUDE_PLUGIN_OPTION_hook_wait:-}}"
    ;;
  merge-gate)
    sub="merge-gate"
    switch="${CLAUDE_PLUGIN_OPTION_HOOK_MERGE_GATE:-${CLAUDE_PLUGIN_OPTION_hook_merge_gate:-}}"
    ;;
  skills-picker)
    sub="skills-picker"
    switch="${CLAUDE_PLUGIN_OPTION_HOOK_SKILLS_PICKER:-${CLAUDE_PLUGIN_OPTION_hook_skills_picker:-}}"
    ;;
  bootstrap)
    sub=""
    switch="${CLAUDE_PLUGIN_OPTION_HOOK_BOOTSTRAP:-${CLAUDE_PLUGIN_OPTION_hook_bootstrap:-}}"
    ;;
  *)
    exit 0
    ;;
esac

if is_off "$switch"; then
  exit 0
fi

if [ "$event" = bootstrap ]; then
  # The script that fetches the binary ships next to this one. hooks.json runs this event
  # asynchronously: a download may take two minutes and must not hold the session start.
  root="$(cd "$(dirname "$0")/.." 2>/dev/null && pwd)" || exit 0
  bootstrap="$root/scripts/plugin-bootstrap.sh"
  [ -f "$bootstrap" ] || exit 0
  sh "$bootstrap" || true
  exit 0
fi

# setup_hint prints the one line for a machine where agent-jobs is not set up yet, once per install
# (the stamp is in the plugin's data directory; without one the line comes at every session start).
setup_hint() {
  data="${CLAUDE_PLUGIN_DATA:-}"
  if [ -n "$data" ]; then
    stamp="$data/setup-hint-shown"
    [ ! -e "$stamp" ] || return 0
    (mkdir -p "$data" && : >"$stamp") 2>/dev/null || true
  fi
  msg='agent-jobs is installed but not set up on this machine yet: run /agent-jobs:setup once. Until then its hooks and tools stay off.'
  printf '{"systemMessage":"%s","hookSpecificOutput":{"hookEventName":"SessionStart","additionalContext":"%s"}}\n' "$msg" "$msg"
}

# agents_hint prints the one line for a machine with several agents where AGENT_JOBS_AGENT names none,
# once per session: SessionStart also comes on resume and compaction, with the same session_id, and a
# new session (also after /clear) has a new one. The ids already told are kept in the plugin's data
# directory; without one, or without a readable id, the line comes at every session start.
agents_hint() {
  input="$(cat 2>/dev/null)" || input=""
  sid="$(printf '%s' "$input" | sed -n 's/.*"session_id"[[:space:]]*:[[:space:]]*"\([A-Za-z0-9_-]\{1,128\}\)".*/\1/p' | head -n 1)" || sid=""
  data="${CLAUDE_PLUGIN_DATA:-}"
  if [ -n "$data" ] && [ -n "$sid" ]; then
    seen="$data/agents-hint-sessions"
    if [ -f "$seen" ] && grep -qxF -e "$sid" "$seen" 2>/dev/null; then
      return 0
    fi
    (mkdir -p "$data" && printf '%s\n' "$sid" >>"$seen") 2>/dev/null || true
    lines="$(wc -l <"$seen" 2>/dev/null)" || lines=0
    if [ "$((lines + 0))" -gt 200 ]; then
      (tail -n 100 "$seen" >"$seen.tmp" && mv -f "$seen.tmp" "$seen") 2>/dev/null || true
    fi
  fi
  msg="agent-jobs: there are $count agents on this machine and AGENT_JOBS_AGENT does not name the one for this session, so its tools, reminders and the owner-waits hold are off here and gh pr merge runs unchecked. Set AGENT_JOBS_AGENT in the env block of the Claude Code settings, then restart the session."
  printf '{"systemMessage":"%s","hookSpecificOutput":{"hookEventName":"SessionStart","additionalContext":"%s"}}\n' "$msg" "$msg"
}

home="${HOME:-}"
bin="$home/.agent-jobs/bin/agent-jobs"
agent="${AGENT_JOBS_AGENT:-}"
ready=1
count=0
if [ -z "$home" ] || [ ! -x "$bin" ]; then
  ready=0
elif [ -z "$agent" ]; then
  state="${AGENT_JOBS_HOME:-$home/.agent-jobs}"
  for f in "$state"/*/orchestrator.md; do
    [ -f "$f" ] || continue
    dir="${f%/orchestrator.md}"
    agent="${dir##*/}"
    count=$((count + 1))
  done
  [ "$count" -eq 1 ] || ready=0
fi

if [ "$ready" -eq 0 ]; then
  if [ "$count" -gt 1 ]; then
    # Several agents and none named. The merge gate must not go quiet: the binary runs without an
    # agent, decides what needs none and warns that a merge runs unchecked. Session-start says why.
    case "$event" in
      merge-gate) "$bin" hook "$sub" --source plugin || true ;;
      session-start) agents_hint ;;
    esac
  elif [ "$event" = session-start ]; then
    setup_hint
  fi
  exit 0
fi

if [ "$event" = wait ]; then
  # The waiter takes this process's place, so the process Claude Code started (and ends, at the hook's
  # timeout or with the session) is the waiter itself and nothing is left behind. Its exit code is the
  # hook's: 2 wakes the session with the job-done line, everything else is 0.
  exec "$bin" hook wait --source plugin --agent "$agent"
  exit 0
fi

"$bin" hook "$sub" --source plugin --agent "$agent" || true
exit 0
