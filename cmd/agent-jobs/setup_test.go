package main

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	agentjobs "github.com/qwwiwi/agent-jobs/assets"
	"github.com/qwwiwi/agent-jobs/internal/jobs"
)

// The fakes below stand in for systemctl, launchctl, loginctl and claude. Each records its arguments in
// $FAKE_LOG and keeps its state as files in $FAKE_DIR; "starting" the service writes the daemon.json the
// real daemon would write ($FAKE_STATE/<agent>/daemon.json, pid $FAKE_PID, version $FAKE_VERSION).
const setupFakeDaemonJSON = `
write_daemon() {
  agent="$1"
  [ -f "$FAKE_DIR/start-silent" ] && return 0
  n=$(cat "$FAKE_DIR/starts" 2>/dev/null || echo 10)
  n=$((n + 1))
  echo "$n" > "$FAKE_DIR/starts"
  mkdir -p "$FAKE_STATE/$agent"
  printf '{"version":"%s","pid":%s,"started_at":"2026-01-01T00:00:%sZ","binary":{}}\n' \
    "$FAKE_VERSION" "$FAKE_PID" "$n" > "$FAKE_STATE/$agent/daemon.json"
}
`

const setupFakeSystemctl = "#!/bin/sh\necho \"$*\" >> \"$FAKE_LOG\"\n" + setupFakeDaemonJSON + `
if [ -n "$FAKE_BUS_DIR" ] && [ "$XDG_RUNTIME_DIR" != "$FAKE_BUS_DIR" ]; then echo "Failed to connect to bus: No medium found" >&2; exit 1; fi
[ "$1" = "--user" ] && shift
cmd="$1"; shift
unit=""; now=0
for a in "$@"; do
  case "$a" in
    --now) now=1 ;;
    agent-jobs@*) unit="$a" ;;
  esac
done
agent="${unit#agent-jobs@}"; agent="${agent%.service}"
case "$cmd" in
  show-environment)
    if [ -f "$FAKE_DIR/no-session" ]; then echo "Failed to connect to bus: No medium found" >&2; exit 1; fi ;;
  is-active)
    if [ -f "$FAKE_DIR/active" ]; then echo active; exit 0; fi
    echo inactive; exit 3 ;;
  daemon-reload) ;;
  enable) if [ "$now" = 1 ]; then touch "$FAKE_DIR/active"; write_daemon "$agent"; fi ;;
  start|restart) touch "$FAKE_DIR/active"; write_daemon "$agent" ;;
  disable|stop) rm -f "$FAKE_DIR/active" ;;
  *) echo "fake systemctl: unknown $cmd" >&2; exit 64 ;;
esac
exit 0
`

const setupFakeLaunchctl = "#!/bin/sh\necho \"$*\" >> \"$FAKE_LOG\"\n" + setupFakeDaemonJSON + `
cmd="$1"; shift
case "$cmd" in
  print)
    [ -f "$FAKE_DIR/loaded" ] || { echo "Could not find service" >&2; exit 113; } ;;
  bootstrap)
    if [ -f "$FAKE_DIR/bootstrap-busy" ]; then rm -f "$FAKE_DIR/bootstrap-busy"; echo "Bootstrap failed: 5: Input/output error" >&2; exit 5; fi
    agent="${2##*/com.agent-jobs.}"; agent="${agent%.plist}"
    touch "$FAKE_DIR/loaded"; write_daemon "$agent" ;;
  bootout) rm -f "$FAKE_DIR/loaded" ;;
  kickstart)
    for a in "$@"; do t="$a"; done
    write_daemon "${t##*/com.agent-jobs.}" ;;
  *) echo "fake launchctl: unknown $cmd" >&2; exit 64 ;;
esac
exit 0
`

const setupFakeLoginctl = `#!/bin/sh
echo "$*" >> "$FAKE_LOG"
printf '%s' "$XDG_RUNTIME_DIR" > "$FAKE_DIR/loginctl-runtime-dir"
echo "Linger=$(cat "$FAKE_DIR/linger" 2>/dev/null || echo yes)"
`

const setupFakeClaude = `#!/bin/sh
printf '%s' "$XDG_RUNTIME_DIR" > "$FAKE_DIR/claude-runtime-dir"
if [ -f "$FAKE_DIR/logged-out" ]; then echo '{"loggedIn": false}'; exit 1; fi
echo '{"loggedIn": true, "authMethod": "claude.ai"}'
`

type setupFixture struct {
	t       *testing.T
	home    string
	dir     string // the fakes' state
	log     string
	tools   string // on PATH, holds the fake claude
	env     *setupEnv
	out     *bytes.Buffer
	running int // running jobs the fixture reports
}

func newSetupFixture(t *testing.T, goos string) *setupFixture {
	t.Helper()
	home := t.TempDir()
	f := &setupFixture{t: t, home: home, dir: filepath.Join(home, "fake"), log: filepath.Join(home, "fake", "calls.log"),
		tools: filepath.Join(home, "tools"), out: &bytes.Buffer{}}
	for name, body := range map[string]string{"systemctl": setupFakeSystemctl, "launchctl": setupFakeLaunchctl, "loginctl": setupFakeLoginctl} {
		f.write(filepath.Join(f.dir, name), body, 0o755)
	}
	f.write(filepath.Join(f.tools, "claude"), setupFakeClaude, 0o755)
	self := filepath.Join(home, "self", "agent-jobs")
	f.write(self, "#!/bin/sh\n", 0o755)
	for k, v := range map[string]string{
		"HOME": home, "XDG_RUNTIME_DIR": "", "FAKE_BUS_DIR": "", "AGENT_JOBS_HOME": "", "AGENT_JOBS_AGENT": "", "XDG_CONFIG_HOME": "", "USER": "tester",
		"PATH":     f.tools + ":/usr/bin:/bin",
		"FAKE_LOG": f.log, "FAKE_DIR": f.dir, "FAKE_STATE": filepath.Join(home, ".agent-jobs"),
		"FAKE_PID": fmt.Sprint(os.Getpid()), "FAKE_VERSION": jobs.Version,
	} {
		t.Setenv(k, v)
	}
	env := defaultSetupEnv()
	env.goos = goos
	env.home = home
	env.self = self
	env.uid = 501
	env.out = f.out
	env.systemctl = filepath.Join(f.dir, "systemctl")
	env.launchctl = filepath.Join(f.dir, "launchctl")
	env.loginctl = filepath.Join(f.dir, "loginctl")
	env.stableClaudeDirs = nil
	env.runUserDir = filepath.Join(home, "run-user") // never the real /run/user of this machine
	env.waitFor = 2 * time.Second
	env.poll = 5 * time.Millisecond
	env.daemonUp = func(string) bool { return f.has("active") || f.has("loaded") || f.has("outside") }
	env.runningJobs = func(string) (int, error) { return f.running, nil }
	f.env = env
	return f
}

