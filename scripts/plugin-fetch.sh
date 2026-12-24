#!/bin/sh
# plugin-fetch.sh: fetch the agent-jobs program for /agent-jobs:setup when it is not on this machine.
#
#   sh "<plugin root>/scripts/plugin-fetch.sh" [<plugin data directory>]
#
# The SessionStart hook fetches the program in the background, but a session that was already open
# when the plugin was installed has run no such hook. The setup command runs this script first, so
# the person needs no extra session. The download itself is scripts/plugin-bootstrap.sh --strict:
# the pinned version only, https only, size and SHA-256 checked before the file can run.
#
# A launcher that already runs (the plugin's or one installed by hand) ends the script at once: no
# output, no network, nothing changed. A launcher that is there and does not run is the bootstrap's
# to judge: it replaces only a link into the plugin's own data directory.
#
# Where the two directories come from. A command file is text for the model: Claude Code writes the
# plugin's root into it (${CLAUDE_PLUGIN_ROOT}), but the shell that runs the command has neither
# plugin variable. So the root is where this script lies, and the data directory is
#   1. the argument, when the command text carried it;
#   2. else CLAUDE_PLUGIN_DATA, when the environment has it;
#   3. else derived from the root. Claude Code installs a marketplace plugin at
#      <config>/plugins/cache/<marketplace>/<plugin>/<version> and keeps its data at
#      <config>/plugins/data/<id>, the id being "<plugin>@<marketplace>" with every character
#      outside A-Z a-z 0-9 _ - replaced by "-" (the same rule as internal/jobs/doctor_pluginbin.go).
#      It is derived only when the root has exactly that shape, the plugin is agent-jobs and
#      <config>/plugins/installed_plugins.json lists "agent-jobs@<marketplace>". Otherwise nothing is
#      guessed: one line says to start a new session, where the hook has the real value.
#
# It prints at most one line. Exit 0: the program is there. Exit 1: it is not, and the line says why.
#
# POSIX sh, as plugin-bootstrap.sh.
set -u

stop() {
  printf 'agent-jobs: %s\n' "$1"
  exit 1
}

if [ -z "${HOME:-}" ]; then
  stop "HOME is not set; the program was not fetched"
fi
if [ -x "$HOME/.agent-jobs/bin/agent-jobs" ]; then
  exit 0
fi

later="start a new Claude Code session (the plugin fetches the program when a session starts), then run /agent-jobs:setup again"

case $0 in
  /*/scripts/plugin-fetch.sh) root=${0%/scripts/plugin-fetch.sh} ;;
  *) stop "the setup command did not name this script by its full path, so the plugin's folder is not known; $later" ;;
esac
bootstrap=$root/scripts/plugin-bootstrap.sh
if [ ! -f "$bootstrap" ]; then
  stop "the plugin has no scripts/plugin-bootstrap.sh; $later"
fi

data=${1:-${CLAUDE_PLUGIN_DATA:-}}
if [ -z "$data" ]; then
  # <plugins>/cache/<marketplace>/<plugin>/<version>
  rest=${root%/*}
  plugin=${rest##*/}
  rest=${rest%/*}
  marketplace=${rest##*/}
  rest=${rest%/*}
  cache=${rest##*/}
  plugins=${rest%/*}
  case $marketplace in
    '' | .* | *[!A-Za-z0-9._-]*) marketplace= ;;
  esac
  if [ "$plugin" != agent-jobs ] || [ "$cache" != cache ] || [ -z "$marketplace" ] || [ -z "$plugins" ] ||
    ! grep -qF "\"agent-jobs@$marketplace\"" "$plugins/installed_plugins.json" 2>/dev/null; then
    stop "where the plugin keeps its files could not be told from $root; $later"
  fi
  id=$(printf '%s' "agent-jobs@$marketplace" | tr -c 'A-Za-z0-9_-' '-') || id=
  if [ -z "$id" ]; then
    stop "where the plugin keeps its files could not be told from $root; $later"
  fi
  data=$plugins/data/$id
fi

CLAUDE_PLUGIN_ROOT=$root CLAUDE_PLUGIN_DATA=$data sh "$bootstrap" --strict
