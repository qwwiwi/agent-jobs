package main

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/qwwiwi/agent-jobs/internal/jobs"
	"github.com/qwwiwi/agent-jobs/internal/store"
)

// The in-process tests of this package run inside whatever runs the suite (an agent session, when an
// agent works on this repository): to them there is no agent session unless a test says so
// (inAgentSession). The real detection is tested in internal/jobs and, through the built binary, below.
func init() { agentSession = func() (jobs.AgentSession, bool) { return jobs.AgentSession{}, false } }

// inAgentSession makes s the agent session the CLI finds itself in, for this test.
func inAgentSession(t *testing.T, s jobs.AgentSession) {
	t.Helper()
	old := agentSession
	agentSession = func() (jobs.AgentSession, bool) { return s, true }
	t.Cleanup(func() { agentSession = old })
}

const retireTestHash = "9f86d081884c7d659a2feaa0c55ad015a3bf4f1b2b0b822cd15d6c15b0f00a08"

// retireGatedRepo stores an approval for a repository path under the agent-jobs home `home` of agent test.
func retireGatedRepo(t *testing.T, home string) string {
	t.Helper()
	t.Setenv("AGENT_JOBS_HOME", home)
	repo := filepath.Join(t.TempDir(), "gone")
	m, err := jobs.Open("test")
	if err != nil {
		t.Fatal(err)
	}
	defer m.Close()
	if err := m.Store.PutApproval(store.ChecklistApproval{Repo: repo, ChecklistID: "demo", Version: 3, ChecklistSHA256: retireTestHash,
		BriefSHA256: "b", Quote: "yes", ApprovedAt: time.Now()}); err != nil {
		t.Fatal(err)
	}
	return repo
}

// retirementOf is the standing retirement of repo: its audit record, nil when it is not retired.
func retirementOf(t *testing.T, repo string) *store.GateRetirement {
	t.Helper()
	m, err := jobs.Open("test")
	if err != nil {
		t.Fatal(err)
	}
	defer m.Close()
	g, err := m.Store.GateRepoOf(repo)
	if err != nil {
		t.Fatal(err)
	}
	r, err := m.Store.LatestGateRetirement(repo)
	if err != nil {
		t.Fatal(err)
	}
	if (g.RetiredSeq == 0) != (r == nil) {
		t.Fatalf("retired seq %d, audit record %+v", g.RetiredSeq, r)
	}
	return r
}

// Inside an agent session the CLI itself refuses the plain `gate retire` (whatever the merge hook saw of
// the command) and takes the owner-word form only with the session's agent named by --agent; the record
// is the agent's and names the session. `status` shows the session and the short checklist hash.
func TestGateRetireInsideAgentSession(t *testing.T) {
	repo := retireGatedRepo(t, t.TempDir())
	t.Setenv("AGENT_JOBS_AGENT", "test")
	sess := jobs.AgentSession{Runtime: "claude", PID: 4242, Cwd: "/srv/orchestrator", Via: "process ancestry"}
	inAgentSession(t, sess)

	for _, args := range [][]string{{"retire", "--agent", "test", repo}, {"retire", repo}} {
		err := cmdGate(args)
		if err == nil || !strings.Contains(err.Error(), "agent session") || !strings.Contains(err.Error(), "claude pid 4242") ||
			!strings.Contains(err.Error(), "--owner-word") {
			t.Fatalf("plain form %q in a session: %v", args, err)
		}
	}
	if err := cmdGate([]string{"retire", "--owner-word", "85630: retire it", repo}); err == nil || !strings.Contains(err.Error(), "--agent") ||
		!strings.Contains(err.Error(), "agent session") {
		t.Fatalf("owner word without --agent in a session (AGENT_JOBS_AGENT set): %v", err)
	}
	if err := cmdGate([]string{"retire", "--agent", "test", "--owner-word", "85630: ", repo}); err == nil {
		t.Fatal("an empty quote retired")
	}
	if r := retirementOf(t, repo); r != nil {
		t.Fatalf("a refused call retired the repository: %+v", r)
	}

	out := captureStdout(t, func() error {
		return cmdGate([]string{"retire", "--agent", "test", "--owner-word", "85630: retire it", repo})
	})
	if !strings.Contains(out, "retired "+repo) || !strings.Contains(out, "claude pid 4242") {
		t.Fatalf("retire: %q", out)
	}
	r := retirementOf(t, repo)
	if r == nil || r.By != store.RetiredByAgent || r.Agent != "test" || r.MessageID != "85630" || r.Session != sess.Record() ||
		r.Session == "" {
		t.Fatalf("record: %+v", r)
	}
	m, err := jobs.Open("test")
	if err != nil {
		t.Fatal(err)
	}
	defer m.Close()
	status := captureStdout(t, func() error { return printMergeGates(m) })
	for _, want := range []string{"by agent test", "claude pid 4242 cwd /srv/orchestrator", "checklist hash " + retireTestHash[:12]} {
		if !strings.Contains(status, want) {
			t.Errorf("status %q lacks %q", status, want)
		}
	}
	if strings.Contains(status, retireTestHash[:13]) {
		t.Errorf("status shows more than the short hash: %q", status)
	}
}