func (f *setupFixture) write(path, body string, mode os.FileMode) {
	f.t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		f.t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(body), mode); err != nil {
		f.t.Fatal(err)
	}
}

func (f *setupFixture) flag(name string) { f.write(filepath.Join(f.dir, name), "", 0o644) }
func (f *setupFixture) has(name string) bool {
	_, err := os.Stat(filepath.Join(f.dir, name))
	return err == nil
}

func (f *setupFixture) stopFake() {
	_ = os.Remove(filepath.Join(f.dir, "active"))
	_ = os.Remove(filepath.Join(f.dir, "loaded"))
}

// setup / uninstall run the command and return what it printed since the last call.
func (f *setupFixture) setup(args ...string) (string, error) {
	f.out.Reset()
	err := runSetup(f.env, args)
	return f.out.String(), err
}

func (f *setupFixture) uninstall(args ...string) (string, error) {
	f.out.Reset()
	err := runUninstall(f.env, args)
	return f.out.String(), err
}

func (f *setupFixture) mustSetup(args ...string) string {
	f.t.Helper()
	out, err := f.setup(args...)
	if err != nil {
		f.t.Fatalf("setup %v: %v\n%s", args, err, out)
	}
	return out
}

// calls returns the recorded service-manager calls and clears the log.
func (f *setupFixture) calls() string {
	b, _ := os.ReadFile(f.log)
	_ = os.Remove(f.log)
	return string(b)
}

func (f *setupFixture) unit(agent string) string {
	return filepath.Join(f.home, ".config/systemd/user/agent-jobs@"+agent+".service")
}

func (f *setupFixture) plist(agent string) string {
	return filepath.Join(f.home, "Library/LaunchAgents/com.agent-jobs."+agent+".plist")
}

func (f *setupFixture) read(path string) string {
	f.t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		f.t.Fatal(err)
	}
	return string(b)
}

func setupWantAll(t *testing.T, what, s string, wants ...string) {
	t.Helper()
	for _, w := range wants {
		if !strings.Contains(s, w) {
			t.Errorf("%s lacks %q:\n%s", what, w, s)
		}
	}
}

func setupWantNone(t *testing.T, what, s string, nots ...string) {
	t.Helper()
	for _, w := range nots {
		if strings.Contains(s, w) {
			t.Errorf("%s must not have %q:\n%s", what, w, s)
		}
	}
}

// setupMutating are the words of a service-manager call that changes something.
var setupMutating = []string{"enable", "disable", "start", "restart", "stop", "daemon-reload", "bootstrap", "bootout", "kickstart"}

// One run on a clean Linux home: the state, a systemd user unit that runs this binary with a PATH that
// finds claude, the service enabled and started, and a summary with the one next step.
func TestSetupLinuxRegistersAndStarts(t *testing.T) {
	f := newSetupFixture(t, "linux")
	out := f.mustSetup()
	if !setupPathExists(filepath.Join(f.home, ".agent-jobs/main/orchestrator.md")) {
		t.Error("the agent state was not created (no orchestrator.md)")
	}
	unit := f.read(f.unit("main"))
	setupWantAll(t, "unit", unit,
		"ExecStart="+f.env.self+" daemon --agent %i\n",
		"Environment=\"PATH="+f.tools+":",
		"KillMode=process", "WantedBy=default.target", "managed-by: agent-jobs setup sha256=")
	setupWantNone(t, "unit", unit, "install-linux.sh", "%h/.local/bin/agent-jobs")
	calls := f.calls()
	setupWantAll(t, "calls", calls, "--user daemon-reload\n", "--user enable --now agent-jobs@main.service\n")
	setupWantAll(t, "summary", out, `"main"`, "agent-jobs@main.service", filepath.Join(f.home, ".agent-jobs/main"), "Next step:")
	setupWantNone(t, "summary", out, "loginctl enable-linger", "restart is needed", "warning:", "/login")
}

// A second run on an unchanged setup changes no file and restarts nothing.
func TestSetupSecondRunRestartsNothing(t *testing.T) {
	for _, goos := range []string{"linux", "darwin"} {
		t.Run(goos, func(t *testing.T) {
			f := newSetupFixture(t, goos)
			f.mustSetup()
			file := f.unit("main")
			if goos == "darwin" {
				file = f.plist("main")
			}
			before := f.read(file)
			f.calls()
			out := f.mustSetup()
			setupWantNone(t, "calls of the second run", f.calls(), setupMutating...)
			if f.read(file) != before {
				t.Error("the second run rewrote the service file")
			}
			setupWantAll(t, "summary", out, "already running")
		})
	}
}

