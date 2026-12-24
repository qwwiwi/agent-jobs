#!/bin/sh
# MCP server of the agent-jobs plugin (declared in .claude-plugin/plugin.json).
#
# Starts `agent-jobs mcp --role orchestrator` from the stable launcher path ~/.agent-jobs/bin/agent-jobs.
# The plugin's own directory moves with every plugin update, so nothing long-lived may point into it;
# the launcher path does not move. Extra arguments are passed on.
#
# The agent is $AGENT_JOBS_AGENT when set, else the only agent that was set up (a directory with
# orchestrator.md under ~/.agent-jobs, or under $AGENT_JOBS_HOME; `agent-jobs setup` writes that file).
#
# When the binary or the agent is missing this script never fails: Claude Code remembers a failed MCP
# start for many minutes, also after the missing part has arrived. It serves a stand-in MCP server
# itself instead (serve_setup_needed below): the protocol's handshake plus one tool that says to run
# /agent-jobs:setup. Stdout belongs to the MCP protocol; the one line for a person goes to stderr.
set -eu

# json_top prints the top-level "id" and "method" of one JSON-RPC message as `id<TAB>method`, both as
# the raw JSON tokens (a string keeps its quotes). It walks the line character by character, so an "id"
# inside params is never taken for the request's id. The id is empty when there is none or it is not a
# number or a string. One awk run per message: an awk that reads the session itself would wait for more
# input before it answers (mawk buffers a pipe).
json_top='
function store() {
  if (want != "val") return
  if (key == "\"id\"") id = tok
  else if (key == "\"method\"") method = tok
}
{
  n = length($0); depth = 0; instr = 0; esc = 0; want = "key"; key = ""; tok = ""; id = ""; method = ""
  for (i = 1; i <= n; i++) {
    c = substr($0, i, 1)
    if (instr) {
      tok = tok c
      if (esc) esc = 0
      else if (c == "\\") esc = 1
      else if (c == "\"") { instr = 0; if (depth == 1 && want == "key") { key = tok; tok = "" } }
      continue
    }
    if (c == "\"") { instr = 1; if (depth == 1 && want == "key") tok = c; else tok = tok c; continue }
    if (c == "{" || c == "[") { depth++; if (depth > 1) tok = tok c; continue }
    if (c == "}" || c == "]") { if (depth == 1) store(); else tok = tok c; depth--; continue }
    if (depth == 1) {
      if (c == ":" && want == "key") { want = "val"; tok = ""; continue }
      if (c == ",") { store(); want = "key"; key = ""; tok = ""; continue }
      if (c == " " || c == "\t" || c == "\r") continue
    }
    if (depth >= 1) tok = tok c
  }
  if (id !~ /^-?[0-9]+(\.[0-9]+)?([eE][-+]?[0-9]+)?$/ && id !~ /^"([^"\\]|\\.)*"$/) id = ""
  printf "%s\t%s\n", id, method
}'

# serve_setup_needed TEXT: a stand-in MCP server on stdin/stdout until the client closes. TEXT says what
# is missing; it must be plain (no quotes, no backslashes), it goes into JSON as it is.
serve_setup_needed() {
  text="agent-jobs is not ready in this session: $1 Run /agent-jobs:setup, then reconnect this server with /mcp or restart the session. The job tools appear after that."
  echo "agent-jobs: $text" >&2
  tab="$(printf '\t')"
  while IFS= read -r line || [ -n "$line" ]; do
    [ -n "$line" ] || continue
    top="$(printf '%s\n' "$line" | awk "$json_top")" || continue
    id="${top%%"$tab"*}"
    method="${top#*"$tab"}"
    # No id: a notification. No method: a response to something. Neither gets an answer.
    if [ -z "$id" ] || [ -z "$method" ]; then
      continue
    fi
    case "$method" in
      '"initialize"')
        # Answer with the version the client speaks: this server uses nothing that differs between them.
        proto="$(printf '%s\n' "$line" | sed -n 's/.*"protocolVersion"[[:space:]]*:[[:space:]]*"\([0-9][0-9][0-9][0-9]-[0-9][0-9]-[0-9][0-9]\)".*/\1/p')"
        result="{\"protocolVersion\":\"${proto:-2025-06-18}\",\"capabilities\":{\"tools\":{}},\"serverInfo\":{\"name\":\"agent-jobs\",\"version\":\"setup-needed\"},\"instructions\":\"$text\"}" ;;
      '"ping"')
        result='{}' ;;
      '"tools/list"')
        result="{\"tools\":[{\"name\":\"setup_needed\",\"description\":\"agent-jobs is not set up in this session yet. Call this to learn what is missing; the person has to run /agent-jobs:setup.\",\"inputSchema\":{\"type\":\"object\",\"properties\":{}}}]}" ;;
      '"tools/call"')
        result="{\"content\":[{\"type\":\"text\",\"text\":\"$text\"}],\"isError\":false}" ;;
      *)
        printf '%s\n' "{\"jsonrpc\":\"2.0\",\"id\":$id,\"error\":{\"code\":-32601,\"message\":\"Method not found\"}}"
        continue ;;
    esac
    printf '%s\n' "{\"jsonrpc\":\"2.0\",\"id\":$id,\"result\":$result}"
  done
  exit 0
}

bin="$HOME/.agent-jobs/bin/agent-jobs"
if [ ! -x "$bin" ]; then
  serve_setup_needed "the agent-jobs program is not installed yet (~/.agent-jobs/bin/agent-jobs)."
fi

if [ -z "${AGENT_JOBS_AGENT:-}" ]; then
  state="${AGENT_JOBS_HOME:-$HOME/.agent-jobs}"
  agent=""
  count=0
  for f in "$state"/*/orchestrator.md; do
    [ -f "$f" ] || continue
    dir="${f%/orchestrator.md}"
    agent="${dir##*/}"
    count=$((count + 1))
  done
  if [ "$count" -eq 0 ]; then
    serve_setup_needed "there is no agent on this machine yet."
  elif [ "$count" -ne 1 ]; then
    serve_setup_needed "there are $count agents here and AGENT_JOBS_AGENT does not name the one for this session (set it in the env block of the Claude Code settings)."
  fi
  AGENT_JOBS_AGENT="$agent"
  export AGENT_JOBS_AGENT
fi

exec "$bin" mcp --role orchestrator "$@"
