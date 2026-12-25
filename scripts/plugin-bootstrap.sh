#!/bin/sh
# plugin-bootstrap.sh: put the agent-jobs binary the plugin pins onto this machine.
#
# The plugin ships release/checksums.json (written by scripts/release-build.sh): for each platform
# the file name, size and SHA-256 of the release binary of exactly this plugin version. This script
#   1. detects the platform and reads its pinned entry;
#   2. downloads that file over https from the GitHub release of that version;
#   3. checks size and SHA-256 while the file is still a non-executable temporary file;
#   4. renames it into ${CLAUDE_PLUGIN_DATA}/bin/ (atomic) and points the stable launcher
#      ~/.agent-jobs/bin/agent-jobs at it (a symbolic link, replaced by an atomic rename).
#
# It never uses sudo, never pipes a download into a shell and never registers a service
# (that is /agent-jobs:setup). It prints at most one line. It always exits 0, so a session start is
# never broken by it; with --strict a run that did not leave the pinned version active exits 1.
#
# No lock: every run downloads into its own temporary file and both final steps are renames, so
# runs that start together cannot see or leave a half-written file.
#
# It never deletes an installed version. A running daemon executes the versioned file it was
# started from, and its jobs call that path (guard hook, MCP server), and another session may be
# installing another version right now; this script can know neither. Old versions are removed only
# by `agent-jobs doctor --fix`, after a daemon restart (docs/PLUGIN-BINARY.md).
#
# After a failed or refused download it leaves a stamp file and does not try again for 10 minutes
# (--strict tries anyway), so a slow network holds at most one session start per 10 minutes.
#
# Environment: CLAUDE_PLUGIN_ROOT (default: the parent of this script's directory),
#   CLAUDE_PLUGIN_DATA (required), HOME (required),
#   AGENT_JOBS_RELEASE_BASE_URL (default https://github.com/qwwiwi/agent-jobs/releases/download; a
#   mirror must be https and serves <base>/<version>/<file>; the pinned hash applies to it as well).
#
# POSIX sh (macOS has no bash newer than 3.2). See docs/PLUGIN-BINARY.md for the trust chain.
set -u

strict=0
if [ "${1:-}" = --strict ]; then
  strict=1
fi

tmp=
ltmp=
# shellcheck disable=SC2317 # runs from the EXIT trap
cleanup() {
  if [ -n "$tmp" ]; then rm -f "$tmp"; fi
  if [ -n "$ltmp" ]; then rm -f "$ltmp"; fi
}
trap cleanup EXIT
trap 'exit 129' HUP
trap 'exit 130' INT
trap 'exit 143' TERM

# stop prints the one line of this run and ends it: exit 0 unless --strict (fail open).
stop() {
  printf 'agent-jobs: %s\n' "$1"
  exit "$strict"
}

data=${CLAUDE_PLUGIN_DATA:-}
if [ -z "$data" ]; then
  stop "CLAUDE_PLUGIN_DATA is not set; binary not installed"
fi
# A relative path would be resolved against each session's own directory, and the launcher link
# would point at a relative target.
case $data in
  /*) ;;
  *) stop "CLAUDE_PLUGIN_DATA must be an absolute path; binary not installed" ;;
esac
if [ -z "${HOME:-}" ]; then
  stop "HOME is not set; binary not installed"
fi
case $0 in
  */*) here=${0%/*} ;;
  *) here=. ;;
esac
root=${CLAUDE_PLUGIN_ROOT:-$here/..}
sums=$root/release/checksums.json
if [ ! -r "$sums" ]; then
  stop "the plugin has no release/checksums.json; binary not installed"
fi

un=$(uname -sm 2>/dev/null) || un=unknown
case $un in
  'Linux x86_64' | 'Linux amd64') platform=linux-amd64 ;;
  'Linux aarch64' | 'Linux arm64') platform=linux-arm64 ;;
  'Darwin x86_64') platform=darwin-amd64 ;;
  'Darwin arm64') platform=darwin-arm64 ;;
  *) stop "unsupported platform '$un' (binaries exist for linux and darwin, amd64 and arm64); binary not installed" ;;
esac

# Read the pinned entry with shell builtins only (no jq on a clean machine, no forks on the fast
# path). release-build.sh writes one file entry per line; every value is validated below, so a
# file in another layout is refused, never half-understood.
version=
file=
size=
sha=
while IFS= read -r line || [ -n "$line" ]; do
  case $line in
    *'"platform": "'"$platform"'"'*)
      v=${line#*'"file": "'}
      file=${v%%'"'*}
      v=${line#*'"size": '}
      size=${v%%[!0-9]*}
      v=${line#*'"sha256": "'}
      sha=${v%%'"'*}
      ;;
    *'"version": "'*)
      if [ -z "$version" ]; then
        v=${line#*'"version": "'}
        version=${v%%'"'*}
      fi
      ;;
  esac
done <"$sums"

case $version in
  '' | [!0-9A-Za-z]* | *[!0-9A-Za-z.+-]*) stop "release/checksums.json has no valid version; binary not installed" ;;
esac
if [ -z "$file" ]; then
  stop "release/checksums.json of $version has no entry for $platform; binary not installed"
fi
# The file name is fixed by version and platform: nothing from the entry can name another path.
if [ "$file" != "agent-jobs-$version-$platform" ]; then
  stop "release/checksums.json names an unexpected file for $platform; binary not installed"
fi
case $size in
  '' | 0*) stop "release/checksums.json has no valid size for $file; binary not installed" ;;
esac
case $sha in
  *[!0-9a-f]*) sha= ;;
esac
if [ "${#sha}" -ne 64 ]; then
  stop "release/checksums.json has no valid sha256 for $file; binary not installed"
fi

bindir=$data/bin
final=$bindir/$file
launcher=$HOME/.agent-jobs/bin/agent-jobs

# Fast path: the pinned version is installed and the launcher resolves to it. No fork, no output.
# -s refuses the empty file a power loss can leave; the exact size cannot be read without a fork.
# shellcheck disable=SC3013 # -ef is in dash, bash 3.2 and every /bin/sh this script targets
if [ -x "$final" ] && [ -s "$final" ] && [ "$launcher" -ef "$final" ]; then
  exit 0
fi

# The launcher is ours only when it is a link into this plugin's bin directory. Anything else was
# put there by hand (an own build, a newer version): never replace it, and do not download behind it.
prev=
if [ -L "$launcher" ]; then
  prev=$(readlink "$launcher" 2>/dev/null) || prev=
  case $prev in
    "$bindir"/agent-jobs-*) ;;
    *) stop "$launcher is a link the plugin did not create; left untouched (the plugin pins $version; remove the link to let the plugin manage the binary)" ;;
  esac
elif [ -e "$launcher" ]; then
  stop "$launcher was installed by hand; left untouched (the plugin pins $version; remove the file to let the plugin manage the binary)"
fi
if [ -n "$prev" ] && [ -x "$prev" ]; then
  keep="keeping ${prev##*/}"