// With the plugin's launcher in place the service runs the stable launcher path, not this binary's own
// path, so a plugin update takes effect after a restart.
func TestSetupUsesLauncherWhenPluginInstalledIt(t *testing.T) {
	f := newSetupFixture(t, "linux")
	launcher := filepath.Join(f.home, ".agent-jobs/bin/agent-jobs")
	f.write(launcher, "#!/bin/sh\n", 0o755)
	f.mustSetup()
	setupWantAll(t, "unit", f.read(f.unit("main")), "ExecStart="+launcher+" daemon --agent %i\n")
}

// Without --agent: the only existing agent; several agents need a name; --agent wins.
func TestSetupPicksAgent(t *testing.T) {
	f := newSetupFixture(t, "linux")
	f.write(filepath.Join(f.home, ".agent-jobs/solo/orchestrator.md"), "duties\n", 0o600)
	f.write(filepath.Join(f.home, ".agent-jobs/bin/readme"), "not an agent\n", 0o600)
	f.mustSetup()
	if !setupPathExists(f.unit("solo")) || setupPathExists(f.unit("main")) {
		t.Fatal("the only existing agent was not chosen")
	}
	f.stopFake() // the fake service manager knows one service; the next agent starts from a stopped one
	f.mustSetup("--agent", "second")
	if !setupPathExists(f.unit("second")) {
		t.Fatal("--agent was not honoured")
	}
	f.calls()
	_, err := f.setup()
	if err == nil {
		t.Fatal("two agents and no --agent: want an error")
	}
	setupWantAll(t, "error", err.Error(), "second", "solo", "--agent")
	setupWantNone(t, "calls", f.calls(), setupMutating...)
	if _, err := f.setup("--agent", "Bad Name"); err == nil {
		t.Error("an invalid agent name was accepted")
	}
}

// A unit that setup did not write (scripts/install-linux.sh, by hand, or ours but edited) is left alone.
func TestSetupLeavesForeignUnitAlone(t *testing.T) {
	foreign := "[Service]\nExecStart=%h/.local/bin/agent-jobs daemon --agent %i\n"
	t.Run("template unit of install-linux.sh", func(t *testing.T) {
		f := newSetupFixture(t, "linux")
		tpl := filepath.Join(f.home, ".config/systemd/user/agent-jobs@.service")
		f.write(tpl, foreign, 0o644)
		out := f.mustSetup()
		setupWantNone(t, "calls", f.calls(), setupMutating...)
		if setupPathExists(f.unit("main")) || f.read(tpl) != foreign {
			t.Error("setup wrote next to, or over, a unit it does not own")
		}
		setupWantAll(t, "summary", out, tpl, "left alone", "systemctl --user enable --now agent-jobs@main.service")
	})
	t.Run("own unit edited by hand", func(t *testing.T) {
		f := newSetupFixture(t, "linux")
		f.mustSetup()
		edited := strings.Replace(f.read(f.unit("main")), "RestartSec=5", "RestartSec=30", 1)
		f.write(f.unit("main"), edited, 0o644)
		f.write(filepath.Join(f.home, ".agent-jobs/bin/agent-jobs"), "#!/bin/sh\n", 0o755) // would make it outdated
		f.calls()
		out := f.mustSetup()
		setupWantNone(t, "calls", f.calls(), setupMutating...)
		if f.read(f.unit("main")) != edited {
			t.Error("setup rewrote a unit that was edited by hand")
		}
		setupWantAll(t, "summary", out, "left alone")
	})
	t.Run("plist written by hand", func(t *testing.T) {
		f := newSetupFixture(t, "darwin")
		f.write(f.plist("main"), "<plist/>\n", 0o644)
		out := f.mustSetup()
		setupWantNone(t, "calls", f.calls(), setupMutating...)
		if f.read(f.plist("main")) != "<plist/>\n" {
			t.Error("setup rewrote a plist it does not own")
		}
		setupWantAll(t, "summary", out, "left alone")
	})
	t.Run("service active without a file of ours", func(t *testing.T) {
		f := newSetupFixture(t, "linux")
		f.flag("active")
		out := f.mustSetup()
		setupWantNone(t, "calls", f.calls(), setupMutating...)
		if setupPathExists(f.unit("main")) {
			t.Error("setup wrote a unit over a running service it does not own")
		}
		setupWantAll(t, "summary", out, "left alone")
	})
}

// Our own unit that is outdated is rewritten and the daemon restarted, but never while jobs run.
func TestSetupUpdatesOutdatedOwnUnit(t *testing.T) {
	f := newSetupFixture(t, "linux")
	f.mustSetup()
	old := f.read(f.unit("main"))
	launcher := filepath.Join(f.home, ".agent-jobs/bin/agent-jobs")
	f.write(launcher, "#!/bin/sh\n", 0o755)
	f.calls()

	f.running = 2
	out := f.mustSetup()
	setupWantNone(t, "calls while jobs run", f.calls(), setupMutating...)
	if f.read(f.unit("main")) != old {
		t.Error("the unit was rewritten while jobs were running")
	}
	setupWantAll(t, "summary", out, "restart is needed", "2 jobs")

	f.running = 0
	out = f.mustSetup()
	setupWantAll(t, "unit", f.read(f.unit("main")), "ExecStart="+launcher+" ")
	setupWantAll(t, "calls", f.calls(), "--user daemon-reload\n", "--user restart agent-jobs@main.service\n")
	setupWantAll(t, "summary", out, "restarted")
}

// A daemon of another version (the plugin updated the binary) is restarted, but never while jobs run.
func TestSetupRestartsDaemonOfOtherVersion(t *testing.T) {
	for goos, want := range map[string]string{"linux": "--user restart agent-jobs@main.service\n", "darwin": "kickstart -k gui/501/com.agent-jobs.main\n"} {
		t.Run(goos, func(t *testing.T) {
			f := newSetupFixture(t, goos)
			t.Setenv("FAKE_VERSION", "0.0.1-old")
			f.mustSetup()
			f.calls()
			t.Setenv("FAKE_VERSION", jobs.Version)

			f.running = 1
			out := f.mustSetup()
			setupWantNone(t, "calls while a job runs", f.calls(), setupMutating...)
			setupWantAll(t, "summary", out, "restart is needed", "1 job ", "0.0.1-old")

			f.running = 0
			out = f.mustSetup()
			setupWantAll(t, "calls", f.calls(), want)
			setupWantAll(t, "summary", out, "restarted")
			f.mustSetup()
			setupWantNone(t, "calls after the restart", f.calls(), setupMutating...)
		})
	}
}

