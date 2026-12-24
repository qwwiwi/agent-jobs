package main

// `agent-jobs setup` and `agent-jobs uninstall`: the agent's state plus the background service of the
// current user (a systemd user unit on Linux, a launchd agent on macOS), rendered from the templates in
// deploy/. No sudo, no download. The service file carries a marker line with the hash of the rest, so
// setup and uninstall can prove a file is theirs and untouched; anything else is left alone.

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"encoding/xml"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/qwwiwi/agent-jobs/deploy"
	"github.com/qwwiwi/agent-jobs/internal/jobs"
	"github.com/qwwiwi/agent-jobs/internal/store"
)

// setupMarker starts the last line of a service file that setup wrote; the hex digest after it is the
// SHA-256 of everything before that line.
const setupMarker = "managed-by: agent-jobs setup sha256="

// setupEnv is what setup and uninstall see of the machine; the tests replace parts of it.
type setupEnv struct {
	goos string
	home string // the user's home directory
	self string // this binary
	uid  int
	user string
	out  io.Writer

	systemctl, launchctl, loginctl string

	// stableClaudeDirs are checked when claude is not on PATH, or only inside a versioned directory.
	stableClaudeDirs []string

	runUserDir string // holds the per-user runtime directories, /run/user

	waitFor time.Duration // how long to wait for the daemon after a start
	poll    time.Duration

	daemonUp    func(stateDir string) bool
	runningJobs func(agent string) (int, error)
}

func setupEnvOr(name, fallback string) string {
	if v := os.Getenv(name); v != "" {
		return v
	}
	return fallback
}

func defaultSetupEnv() *setupEnv {
	home, _ := os.UserHomeDir()
	self, err := os.Executable()
	if err != nil {
		self = os.Args[0]
	}
	name := os.Getenv("USER")
	if u, err := user.Current(); name == "" && err == nil {
		name = u.Username
	}
	return &setupEnv{
		goos: runtime.GOOS, home: home, self: self, uid: os.Getuid(), user: name, out: os.Stdout,
		// The overrides are test hooks, as AGENT_JOBS_SYSTEMCTL is for scripts/install-linux.sh.
		systemctl:        setupEnvOr("AGENT_JOBS_SYSTEMCTL", "systemctl"),
		launchctl:        setupEnvOr("AGENT_JOBS_LAUNCHCTL", "launchctl"),
		loginctl:         setupEnvOr("AGENT_JOBS_LOGINCTL", "loginctl"),
		stableClaudeDirs: []string{filepath.Join(home, ".local", "bin"), "/opt/homebrew/bin", "/usr/local/bin"},
		runUserDir:       "/run/user",
		waitFor:          20 * time.Second,
		poll:             200 * time.Millisecond,
		daemonUp:         realDaemonUp,
		runningJobs:      realRunningJobs,
	}
}

func cmdSetup(args []string) error     { return runSetup(defaultSetupEnv(), args) }
func cmdUninstall(args []string) error { return runUninstall(defaultSetupEnv(), args) }

// run executes a service-manager command and returns its trimmed output.
func (e *setupEnv) run(name string, args ...string) (string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, name, args...)
	if name == e.systemctl || name == e.loginctl {
		cmd.Env = e.userBusEnv()
	}
	out, err := cmd.CombinedOutput()
	return strings.TrimSpace(string(out)), err
}

// userBusEnv is the environment of a systemctl or loginctl call. Some logins do not set XDG_RUNTIME_DIR
// although the user manager runs: then the user's own bus socket names the directory. nil (this process's
// environment, unchanged) in every other case.
func (e *setupEnv) userBusEnv() []string {
	if os.Getenv("XDG_RUNTIME_DIR") != "" {
		return nil
	}
	dir := filepath.Join(e.runUserDir, strconv.Itoa(e.uid))
	fi, err := os.Stat(filepath.Join(dir, "bus"))
	if err != nil || fi.Mode()&os.ModeSocket == 0 {
		return nil
	}
	if st, ok := fi.Sys().(*syscall.Stat_t); !ok || int(st.Uid) != e.uid {
		return nil
	}
	return append(os.Environ(), "XDG_RUNTIME_DIR="+dir)
}

// must is run for a call that has to succeed: the error carries the command and what it printed.
func (e *setupEnv) must(name string, args ...string) error {
	out, err := e.run(name, args...)
	if err != nil {
		return fmt.Errorf("%s %s: %w: %s", filepath.Base(name), strings.Join(args, " "), err, out)
	}
	return nil
}

func setupPathExists(path string) bool {
	_, err := os.Lstat(path)
	return err == nil
}

func setupIsExecutable(path string) bool {
	fi, err := os.Stat(path)
	return err == nil && fi.Mode().IsRegular() && fi.Mode()&0o111 != 0
}