// Outside any agent session the owner's plain form works as before and is recorded as the owner's;
// `status` shows the short checklist hash for it too.
func TestGateRetireOwnerTerminalShowsHash(t *testing.T) {
	repo := retireGatedRepo(t, t.TempDir())
	if err := cmdGate([]string{"retire", "--agent", "test", repo}); err != nil {
		t.Fatal(err)
	}
	r := retirementOf(t, repo)
	if r == nil || r.By != store.RetiredByOwner || r.Session != "" || r.Agent != "" {
		t.Fatalf("record: %+v", r)
	}
	m, err := jobs.Open("test")
	if err != nil {
		t.Fatal(err)
	}
	defer m.Close()
	status := captureStdout(t, func() error { return printMergeGates(m) })
	if !strings.Contains(status, "by the owner") || !strings.Contains(status, "checklist hash "+retireTestHash[:12]) ||
		strings.Contains(status, retireTestHash[:13]) {
		t.Fatalf("status: %q", status)
	}
}

// retireBinary builds the binary under test once per test: the hooked build, so that the job wrapper and
// the agent session this suite itself may run in are not counted (they are named as outer in env).
func retireBinary(t *testing.T) (bin string, env []string) {
	t.Helper()
	if runtime.GOOS != "linux" {
		t.Skip("process ancestry is read from /proc: Linux only")
	}
	bin = filepath.Join(t.TempDir(), "agent-jobs")
	if out, err := exec.Command("go", "build", "-tags", "agentjobs_testhooks", "-o", bin, ".").CombinedOutput(); err != nil {
		t.Fatalf("go build: %v\n%s", err, out)
	}
	drop := append(jobs.AgentSessionEnvNames(), jobs.JobEnvVar, jobs.JobDirEnvVar, "AGENT_JOBS_AGENT", "AGENT_JOBS_HOME",
		"AGENT_JOBS_TEST_OUTER_WRAPPER", "AGENT_JOBS_TEST_OUTER_SESSION")
	for _, kv := range os.Environ() {
		if k, _, _ := strings.Cut(kv, "="); !slices.Contains(drop, k) && !strings.HasPrefix(k, "GIT_") {
			env = append(env, kv)
		}
	}
	var wrappers, sessions []string
	for _, find := range []func() (int, bool){jobs.WrapperAncestor, jobs.WrapperSession} {
		if pid, _ := find(); pid > 1 {
			wrappers = append(wrappers, fmt.Sprint(pid))
		}
	}
	for _, pid := range jobs.AgentRuntimeAncestors() {
		sessions = append(sessions, fmt.Sprint(pid))
	}
	return bin, append(env, "AGENT_JOBS_TEST_OUTER_WRAPPER="+strings.Join(wrappers, ","),
		"AGENT_JOBS_TEST_OUTER_SESSION="+strings.Join(sessions, ","))
}

// runBin runs argv with env and returns its exit code and combined output.
func runBin(t *testing.T, env []string, argv ...string) (int, string) {
	t.Helper()
	cmd := exec.Command(argv[0], argv[1:]...)
	cmd.Env = env
	var out bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &out
	err := cmd.Run()
	var ee *exec.ExitError
	if err != nil && !errors.As(err, &ee) {
		t.Fatalf("%q: %v", argv, err)
	}
	return cmd.ProcessState.ExitCode(), out.String()
}