// No systemd user session: one clear line and the foreground command; nothing is registered.
func TestSetupNoUserSession(t *testing.T) {
	f := newSetupFixture(t, "linux")
	f.flag("no-session")
	out := f.mustSetup()
	setupWantNone(t, "calls", f.calls(), setupMutating...)
	if setupPathExists(f.unit("main")) {
		t.Error("a unit was written without a user session to run it")
	}
	if !setupPathExists(filepath.Join(f.home, ".agent-jobs/main/orchestrator.md")) {
		t.Error("the agent state was not created")
	}
	setupWantAll(t, "summary", out, "no systemd user session", f.env.self+" daemon --agent main")

	f2 := newSetupFixture(t, "linux")
	f2.env.systemctl = filepath.Join(f2.dir, "missing-systemctl")
	setupWantAll(t, "summary without systemctl", f2.mustSetup(), "no systemd user session", " daemon --agent main")
}

// Linger off: the service stops at logout, and the summary names the exact command.
func TestSetupLingerOff(t *testing.T) {
	f := newSetupFixture(t, "linux")
	f.write(filepath.Join(f.dir, "linger"), "no\n", 0o644)
	setupWantAll(t, "summary", f.mustSetup(), "stops when you log out", "loginctl enable-linger tester")
}

// claude missing fails setup before anything is created.
func TestSetupNeedsClaude(t *testing.T) {
	t.Run("missing", func(t *testing.T) {
		f := newSetupFixture(t, "linux")
		if err := os.Remove(filepath.Join(f.tools, "claude")); err != nil {
			t.Fatal(err)
		}
		_, err := f.setup()
		if err == nil || !strings.Contains(err.Error(), "claude") || !strings.Contains(err.Error(), "not found") {
			t.Fatalf("want a clear error about the missing claude, got %v", err)
		}
		if setupPathExists(f.unit("main")) || setupPathExists(filepath.Join(f.home, ".agent-jobs/main")) {
			t.Error("setup created something although claude is missing")
		}
	})
	t.Run("login state unknown is not fatal", func(t *testing.T) {
		f := newSetupFixture(t, "linux")
		f.write(filepath.Join(f.tools, "claude"), "#!/bin/sh\necho 'error: unknown command auth' >&2\nexit 1\n", 0o755)
		setupWantAll(t, "summary", f.mustSetup(), "could not check the login")
	})
}

// A negative login answer is a warning, not a refusal: it can be wrong (a Mac over ssh). The service is
// registered, one line says what it means, and the next step names the login first.
func TestSetupNoLoginIsWarning(t *testing.T) {
	for goos, started := range map[string]string{"linux": "--user enable --now agent-jobs@main.service\n", "darwin": "bootstrap gui/501 "} {
		t.Run(goos, func(t *testing.T) {
			f := newSetupFixture(t, goos)
			f.flag("logged-out")
			out := f.mustSetup()
			setupWantAll(t, "calls", f.calls(), started)
			var warnings, next []string
			for _, l := range strings.Split(out, "\n") {
				if strings.Contains(l, "reports no login") {
					warnings = append(warnings, l)
				}
				if strings.HasPrefix(l, "Next step:") {
					next = append(next, l)
				}
			}
			if len(warnings) != 1 || len(next) != 1 {
				t.Fatalf("want one warning line and one next step line:\n%s", out)
			}
			setupWantAll(t, "warning", warnings[0], "warning:", "Claude Code reports no login here",
				"jobs will fail until it is logged in", "start `claude` once and use /login", "over ssh on a Mac this answer can be wrong")
			if !strings.HasPrefix(next[0], "Next step: first log in to Claude Code") {
				t.Errorf("the next step must name the login first: %s", next[0])
			}
			setupWantAll(t, "next step", next[0], "/login", "restart this Claude Code session")
			setupWantNone(t, "summary", out, "(logged in)")
		})
	}
	t.Run("the login comes first before any other next step", func(t *testing.T) {
		f := newSetupFixture(t, "linux")
		f.flag("logged-out")
		f.flag("no-session")
		setupWantAll(t, "summary", f.mustSetup(), "Next step: first log in to Claude Code", "daemon --agent main")
	})
}

// setupUserBus makes <runUserDir>/<uid>/bus a socket owned by this process's user and returns that runtime
// directory. The root is a short path: a socket path has a small length limit.
func setupUserBus(f *setupFixture) string {
	f.t.Helper()
	root, err := os.MkdirTemp("", "rt")
	if err != nil {
		f.t.Fatal(err)
	}
	f.t.Cleanup(func() { _ = os.RemoveAll(root) })
	f.env.runUserDir = root
	f.env.uid = os.Getuid()
	dir := filepath.Join(root, fmt.Sprint(f.env.uid))
	if err := os.MkdirAll(dir, 0o700); err != nil {
		f.t.Fatal(err)
	}
	l, err := net.Listen("unix", filepath.Join(dir, "bus"))
	if err != nil {
		f.t.Fatal(err)
	}
	f.t.Cleanup(func() { _ = l.Close() })
	return dir
}