// serviceBin is what the service runs: the stable launcher path when the plugin installed the binary
// (a plugin update then takes effect after a restart), else this binary.
func (e *setupEnv) serviceBin() string {
	launcher := filepath.Join(e.home, ".agent-jobs", "bin", "agent-jobs")
	if setupIsExecutable(launcher) {
		return launcher
	}
	return e.self
}

// setupAgents lists, sorted, the directories under the state home that hold one of the marker files.
func setupAgents(home string, markers ...string) []string {
	seen := map[string]bool{}
	var names []string
	for _, marker := range markers {
		found, _ := filepath.Glob(filepath.Join(home, "*", marker))
		for _, f := range found {
			if name := filepath.Base(filepath.Dir(f)); !seen[name] {
				seen[name] = true
				names = append(names, name)
			}
		}
	}
	sort.Strings(names)
	return names
}

// setupSeveralAgentsNote is the summary line of a setup that leaves more than one agent on the machine
// ("" with one): the plugin picks the only agent by itself, but with several a session has to name its
// own. agents are the directories with an orchestrator.md, as the plugin's scripts count them.
func setupSeveralAgentsNote(agents []string, agent string, created bool) string {
	if !slices.Contains(agents, agent) {
		agents = append(slices.Clone(agents), agent)
		sort.Strings(agents)
	}
	if len(agents) < 2 {
		return ""
	}
	when := "a Claude Code session has to"
	if created {
		when = "from now on a Claude Code session has to"
	}
	return fmt.Sprintf("this machine has %d agents (%s): %s name its agent, or the plugin's tools and reminders stay off in it and gh pr merge runs unchecked. "+
		`Put "env": {"AGENT_JOBS_AGENT": %q} into the Claude Code settings this agent's sessions read (the project's .claude/settings.json, or ~/.claude/settings.json for every session)`,
		len(agents), strings.Join(agents, ", "), when, agent)
}

// pickSetupAgent: the name given, else the only agent that was set up, else "main".
func pickSetupAgent(given string) (string, error) {
	if given != "" {
		return given, nil
	}
	home, err := jobs.Home()
	if err != nil {
		return "", err
	}
	// An agent is a directory with its duties file or its job database: one that lost orchestrator.md
	// is still the agent to pick, not a reason to plan a second one.
	names := setupAgents(home, "orchestrator.md", "jobs.db")
	switch len(names) {
	case 0:
		return "main", nil
	case 1:
		return names[0], nil
	}
	return "", fmt.Errorf("several agents exist here (%s): name one with --agent NAME", strings.Join(names, ", "))
}

// --- claude -------------------------------------------------------------------------------------

var (
	reSetupVersionDir  = regexp.MustCompile(`^v?\d+\.\d+(\.\d+)*([-+].*)?$`)
	reSetupNotLoggedIn = regexp.MustCompile(`"loggedIn"\s*:\s*false`)
	reSetupUnitPath    = regexp.MustCompile(`^[A-Za-z0-9/._+@, -]+$`)
	errSetupNoClaude   = errors.New("claude was not found")
)

type setupClaude struct {
	path      string
	dir       string // goes first in the service's PATH; "" when the config names an absolute path
	versioned bool   // found only inside a versioned directory: the next update moves it
	login     string // "logged in", or why that is not known to be so
	noLogin   bool   // claude answered that nobody is logged in
}

// setupVersionedPath: one of the directories on the way to path is named like a version (2.1.5, v20.11.0).
func setupVersionedPath(path string) bool {
	for _, part := range strings.Split(filepath.Dir(path), string(filepath.Separator)) {
		if reSetupVersionDir.MatchString(part) {
			return true
		}
	}
	return false
}

// findClaude resolves the claude binary the daemon will start, the way the daemon will (config
// claude_bin, else `claude` on PATH), and asks it whether it is logged in; a "no" is reported, not
// refused, because it can be wrong (a Mac over ssh). A service has a short PATH, so the directory found
// here goes into the service's PATH. The link in a stable directory is kept as found (never resolved):
// Claude Code updates move the target between versioned directories.
func (e *setupEnv) findClaude(configured string) (setupClaude, error) {
	name := configured
	if name == "" {
		name = "claude"
	}
	var c setupClaude
	if filepath.IsAbs(name) {
		if !setupIsExecutable(name) {
			return c, fmt.Errorf("%w: config claude_bin names %s, which is not an executable file", errSetupNoClaude, name)
		}
		c.path = name
	} else {
		hit, err := exec.LookPath(name)
		if err == nil {
			if abs, err := filepath.Abs(hit); err == nil {
				hit = abs
			}
		} else {
			hit = ""
		}
		if hit == "" || setupVersionedPath(hit) {
			for _, d := range e.stableClaudeDirs {
				if p := filepath.Join(d, name); setupIsExecutable(p) && !setupVersionedPath(p) {
					hit = p
					break
				}
			}
		}
		if hit == "" {
			return c, fmt.Errorf("%w on PATH: install Claude Code, check that `%s` starts in this terminal, then run setup again", errSetupNoClaude, name)
		}
		c.path, c.dir, c.versioned = hit, filepath.Dir(hit), setupVersionedPath(hit)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, c.path, "auth", "status").CombinedOutput()
	switch {
	case reSetupNotLoggedIn.Match(out):
		c.login, c.noLogin = "no login reported", true
	case err != nil:
		c.login = "could not check the login (`claude auth status` did not work); if jobs fail at once, start `claude` and log in"
	default:
		c.login = "logged in"
	}
	return c, nil
}

