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
// (`--owner-word "<message id>: <verbatim quote>"`) only as ONE standalone simple command with every
// word written out (plain or quoted text) and its own agent named by --agent. A word that is empty or
// has no message id, any expansion (variable, substitution, glob, brace, tilde, ANSI-C quoting, a
// backslash), a compound command (chain, newline, subshell, pipe, background, redirection), a nested
// script, a wrapper or assignment prefix, another agent's name or none, or a form the CLI would not read
// as the flag, is refused like the plain form.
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
		`  agent-jobs gate retire --agent=test --owner-word "85630: Да, снимай!" '/srv/my repo'  `,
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
		// One standalone simple command: no chain, newline, subshell, group, pipe, background or redirection.
		`cd /tmp && env X=1 agent-jobs gate retire --agent test --owner-word "85630: retire it" /srv/repo`,
		`cd /tmp && agent-jobs gate retire --agent test --owner-word "85630: retire it" /srv/repo`,
		`agent-jobs gate retire --agent test --owner-word "85630: retire it" /srv/repo && echo done`,
		`agent-jobs gate retire --agent test --owner-word "85630: retire it" /srv/repo; echo done`,
		"echo start\nagent-jobs gate retire --agent test --owner-word \"85630: retire it\" /srv/repo",
		"agent-jobs gate retire --agent test --owner-word \"85630: retire it\" /srv/repo\necho done",
		"agent-jobs gate retire --agent test --owner-word \"85630: retire it\" /srv/repo\n",
		`(agent-jobs gate retire --agent test --owner-word "85630: retire it" /srv/repo)`,
		`{ agent-jobs gate retire --agent test --owner-word "85630: retire it" /srv/repo; }`,
		`agent-jobs gate retire --agent test --owner-word "85630: retire it" /srv/repo | cat`,
		`agent-jobs gate retire --agent test --owner-word "85630: retire it" /srv/repo &`,
		`agent-jobs gate retire --agent test --owner-word "85630: retire it" /srv/repo > /tmp/out`,
		`agent-jobs gate retire --agent test --owner-word "85630: retire it" /srv/repo < /tmp/in`,
		`if true; then agent-jobs gate retire --agent test --owner-word "85630: retire it" /srv/repo; fi`,
		`! agent-jobs gate retire --agent test --owner-word "85630: retire it" /srv/repo`,
		// No wrapper and no assignment before the program.
		`env X=1 agent-jobs gate retire --agent test --owner-word "85630: retire it" /srv/repo`,
		`AGENT_JOBS_HOME=/tmp/x agent-jobs gate retire --agent test --owner-word "85630: retire it" /srv/repo`,
		`exec agent-jobs gate retire --agent test --owner-word "85630: retire it" /srv/repo`,
		`command agent-jobs gate retire --agent test --owner-word "85630: retire it" /srv/repo`,
		// No word the shell expands: tilde, brace, ANSI-C quoting, backslash, history, comment.
		`agent-jobs gate retire --agent test --owner-word "85630: retire it" ~/repo`,
		`agent-jobs gate retire --agent test --owner-word "85630: retire it" ~other/repo`,
		`agent-jobs gate retire --agent test --owner-word "85630: retire it" --agent=~/x /srv/repo`,
		`agent-jobs gate retire --agent test --owner-word "85630: retire it" /srv/{a,b}`,
		`agent-jobs gate retire --agent test --owner-word $'85630: retire it' /srv/repo`,
		`agent-jobs gate retire --agent test --owner-word "85630: retire it" $'/srv/repo'`,
		`agent-jobs gate retire --agent test --owner-word "85630: retire \"it\"" /srv/repo`,
		`agent-jobs gate retire --agent test --owner-word 85630:\ retire\ it /srv/repo`,
		`agent-jobs gate retire --agent test --owner-word "85630: retire it" /srv/repo # note`,
		`agent-jobs gate retire --agent test --owner-word "85630: retire it" /srv/repo !!`,
		"agent-jobs gate retire --agent test --owner-word \"85630: retire `it`\" /srv/repo",
		// The session's own agent, named: the hook runs as agent test.
		`agent-jobs gate retire --agent other --owner-word "85630: retire it" /srv/repo`,
		`agent-jobs gate retire --owner-word "85630: retire it" /srv/repo`,
		`agent-jobs gate retire --agent "" --owner-word "85630: retire it" /srv/repo`,
		`agent-jobs gate retire --agent test --agent other --owner-word "85630: retire it" /srv/repo`,
	} {
		if code, errs := run(cmd); code != 2 || !strings.HasPrefix(errs, jobs.MergeGatePrefix) || !strings.Contains(errs, "gate retire") ||
			!strings.Contains(errs, "--owner-word") {
			t.Errorf("%q: exit %d, stderr %q", cmd, code, errs)
		}
	}
}

// A merge hook registered without --agent cannot tell whose session it guards: it refuses the
// owner-word form too.
func TestHookMergeGateRetireNeedsHookAgent(t *testing.T) {
	t.Setenv("AGENT_JOBS_HOME", t.TempDir())
	t.Setenv("AGENT_JOBS_AGENT", "")
	var out, errb bytes.Buffer
	code := runHook([]string{"merge-gate"}, strings.NewReader(bashEvent(t.TempDir(),
		`agent-jobs gate retire --agent test --owner-word "85630: retire it" /srv/repo`)), &out, &errb, open)
	if code != 2 || !strings.HasPrefix(errb.String(), jobs.MergeGatePrefix) || !strings.Contains(errb.String(), "--agent") {
		t.Fatalf("exit %d, stderr %q", code, errb.String())
	}
	// Review 2b22 N2: a plugin user registered nothing by hand; their fix is AGENT_JOBS_AGENT.
	if !strings.Contains(errb.String(), "AGENT_JOBS_AGENT") {
		t.Fatalf("the refusal does not name AGENT_JOBS_AGENT: %q", errb.String())
	}
}

// A merge hook registered without --agent has no identity for the retirement check: AGENT_JOBS_AGENT it
// inherits from the session's environment does not stand in for the registration flag, so the
// owner-word form is refused and the refusal names the registration. With the flag the same command
// passes, whatever the environment says.
func TestHookMergeGateRetireNeedsRegisteredAgent(t *testing.T) {
	t.Setenv("AGENT_JOBS_HOME", t.TempDir())
	t.Setenv("AGENT_JOBS_AGENT", "test")
	dir := t.TempDir()
	cmd := `agent-jobs gate retire --agent test --owner-word "85630: retire it" /srv/repo`
	run := func(args ...string) (int, string) {
		var out, errb bytes.Buffer
		code := runHook(append([]string{"merge-gate"}, args...), strings.NewReader(bashEvent(dir, cmd)), &out, &errb, open)
		return code, errb.String()
	}
	if code, errs := run(); code != 2 || !strings.Contains(errs, "registered without --agent") {
		t.Errorf("no --agent, AGENT_JOBS_AGENT=test: exit %d, stderr %q", code, errs)
	}
	if code, errs := run("--agent", "test"); code != 0 || errs != "" {
		t.Errorf("--agent test: exit %d, stderr %q", code, errs)
	}
	t.Setenv("AGENT_JOBS_AGENT", "other")
	if code, errs := run("--agent=test"); code != 0 || errs != "" {
		t.Errorf("--agent=test, AGENT_JOBS_AGENT=other: exit %d, stderr %q", code, errs)
	}
}