// A login without XDG_RUNTIME_DIR but with the user's bus socket: setup and uninstall reach the user
// manager through that runtime directory, which only the systemctl and loginctl calls get.
func TestSetupFindsUserBusWithoutRuntimeDir(t *testing.T) {
	f := newSetupFixture(t, "linux")
	dir := setupUserBus(f)
	t.Setenv("FAKE_BUS_DIR", dir)
	out := f.mustSetup()
	setupWantNone(t, "summary", out, "no systemd user session")
	setupWantAll(t, "calls", f.calls(), "--user enable --now agent-jobs@main.service\n")
	if got := f.read(filepath.Join(f.dir, "loginctl-runtime-dir")); got != dir {
		t.Errorf("loginctl got XDG_RUNTIME_DIR=%q, want %q", got, dir)
	}
	if got := f.read(filepath.Join(f.dir, "claude-runtime-dir")); got != "" {
		t.Errorf("claude got XDG_RUNTIME_DIR=%q, want none", got)
	}
	if got := os.Getenv("XDG_RUNTIME_DIR"); got != "" {
		t.Errorf("setup changed its own environment: XDG_RUNTIME_DIR=%q", got)
	}
	out, err := f.uninstall()
	if err != nil {
		t.Fatalf("uninstall: %v\n%s", err, out)
	}
	setupWantAll(t, "calls", f.calls(), "--user disable --now agent-jobs@main.service\n", "--user daemon-reload\n")
	if f.has("active") {
		t.Error("uninstall did not stop the service")
	}
}

// The runtime directory is used only when XDG_RUNTIME_DIR is unset and the bus is the user's own socket.
func TestSetupRuntimeDirOnlyForOwnSocket(t *testing.T) {
	noSession := func(t *testing.T, f *setupFixture, dir string) {
		t.Helper()
		t.Setenv("FAKE_BUS_DIR", dir)
		setupWantAll(t, "summary", f.mustSetup(), "no systemd user session")
	}
	t.Run("the bus is not a socket", func(t *testing.T) {
		f := newSetupFixture(t, "linux")
		f.env.uid = os.Getuid()
		dir := filepath.Join(f.env.runUserDir, fmt.Sprint(f.env.uid))
		f.write(filepath.Join(dir, "bus"), "", 0o600)
		noSession(t, f, dir)
	})
	t.Run("the socket belongs to another user", func(t *testing.T) {
		f := newSetupFixture(t, "linux")
		dir := setupUserBus(f)
		f.env.uid = os.Getuid() + 1
		other := filepath.Join(f.env.runUserDir, fmt.Sprint(f.env.uid))
		if err := os.Rename(dir, other); err != nil {
			t.Fatal(err)
		}
		noSession(t, f, other)
	})
	t.Run("XDG_RUNTIME_DIR is set", func(t *testing.T) {
		f := newSetupFixture(t, "linux")
		dir := setupUserBus(f)
		t.Setenv("XDG_RUNTIME_DIR", f.home)
		noSession(t, f, dir)
	})
}

// claude found only inside a versioned directory moves with the next update: a stable location wins,
// and without one the summary says to run setup again after an update.
func TestSetupClaudeSurvivesUpdate(t *testing.T) {
	f := newSetupFixture(t, "linux")
	versioned := filepath.Join(f.home, "app/claude-code/2.1.5")
	if err := os.Rename(f.tools, versioned); err != nil && !os.IsNotExist(err) {
		f.write(filepath.Join(versioned, "claude"), setupFakeClaude, 0o755)
	}
	f.write(filepath.Join(versioned, "claude"), setupFakeClaude, 0o755)
	t.Setenv("PATH", versioned+":/usr/bin:/bin")
	stable := filepath.Join(f.home, ".local/bin")
	f.env.stableClaudeDirs = []string{stable}

	out := f.mustSetup("--agent", "one")
	setupWantAll(t, "unit", f.read(f.unit("one")), "Environment=\"PATH="+versioned+":")
	setupWantAll(t, "summary", out, "versioned", "run setup again")

	f.write(filepath.Join(stable, "claude"), setupFakeClaude, 0o755)
	f.stopFake()
	out = f.mustSetup("--agent", "two")
	setupWantAll(t, "unit", f.read(f.unit("two")), "Environment=\"PATH="+stable+":")
	setupWantNone(t, "unit", f.read(f.unit("two")), versioned)
	setupWantNone(t, "summary", out, "versioned")
}

// --dry-run says what would happen and changes nothing.
func TestSetupDryRunChangesNothing(t *testing.T) {
	for _, goos := range []string{"linux", "darwin"} {
		t.Run(goos, func(t *testing.T) {
			f := newSetupFixture(t, goos)
			out := f.mustSetup("--dry-run")
			setupWantNone(t, "calls", f.calls(), setupMutating...)
			if setupPathExists(filepath.Join(f.home, ".agent-jobs")) || setupPathExists(f.unit("main")) || setupPathExists(f.plist("main")) {
				t.Error("--dry-run created files")
			}
			setupWantAll(t, "summary", out, "dry run", "would")
		})
	}
}

// macOS: a launchd agent in ~/Library/LaunchAgents, bootstrapped into the user's gui domain.
func TestSetupMacRegistersAgent(t *testing.T) {
	f := newSetupFixture(t, "darwin")
	f.flag("bootstrap-busy") // launchd answers "5: Input/output error" once; setup tries again
	out := f.mustSetup()
	plist := f.read(f.plist("main"))
	setupWantAll(t, "plist", plist,
		"<string>com.agent-jobs.main</string>", "<string>"+f.env.self+"</string>",
		"<string>"+f.tools+":", "<string>"+f.home+"/.agent-jobs/main/daemon.log</string>",
		"<key>AbandonProcessGroup</key>", "managed-by: agent-jobs setup sha256=")
	setupWantNone(t, "plist", plist, "{{")
	if !strings.HasSuffix(plist, "-->\n</dict>\n</plist>\n") {
		t.Errorf("the marker must be a comment inside the top-level dict, the file must end with </plist>:\n%s", plist)
	}
	setupWantAll(t, "calls", f.calls(), "bootstrap gui/501 "+f.plist("main")+"\n")
	setupWantAll(t, "summary", out, "com.agent-jobs.main", "Next step:")
}

