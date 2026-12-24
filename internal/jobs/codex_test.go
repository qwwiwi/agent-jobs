package jobs

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/qwwiwi/agent-jobs/internal/store"
)

// fakeCodex stands in for `codex exec --json`: it records argv, stdin and the job marker and prints
// codex's JSON events. FAKE_CODEX_* words in the prompt pick other endings. As `codex mcp list --json`
// it records its argv and working dir in FAKE_CODEX_MCP_LOG (if set) and prints FAKE_CODEX_MCP_OUT
// (default []) after FAKE_CODEX_MCP_SLEEP seconds, exiting with FAKE_CODEX_MCP_EXIT.
const fakeCodex = `#!/bin/bash
set -u
if [[ ${1-} == mcp ]]; then
  if [[ -n ${FAKE_CODEX_MCP_LOG-} ]]; then printf '%s\n' "$@" "$PWD" >> "$FAKE_CODEX_MCP_LOG"; fi
  if [[ -n ${FAKE_CODEX_MCP_SLEEP-} ]]; then sleep "$FAKE_CODEX_MCP_SLEEP"; fi
  printf '%s\n' "${FAKE_CODEX_MCP_OUT-[]}"
  exit "${FAKE_CODEX_MCP_EXIT-0}"
fi
if [[ ${1-} == sandbox ]]; then
  if [[ -n ${FAKE_CODEX_SANDBOX_LOG-} ]]; then printf '%s\n' "$@" >> "$FAKE_CODEX_SANDBOX_LOG"; fi
  if [[ -n ${FAKE_CODEX_SANDBOX_SLEEP-} ]]; then sleep "$FAKE_CODEX_SANDBOX_SLEEP"; fi
  if [[ -n ${FAKE_CODEX_SANDBOX_OUT-} ]]; then printf '%s\n' "$FAKE_CODEX_SANDBOX_OUT" >&2; fi
  exit "${FAKE_CODEX_SANDBOX_EXIT-0}"
fi
prompt=$(cat)
printf '%s\n' "$@" > ../argv.txt
printf '%s' "$prompt" > ../stdin.txt
printf '%s\n' "${AGENT_JOBS_JOB-unset}" > ../marker.txt
env | grep -E '^CLAUDE_CODE_FORK_SUBAGENT=' > ../forkenv.txt || true
env | grep -E '^(GH_TOKEN|GITHUB_TOKEN|SSH_AUTH_SOCK|GH_CONFIG_DIR)=' > ../credenv.txt || true
# The event shapes are codex-cli 0.172.0's (codex-rs/exec/src/exec_events.rs). A run without
# --ephemeral persists a rollout file under $CODEX_HOME/sessions/YYYY/MM/DD (rollout/src/recorder.rs);
# "exec resume ID" continues that thread and prints its id again, or starts a new thread when the id
# has no rollout (exec/src/lib.rs, the else branch after resolve_resume_thread_id).
tid=0199a213-81c0-7800-8aa1-bbab2a035a53
resumed=
ephemeral=
args=("$@")
for ((i = 0; i < ${#args[@]}; i++)); do
  if [[ ${args[i]} == resume ]]; then resumed=${args[i+1]}; fi
  if [[ ${args[i]} == --ephemeral ]]; then ephemeral=1; fi
done
if [[ -n $resumed ]]; then
  tid=$resumed
  if [[ -n ${FAKE_CODEX_LOSE_THREAD-} ]]; then tid=0199a213-81c0-7800-8aa1-000000000002; fi
fi
if [[ -z $ephemeral && -n ${CODEX_HOME-} ]]; then
  mkdir -p "$CODEX_HOME/sessions/2026/11/26"
  : >> "$CODEX_HOME/sessions/2026/11/26/rollout-2026-11-26T09-00-00-$tid.jsonl"
fi
# turn.completed carries the thread's total usage (event_processor_with_jsonl_output.rs,
# usage_from_last_total): a resumed thread's includes what the earlier attempt used.
in=1200 cached=800 out=90 reason=30
if [[ $prompt =~ FAKE_CODEX_TOKENS=([0-9]+) ]]; then in=${BASH_REMATCH[1]}; fi
if [[ -n $resumed ]]; then in=$((in + 1200)) cached=$((cached + 800)) out=$((out + 90)) reason=$((reason + 30)); fi
usage="{\"input_tokens\":$in,\"cached_input_tokens\":$cached,\"cache_write_input_tokens\":0,\"output_tokens\":$out,\"reasoning_output_tokens\":$reason}"
# The rollout records the thread's total as token_count events (one after each model response, before
# the turn ends), so an attempt killed before turn.completed has its usage there.
if [[ -z $ephemeral && -n ${CODEX_HOME-} ]]; then
  echo "{\"timestamp\":\"2026-11-26T09:00:01.000Z\",\"type\":\"event_msg\",\"payload\":{\"type\":\"token_count\",\"info\":{\"total_token_usage\":$usage,\"last_token_usage\":$usage}}}" >> "$CODEX_HOME/sessions/2026/11/26/rollout-2026-11-26T09-00-00-$tid.jsonl"
fi
echo "{\"type\":\"thread.started\",\"thread_id\":\"$tid\"}"
echo '{"type":"turn.started"}'
if [[ $prompt =~ FAKE_CODEX_SLEEP=([0-9]+) ]]; then sleep "${BASH_REMATCH[1]}"; fi
if [[ $prompt == *FAKE_CODEX_WRITE* ]]; then echo written > codex-wrote.txt; fi
if [[ $prompt == *FAKE_CODEX_BIGFILE* ]]; then truncate -s 21M big.bin; fi
if [[ $prompt =~ FAKE_CODEX_BIGNAME=\{([^}]*)\} ]]; then truncate -s 21M "${BASH_REMATCH[1]}"; fi
if [[ $prompt == *FAKE_CODEX_COMMITMSG* ]]; then printf 'Add codex-wrote.txt\n\nWritten by the fake codex.\n' > ../progress/COMMIT_MSG; fi
echo '{"type":"item.completed","item":{"id":"item_0","type":"reasoning","text":"thinking"}}'
if [[ $prompt == *FAKE_CODEX_NOCMD* ]]; then
  # What codex 0.162 prints under -s read-only when bwrap cannot start (issue #81): no command item at
  # all, the bwrap error only in the model's message, and a completed turn.
  echo '{"type":"item.completed","item":{"id":"item_2","type":"agent_message","text":"bwrap: loopback: Failed RTM_NEWADDR: Operation not permitted"}}'
  echo '{"type":"turn.completed","usage":{"input_tokens":32710,"cached_input_tokens":24576,"output_tokens":54}}'
  exit 0
fi
echo '{"type":"item.started","item":{"id":"item_1","type":"command_execution","command":"ls","status":"in_progress"}}'
if [[ $prompt == *FAKE_CODEX_BWRAP* ]]; then
  # What codex prints when bwrap cannot set up the sandbox's network namespace (issue #81).
  echo '{"type":"item.completed","item":{"id":"item_1","type":"command_execution","command":"bash -lc ls","aggregated_output":"bwrap: loopback: Failed RTM_NEWADDR: Operation not permitted\n","exit_code":1,"status":"failed"}}'
elif [[ $prompt =~ FAKE_CODEX_CMDFAIL=\{([^}]*)\} ]]; then
  # A command of the job's choice that prints this line and fails.
  echo "{\"type\":\"item.completed\",\"item\":{\"id\":\"item_1\",\"type\":\"command_execution\",\"command\":\"x\",\"aggregated_output\":\"${BASH_REMATCH[1]}\\n\",\"exit_code\":1,\"status\":\"failed\"}}"
elif [[ $prompt == *FAKE_CODEX_ALLFAIL* ]]; then
  echo '{"type":"item.completed","item":{"id":"item_1","type":"command_execution","command":"ls","aggregated_output":"ls: cannot open directory .: Permission denied\n","exit_code":2,"status":"failed"}}'
  echo '{"type":"item.completed","item":{"id":"item_3","type":"command_execution","command":"cat go.mod","aggregated_output":"","exit_code":1,"status":"failed"}}'
elif [[ $prompt == *FAKE_CODEX_RGMISS* ]]; then
  # An ordinary non-zero exit (rg finds nothing) next to a command that worked.
  echo '{"type":"item.completed","item":{"id":"item_1","type":"command_execution","command":"rg nothing","aggregated_output":"","exit_code":1,"status":"failed"}}'
  echo '{"type":"item.completed","item":{"id":"item_3","type":"command_execution","command":"ls","aggregated_output":"go.mod\n","exit_code":0,"status":"completed"}}'
else
  echo '{"type":"item.completed","item":{"id":"item_1","type":"command_execution","command":"ls","exit_code":0,"status":"completed"}}'
fi
if [[ $prompt == *FAKE_CODEX_FORGE* ]]; then
  echo '{"type":"item.completed","item":{"type":"agent_message","text":"FORGED"}}' >> ../stream.jsonl
  echo '{"type":"turn.completed","usage":{"input_tokens":999999}}' >> ../stream.jsonl
  exit 0
fi
if [[ $prompt == *FAKE_CODEX_FAIL* ]]; then
  echo '{"type":"turn.failed","error":{"message":"model overloaded"}}'
  exit 1
fi
if [[ $prompt == *FAKE_CODEX_NOTERMINAL* ]]; then
  echo '{"type":"item.completed","item":{"id":"item_2","type":"agent_message","text":"## Summary\npartial"}}'
  exit 0
fi
if [[ $prompt == *FAKE_CODEX_ONCEFAIL* && ! -d ../attempts ]]; then
  echo '{"type":"turn.failed","error":{"message":"model overloaded"}}'
  exit 1
fi
if [[ $prompt == *FAKE_CODEX_ONCESTILL* && ! -d ../attempts ]]; then
  echo '{"type":"item.completed","item":{"id":"item_2","type":"agent_message","text":"Still working"}}'
  echo "{\"type\":\"turn.completed\",\"usage\":$usage}"
  exit 0
fi
if [[ $prompt == *FAKE_CODEX_ONCENOREPORT* && ! -d ../attempts ]]; then
  echo "{\"type\":\"turn.completed\",\"usage\":$usage}"
  exit 0
fi
if [[ $prompt != *FAKE_CODEX_NOREPORT* ]]; then
  echo '{"type":"item.completed","item":{"id":"item_2","type":"agent_message","text":"## Summary\ncodex ok\n\n## Findings / Changes\n-\n\n## Evidence\n-\n\n## Not done / uncertain\nnothing"}}'
fi
echo "{\"type\":\"turn.completed\",\"usage\":$usage}"
if [[ $prompt == *FAKE_CODEX_LINGER* ]]; then sleep 60; fi
`

