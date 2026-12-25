# The plugin's binary: build, download, trust

The Claude Code plugin is a thin layer over the `agent-jobs` Go binary. The plugin's git tree
does not contain the binary. It contains `release/checksums.json`, which pins the exact release
files of the plugin's version, and `scripts/plugin-bootstrap.sh`, which downloads the file for
the user's platform and installs it only when it matches the pin.

## Building a release

```bash
scripts/release-build.sh --version v1.0.0
```

This builds `cmd/agent-jobs` for linux and darwin, amd64 and arm64, and writes:

- `release/dist/agent-jobs-<version>-<os>-<arch>`: the four files to attach to the GitHub
  release `<version>` under exactly these names (the directory is ignored by git);
- `release/checksums.json`: the version, the Go toolchain, and for each platform the file name,
  the size in bytes and the SHA-256. This file is committed and ships inside the plugin.

The version is stamped the way every other build of the project does it
(`-ldflags "-X main.version=..."`). Without `--version` it is `git describe --tags --always --dirty`.

The binaries are built without cgo (`CGO_ENABLED=0`): statically linked on linux, and on darwin
linked only against the system library every macOS program needs. They are reproducible. Their bytes depend only on the
source tree, the version string and the Go toolchain version: the build uses `-trimpath`, an
empty build id, no VCS stamping (`-buildvcs=false`), fixed CPU levels, and ignores the machine's
Go env file, `GOFLAGS` and `GOEXPERIMENT`. No VCS stamping matters for the release order: the
checksums are committed after the build, and the tagged commit (source plus checksums) still
rebuilds to the same bytes.

Anyone can check a release against its source:

```bash
git checkout v1.0.0
scripts/release-build.sh --verify   # rebuilds in a temporary directory, compares, changes nothing
```

It exits 0 when a rebuild matches `release/checksums.json`, 1 when it differs (and prints the
diff), 2 when the installed Go toolchain is not the one recorded in the file.

Release order: build on the release commit, commit `release/checksums.json` together with the
plugin version, tag that commit, upload the four files to the GitHub release of that tag, then
run `--verify` from a clean checkout of the tag. The script itself uploads nothing and creates
no tag.

## What the bootstrap does

`scripts/plugin-bootstrap.sh` is meant to run when a session starts. It needs
`CLAUDE_PLUGIN_DATA` (an absolute path; a relative one is refused) and `HOME`; it finds the checksums through `CLAUDE_PLUGIN_ROOT` (or next to
itself). It needs `curl` and `sha256sum` or `shasum`, which linux and macOS have.

1. Detects the platform and reads its pinned entry from `release/checksums.json`. The file name
   must be `agent-jobs-<version>-<os>-<arch>`, so an entry cannot name another path.
2. If that file is installed, not empty and the launcher resolves to it: exits, no output, no
   network (about 3 ms). This path starts no other program, so it checks that the file has
   content but not its exact size: a shell cannot read a file's size without starting one. An
   empty file (what a power loss right after an install can leave) is downloaded again.
3. Otherwise downloads
   `https://github.com/qwwiwi/agent-jobs/releases/download/<version>/<file>` into a temporary
   file with mode 600 in `${CLAUDE_PLUGIN_DATA}/bin/`. Only https is allowed, also after a
   redirect.
4. Compares the size and the SHA-256 with the pin while the file is still not executable.
5. Makes it executable, renames it to `${CLAUDE_PLUGIN_DATA}/bin/<file>` (atomic) and replaces
   the launcher `~/.agent-jobs/bin/agent-jobs`, a symbolic link to it, by another atomic rename.
6. Leaves every version installed earlier in place. A plugin rollback to one of them therefore
   needs no network.

The bootstrap never deletes an installed version, because a running daemon keeps executing the
versioned file it was started from, its jobs call that same path for their guard hook and MCP
server, and another session may be installing another version at the same moment.

Setup removes no old version either. `agent-jobs doctor --fix` does (without `--fix`, as
`/agent-jobs:doctor` runs it, it only lists them). It keeps the file the launcher resolves to and
removes another `agent-jobs-*` file in `${CLAUDE_PLUGIN_DATA}/bin/` only when the plugin is
installed and enabled, the launcher points into that directory, the daemon has been restarted on
that file, the agent has no running job, no process or settings file uses the old one, and it is
more than an hour old. In any doubt, and always on macOS (there is no `/proc` to prove it), old
versions stay and the report says why. More in the [guide](GUIDE.md), under "Installed twice".

The bootstrap prints at most one line and always exits 0, so a failure never breaks the session
(`--strict` exits 1 instead, for a setup or doctor command that wants to know).