// servicePath is the PATH the service gets: claude's directory first, then git's, then the usual ones.
func (e *setupEnv) servicePath(claudeDir string) []string {
	dirs := []string{claudeDir}
	if git, err := exec.LookPath("git"); err == nil && filepath.IsAbs(git) {
		dirs = append(dirs, filepath.Dir(git))
	}
	dirs = append(dirs, filepath.Join(e.home, ".local", "bin"))
	if e.goos == "darwin" {
		dirs = append(dirs, "/opt/homebrew/bin")
	}
	dirs = append(dirs, "/usr/local/bin", "/usr/bin", "/bin")
	if e.goos == "darwin" {
		dirs = append(dirs, "/usr/sbin", "/sbin")
	}
	var out []string
	seen := map[string]bool{}
	for _, d := range dirs {
		if d != "" && !seen[d] {
			seen[d] = true
			out = append(out, d)
		}
	}
	return out
}

// --- the daemon ---------------------------------------------------------------------------------

func setupReadDaemon(stateDir string) *jobs.DaemonInfo {
	b, err := os.ReadFile(filepath.Join(stateDir, jobs.DaemonInfoFile))
	if err != nil {
		return nil
	}
	var d jobs.DaemonInfo
	if json.Unmarshal(b, &d) != nil {
		return nil
	}
	return &d
}

func setupPidAlive(pid int) bool {
	if pid <= 1 {
		return false
	}
	err := syscall.Kill(pid, 0)
	return err == nil || errors.Is(err, syscall.EPERM)
}

// realDaemonUp: a daemon of this state runs now. daemon.json alone can be stale (its pid may live again
// as another process), so the daemon's lock decides: a running daemon holds it for its whole life.
func realDaemonUp(stateDir string) bool {
	d := setupReadDaemon(stateDir)
	if d == nil || !setupPidAlive(d.PID) {
		return false
	}
	f, err := os.OpenFile(filepath.Join(stateDir, "daemon.lock"), os.O_RDWR, 0)
	if err != nil {
		return false
	}
	defer f.Close()
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		return true
	}
	_ = syscall.Flock(int(f.Fd()), syscall.LOCK_UN)
	return false
}

// realRunningJobs counts the agent's running jobs without creating or migrating any state.
func realRunningJobs(agent string) (int, error) {
	dir, err := jobs.StateDir(agent)
	if err != nil {
		return 0, err
	}
	if _, err := os.Stat(filepath.Join(dir, "jobs.db")); err != nil {
		return 0, nil
	}
	m, err := openReadOnly(agent)
	if err != nil {
		return 0, err
	}
	defer m.Close()
	running, err := m.Store.ListByStatus(store.StatusRunning)
	return len(running), err
}

// waitForDaemon returns once a daemon that started after `before` was read has written daemon.json.
func (e *setupEnv) waitForDaemon(stateDir string, before *jobs.DaemonInfo, logs string) error {
	deadline := time.Now().Add(e.waitFor)
	for {
		if d := setupReadDaemon(stateDir); d != nil && setupPidAlive(d.PID) &&
			(before == nil || d.PID != before.PID || !d.StartedAt.Equal(before.StartedAt)) {
			return nil
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("the service was started, but the daemon did not answer within %s; look at its log: %s", e.waitFor, logs)
		}
		time.Sleep(e.poll)
	}
}

// installedVersion asks the binary the service runs for its version (it may be newer than this process
// when the plugin has just updated it); this process's own version when it does not say.
func (e *setupEnv) installedVersion(bin string) string {
	if bin != e.self {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		out, err := exec.CommandContext(ctx, bin, "version").Output()
		if v, ok := strings.CutPrefix(strings.TrimSpace(string(out)), "agent-jobs "); err == nil && ok && v != "" {
			return v
		}
	}
	return jobs.Version
}