// newCodexManager is newManager with the fake codex first on PATH (and named as the codex binary).
func newCodexManager(t *testing.T) *Manager {
	t.Helper()
	m := newManager(t)
	t.Setenv("PATH", fakeHelpr+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("AGENT_JOBS_CODEX_BIN", filepath.Join(fakeHelpr, "codex"))
	// The fake codex keeps its rollout files here, never in the host's ~/.codex.
	t.Setenv("CODEX_HOME", t.TempDir())
	// Tests never read the host's /etc/codex: a missing dir by default.
	prevDir := codexSystemConfigDir
	codexSystemConfigDir = filepath.Join(t.TempDir(), "no-etc-codex")
	t.Cleanup(func() { codexSystemConfigDir = prevDir })
	// These tests start more codex jobs than the default daily cap; the cap has its own tests.
	off := 0
	m.Cfg.CodexJobsPerDay = &off
	return m
}

func codexReview(r *StartRequest) { r.Kind, r.Model = "review", "gpt-6.1-sol" }

// The fork subagent override is claude-only: a codex job gets the daemon's value unchanged.
func TestCodexKeepsForkSubagentEnv(t *testing.T) {
	m := newCodexManager(t)
	t.Setenv(ForkSubagentEnvVar, "1")
	j := runToEnd(t, m, enqueue(t, m, "review the thing", codexReview).ID)
	if j.Status != store.StatusSucceeded {
		t.Fatalf("got %s %q", j.Status, j.Error)
	}
	b, err := os.ReadFile(filepath.Join(m.JobDir(j.ID), "forkenv.txt"))
	if err != nil {
		t.Fatal(err)
	}
	if got := string(b); got != ForkSubagentEnvVar+"=1\n" {
		t.Fatalf("codex fork subagent env %q", got)
	}
}

func TestCodexReadOnlyReviewWritesReportFromStream(t *testing.T) {
	m := newCodexManager(t)
	j := enqueue(t, m, "review the thing", codexReview)
	if j.Runner != store.RunnerCodex || j.ReasoningEffort != DefaultReasoningEffort {
		t.Fatalf("runner %q effort %q", j.Runner, j.ReasoningEffort)
	}
	j = runToEnd(t, m, j.ID)
	if j.Status != store.StatusSucceeded {
		t.Fatalf("got %s %q", j.Status, j.Error)
	}
	if j.Turns != 2 || j.CostUSD != 0 || !j.CostUnknown || j.MaxTurns != 0 || j.MaxBudgetUSD != 0 {
		t.Fatalf("turns=%d cost=%v unknown=%v limits=%d/%v", j.Turns, j.CostUSD, j.CostUnknown, j.MaxTurns, j.MaxBudgetUSD)
	}
	dir := m.JobDir(j.ID)
	rep, _ := os.ReadFile(filepath.Join(dir, "report.md"))
	if !strings.Contains(string(rep), "codex ok") || !strings.Contains(string(rep), "## Not done / uncertain") {
		t.Fatalf("report.md: %q", rep)
	}
	argv, _ := os.ReadFile(filepath.Join(dir, "argv.txt"))
	// --ephemeral: no session files (codex_resumable is off by default).
	want := "exec\n--json\n--ignore-user-config\n--ignore-rules\n--ephemeral\n--skip-git-repo-check\n" +
		"-s\nread-only\n-c\napproval_policy=\"never\"\n-c\nmcp_servers={}\n" +
		"--disable\napps\n--disable\nbrowser_use\n--disable\nbrowser_use_external\n" +
		"--disable\nbrowser_use_full_cdp_access\n--disable\ncomputer_use\n--disable\nimage_generation\n" +
		"--disable\nmulti_agent\n--disable\nmulti_agent_v2\n--disable\nplugins\n--disable\nplugin_sharing\n--disable\nremote_plugin\n" +
		"--disable\nskill_mcp_dependency_install\n--disable\ndaemon_auto_start\n" +
		"--disable\nin_app_local_automation\n--disable\ngoals\n--disable\nrealtime_conversation\n" +
		"--disable\nworktrees\n--disable\nhooks\n-c\nagents.enabled=false\n" +
		"-m\ngpt-6.1-sol\n-c\nmodel_reasoning_effort=high\n-\n"
	if string(argv) != want {
		t.Fatalf("codex argv:\n%s\nwant:\n%s", argv, want)
	}
	stdin, _ := os.ReadFile(filepath.Join(dir, "stdin.txt"))
	prompt, _ := os.ReadFile(filepath.Join(dir, "prompt.md"))
	if len(prompt) == 0 || string(stdin) != strings.TrimRight(string(prompt), "\n") {
		t.Fatal("codex must get prompt.md on stdin")
	}
	if marker, _ := os.ReadFile(filepath.Join(dir, "marker.txt")); strings.TrimSpace(string(marker)) != j.ID {
		t.Fatalf("job marker %q", marker)
	}
	if log, _ := os.ReadFile(filepath.Join(dir, "stderr.log")); !strings.Contains(string(log), "input 1200 (cached 800), output 90 (reasoning 30) tokens") {
		t.Fatalf("usage not logged: %s", log)
	}
	// Unknown cost and the absent turn/budget caps are said as such, never as $0.00 or a number.
	if line := DoneLine(j, 0); !strings.Contains(line, "· cost unknown ·") || strings.Contains(line, "$0.00") {
		t.Fatalf("done line %q", line)
	}
	if c := CostText(j.CostUSD, j.CostUnknown); c != "unknown" {
		t.Fatalf("cost text %q", c)
	}
	if l := LimitsText(j); l != "n/a (codex) turns · n/a (codex) budget · 45m" {
		t.Fatalf("limits text %q", l)
	}
	claude := &store.Job{Runner: store.RunnerClaude, MaxTurns: 80, MaxBudgetUSD: 10, TimeoutMinutes: 45}
	if l, c := LimitsText(claude), CostText(1.234, false); l != "80 turns · $10 · 45m" || c != "$1.23" {
		t.Fatalf("claude limits %q cost %q", l, c)
	}
}

// TestCodexWithoutTerminalEventFails: exit 0 and an agent message, but no turn.completed (the stream
// ended early): the job fails and the partial message does not become the report.
func TestCodexWithoutTerminalEventFails(t *testing.T) {
	m := newCodexManager(t)
	j := runToEnd(t, m, enqueue(t, m, "FAKE_CODEX_NOTERMINAL", codexReview).ID)
	if j.Status != store.StatusFailed || !strings.Contains(j.Error, "turn.completed") {
		t.Fatalf("got %s %q", j.Status, j.Error)
	}
	if hasReport(m.JobDir(j.ID)) {
		t.Fatal("a partial agent message must not become report.md")
	}
}

func TestCodexOwnReportKept(t *testing.T) {
	m := newCodexManager(t)
	j := enqueue(t, m, "FAKE_CODEX_SLEEP=2", codexReview)
	if err := m.Tick(); err != nil {
		t.Fatal(err)
	}
	// A report.md the job wrote itself wins over the final message.
	if err := os.WriteFile(filepath.Join(m.JobDir(j.ID), "report.md"), []byte("## Summary\nown\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	j = runToEnd(t, m, j.ID)
	rep, _ := os.ReadFile(filepath.Join(m.JobDir(j.ID), "report.md"))
	if j.Status != store.StatusSucceeded || string(rep) != "## Summary\nown\n" {
		t.Fatalf("got %s %q, report %q", j.Status, j.Error, rep)
	}
}

func TestCodexWithoutReportFails(t *testing.T) {
	m := newCodexManager(t)
	noAutoContinue(m) // the attempt as it ended (its continuation: codex_resume_test.go)
	j := runToEnd(t, m, enqueue(t, m, "FAKE_CODEX_NOREPORT", codexReview).ID)
	if j.Status != store.StatusFailed || !strings.Contains(j.Error, "without a report") {
		t.Fatalf("got %s %q", j.Status, j.Error)
	}
	j = runToEnd(t, m, enqueue(t, m, "FAKE_CODEX_FAIL", codexReview).ID)
	if j.Status != store.StatusFailed || !strings.Contains(j.Error, "codex exited with code 1") {
		t.Fatalf("got %s %q", j.Status, j.Error)
	}
	// A codex job has no turn or budget limit to pass on a resume (the resume itself: codex_resume_test.go).
	if _, err := m.Resume(j.ID, "try again", Limits{MaxTurns: 5}); err == nil || !strings.Contains(err.Error(), "no turn or budget limit") {
		t.Fatalf("resume of a codex job with max_turns: %v", err)
	}
}

func TestCodexTimeoutKills(t *testing.T) {
	m := newCodexManager(t)
	noAutoContinue(m) // the timeout as it ended (its continuation: TestCodexTimeoutAutoContinuedOnce)
	j := enqueue(t, m, "FAKE_CODEX_SLEEP=60", func(r *StartRequest) { codexReview(r); r.TimeoutMinutes = 1 })
	if err := m.Tick(); err != nil {
		t.Fatal(err)
	}
	j = get(t, m, j.ID)
	if j.Status != store.StatusRunning {
		t.Fatalf("job not running: %s", j.Status)
	}
	waitFor(t, "fake codex", 5*time.Second, func() bool {
		_, err := os.Stat(filepath.Join(m.JobDir(j.ID), "argv.txt"))
		return err == nil
	})
	real := time.Now
	m.Now = func() time.Time { return real().Add(2 * time.Minute) }
	if err := m.Tick(); err != nil {
		t.Fatal(err)
	}
	j = get(t, m, j.ID)
	if j.Status != store.StatusTimeout || !j.CostUnknown {
		t.Fatalf("status %s unknown=%v, want timeout with cost unknown", j.Status, j.CostUnknown)
	}
	waitFor(t, "process group gone", 5*time.Second, func() bool { return !groupAlive(j.PGID) })
}

func TestCodexCancelKills(t *testing.T) {
	m := newCodexManager(t)
	j := enqueue(t, m, "FAKE_CODEX_SLEEP=60", codexReview)
	if err := m.Tick(); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "fake codex", 5*time.Second, func() bool {
		_, err := os.Stat(filepath.Join(m.JobDir(j.ID), "argv.txt"))
		return err == nil
	})
	j = get(t, m, j.ID)
	if err := m.Cancel(j.ID); err != nil {
		t.Fatal(err)
	}
	if got := get(t, m, j.ID); got.Status != store.StatusCancelled || !got.CostUnknown {
		t.Fatalf("status %s unknown=%v", got.Status, got.CostUnknown)
	}
	waitFor(t, "process group gone", 5*time.Second, func() bool { return !groupAlive(j.PGID) })
}

func TestCodexWriteJobRefusedByDefault(t *testing.T) {
	m := newCodexManager(t)
	for _, kind := range []string{"fix", "general"} {
		_, err := m.Enqueue(StartRequest{Title: "t", Kind: kind, Brief: "b", Model: "gpt-6.1-sol"})
		if err == nil || !strings.Contains(err.Error(), "codex_write_allowed") {
			t.Fatalf("%s codex job: %v", kind, err)
		}
	}
	// A queued write job is refused at launch when the config on disk no longer allows it: the launch
	// requires both the active daemon opt-in and config.json's current opt-in.
	writeCodexConfig(t, m, `{"codex_write_allowed":true}`)
	m.Cfg.CodexWriteAllowed = true
	j := enqueue(t, m, "fix it", func(r *StartRequest) { r.Kind, r.Model = "fix", "gpt-6.1-sol" })
	writeCodexConfig(t, m, `{"codex_write_allowed":false}`)
	if err := m.Tick(); err != nil {
		t.Fatal(err)
	}
	if got := get(t, m, j.ID); got.Status != store.StatusFailed || !strings.Contains(got.Error, "codex_write_allowed") {
		t.Fatalf("got %s %q", got.Status, got.Error)
	}
	if _, err := os.Stat(filepath.Join(m.JobDir(j.ID), "argv.txt")); err == nil {
		t.Fatal("refused job must not run codex")
	}
	// A config that does not load refuses the launch too (read-only jobs included).
	writeCodexConfig(t, m, `{"codex_write_allowed":true}`)
	j = enqueue(t, m, "fix it", func(r *StartRequest) { r.Kind, r.Model = "fix", "gpt-6.1-sol" })
	ro := enqueue(t, m, "review it", codexReview)
	writeCodexConfig(t, m, `{"codex_reasoning_effort":"max"}`)
	if err := m.Tick(); err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{j.ID, ro.ID} {
		if got := get(t, m, id); got.Status != store.StatusFailed || !strings.Contains(got.Error, "config") {
			t.Fatalf("invalid config: got %s %q", got.Status, got.Error)
		}
	}
	// Allowed on disk: workspace-write sandbox.
	writeCodexConfig(t, m, `{"codex_write_allowed":true}`)
	j = runToEnd(t, m, enqueue(t, m, "fix it", func(r *StartRequest) { r.Kind, r.Model = "fix", "gpt-6.1-sol" }).ID)
	argv, _ := os.ReadFile(filepath.Join(m.JobDir(j.ID), "argv.txt"))
	if j.Status != store.StatusSucceeded || !strings.Contains(string(argv), "-s\nworkspace-write\n") {
		t.Fatalf("got %s %q argv %q", j.Status, j.Error, argv)
	}
}

// Before every codex launch the daemon runs `<codex bin> mcp list --json` in the job's work dir: only
// an empty JSON array lets the job run; MCP servers (listed by name), garbage, an exit code or a hang
// refuse it before codex exec starts (DEVIATIONS #5).
func TestCodexRefusedWithInheritedMCP(t *testing.T) {
	m := newCodexManager(t)
	log := filepath.Join(t.TempDir(), "mcp.log")
	t.Setenv("FAKE_CODEX_MCP_LOG", log)
	j := runToEnd(t, m, enqueue(t, m, "review it", codexReview).ID)
	if j.Status != store.StatusSucceeded {
		t.Fatalf("mcp list [] must launch: %s %q", j.Status, j.Error)
	}
	calls, _ := os.ReadFile(log)
	if want := "mcp\nlist\n--json\n" + filepath.Join(m.JobDir(j.ID), "work") + "\n"; string(calls) != want {
		t.Fatalf("mcp check calls:\n%s\nwant:\n%s", calls, want)
	}
	defer func(d time.Duration) { codexMCPTimeout = d }(codexMCPTimeout)
	codexMCPTimeout = time.Second
	for _, c := range []struct {
		name, out, exit, sleep, want string
	}{
		{"servers", `[{"name":"github","enabled":true},{"name":"brain","enabled":false}]`, "0", "",
			"codex has MCP servers configured: github, brain; codex jobs refuse to run with inherited MCP servers"},
		{"unnamed", `[{}]`, "0", "", "codex has MCP servers configured: (unnamed)"},
		{"garbage", `no servers`, "0", "", "codex MCP check"},
		{"trailing", `[] []`, "0", "", "codex MCP check"},
		{"exit", `[]`, "1", "", "codex MCP check"},
		{"timeout", `[]`, "0", "5", "timed out"},
	} {
		t.Setenv("FAKE_CODEX_MCP_OUT", c.out)
		t.Setenv("FAKE_CODEX_MCP_EXIT", c.exit)
		t.Setenv("FAKE_CODEX_MCP_SLEEP", c.sleep)
		start := time.Now()
		j := enqueue(t, m, "review it", codexReview)
		if err := m.Tick(); err != nil {
			t.Fatal(err)
		}
		got := get(t, m, j.ID)
		if got.Status != store.StatusFailed || !strings.Contains(got.Error, c.want) {
			t.Fatalf("%s: got %s %q, want failed with %q", c.name, got.Status, got.Error, c.want)
		}
		if _, err := os.Stat(filepath.Join(m.JobDir(j.ID), "argv.txt")); err == nil {
			t.Fatalf("%s: refused job must not run codex exec", c.name)
		}
		if d := time.Since(start); d > 4*time.Second {
			t.Fatalf("%s: the check took %s", c.name, d)
		}
	}
}

// A system or managed codex config layer in /etc/codex is applied after the job's CLI overrides and can
// turn `apps` back on (its codex_apps server is not in `mcp list`), so a codex launch is refused while
// that directory holds anything; a missing or empty one launches (DEVIATIONS #5).
func TestCodexRefusedWithSystemConfig(t *testing.T) {
	m := newCodexManager(t)
	etc := filepath.Join(t.TempDir(), "etc-codex")
	codexSystemConfigDir = etc
	if j := runToEnd(t, m, enqueue(t, m, "review it", codexReview).ID); j.Status != store.StatusSucceeded {
		t.Fatalf("missing dir must launch: %s %q", j.Status, j.Error)
	}
	if err := os.Mkdir(etc, 0o755); err != nil {
		t.Fatal(err)
	}
	if j := runToEnd(t, m, enqueue(t, m, "review it", codexReview).ID); j.Status != store.StatusSucceeded {
		t.Fatalf("empty dir must launch: %s %q", j.Status, j.Error)
	}
	for _, c := range []struct{ file, want string }{
		{"managed_config.toml", "(managed_config.toml)"},
		{"config.toml", "(config.toml, managed_config.toml)"},
		{"requirements.toml", "(config.toml, managed_config.toml, requirements.toml)"},
	} {
		if err := os.WriteFile(filepath.Join(etc, c.file), []byte("[features]\napps = true\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		j := enqueue(t, m, "review it", codexReview)
		if err := m.Tick(); err != nil {
			t.Fatal(err)
		}
		want := "codex has system or managed configuration in " + etc + " " + c.want +
			"; codex jobs refuse to run with it"
		if got := get(t, m, j.ID); got.Status != store.StatusFailed || !strings.Contains(got.Error, want) {
			t.Fatalf("%s: got %s %q, want failed with %q", c.file, got.Status, got.Error, want)
		}
		if _, err := os.Stat(filepath.Join(m.JobDir(j.ID), "argv.txt")); err == nil {
			t.Fatalf("%s: refused job must not run codex exec", c.file)
		}
	}
}

// writeCodexConfig rewrites the manager's config.json on disk (the daemon's m.Cfg is left as is).
func writeCodexConfig(t *testing.T, m *Manager, body string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(m.StateDir, "config.json"), []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestRunnerRouting(t *testing.T) {
	for _, c := range []struct {
		runner, model, want string
		ok                  bool
	}{
		{"", "gpt-6.1-sol", store.RunnerCodex, true},
		{"", "GPT-6-astra", store.RunnerCodex, true},
		{"", "opus", store.RunnerClaude, true},
		{"codex", "gpt-6-astra", store.RunnerCodex, true},
		{"claude", "sonnet", store.RunnerClaude, true},
		{"codex", "opus", "", false},
		{"claude", "gpt-6.1-sol", "", false},
		{"gemini", "x", "", false},
	} {
		got, err := ResolveRunner(c.runner, c.model)
		if (err == nil) != c.ok || got != c.want {
			t.Fatalf("ResolveRunner(%q, %q) = %q, %v", c.runner, c.model, got, err)
		}
	}
	m := newCodexManager(t)
	// Defaults are unchanged: review/hard stays on claude, at the kind's claude effort.
	j := enqueue(t, m, "x", func(r *StartRequest) { r.Kind, r.Model, r.Complexity = "review", "", "hard" })
	if j.Runner != store.RunnerClaude || j.Model != "fable" || j.ReasoningEffort != "high" {
		t.Fatalf("default review/hard: %s %s %q", j.Runner, j.Model, j.ReasoningEffort)
	}
	if _, err := m.Enqueue(StartRequest{Title: "t", Kind: "review", Brief: "b", Complexity: "hard", Runner: "codex"}); err == nil {
		t.Fatal("runner codex without a configured codex model must be rejected")
	}
	// A configured cell routes to codex; the config's effort applies.
	m.Cfg.Models = map[string]map[string]string{"review": {"hard": "gpt-6-astra"}}
	m.Cfg.CodexReasoningEffort = "medium"
	j = enqueue(t, m, "x", func(r *StartRequest) { r.Kind, r.Model, r.Complexity = "review", "", "hard" })
	if j.Runner != store.RunnerCodex || j.Model != "gpt-6-astra" || j.ReasoningEffort != "medium" {
		t.Fatalf("configured review/hard: %s %s %q", j.Runner, j.Model, j.ReasoningEffort)
	}
	j = enqueue(t, m, "x", func(r *StartRequest) { codexReview(r); r.ReasoningEffort = "low" })
	if j.ReasoningEffort != "low" {
		t.Fatalf("job effort %q", j.ReasoningEffort)
	}
	for name, r := range map[string]StartRequest{
		"bad claude effort": {Model: "opus", ReasoningEffort: "turbo"},
		"bad effort":        {Model: "gpt-6.1-sol", ReasoningEffort: "max"},
		"turn cap":          {Model: "gpt-6.1-sol", MaxTurns: 10},
		"budget cap":        {Model: "gpt-6.1-sol", MaxBudgetUSD: 5},
	} {
		r.Title, r.Kind, r.Brief = "t", "review", "b"
		if _, err := m.Enqueue(r); err == nil {
			t.Fatalf("%s: want rejection", name)
		}
	}
	t.Setenv("AGENT_JOBS_CODEX_BIN", "")
	if b := (Config{}).codexBin(); b != "codex" {
		t.Fatalf("default codex binary %q", b)
	}
}

func TestCodexConfigValidated(t *testing.T) {
	for name, body := range map[string]string{
		"effort":     `{"codex_reasoning_effort":"max"}`,
		"kind":       `{"models":{"deploy":{"hard":"gpt-6.1-sol"}}}`,
		"complexity": `{"models":{"review":{"extreme":"gpt-6.1-sol"}}}`,
		"model":      `{"models":{"review":{"hard":"-x"}}}`,
	} {
		dir := t.TempDir()
		if err := os.WriteFile(filepath.Join(dir, "config.json"), []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := LoadConfig(dir); err == nil {
			t.Fatalf("%s: config %s must be rejected", name, body)
		}
	}
}

func TestParseCodexStreamUsage(t *testing.T) {
	p := filepath.Join(t.TempDir(), "stream.jsonl")
	lines := []string{
		`{"type":"thread.started","thread_id":"t"}`,
		`{"type":"turn.started"}`,
		`{"type":"item.completed","item":{"id":"i0","type":"reasoning","text":"r"}}`,
		`{"type":"item.completed","item":{"id":"i1","type":"agent_message","text":"first"}}`,
		`{"type":"turn.completed","usage":{"input_tokens":100,"cached_input_tokens":40,"output_tokens":10}}`,
		`not json`,
		`{"type":"error","message":"Reconnecting... 1/5"}`,
		`{"type":"item.completed","item":{"id":"i2","type":"file_change","changes":[]}}`,
		`{"type":"item.completed","item":{"id":"i3","type":"agent_message","text":"## Summary\nlast"}}`,
		`{"type":"turn.completed","usage":{"input_tokens":200,"cached_input_tokens":60,"output_tokens":20}}`,
	}
	if err := os.WriteFile(p, []byte(strings.Join(lines, "\n")+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	r := ParseCodexStream(p)
	if !r.Found || r.IsError || r.Subtype != "success" || r.Text != "## Summary\nlast" || r.Turns != 3 {
		t.Fatalf("parsed %+v", r)
	}
	if r.InputTokens != 300 || r.CachedInputTokens != 100 || r.OutputTokens != 30 || r.CostUSD != 0 {
		t.Fatalf("usage %+v", r)
	}
	if err := os.WriteFile(p, []byte(`{"type":"turn.failed","error":{"message":"quota"}}`+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if r := ParseCodexStream(p); !r.Found || !r.IsError || r.Subtype != "turn_failed: quota" {
		t.Fatalf("failed turn %+v", r)
	}
	if r := ParseCodexStream(filepath.Join(t.TempDir(), "missing")); r.Found || r.Runner != store.RunnerCodex {
		t.Fatalf("missing stream %+v", r)
	}
}

// TestParseCodexStreamRealSample parses a stream recorded from codex-cli 0.162.1 on the host: an
// "error" item is a warning (unrecognized config settings), not a turn.
func TestParseCodexStreamRealSample(t *testing.T) {
	r := ParseCodexStream(filepath.Join("testdata", "codex-0.162.1-stream.jsonl"))
	if !r.Found || r.IsError || r.Subtype != "success" || r.Text != "OK" || r.Turns != 1 {
		t.Fatalf("parsed %+v", r)
	}
	if r.InputTokens != 18525 || r.CachedInputTokens != 12288 || r.OutputTokens != 5 || r.CostUSD != 0 {
		t.Fatalf("usage %+v", r)
	}
}

// TestParseCodexStreamStrict: a line over the limit is skipped and counted (the messages after it still
// count), a stream without a terminal turn.completed is not a success, and a later turn that started but
// never ended voids the earlier completion.
func TestParseCodexStreamStrict(t *testing.T) {
	old := codexMaxLineBytes
	codexMaxLineBytes = 1 << 10
	t.Cleanup(func() { codexMaxLineBytes = old })
	p := filepath.Join(t.TempDir(), "stream.jsonl")
	write := func(lines ...string) StreamResult {
		t.Helper()
		if err := os.WriteFile(p, []byte(strings.Join(lines, "\n")), 0o600); err != nil {
			t.Fatal(err)
		}
		return ParseCodexStream(p)
	}
	huge := `{"type":"item.completed","item":{"type":"command_execution","aggregated_output":"` + strings.Repeat("x", 8<<10) + `"}}`
	first := `{"type":"item.completed","item":{"type":"agent_message","text":"first"}}`
	last := `{"type":"item.completed","item":{"type":"agent_message","text":"last"}}`
	done := `{"type":"turn.completed","usage":{"input_tokens":1,"cached_input_tokens":0,"output_tokens":1}}`
	r := write(`{"type":"turn.started"}`, first, huge, last, done+"\n")
	if !r.Found || r.IsError || r.Text != "last" || r.Skipped != 1 || r.Err != "" || r.Turns != 2 {
		t.Fatalf("oversized line between messages: %+v", r)
	}
	if st, msg := Verdict(0, r, t.TempDir()); st != store.StatusFailed || msg != "exit 0 without a report" {
		t.Fatalf("verdict %s %q", st, msg)
	}
	// Missing turn.completed with exit 0.
	r = write(`{"type":"turn.started"}`, first+"\n")
	if r.Found || r.Text != "first" {
		t.Fatalf("no terminal event: %+v", r)
	}
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "report.md"), []byte("## Summary\nx\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if st, msg := Verdict(0, r, dir); st != store.StatusFailed || !strings.Contains(msg, "turn.completed") {
		t.Fatalf("verdict without terminal event: %s %q", st, msg)
	}
	// Truncated stream: a later turn started and its last line is cut.
	r = write(`{"type":"turn.started"}`, first, done, `{"type":"turn.started"}`, `{"type":"item.completed","item":{"type":"agent_mess`)
	if r.Found {
		t.Fatalf("truncated stream: %+v", r)
	}
	if st, _ := Verdict(0, r, dir); st != store.StatusFailed {
		t.Fatalf("truncated stream verdict %s", st)
	}
	// The failed turn is terminal but an error.
	r = write(`{"type":"turn.started"}`, `{"type":"turn.failed","error":{"message":"quota"}}`)
	if st, msg := Verdict(0, r, dir); st != store.StatusFailed || !strings.Contains(msg, "quota") {
		t.Fatalf("failed turn verdict %s %q", st, msg)
	}
	// A read error is propagated (a directory is not a stream).
	if r := ParseCodexStream(t.TempDir()); r.Err == "" {
		t.Fatalf("read error not propagated: %+v", r)
	} else if st, msg := Verdict(0, r, dir); st != store.StatusFailed || !strings.Contains(msg, "stream") {
		t.Fatalf("read error verdict %s %q", st, msg)
	}
}

// Issue #243: `--disable multi_agent` turns off only codex's V1 collab feature; a model whose catalog
// entry says multi_agent_version V2 still gets the spawn tools unless `agents.enabled` is false (codex
// rust-v0.172.0, Config::multi_agent_version_override). Every sandbox's argv carries the override once,
// as a `-c` value, next to the --disable flags and before the prompt, and the wrapper accepts it.
func TestCodexArgsDisableAgentsV2(t *testing.T) {
	jobDir := filepath.Join(t.TempDir(), "jobs", "j1")
	for _, sandbox := range []string{CodexSandboxReadOnly, CodexSandboxWrite, CodexSandboxFullAccess} {
		args := CodexArgs(&store.Job{Kind: "fix", Model: "gpt-6.1-sol"}, "high", sandbox, jobDir, true)
		const override = "agents.enabled=false"
		i := slices.Index(args, override)
		if i < 1 || args[i-1] != "-c" {
			t.Fatalf("%s: argv lacks -c %s: %q", sandbox, override, args)
		}
		// Every override of the agents table, in any spelling codex takes, is exactly the one above:
		// a later `-c agents.enabled=true` (or `agents={...}`) would win over it.
		if got := codexAgentsOverrides(args); !slices.Equal(got, []string{override}) {
			t.Fatalf("%s: agents overrides %q, want exactly [%s]: %q", sandbox, got, override, args)
		}
		for _, f := range []string{"multi_agent", "multi_agent_v2"} {
			ma := slices.Index(args, f)
			if ma < 1 || args[ma-1] != "--disable" {
				t.Fatalf("%s: --disable %s missing: %q", sandbox, f, args)
			}
		}
		if i > slices.Index(args, "-m") || i > slices.Index(args, "-") {
			t.Fatalf("%s: override after the model or the prompt: %q", sandbox, args)
		}
		if _, err := codexArgvSandbox(append([]string{"codex"}, args...)); err != nil {
			t.Fatalf("%s: wrapper refuses the argv: %v", sandbox, err)
		}
	}
}

// codexAgentsOverrides returns every config override in a codex argv (`-c v`, `--config v`, `-cv`,
// `-c=v`, `--config=v`) whose key is the agents table or a key below it, key parts trimmed of blanks
// and quotes as codex reads them.
func codexAgentsOverrides(args []string) []string {
	var out []string
	for i := 0; i < len(args); i++ {
		a, value := args[i], ""
		switch {
		case a == "-c" || a == "--config":
			if i+1 >= len(args) {
				continue
			}
			i++
			value = args[i]
		case strings.HasPrefix(a, "--config="):
			value = strings.TrimPrefix(a, "--config=")
		case strings.HasPrefix(a, "-c") && len(a) > 2:
			value = strings.TrimPrefix(a[2:], "=")
		default:
			continue
		}
		key, _, _ := strings.Cut(value, "=")
		head, _, _ := strings.Cut(key, ".")
		if strings.Trim(head, " \t\"'") == "agents" {
			out = append(out, value)
		}
	}
	return out
}
