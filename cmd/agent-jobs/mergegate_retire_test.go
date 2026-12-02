package main

import (
	"bytes"
	"strings"
	"testing"

	"github.com/qwwiwi/agent-jobs/internal/jobs"
)

// The merge hook refuses a Bash command of the orchestrator session that runs `agent-jobs gate retire`
// (the owner runs it in a terminal outside the session), in any spelling the reader can read, gated
// repository or not; a command that only mentions it passes.
func TestHookMergeGateRefusesRetire(t *testing.T) {
	t.Setenv("AGENT_JOBS_HOME", t.TempDir())
	dir := t.TempDir()
	run := func(command string) (int, string) {
		var out, errb bytes.Buffer
		code := runHook([]string{"merge-gate", "--agent", "test"}, strings.NewReader(bashEvent(dir, command)), &out, &errb, open)
		return code, errb.String()
	}
	for _, cmd := range []string{
		"agent-jobs gate retire --agent test /srv/repo",
		"/home/openclaw/.local/bin/agent-jobs gate retire --agent test /srv/repo",
		"cd /tmp && agent-jobs gate retire /srv/repo --agent test",
		"sh -c 'agent-jobs gate retire --agent test /srv/repo'",
		"env X=1 agent-jobs gate retire --agent test /srv/repo",
		"go run ./cmd/agent-jobs gate retire --agent test /srv/repo",
		`"$AJ" gate retire --agent test /srv/repo`,
	} {
		if code, errs := run(cmd); code != 2 || !strings.HasPrefix(errs, jobs.MergeGatePrefix) || !strings.Contains(errs, "gate retire") {
			t.Errorf("%q: exit %d, stderr %q", cmd, code, errs)
		}
	}
	for _, cmd := range []string{
		"echo agent-jobs gate retire",
		"agent-jobs gate release-check --agent test --repo /srv/repo --sha x",
		"grep -n 'gate retire' README.md",
	} {
		if code, errs := run(cmd); code != 0 || errs != "" {
			t.Errorf("%q: exit %d, stderr %q", cmd, code, errs)
		}
	}
}

// The merge hook lets the orchestrator session run `agent-jobs gate retire` with the owner's word
// (`--owner-word "<message id>: <verbatim quote>"`) written out literally in the top-level command; a
// word that is empty, has no message id, comes from an expansion, sits in a nested script or behind a
// program the hook cannot name, or that the CLI would not read as the flag, is refused like the plain form.
func TestHookMergeGateAllowsRetireOnOwnerWord(t *testing.T) {
	t.Setenv("AGENT_JOBS_HOME", t.TempDir())
	dir := t.TempDir()
	run := func(command string) (int, string) {
		var out, errb bytes.Buffer
		code := runHook([]string{"merge-gate", "--agent", "test"}, strings.NewReader(bashEvent(dir, command)), &out, &errb, open)
		return code, errb.String()
	}
	for _, cmd := range []string{
		`agent-jobs gate retire --agent test --owner-word "85630: Нет, ты должен сам уметь снимать" /srv/repo`,
		`agent-jobs gate retire --agent test --owner-word="85630: retire it" /srv/repo`,
		`/home/openclaw/.local/bin/agent-jobs gate retire /srv/repo --agent test -owner-word '85630: retire it'`,
		`cd /tmp && env X=1 agent-jobs gate retire --agent test --owner-word "85630: retire it" /srv/repo`,
	} {
		if code, errs := run(cmd); code != 0 || errs != "" {
			t.Errorf("%q: exit %d, stderr %q", cmd, code, errs)
		}
	}
	for _, cmd := range []string{
		`agent-jobs gate retire --agent test --owner-word "" /srv/repo`,
		`agent-jobs gate retire --agent test --owner-word "85630: " /srv/repo`,
		`agent-jobs gate retire --agent test --owner-word "85630: «...»" /srv/repo`,
		`agent-jobs gate retire --agent test --owner-word "retire it" /srv/repo`,
		`agent-jobs gate retire --agent test --owner-word "85630 retire it" /srv/repo`,
		`agent-jobs gate retire --agent test --owner-word "$WORD" /srv/repo`,
		`agent-jobs gate retire --agent test --owner-word "85630: $(cat q)" /srv/repo`,
		`agent-jobs gate retire --agent test --owner-word "85630: retire it" "$REPO"`,
		`agent-jobs gate retire --agent test --owner-word "85630: retire it" /srv/*`,
		`sh -c 'agent-jobs gate retire --agent test --owner-word "85630: retire it" /srv/repo'`,
		`go run ./cmd/agent-jobs gate retire --agent test --owner-word "85630: retire it" /srv/repo`,
		`"$AJ" gate retire --agent test --owner-word "85630: retire it" /srv/repo`,
		`agent-jobs gate retire --agent test /srv/repo -- --owner-word "85630: retire it"`,
		`agent-jobs gate retire --agent "--owner-word=85630: retire it" /srv/repo`,
		`agent-jobs gate retire --agent test --owner-word "85630: retire it" /srv/repo; agent-jobs gate retire --agent test /srv/other`,
		`agent-jobs gate retire --agent test --owner-word "85630: retire it" --no-such-flag /srv/repo`,
	} {
		if code, errs := run(cmd); code != 2 || !strings.HasPrefix(errs, jobs.MergeGatePrefix) || !strings.Contains(errs, "gate retire") ||
			!strings.Contains(errs, "--owner-word") {
			t.Errorf("%q: exit %d, stderr %q", cmd, code, errs)
		}
	}
}