// daemonOutdated says why the running daemon needs a restart ("" when it does not).
func (e *setupEnv) daemonOutdated(stateDir, bin string) string {
	d := setupReadDaemon(stateDir)
	if d == nil {
		return ""
	}
	if installed := e.installedVersion(bin); d.Version != installed {
		return fmt.Sprintf("the daemon runs agent-jobs %s, the installed binary is %s", jobs.Printable(d.Version, 64), installed)
	}
	return ""
}

// --- service files ------------------------------------------------------------------------------

type setupFileState int

const (
	setupFileNone    setupFileState = iota
	setupFileOurs                   // written by setup and not changed since
	setupFileForeign                // anything else: another installer, written by hand, or ours but edited
)

// setupClassifyFile reads a service file and says whose it is.
func setupClassifyFile(path string) (setupFileState, []byte, error) {
	b, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return setupFileNone, nil, nil
	}
	if err != nil {
		return setupFileNone, nil, err
	}
	// Ours when the marker line carries the hash of the file without that line.
	text := string(b)
	at := strings.LastIndex(text, setupMarker)
	if at < 0 {
		return setupFileForeign, b, nil
	}
	start := strings.LastIndex(text[:at], "\n") + 1
	end := strings.Index(text[at:], "\n")
	digest := text[at+len(setupMarker):]
	if end < 0 || len(digest) < 64 {
		return setupFileForeign, b, nil
	}
	sum := sha256.Sum256([]byte(text[:start] + text[at+end+1:]))
	if digest[:64] != hex.EncodeToString(sum[:]) {
		return setupFileForeign, b, nil
	}
	return setupFileOurs, b, nil
}

// setupWithMarker adds the marker line (inside the file format's comment) to a rendered service file: before
// the last line that is `before`, or at the end when before is "".
func setupWithMarker(body, before, open, closing string) ([]byte, error) {
	sum := sha256.Sum256([]byte(body))
	line := open + setupMarker + hex.EncodeToString(sum[:]) + closing + "\n"
	if before == "" {
		return []byte(body + line), nil
	}
	at := strings.LastIndex(body, before+"\n")
	if at < 0 || (at > 0 && body[at-1] != '\n') {
		return nil, fmt.Errorf("the embedded service template has no line %q", before)
	}
	return []byte(body[:at] + line + body[at:]), nil
}

func setupWriteFile(path string, content []byte) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, content, 0o644); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

// setupService is one background service of one agent, as the OS's service manager knows it.
type setupService interface {
	name() string            // what the person sees: the unit or the label
	file() string            // the file setup writes
	render() ([]byte, error) // its content, marker included
	unavailable() string     // why no service can be registered here ("" when one can)
	other() string           // another definition of this service that setup would shadow ("" none)
	active() bool
	start(wasActive bool) error // after the file was written: register and (re)start
	restart() error
	remove() error // stop, deregister and delete the file
	startHint() string
	logsHint() string
	note() string // something the person should know about this service ("" nothing)
}

func (e *setupEnv) service(agent, stateDir, bin string, path []string) (setupService, error) {
	switch e.goos {
	case "linux":
		conf := setupEnvOr("XDG_CONFIG_HOME", filepath.Join(e.home, ".config"))
		return &systemdService{e: e, agent: agent, bin: bin, path: path, dir: filepath.Join(conf, "systemd", "user")}, nil
	case "darwin":
		return &launchdService{e: e, agent: agent, bin: bin, path: path, stateDir: stateDir}, nil
	}
	return nil, fmt.Errorf("setup registers a service on Linux (systemd) and macOS (launchd) only; on %s run the daemon yourself: %s daemon --agent %s", e.goos, bin, agent)
}

// setupReplaceLine replaces the single line of text that starts with prefix.
func setupReplaceLine(text, prefix, line string) (string, error) {
	lines := strings.Split(text, "\n")
	n := 0
	for i, l := range lines {
		if strings.HasPrefix(l, prefix) {
			lines[i] = line
			n++
		}
	}
	if n != 1 {
		return "", fmt.Errorf("the embedded service template has %d lines starting with %q, want one", n, prefix)
	}
	return strings.Join(lines, "\n"), nil
}

// --- systemd (Linux) ----------------------------------------------------------------------------

type systemdService struct {
	e     *setupEnv
	agent string
	bin   string
	path  []string
	dir   string // ~/.config/systemd/user
}

func (s *systemdService) name() string { return "agent-jobs@" + s.agent + ".service" }
func (s *systemdService) file() string { return filepath.Join(s.dir, s.name()) }

func (s *systemdService) sc(args ...string) error {
	return s.e.must(s.e.systemctl, append([]string{"--user"}, args...)...)
}