else
  keep="nothing installed"
fi

sha256_of() {
  if command -v sha256sum >/dev/null 2>&1; then
    out=$(sha256sum <"$1") || return 1
  else
    out=$(shasum -a 256 <"$1") || return 1
  fi
  printf '%s\n' "${out%% *}"
}

# fail marks a failed or refused download for the retry pause, then stops like stop.
stamp=$bindir/.download-failed
fail() {
  touch "$stamp" 2>/dev/null
  stop "$1"
}

downloaded=0
if [ ! -x "$final" ] || [ ! -s "$final" ]; then
  base=${AGENT_JOBS_RELEASE_BASE_URL:-https://github.com/qwwiwi/agent-jobs/releases/download}
  case $base in
    https://*) ;;
    *) stop "the release URL must be https; binary not installed, $keep" ;;
  esac
  if ! command -v curl >/dev/null 2>&1; then
    stop "curl not found; cannot download $file, $keep"
  fi
  if ! command -v sha256sum >/dev/null 2>&1 && ! command -v shasum >/dev/null 2>&1; then
    stop "neither sha256sum nor shasum found; cannot verify $file, $keep"
  fi
  if ! mkdir -p "$bindir" 2>/dev/null; then
    stop "cannot create $bindir; binary not installed, $keep"
  fi
  # Downloads of runs that were killed (the EXIT trap removes every other one).
  find "$bindir" -name '.download.*' -mmin +60 -exec rm -f {} + 2>/dev/null
  # mktemp creates the file with mode 600: it is not executable until it is verified.
  if ! tmp=$(mktemp "$bindir/.download.XXXXXX" 2>/dev/null); then
    tmp=
    stop "cannot write to $bindir; binary not installed, $keep"
  fi
  # One attempt per 10 minutes: a download that just failed is not repeated by every session start.
  # A stamp newer than the file just created is from the future (the clock was corrected): ignored.
  if [ "$strict" -eq 0 ] && [ -n "$(find "$stamp" -prune -mmin -10 ! -newer "$tmp" 2>/dev/null)" ]; then
    stop "a download failed less than 10 minutes ago; not tried again yet, $keep"
  fi
  # -q: no ~/.curlrc. https only, also after a redirect (GitHub redirects a release file to its
  # storage host, so the host is not pinned; the hash is). --max-filesize stops an oversized body.
  curl -q --fail --silent --location --proto '=https' --proto-redir '=https' --max-redirs 5 \
    --connect-timeout 10 --max-time 120 --max-filesize "$size" \
    --output "$tmp" "$base/$version/$file" 2>/dev/null
  rc=$?
  if [ "$rc" -ne 0 ]; then
    fail "download of $file failed (curl exit $rc); $keep, tried again in 10 minutes"
  fi
  got=$(wc -c <"$tmp") || got=0
  got=$((got + 0))
  if [ "$got" -ne "$size" ]; then
    fail "size mismatch for $file (pinned $size bytes, got $got); refused, $keep"
  fi
  gotsha=$(sha256_of "$tmp") || gotsha=
  if [ "$gotsha" != "$sha" ]; then
    fail "checksum mismatch for $file (pinned $sha, got ${gotsha:-none}); refused, $keep"
  fi
  if ! chmod 755 "$tmp" || ! mv -f "$tmp" "$final"; then
    stop "cannot install $final; $keep"
  fi
  tmp=
  rm -f "$stamp" 2>/dev/null
  downloaded=1
fi

ldir=${launcher%/*}
ltmp=$ldir/.agent-jobs.$$
if ! mkdir -p "$ldir" 2>/dev/null || ! rm -f "$ltmp" 2>/dev/null ||
  ! ln -s "$final" "$ltmp" 2>/dev/null || ! mv -f "$ltmp" "$launcher" 2>/dev/null; then
  stop "cannot update $launcher ($version is at $final); $keep"
fi
ltmp=

was=
if [ -n "$prev" ] && [ "$prev" != "$final" ]; then
  was=", was ${prev##*/}"
fi
if [ "$downloaded" -eq 1 ]; then
  printf 'agent-jobs: installed %s (%s)%s\n' "$version" "$platform" "$was"
else
  printf 'agent-jobs: switched to %s (%s)%s\n' "$version" "$platform" "$was"
fi
exit 0
