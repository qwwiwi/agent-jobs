package jobs

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/qwwiwi/agent-jobs/internal/checklist"
)

// The reminder is for the bound session's owner prompts only and speaks only when a checklist decision
// is pending in the repository at the session's cwd (owner decision 2026-10-25): a checklist not approved
// (with the reason) or a brief without a checklist. It prints nothing for an approved, unchanged
// checklist, a repository without a brief, no repository, no cwd or a daemon prompt («[jobs:…»). The
// size rule is added only while size_required is on.
func TestBriefReminder(t *testing.T) {
	m := newManager(t)
	if line, err := m.BriefReminder(UserPromptInput{SessionID: "s1", Cwd: t.TempDir()}); err != nil || line != "" {
		t.Fatalf("no session bound: %q %v", line, err)
	}
	if err := m.Store.BindHookSession("s1", m.Now()); err != nil {
		t.Fatal(err)
	}
	if line, err := m.BriefReminder(UserPromptInput{SessionID: "other", Cwd: t.TempDir()}); err != nil || line != "" {
		t.Fatalf("another session: %q %v", line, err)
	}
	remindPrompt := func(cwd, prompt string) string {
		t.Helper()
		line, err := m.BriefReminder(UserPromptInput{SessionID: "s1", Cwd: cwd, Prompt: prompt})
		if err != nil {
			t.Fatal(err)
		}
		if line != "" && (!strings.HasPrefix(line, BriefReminderPrefix+"Checklist: ") || strings.Contains(line, "\n")) {
			t.Fatalf("not the one reminder line: %q", line)
		}
		return line
	}
	remind := func(cwd string) string { t.Helper(); return remindPrompt(cwd, "build the login page") }
	repo := sizeRepo(t, m)
	if line := remind(filepath.Join(repo, "brief")); line != "" {
		t.Errorf("approved: %q", line)
	}
	if err := os.WriteFile(checklist.BriefPath(repo), []byte("# Brief\n\nchanged\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if line := remind(repo); !strings.Contains(line, "demo v2 in "+repo+" is not approved: ") || strings.Contains(line, SizeRuleNote) {
		t.Errorf("edited: %q", line)
	}
	if line := remindPrompt(repo, "  [jobs:job-done] job x succeeded"); line != "" {
		t.Errorf("daemon prompt: %q", line)
	}
	// A wake of the session is not an owner prompt; the user's words after its tag are.
	wake := "<task-notification>\n<summary>Stop hook feedback</summary>\n</task-notification>\n<system-reminder>\nStop hook blocking error\n</system-reminder>"
	if line := remindPrompt(repo, wake); line != "" {
		t.Errorf("wake prompt: %q", line)
	}
	if line := remindPrompt(repo, wake+"\nand now build it"); line == "" {
		t.Error("the user's text after a notification got no reminder")
	}
	m.Cfg.SizeRequired = true
	if line := remind(repo); !strings.HasSuffix(line, " "+SizeRuleNote+".") {
		t.Errorf("size_required on: %q", line)
	}
	m.Cfg.SizeRequired = false
	if line := remind(newRepo(t)); line != "" {
		t.Errorf("no brief: %q", line)
	}
	briefOnly := newRepo(t)
	if err := os.MkdirAll(filepath.Dir(checklist.BriefPath(briefOnly)), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(checklist.BriefPath(briefOnly), []byte("# Brief\n\nI want a page.\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if line := remind(briefOnly); !strings.Contains(line, "but no "+checklist.ChecklistRel) {
		t.Errorf("brief without a checklist: %q", line)
	}
	if line := remind(t.TempDir()); line != "" {
		t.Errorf("no repo: %q", line)
	}
	if line := remind(""); line != "" {
		t.Errorf("no cwd: %q", line)
	}
}

// The hook input must be a UserPromptSubmit event with a session_id; cwd is optional.
func TestParseUserPromptInput(t *testing.T) {
	in, err := ParseUserPromptInput(strings.NewReader(`{"hook_event_name":"UserPromptSubmit","session_id":"s1","cwd":"/x","prompt":"hi"}`))
	if err != nil || in.SessionID != "s1" || in.Cwd != "/x" || in.Prompt != "hi" {
		t.Fatalf("%+v %v", in, err)
	}
	for name, raw := range map[string]string{
		"other event": `{"hook_event_name":"Stop","session_id":"s1"}`,
		"no session":  `{"hook_event_name":"UserPromptSubmit"}`,
		"bad json":    `{`,
		"empty":       ``,
	} {
		if _, err := ParseUserPromptInput(strings.NewReader(raw)); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

func TestNotificationPrompt(t *testing.T) {
	for prompt, want := range map[string]bool{
		"<task-notification>\n<summary>Stop hook feedback</summary>\n</task-notification>\n<system-reminder>\nx\n</system-reminder>": true,
		" <task-notification><summary>Background command ended</summary></task-notification>\n":                                      true,
		"<task-notification>a</task-notification><task-notification>b</task-notification>":                                           true,
		"":                                     false,
		"hi":                                   false,
		"<system-reminder>x</system-reminder>": false,
		"<task-notification>never closed":      false,
		"<task-notification>a</task-notification> so what is this?":  false,
		"what is <task-notification>a</task-notification>":           false,
		"<task-notification>a</task-notification><system-reminder>x": false,
		"<task-notification>a</task-notification>\n<other>x</other>": false,
		"[jobs:job-done] x <task-notification></task-notification>":  false,
	} {
		if got := NotificationPrompt(prompt); got != want {
			t.Errorf("NotificationPrompt(%q) = %v, want %v", prompt, got, want)
		}
	}
}