// render turns the shared template into this agent's own unit: the binary and the PATH are the ones
// found at setup time. The file is an instance unit (agent-jobs@NAME.service), so it belongs to one
// agent and %i keeps working.
func (s *systemdService) render() ([]byte, error) {
	for _, p := range append([]string{s.bin}, s.path...) {
		if !reSetupUnitPath.MatchString(p) {
			return nil, fmt.Errorf("the path %q has characters a systemd unit cannot carry safely; move it, or run the daemon yourself: %s daemon --agent %s", p, s.bin, s.agent)
		}
	}
	i := strings.Index(deploy.SystemdUnit, "[Unit]")
	if i < 0 {
		return nil, errors.New("the embedded systemd template has no [Unit] section")
	}
	bin := s.bin
	if strings.Contains(bin, " ") {
		bin = `"` + bin + `"`
	}
	body, err := setupReplaceLine(deploy.SystemdUnit[i:], "ExecStart=", "ExecStart="+bin+" daemon --agent %i")
	if err != nil {
		return nil, err
	}
	body, err = setupReplaceLine(body, "Environment=PATH=", `Environment="PATH=`+strings.Join(s.path, ":")+`"`)
	if err != nil {
		return nil, err
	}
	head := "# agent-jobs daemon of the agent " + s.agent + ". Written by `agent-jobs setup`; `agent-jobs uninstall --agent " + s.agent + "`\n" +
		"# removes it. Once you edit this file, setup and uninstall leave it alone.\n"
	return setupWithMarker(head+body, "", "# ", "")
}

func (s *systemdService) unavailable() string {
	if _, err := s.e.run(s.e.systemctl, "--user", "show-environment"); err != nil {
		return "there is no systemd user session here (a container, WSL without systemd, or a login without one)"
	}
	return ""
}

// other: the unit template scripts/install-linux.sh installs; an instance file would shadow it.
func (s *systemdService) other() string {
	if tpl := filepath.Join(s.dir, "agent-jobs@.service"); setupPathExists(tpl) {
		return tpl
	}
	return ""
}

func (s *systemdService) active() bool {
	_, err := s.e.run(s.e.systemctl, "--user", "is-active", s.name())
	return err == nil
}

func (s *systemdService) start(wasActive bool) error {
	if err := s.sc("daemon-reload"); err != nil {
		return err
	}
	if wasActive {
		return s.sc("restart", s.name())
	}
	return s.sc("enable", "--now", s.name())
}

func (s *systemdService) restart() error { return s.sc("restart", s.name()) }

func (s *systemdService) remove() error {
	if err := s.sc("disable", "--now", s.name()); err != nil && s.unavailable() == "" {
		return err
	}
	if err := os.Remove(s.file()); err != nil {
		return err
	}
	_, _ = s.e.run(s.e.systemctl, "--user", "daemon-reload")
	return nil
}

func (s *systemdService) startHint() string { return "systemctl --user enable --now " + s.name() }
func (s *systemdService) logsHint() string {
	return "journalctl --user -u " + s.name() + " -n 50"
}

// note: with linger off the user manager, and the service with it, stops at logout.
func (s *systemdService) note() string {
	out, err := s.e.run(s.e.loginctl, "show-user", s.e.user, "--property=Linger")
	if err != nil || !strings.Contains(out, "Linger=no") {
		return ""
	}
	return "the service stops when you log out of this machine. To keep it running: loginctl enable-linger " + s.e.user
}

// --- launchd (macOS) ----------------------------------------------------------------------------

type launchdService struct {
	e        *setupEnv
	agent    string
	bin      string
	path     []string
	stateDir string
}

func (s *launchdService) name() string   { return "com.agent-jobs." + s.agent }
func (s *launchdService) domain() string { return fmt.Sprintf("gui/%d", s.e.uid) }
func (s *launchdService) target() string { return s.domain() + "/" + s.name() }
func (s *launchdService) file() string {
	return filepath.Join(s.e.home, "Library", "LaunchAgents", s.name()+".plist")
}

func setupXMLText(s string) string {
	var b bytes.Buffer
	_ = xml.EscapeText(&b, []byte(s))
	return b.String()
}

func (s *launchdService) render() ([]byte, error) {
	const tplPath = "{{HOME}}/.local/bin:/opt/homebrew/bin:/usr/local/bin:/usr/bin:/bin:/usr/sbin:/sbin"
	tpl := deploy.LaunchdPlist
	// The template's own comment explains the manual steps; it does not belong in the rendered file.
	if i, j := strings.Index(tpl, "<!--"), strings.Index(tpl, "-->\n"); i >= 0 && j > i {
		tpl = tpl[:i] + tpl[j+len("-->\n"):]
	}
	if strings.Count(tpl, tplPath) != 1 {
		return nil, errors.New("the embedded launchd template has no PATH entry of the expected form")
	}
	body := strings.NewReplacer(
		tplPath, setupXMLText(strings.Join(s.path, ":")),
		"{{AGENT}}", setupXMLText(s.agent),
		"{{BIN}}", setupXMLText(s.bin),
		"{{HOME}}", setupXMLText(s.e.home),
	).Replace(tpl)
	if strings.Contains(body, "{{") {
		return nil, errors.New("the embedded launchd template has a placeholder setup does not know")
	}
	if !strings.HasSuffix(body, "\n") {
		body += "\n"
	}
	// A comment inside the top-level dict, where the template already has one: launchd reads those.
	return setupWithMarker(body, "</dict>", "  <!-- ", " -->")
}