`/agent-jobs:setup` does not wait for a session start. A session that was already open when the
plugin was installed has run no SessionStart hook, so the command first runs
`scripts/plugin-fetch.sh`, which runs the bootstrap with `--strict` when the launcher is missing
or does not run, and does nothing when it runs (also one installed by hand). A command file is
text for the model: Claude Code writes the plugin's root into it, but the shell that runs the
command has neither `CLAUDE_PLUGIN_ROOT` nor `CLAUDE_PLUGIN_DATA`. The script therefore takes the
root from its own path and the data directory from its argument or the environment; without
either it derives `<config>/plugins/data/<id>` from the install path
`<config>/plugins/cache/<marketplace>/agent-jobs/<version>` (the id is `agent-jobs@<marketplace>`
with every character outside `A-Z a-z 0-9 _ -` replaced by `-`, the rule `agent-jobs doctor` uses),
and only when `installed_plugins.json` lists that plugin. In any other layout it guesses nothing
and says to start a new session. It has no download of its own.

| Situation | Result |
|---|---|
| Size or SHA-256 does not match | Refused; the line says so and names the version that stays active |
| No network, timeout, 404, connection cut | One line; the previous version stays; tried again after 10 minutes |
| A session starts less than 10 minutes after a failed or refused download | No download; one line says so. The stamp file is `${CLAUDE_PLUGIN_DATA}/bin/.download-failed`; `--strict` tries anyway |
| Two sessions start at once | Each downloads into its own temporary file; both renames are atomic; no lock, nothing half-written |
| Two sessions with different plugin versions start at once | Both versions are installed; the launcher points at the one that finished last; nothing is deleted |
| The launcher is a regular file, or a link to somewhere else | Installed by hand: never replaced, no download; one line says so |
| The launcher is a link into the plugin's own data directory that points at nothing (the plugin was removed and installed again) | The plugin's own: the pinned version is downloaded and the link replaced |
| Unsupported platform, no entry for it, malformed checksums | One line, nothing downloaded |
| A directory cannot be written | One line |

It never uses `sudo`, never pipes a download into a shell, never edits shell profiles and never
registers a service. Registering the daemon is the explicit `/agent-jobs:setup` step.

`AGENT_JOBS_RELEASE_BASE_URL` points the download at a mirror (`<base>/<version>/<file>`, https
only). The pinned size and hash apply to a mirror in the same way, so the variable cannot be used
to install other bytes.

## Trust chain

```
marketplace entry -> plugin git commit -> release/checksums.json -> downloaded binary
```

Claude Code fetches the plugin's files from the repository. Those files carry the hash of the
binary. The binary is the only part that comes from somewhere else, and it is accepted only when
it matches. The root of trust is therefore the repository content the user installed, and
nothing else.

**An attacker who controls the release files** (can replace or delete the files of a GitHub
release, or controls the storage host GitHub redirects to):

- cannot make a user run other bytes: a replaced file fails the size or SHA-256 check before it
  is executable, is deleted, and the previous version stays active;
- cannot downgrade a user: the file name and hash of exactly the pinned version are required;
- can prevent new installs and upgrades by removing or breaking the file. Installed versions
  keep working.

**An attacker who controls the repository** (can push to the branch or tag users install the
plugin from):

- can do everything: change the hooks, the bootstrap script and `release/checksums.json`
  together, which is code execution as the user on the next plugin update. The checksum does
  not defend against this; it is what this attacker rewrites;
- is limited only by what stands in front of the repository: branch protection and review, a
  marketplace entry pinned to a commit, and plugin auto-update, which is off by default for
  third-party marketplaces;
- can be detected, not stopped, by the reproducible build, and only by someone who does not
  take the script from the attacker: `release-build.sh --verify` shows whether the pinned
  hashes are the ones the checked-out source produces. It helps only when it is run from a
  trusted copy of the script against source that was reviewed; run from the attacker's
  checkout it proves nothing, because they can rewrite `release-build.sh` or the source as
  well.

**An attacker on the network** (reads or changes traffic, answers DNS, runs a hostile mirror or
redirect target):

- cannot substitute the binary, even with a certificate the machine trusts: the hash is pinned
  in the plugin, not fetched over the same connection;
- cannot move the download to plain http: `curl` is restricted to https, redirects included;
- can block or slow the download (10 s to connect, 120 s in total, then one line and the session
  goes on; the next attempt is 10 minutes later, so this costs at most one session start per
  10 minutes) and can see which version and platform is requested.

Outside this chain:

- Whoever builds the release. A compromised build machine or Go toolchain produces a bad binary
  with a matching checksum. `--verify` on a second machine is the check for that.
- The user's own account. A process that can write to `${CLAUDE_PLUGIN_DATA}` or
  `~/.agent-jobs/bin` already runs as the user. The already-installed path does not hash the
  binary again on every session start.
- Signatures. The binaries are not signed and not notarized; integrity rests on the pinned hash
  alone.