// The binary itself, in a real process tree. In the owner's terminal (no agent runtime above, no session
// marker) the plain form retires and is recorded as the owner's. Under an agent runtime (a process named
// claude) it is refused however the shell delivers the words `gate retire`: written out, through `env
// -S`, ANSI-C quoting or an alias, forms a reader of the command text does not see as a retire call; a
// session marker in the environment is enough too. The owner-word form runs there only with --agent
// named, and its record is the agent's and names the session. Nothing a session runs is recorded as
// the owner's.
func TestGateRetireBinaryRefusesPlainFormInAgentSession(t *testing.T) {
	bin, base := retireBinary(t)
	bash, err := exec.LookPath("bash")
	if err != nil {
		t.Skip("no bash")
	}
	// The fake agent runtime: a shell whose process is named claude, like Claude Code's own.
	rtDir := t.TempDir()
	claude := filepath.Join(rtDir, "claude")
	body, err := os.ReadFile(bash)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(claude, body, 0o755); err != nil {
		t.Fatal(err)
	}
	type tc struct {
		name    string
		session bool     // run under the fake runtime
		env     []string // extra environment
		script  string   // the shell script ($BIN, $REPO), or argv after the binary when not a session
		argv    []string
		retired string // "" = refused, else the By of the record
		stderr  string
	}
	word := `--owner-word "85630: retire it"`
	for _, c := range []tc{
		{name: "owner terminal, plain", argv: []string{"gate", "retire", "--agent", "test"}, retired: store.RetiredByOwner},
		{name: "session marker in the environment, plain", env: []string{"CLAUDECODE=1"},
			argv: []string{"gate", "retire", "--agent", "test"}, stderr: "agent session"},
		{name: "session, plain written out", session: true, script: `"$BIN" gate retire --agent test "$REPO"`, stderr: "agent session"},
		{name: "session, plain through env -S", session: true, script: `env -S "$BIN gate retire --agent test $REPO"`, stderr: "agent session"},
		{name: "session, plain through ANSI-C quoting", session: true, script: `"$BIN" $'ga\x74e' $'ret\x69re' --agent test "$REPO"`,
			stderr: "agent session"},
		{name: "session, plain through an alias", session: true,
			script: "shopt -s expand_aliases\nalias tidy=\"$BIN gate retire\"\ntidy --agent test \"$REPO\"", stderr: "agent session"},
		{name: "session, plain from a script file in a subshell", session: true,
			script: `printf '%s\n' "\"$BIN\" gate retire --agent test \"$REPO\"" > "$TMPD/r.sh"; (sh "$TMPD/r.sh")`, stderr: "agent session"},
		{name: "session, owner word without --agent", session: true, env: []string{"AGENT_JOBS_AGENT=test"},
			script: `"$BIN" gate retire ` + word + ` "$REPO"`, stderr: "--agent"},
		{name: "session, owner word", session: true, script: `"$BIN" gate retire --agent test ` + word + ` "$REPO"`,
			retired: store.RetiredByAgent},
	} {
		t.Run(c.name, func(t *testing.T) {
			home := t.TempDir()
			repo := retireGatedRepo(t, home)
			env := append(slices.Clone(base), "AGENT_JOBS_HOME="+home, "BIN="+bin, "REPO="+repo, "TMPD="+t.TempDir())
			env = append(env, c.env...)
			var code int
			var out string
			if c.session {
				code, out = runBin(t, env, claude, "-c", c.script+"\nexit $?")
			} else {
				code, out = runBin(t, env, append([]string{bin}, append(c.argv, repo)...)...)
			}
			r := retirementOf(t, repo)
			if c.retired == "" {
				if code == 0 || r != nil || !strings.Contains(out, c.stderr) {
					t.Fatalf("exit %d, output %q, record %+v", code, out, r)
				}
				return
			}
			if code != 0 || r == nil || r.By != c.retired {
				t.Fatalf("exit %d, output %q, record %+v", code, out, r)
			}
			if c.retired == store.RetiredByAgent && (r.Agent != "test" || !strings.Contains(r.Session, "claude pid ") ||
				!strings.Contains(r.Session, "process ancestry")) {
				t.Fatalf("the agent's record does not name the session: %+v", r)
			}
			if c.retired == store.RetiredByOwner && r.Session != "" {
				t.Fatalf("the owner's record names a session: %+v", r)
			}
		})
	}
}

// A job is refused `gate retire` by the binary also in the valid owner-word form: nothing is retired.
func TestGateRetireBinaryRefusedInsideJob(t *testing.T) {
	bin, base := retireBinary(t)
	for _, args := range [][]string{
		{"gate", "retire", "--agent", "test", "--owner-word", "85630: retire it"},
		{"gate", "retire", "--agent", "test"},
	} {
		home := t.TempDir()
		repo := retireGatedRepo(t, home)
		env := append(slices.Clone(base), "AGENT_JOBS_HOME="+home, jobs.JobEnvVar+"=261202-000000-job1")
		code, out := runBin(t, env, append([]string{bin}, append(args, repo)...)...)
		if code == 0 || !strings.Contains(out, "refused: running inside job") {
			t.Fatalf("%q: exit %d, output %q", args, code, out)
		}
		if r := retirementOf(t, repo); r != nil {
			t.Fatalf("%q: a job retired the repository: %+v", args, r)
		}
	}
}