func (s *launchdService) unavailable() string { return "" }
func (s *launchdService) other() string       { return "" }

func (s *launchdService) active() bool {
	_, err := s.e.run(s.e.launchctl, "print", s.target())
	return err == nil
}

// start loads the plist. After a bootout launchd needs a moment before it takes the same label again
// (it answers "5: Input/output error" until then), so the bootstrap is tried a few times.
func (s *launchdService) start(wasActive bool) error {
	if wasActive {
		if err := s.e.must(s.e.launchctl, "bootout", s.target()); err != nil {
			return err
		}
	}
	var err error
	for try := 0; try < 5; try++ {
		if err = s.e.must(s.e.launchctl, "bootstrap", s.domain(), s.file()); err == nil {
			return nil
		}
		time.Sleep(5 * s.e.poll)
	}
	return fmt.Errorf("%w (launchd loads an agent only in a logged-in desktop session; without one run the daemon yourself: %s daemon --agent %s)", err, s.bin, s.agent)
}

func (s *launchdService) restart() error {
	return s.e.must(s.e.launchctl, "kickstart", "-k", s.target())
}

func (s *launchdService) remove() error {
	if s.active() {
		if err := s.e.must(s.e.launchctl, "bootout", s.target()); err != nil {
			return err
		}
	}
	return os.Remove(s.file())
}

func (s *launchdService) startHint() string {
	return "launchctl bootstrap " + s.domain() + " " + s.file()
}
func (s *launchdService) logsHint() string { return filepath.Join(s.stateDir, "daemon.log") }
func (s *launchdService) note() string     { return "" }

// --- setup --------------------------------------------------------------------------------------

// setupInitQuiet creates the agent's state as `init` does. init prints its own lines for a person who ran
// it by hand; setup prints one summary instead, so they are dropped here.
func setupInitQuiet(agent string) error {
	null, err := os.OpenFile(os.DevNull, os.O_WRONLY, 0)
	if err != nil {
		return err
	}
	defer null.Close()
	saved := os.Stdout
	os.Stdout = null
	defer func() { os.Stdout = saved }()
	return cmdInit([]string{"--agent", agent})
}

func setupJobsWord(n int) string {
	if n == 1 {
		return "1 job is"
	}
	return fmt.Sprintf("%d jobs are", n)
}

const setupDoneStep = "restart this Claude Code session (or run /mcp and reconnect agent-jobs) so the agent-jobs tools appear, then ask for a background job."