// macOS: an outdated plist of ours is replaced with bootout and bootstrap.
func TestSetupMacUpdatesOutdatedPlist(t *testing.T) {
	f := newSetupFixture(t, "darwin")
	f.mustSetup()
	launcher := filepath.Join(f.home, ".agent-jobs/bin/agent-jobs")
	f.write(launcher, "#!/bin/sh\n", 0o755)
	f.calls()
	f.mustSetup()
	setupWantAll(t, "plist", f.read(f.plist("main")), "<string>"+launcher+"</string>")
	calls := f.calls()
	out, in := strings.Index(calls, "bootout gui/501/com.agent-jobs.main\n"), strings.Index(calls, "bootstrap gui/501 ")
	if out < 0 || in < out {
		t.Errorf("want bootout, then bootstrap:\n%s", calls)
	}
}

// The service was started but the daemon never answered: an error that names where the log is.
func TestSetupDaemonDoesNotAnswer(t *testing.T) {
	f := newSetupFixture(t, "linux")
	f.flag("start-silent")
	f.env.waitFor = 50 * time.Millisecond
	_, err := f.setup()
	if err == nil {
		t.Fatal("want an error when the daemon does not answer")
	}
	setupWantAll(t, "error", err.Error(), "did not answer", "journalctl --user -u agent-jobs@main.service")
}

// A daemon already running outside a service (a terminal) is not fought over.
func TestSetupDaemonRunsOutsideService(t *testing.T) {
	f := newSetupFixture(t, "linux")
	f.flag("outside")
	out := f.mustSetup()
	setupWantNone(t, "calls", f.calls(), setupMutating...)
	if setupPathExists(f.unit("main")) {
		t.Error("a unit was written although a daemon runs outside a service")
	}
	setupWantAll(t, "summary", out, "already runs outside", "run setup again")
}

// A path a service file cannot carry safely is refused, not written.
func TestSetupRefusesUnsafePath(t *testing.T) {
	f := newSetupFixture(t, "linux")
	f.env.self = filepath.Join(f.home, "odd%dir", "agent-jobs")
	f.write(f.env.self, "#!/bin/sh\n", 0o755)
	if _, err := f.setup(); err == nil || !strings.Contains(err.Error(), "odd%dir") {
		t.Fatalf("want an error naming the path, got %v", err)
	}
	if setupPathExists(f.unit("main")) {
		t.Error("a unit with an unsafe path was written")
	}
}

