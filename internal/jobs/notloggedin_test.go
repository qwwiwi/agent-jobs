package jobs

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/qwwiwi/agent-jobs/internal/store"
)

// fakeLoggedOutClaude answers like a claude that is not logged in: no model turn, one result event that
// is an error at no cost with claude's own words, exit 1. Every start is counted in FAKE_LOGIN_RUNS.
const fakeLoggedOutClaude = `#!/bin/sh
cat >/dev/null
echo run >>"$FAKE_LOGIN_RUNS"
echo '{"type":"system","subtype":"init","session_id":"00000000-0000-4000-8000-000000000001"}'
echo '{"type":"assistant","message":{"model":"<synthetic>","role":"assistant","content":[{"type":"text","text":"Not logged in · Please run /login"}]},"error":"authentication_failed"}'
echo '{"type":"result","subtype":"success","is_error":true,"num_turns":1,"total_cost_usd":0,"result":"Not logged in · Please run /login"}'
exit 1
`

func TestLoginRefusal(t *testing.T) {
	said := "Not logged in · Please run /login"
	for name, c := range map[string]struct {
		res  StreamResult
		want bool
	}{
		"claude says not logged in":      {StreamResult{Found: true, IsError: true, Turns: 1, Text: said, Progressed: true}, true},
		"invalid key":                    {StreamResult{Found: true, IsError: true, Turns: 1, Text: "Invalid API key · Please run /login"}, true},
		"the model's own words, paid":    {StreamResult{Found: true, IsError: true, Turns: 4, CostUSD: 0.2, Text: said}, false},
		"a report that quotes the words": {StreamResult{Found: true, Turns: 3, CostUSD: 0.1, Text: "## Summary\n" + said}, false},
		"not an error result":            {StreamResult{Found: true, Turns: 1, Text: said}, false},
		"another error at no cost":       {StreamResult{Found: true, IsError: true, Turns: 1, Text: "API Error: 529 overloaded"}, false},
		"no result event":                {StreamResult{Text: said}, false},
		"codex":                          {StreamResult{Found: true, IsError: true, Text: said, Runner: store.RunnerCodex}, false},
	} {
		if got := loginRefusal(c.res); (got != "") != c.want {
			t.Errorf("%s: got %q, want a reason: %v", name, got, c.want)
		}
	}
}

func TestNotLoggedIn(t *testing.T) {
	base := StreamResult{Completed: true, ExitCode: 1, Found: true, IsError: true, Turns: 1, Progressed: true, NoLogin: "Not logged in"}
	for name, c := range map[string]struct {
		mod  func(*StreamResult)
		want bool
	}{
		"recorded by the wrapper": {func(*StreamResult) {}, true},
		"nothing recorded":        {func(r *StreamResult) { r.NoLogin = "" }, false},
		"exit 0":                  {func(r *StreamResult) { r.ExitCode = 0 }, false},
		"paid":                    {func(r *StreamResult) { r.CostUSD = 0.1 }, false},
		"provider failure":        {func(r *StreamResult) { r.ProviderFailure = "no key" }, false},
		"sweep failure":           {func(r *StreamResult) { r.SweepFailure = "left" }, false},
		"wrapper died":            {func(r *StreamResult) { r.Completed = false }, false},
		"codex":                   {func(r *StreamResult) { r.Runner = store.RunnerCodex }, false},
	} {
		res := base
		c.mod(&res)
		if got := notLoggedIn(&store.Job{}, res); (got != "") != c.want {
			t.Errorf("%s: got %q, want a reason: %v", name, got, c.want)
		}
	}
	// An OpenRouter job runs on a key of its own: what its claude says about a login is not about the
	// login of Claude Code, and /login would not help.
	if got := notLoggedIn(&store.Job{Provider: store.ProviderOpenRouter}, base); got != "" {
		t.Errorf("an openrouter job: got %q, want none", got)
	}
}

// A job on a machine where Claude Code is not logged in fails once, says so in plain words with what to
// do, in its error and on its job-done line, costs nothing and is never put back into the queue: a
// login does not come back by itself.
func TestJobWithoutLoginFailsOnceAndSaysWhatToDo(t *testing.T) {
	m := newManager(t)
	dir := t.TempDir()
	bin, runs := filepath.Join(dir, "claude"), filepath.Join(dir, "runs")
	if err := os.WriteFile(bin, []byte(fakeLoggedOutClaude), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("AGENT_JOBS_CLAUDE_BIN", bin)
	t.Setenv("FAKE_LOGIN_RUNS", runs)
	j := enqueue(t, m, "do the task", nil)
	budget, turns, timeout := j.MaxBudgetUSD, j.MaxTurns, j.TimeoutMinutes
	j = collectOnce(t, m, j.ID)
	if j.Status != store.StatusFailed || j.Attempt != 1 {
		t.Fatalf("after the launch: %s attempt %d (%q)", j.Status, j.Attempt, j.Error)
	}
	for _, want := range []string{"Claude Code is not logged in", "start `claude`", "/login", launchRetryMark, "not retried"} {
		if !strings.Contains(j.Error, want) {
			t.Errorf("the error lacks %q: %q", want, j.Error)
		}
	}
	if strings.Contains(j.Error, "exited with code 1") {
		t.Errorf("the error is still the bare exit code: %q", j.Error)
	}
	if j.CostUnknown || j.CostUSD != 0 || j.Turns != 0 {
		t.Errorf("a launch without a login was charged: cost %v unknown %v turns %d", j.CostUSD, j.CostUnknown, j.Turns)
	}
	if j.MaxBudgetUSD != budget || j.MaxTurns != turns || j.TimeoutMinutes != timeout {
		t.Errorf("the limits changed: $%v/%d turns/%d min", j.MaxBudgetUSD, j.MaxTurns, j.TimeoutMinutes)
	}
	line := m.DoneLineFor(j)
	for _, want := range []string{" failed ", "Claude Code is not logged in", "start `claude`", "/login"} {
		if !strings.Contains(line, want) {
			t.Errorf("the job-done line lacks %q: %s", want, line)
		}
	}
	// Later ticks never start it again.
	for i := 0; i < 3; i++ {
		tick(t, m)
	}
	if j = get(t, m, j.ID); j.Status != store.StatusFailed || j.Attempt != 1 {
		t.Fatalf("retried: %s attempt %d (%q)", j.Status, j.Attempt, j.Error)
	}
	if n := strings.Count(readFile(t, runs), "run"); n != 1 {
		t.Fatalf("claude was started %d times, want once", n)
	}
}