func runSetup(e *setupEnv, args []string) error {
	fs := flag.NewFlagSet("setup", flag.ContinueOnError)
	agentArg := agentFlag(fs)
	dry := fs.Bool("dry-run", false, "say what setup would do and change nothing")
	if pos, err := parse(fs, args); err != nil {
		return err
	} else if len(pos) > 0 {
		return fmt.Errorf("setup takes no arguments besides --agent NAME and --dry-run (got %q)", pos[0])
	}
	if os.Getenv("AGENT_JOBS_HOME") != "" {
		return errors.New("AGENT_JOBS_HOME is set: setup registers a service for the default state in ~/.agent-jobs only; unset it, or start the daemon yourself with that variable")
	}
	agent, err := pickSetupAgent(*agentArg)
	if err != nil {
		return err
	}
	stateDir, err := jobs.StateDir(agent)
	if err != nil {
		return err
	}
	// Everything that can refuse the setup is checked before anything is created.
	cfg, err := jobs.LoadConfig(stateDir)
	if err != nil {
		return err
	}
	claude, err := e.findClaude(cfg.ClaudeBin)
	if err != nil {
		return err
	}
	bin := e.serviceBin()
	svc, err := e.service(agent, stateDir, bin, e.servicePath(claude.dir))
	if err != nil {
		return err
	}
	want, err := svc.render()
	if err != nil {
		return err
	}
	state, current, err := setupClassifyFile(svc.file())
	if err != nil {
		return err
	}

	would := func(done, planned string) string {
		if *dry {
			return "would be " + planned
		}
		return done
	}
	stateLine := "already there"
	created := !setupPathExists(filepath.Join(stateDir, "orchestrator.md"))
	if created {
		stateLine = would("created", "created")
	}
	var notes []string
	doc := filepath.Join(stateDir, "orchestrator.md")
	if toMerge, err := orchestratorDocToMerge(stateDir); err != nil {
		return err
	} else if toMerge {
		notes = append(notes, fmt.Sprintf("%s was edited here and is kept; the new version %s next to it: %s.new (merge it by hand)", doc, would("is", "put"), doc))
	}
	if !*dry {
		if err := setupInitQuiet(agent); err != nil {
			return err
		}
	}
	if n := setupSeveralAgentsNote(setupAgents(filepath.Dir(stateDir), "orchestrator.md"), agent, created); n != "" {
		notes = append(notes, n)
	}

	next := setupDoneStep
	foreground := fmt.Sprintf("%s daemon --agent %s", bin, agent)
	var svcLine string
	// apply writes the file when it differs and (re)starts the service, then waits for the daemon.
	apply := func(wasActive bool) error {
		before := setupReadDaemon(stateDir)
		if !bytes.Equal(current, want) {
			if err := setupWriteFile(svc.file(), want); err != nil {
				return err
			}
		}
		if err := svc.start(wasActive); err != nil {
			return err
		}
		return e.waitForDaemon(stateDir, before, svc.logsHint())
	}
	// pending: a restart is due, but jobs are running. Nothing is changed, so the next run sees it again.
	pending := func(why string, n int) {
		svcLine = fmt.Sprintf("%s is running, but a restart is needed (%s). %s still running, so nothing was restarted", svc.name(), why, setupJobsWord(n))
		next = fmt.Sprintf("when the jobs are done, run setup again: %s setup --agent %s", bin, agent)
	}

	if reason := svc.unavailable(); reason != "" {
		svcLine = "not registered: " + reason
		next = "run the daemon in the foreground, in a terminal that stays open: " + foreground
	} else if other := svc.other(); state == setupFileForeign || (state == setupFileNone && (other != "" || svc.active())) {
		by := "a service that setup did not register"
		if state == setupFileForeign {
			by = svc.file() + ", which setup did not write (or which was edited since)"
		} else if other != "" {
			by = other + ", which setup did not write"
		}
		if svc.active() {
			svcLine = fmt.Sprintf("%s is running from %s: left alone", svc.name(), by)
			// Setup does not restart a service it does not own, so an old daemon behind it is at least named.
			if why := e.daemonOutdated(stateDir, bin); why != "" {
				svcLine += fmt.Sprintf(". Mind that %s: restart it yourself when no job is running", why)
			}
		} else {
			svcLine = fmt.Sprintf("%s is defined by %s: left alone. It is not running", svc.name(), by)
			next = "start it: " + svc.startHint()
		}
	} else {
		active := svc.active()
		same := state == setupFileOurs && bytes.Equal(current, want)
		running := 0
		if active {
			if running, err = e.runningJobs(agent); err != nil {
				return err
			}
		}
		switch {
		case !active && e.daemonUp(stateDir):
			svcLine = fmt.Sprintf("not registered: a daemon of %q already runs outside a service (started by hand in a terminal?)", agent)
			next = "stop that daemon (Ctrl-C in its terminal), then run setup again"
		case !active:
			if svcLine = svc.name() + " would be registered and started (" + svc.file() + ")"; !*dry {
				if err := apply(false); err != nil {
					return err
				}
				svcLine = svc.name() + " registered and started (" + svc.file() + ")"
			}
		case !same:
			if running > 0 {
				pending("its service file is outdated", running)
				break
			}
			if svcLine = svc.name() + " would be updated and restarted (" + svc.file() + " is outdated)"; !*dry {
				if err := apply(true); err != nil {
					return err
				}
				svcLine = svc.name() + " updated and restarted (" + svc.file() + ")"
			}
		default:
			why := e.daemonOutdated(stateDir, bin)
			switch {
			case why == "":
				svcLine = svc.name() + " is already running, nothing changed"
			case running > 0:
				pending(why, running)
			case *dry:
				svcLine = fmt.Sprintf("%s would be restarted (%s)", svc.name(), why)
			default:
				before := setupReadDaemon(stateDir)
				if err := svc.restart(); err != nil {
					return err
				}
				if err := e.waitForDaemon(stateDir, before, svc.logsHint()); err != nil {
					return err
				}
				svcLine = fmt.Sprintf("%s restarted (%s)", svc.name(), why)
			}
		}
		if n := svc.note(); n != "" {
			notes = append(notes, n)
		}
	}
	if claude.versioned {
		notes = append(notes, fmt.Sprintf("claude was found only inside a versioned directory (%s); a Claude Code update moves it, so run setup again after one", claude.dir))
	}

	head := fmt.Sprintf("agent-jobs setup: agent %q", agent)
	if *dry {
		head += " (dry run: nothing is changed)"
	}
	fmt.Fprintln(e.out, head)
	fmt.Fprintf(e.out, "  state:   %s (%s)\n", stateDir, stateLine)
	fmt.Fprintf(e.out, "  claude:  %s (%s)\n", claude.path, claude.login)
	fmt.Fprintf(e.out, "  service: %s\n", svcLine)
	if claude.noLogin {
		fmt.Fprintln(e.out, "  warning: Claude Code reports no login here: jobs will fail until it is logged in (start `claude` once and use /login); over ssh on a Mac this answer can be wrong")
		next = "first log in to Claude Code (start `claude` once and use /login). After that: " + next
	}
	for _, n := range notes {
		fmt.Fprintf(e.out, "  note:    %s\n", n)
	}
	fmt.Fprintf(e.out, "Next step: %s\n", next)
	return nil
}