// The real probe: a daemon is up only when daemon.json names a live pid and the daemon lock is held.
func TestSetupDaemonProbe(t *testing.T) {
	dir := t.TempDir()
	if realDaemonUp(dir) {
		t.Fatal("an empty state dir has no daemon")
	}
	info := fmt.Sprintf(`{"version":"x","pid":%d,"started_at":"2026-01-01T00:00:00Z","binary":{}}`, os.Getpid())
	if err := os.WriteFile(filepath.Join(dir, jobs.DaemonInfoFile), []byte(info), 0o600); err != nil {
		t.Fatal(err)
	}
	if realDaemonUp(dir) {
		t.Fatal("a stale daemon.json whose pid lives again is not a daemon: nobody holds the lock")
	}
	lock, err := os.OpenFile(filepath.Join(dir, "daemon.lock"), os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	defer lock.Close()
	if err := syscall.Flock(int(lock.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		t.Fatal(err)
	}
	if !realDaemonUp(dir) {
		t.Fatal("daemon.json with a live pid and a held lock is a running daemon")
	}
}

// The real job count reads the agent's store; a fresh agent has none running.
func TestSetupCountsRunningJobs(t *testing.T) {
	f := newSetupFixture(t, "linux")
	f.mustSetup()
	n, err := realRunningJobs("main")
	if err != nil || n != 0 {
		t.Fatalf("running jobs of a fresh agent: %d, %v", n, err)
	}
	if n, err := realRunningJobs("never-set-up"); err != nil || n != 0 {
		t.Fatalf("an agent without state: %d, %v", n, err)
	}
	if setupPathExists(filepath.Join(f.home, ".agent-jobs/never-set-up")) {
		t.Error("counting jobs created state")
	}
}

// uninstall stops and removes only what setup made; the state stays and the summary names it.
func TestUninstallRemovesOnlyOwnService(t *testing.T) {
	t.Run("linux", func(t *testing.T) {
		f := newSetupFixture(t, "linux")
		f.mustSetup()
		f.calls()
		out, err := f.uninstall()
		if err != nil {
			t.Fatal(err)
		}
		setupWantAll(t, "calls", f.calls(), "--user disable --now agent-jobs@main.service\n", "--user daemon-reload\n")
		if setupPathExists(f.unit("main")) {
			t.Error("the unit is still there")
		}
		state := filepath.Join(f.home, ".agent-jobs/main")
		if !setupPathExists(filepath.Join(state, "orchestrator.md")) {
			t.Error("uninstall removed state")
		}
		setupWantAll(t, "summary", out, state, "removed")
		out, err = f.uninstall()
		if err != nil {
			t.Fatal(err)
		}
		setupWantNone(t, "calls of a second uninstall", f.calls(), setupMutating...)
		setupWantAll(t, "summary", out, "nothing to remove", state)
	})
	t.Run("darwin", func(t *testing.T) {
		f := newSetupFixture(t, "darwin")
		f.mustSetup()
		f.calls()
		out, err := f.uninstall()
		if err != nil {
			t.Fatal(err)
		}
		setupWantAll(t, "calls", f.calls(), "bootout gui/501/com.agent-jobs.main\n")
		if setupPathExists(f.plist("main")) {
			t.Error("the plist is still there")
		}
		setupWantAll(t, "summary", out, filepath.Join(f.home, ".agent-jobs/main"), "removed")
	})
}

func TestUninstallLeavesForeignServiceAlone(t *testing.T) {
	f := newSetupFixture(t, "linux")
	tpl := filepath.Join(f.home, ".config/systemd/user/agent-jobs@.service")
	f.write(tpl, "[Service]\nExecStart=/x daemon --agent %i\n", 0o644)
	f.write(f.unit("main"), "[Service]\nExecStart=/y daemon --agent main\n", 0o644)
	f.flag("active")
	out, err := f.uninstall()
	if err != nil {
		t.Fatal(err)
	}
	setupWantNone(t, "calls", f.calls(), setupMutating...)
	if !setupPathExists(tpl) || !setupPathExists(f.unit("main")) {
		t.Error("uninstall removed a unit that setup did not make")
	}
	setupWantAll(t, "summary", out, "left alone", f.unit("main"), filepath.Join(f.home, ".agent-jobs/main"))
}

// F3: a setup that leaves more than one agent on the machine says that sessions now need
// AGENT_JOBS_AGENT; the first agent's setup has nothing to say about it.
func TestSetupSecondAgentSaysSessionsNeedAgent(t *testing.T) {
	f := newSetupFixture(t, "linux")
	setupWantNone(t, "the first agent", f.mustSetup(), "AGENT_JOBS_AGENT")
	f.stopFake()
	dry := f.mustSetup("--agent", "two", "--dry-run")
	setupWantAll(t, "dry run of a second agent", dry, "note:", "2 agents (main, two)", "AGENT_JOBS_AGENT", "from now on")
	out := f.mustSetup("--agent", "two")
	setupWantAll(t, "a second agent", out, "note:", "2 agents (main, two)", "from now on", `"env": {"AGENT_JOBS_AGENT": "two"}`, "gh pr merge runs unchecked")
	// A repeat still says what sessions need, without «from now on».
	again := f.mustSetup("--agent", "two")
	setupWantAll(t, "a repeat", again, "2 agents (main, two)", "AGENT_JOBS_AGENT")
	setupWantNone(t, "a repeat", again, "from now on")
}

// N1: setup (and init, which it runs) never overwrites an orchestrator.md the user changed: the file
// stays, one line says so, and the new version is put next to it. A file that is exactly a text
// agent-jobs shipped earlier is replaced.
func TestSetupKeepsEditedOrchestratorDoc(t *testing.T) {
	f := newSetupFixture(t, "linux")
	f.mustSetup()
	doc := filepath.Join(f.home, ".agent-jobs/main/orchestrator.md")
	shipped := f.read(doc)
	if tpl, err := agentjobs.Templates.ReadFile("prompts/orchestrator.md"); err != nil || shipped != string(tpl) {
		t.Fatalf("the first setup did not write the shipped text: %v", err)
	}
	if sum := sha256.Sum256([]byte(shipped)); !shippedOrchestratorDocs[hex.EncodeToString(sum[:])] {
		t.Fatal("the shipped orchestrator.md is not in shippedOrchestratorDocs: add its sha256, or the next version cannot replace it")
	}
	setupWantNone(t, "an untouched file", f.mustSetup(), "kept")
	if setupPathExists(doc + ".new") {
		t.Fatal("a copy was put next to an untouched file")
	}

	edited := shipped + "\nMy own rule: never merge on a Friday.\n"
	f.write(doc, edited, 0o600)
	dry := f.mustSetup("--dry-run")
	setupWantAll(t, "dry run over an edited file", dry, "note:", doc+" was edited here and is kept", doc+".new")
	if setupPathExists(doc + ".new") {
		t.Fatal("the dry run wrote the copy")
	}
	out := f.mustSetup()
	setupWantAll(t, "an edited file", out, "note:", doc+" was edited here and is kept", doc+".new")
	if f.read(doc) != edited {
		t.Fatal("setup overwrote an edited orchestrator.md")
	}
	if f.read(doc+".new") != shipped {
		t.Fatal("the new version is not next to the kept file")
	}

	// An earlier shipped text is the tool's own: it is replaced, with nothing to say.
	earlier := "duties as an earlier version shipped them\n"
	sum := sha256.Sum256([]byte(earlier))
	shippedOrchestratorDocs[hex.EncodeToString(sum[:])] = true
	defer delete(shippedOrchestratorDocs, hex.EncodeToString(sum[:]))
	f.write(doc, earlier, 0o600)
	setupWantNone(t, "an earlier shipped text", f.mustSetup(), "kept")
	if f.read(doc) != shipped {
		t.Fatal("an earlier shipped text was not replaced")
	}
}

// N2: a service that setup did not write is left alone, but a daemon of another version behind it is
// named, with what to do.
func TestSetupNamesOldDaemonBehindForeignService(t *testing.T) {
	f := newSetupFixture(t, "linux")
	t.Setenv("FAKE_VERSION", "0.0.1-old")
	f.mustSetup()
	t.Setenv("FAKE_VERSION", jobs.Version)
	f.write(f.unit("main"), strings.Replace(f.read(f.unit("main")), "RestartSec=5", "RestartSec=30", 1), 0o644)
	f.calls()
	out := f.mustSetup()
	setupWantNone(t, "calls", f.calls(), setupMutating...)
	setupWantAll(t, "summary", out, "left alone", "the daemon runs agent-jobs 0.0.1-old", "restart it yourself")
}

// N3: an agent directory that has a job database but lost its orchestrator.md is still an agent: setup
// without a name picks it instead of planning a second one, «main».
func TestSetupCountsAgentWithoutOrchestratorDoc(t *testing.T) {
	f := newSetupFixture(t, "linux")
	f.mustSetup("--agent", "old")
	if err := os.Remove(filepath.Join(f.home, ".agent-jobs/old/orchestrator.md")); err != nil {
		t.Fatal(err)
	}
	out := f.mustSetup("--dry-run")
	setupWantAll(t, "dry run", out, `agent "old"`)
	setupWantNone(t, "dry run", out, `agent "main"`)
}

// Review 2b22 N1: every orchestrator.md text that the history of a release tag carries is in the list,
// so an untouched file of any released version is replaced and not taken for the user's own. The log
// shows merge commits against each parent: a text can be born in a merge.
func TestShippedOrchestratorDocsCoverReleaseHistory(t *testing.T) {
	git := func(args ...string) []byte {
		t.Helper()
		out, err := exec.Command("git", append([]string{"-C", filepath.Join("..", "..")}, args...)...).Output()
		if err != nil {
			t.Fatalf("git %v: %v", args, err)
		}
		return out
	}
	if exec.Command("git", "-C", filepath.Join("..", ".."), "rev-parse", "--git-dir").Run() != nil {
		t.Skip("not a git checkout")
	}
	tags := strings.Fields(string(git("for-each-ref", "--format=%(refname)", "refs/tags/v*")))
	if len(tags) == 0 {
		t.Skip("no release tags here")
	}
	log := git(append(append([]string{"log", "-m", "--full-history", "--raw", "--no-abbrev", "--no-renames", "--format=%H"},
		tags...), "--", "prompts/orchestrator.md")...)
	seen := map[string]bool{}
	for _, line := range strings.Split(string(log), "\n") {
		// ":100644 100644 <old blob> <new blob> M\tprompts/orchestrator.md"
		w := strings.Fields(line)
		if len(w) < 6 || !strings.HasPrefix(w[0], ":") || strings.Trim(w[3], "0") == "" || seen[w[3]] {
			continue
		}
		seen[w[3]] = true
		sum := sha256.Sum256(git("cat-file", "blob", w[3]))
		if h := hex.EncodeToString(sum[:]); !shippedOrchestratorDocs[h] {
			t.Errorf("a released orchestrator.md (blob %s) is not in shippedOrchestratorDocs: add %q", w[3], h)
		}
	}
	if len(seen) == 0 {
		t.Fatal("the release tags show no orchestrator.md text: the log was not read")
	}
}

// Review 2b22 N4: once orchestrator.md.new holds the current text, init and setup neither write it
// again nor repeat the advice to merge it; a copy of an older text is renewed and named once.
func TestSetupQuietWhenNewOrchestratorDocIsCurrent(t *testing.T) {
	f := newSetupFixture(t, "linux")
	f.mustSetup()
	doc := filepath.Join(f.home, ".agent-jobs/main/orchestrator.md")
	shipped := f.read(doc)
	f.write(doc, shipped+"\nMy own rule.\n", 0o600)
	runInit := func() string {
		t.Helper()
		return captureStdout(t, func() error { return cmdInit([]string{"--agent", "main"}) })
	}
	setupWantAll(t, "the first init over an edited file", runInit(), "was edited here", doc+".new", "merge it by hand")

	past := time.Date(2000, 1, 1, 0, 0, 0, 0, time.UTC)
	if err := os.Chtimes(doc+".new", past, past); err != nil {
		t.Fatal(err)
	}
	setupWantNone(t, "a repeated init", runInit(), "merge it by hand", ".new")
	setupWantNone(t, "a repeated setup", f.mustSetup(), "merge it by hand", "orchestrator.md.new")
	setupWantNone(t, "a repeated dry run", f.mustSetup("--dry-run"), "merge it by hand", "orchestrator.md.new")
	if st, err := os.Stat(doc + ".new"); err != nil || !st.ModTime().Equal(past) {
		t.Fatalf("the current copy was written again: %v %v", st, err)
	}

	f.write(doc+".new", "the text of an older version\n", 0o600)
	setupWantAll(t, "a setup over an old copy", f.mustSetup(), "merge it by hand", doc+".new")
	if f.read(doc+".new") != shipped {
		t.Fatal("an old copy was not renewed")
	}
}

// When uninstall removes the service of the last agent, one line says what is left on disk and how to
// remove it; uninstall deletes none of it. While another agent still has a service the line is absent.
func TestUninstallOfLastServiceSaysWhatIsLeft(t *testing.T) {
	f := newSetupFixture(t, "linux")
	f.mustSetup()
	f.stopFake()
	f.mustSetup("--agent", "two")
	root := filepath.Join(f.home, ".agent-jobs")
	// The launcher the plugin made: a link into the plugin's data directory, which is gone already.
	launcher := filepath.Join(root, "bin", "agent-jobs")
	if err := os.MkdirAll(filepath.Dir(launcher), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(f.home, ".claude/plugins/data/agent-jobs-agent-jobs/bin/agent-jobs-v1.0.0-linux-amd64"), launcher); err != nil {
		t.Fatal(err)
	}
	out, err := f.uninstall("--agent", "two")
	if err != nil {
		t.Fatal(err)
	}
	setupWantNone(t, "summary while main still has a service", out, "left:")
	out, err = f.uninstall("--agent", "main")
	if err != nil {
		t.Fatal(err)
	}
	var left []string
	for _, line := range strings.Split(out, "\n") {
		if strings.HasPrefix(line, "  left:") {
			left = append(left, line)
		}
	}
	if len(left) != 1 {
		t.Fatalf("want one line that says what is left, got %d:\n%s", len(left), out)
	}
	setupWantAll(t, "the line", left[0], root, "bin/agent-jobs", "/plugin", "rm -r "+root, "nothing was deleted")
	for _, p := range []string{filepath.Join(root, "main", "orchestrator.md"), filepath.Join(root, "two", "orchestrator.md")} {
		if !setupPathExists(p) {
			t.Errorf("uninstall deleted %s", p)
		}
	}
	if _, err := os.Lstat(launcher); err != nil {
		t.Errorf("uninstall deleted the launcher link: %v", err)
	}
	// Nothing was removed by a second run, so it has no such line.
	out, err = f.uninstall("--agent", "main")
	if err != nil {
		t.Fatal(err)
	}
	setupWantNone(t, "summary of a second uninstall", out, "left:")
}