// --- uninstall ----------------------------------------------------------------------------------

func runUninstall(e *setupEnv, args []string) error {
	fs := flag.NewFlagSet("uninstall", flag.ContinueOnError)
	agentArg := agentFlag(fs)
	if pos, err := parse(fs, args); err != nil {
		return err
	} else if len(pos) > 0 {
		return fmt.Errorf("uninstall takes no arguments besides --agent NAME (got %q)", pos[0])
	}
	agent, err := pickSetupAgent(*agentArg)
	if err != nil {
		return err
	}
	stateDir, err := jobs.StateDir(agent)
	if err != nil {
		return err
	}
	svc, err := e.service(agent, stateDir, e.serviceBin(), nil)
	if err != nil {
		return err
	}
	state, _, err := setupClassifyFile(svc.file())
	if err != nil {
		return err
	}
	var svcLine string
	switch state {
	case setupFileOurs:
		if err := svc.remove(); err != nil {
			return err
		}
		svcLine = fmt.Sprintf("%s stopped and removed (%s)", svc.name(), svc.file())
	case setupFileForeign:
		svcLine = fmt.Sprintf("%s was not written by setup (or was edited since): left alone", svc.file())
	default:
		svcLine = "nothing to remove: setup registered no service for this agent"
		if other := svc.other(); other != "" {
			svcLine += fmt.Sprintf(" (%s was not written by setup: left alone)", other)
		}
	}
	fmt.Fprintf(e.out, "agent-jobs uninstall: agent %q\n", agent)
	fmt.Fprintf(e.out, "  service: %s\n", svcLine)
	if n, err := e.runningJobs(agent); err == nil && n > 0 && state == setupFileOurs {
		fmt.Fprintf(e.out, "  note:    %s still running; running jobs finish on their own, but nothing collects them until a daemon runs again\n", setupJobsWord(n))
	}
	fmt.Fprintf(e.out, "  state:   %s stays (jobs, reports, settings); delete it yourself when you no longer need it\n", stateDir)
	if state == setupFileOurs {
		if left := e.leftOnDisk(agent); left != "" {
			fmt.Fprintf(e.out, "  left:    %s\n", left)
		}
	}
	return nil
}

// leftOnDisk is the one line of an uninstall that removed the service of the last agent (every agent
// but removed is looked at; "" while one of them still has a service file, or when that cannot be
// told): what is still on disk and how to remove it. Uninstall itself deletes none of it.
func (e *setupEnv) leftOnDisk(removed string) string {
	home, err := jobs.Home()
	if err != nil {
		return ""
	}
	for _, name := range setupAgents(home, "orchestrator.md", "jobs.db") {
		if name == removed {
			continue
		}
		stateDir, err := jobs.StateDir(name)
		if err != nil {
			return ""
		}
		svc, err := e.service(name, stateDir, e.serviceBin(), nil)
		if err != nil {
			return ""
		}
		if _, err := os.Lstat(svc.file()); err == nil || !errors.Is(err, os.ErrNotExist) {
			return ""
		}
	}
	// The launcher is under the user's home whatever AGENT_JOBS_HOME says.
	launcherRoot := filepath.Join(e.home, ".agent-jobs")
	// The command is copied into a shell: a path with anything but plain characters is quoted.
	quote := func(path string) string {
		if reSetupUnitPath.MatchString(path) && !strings.ContainsAny(path, ", ") {
			return path
		}
		return "'" + strings.ReplaceAll(path, "'", `'\''`) + "'"
	}
	roots := quote(home)
	if filepath.Clean(home) != filepath.Clean(launcherRoot) {
		roots += " " + quote(launcherRoot)
	}
	return fmt.Sprintf("that was the last agent-jobs service and nothing was deleted: every agent's jobs, reports and settings are in %s, and %s is the link to the program, "+
		"which stops working once the plugin is removed. To remove everything, remove the plugin in Claude Code (the /plugin menu), then run: rm -r %s",
		home, filepath.Join(launcherRoot, "bin", "agent-jobs"), roots)
}
