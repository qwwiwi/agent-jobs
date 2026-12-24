package jobs

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// A plugin enabled only for the orchestrator directory does not cover the user's other directories:
// the user-wide entries stay, the orchestrator directory's own go.
func TestDoctorFixPluginEnabledOnlyForOrchestratorDir(t *testing.T) {
	f := newDFHome(t)
	user := strings.Replace(dfLegacy, `"agent-jobs@agent-jobs": true`, `"other@x": true`, 1)
	f.write(f.userSettings(), user, 0o600)
	local := filepath.Join(f.orch, ".claude", "settings.local.json")
	f.write(local, `{"enabledPlugins":{"agent-jobs@agent-jobs":true},"hooks":{"Stop":[{"hooks":[{"type":"command","command":"agent-jobs hook stop --agent a"}]}]}}`, 0o600)
	claudeJSON := `{"mcpServers":{"agent-jobs":{"command":"agent-jobs","args":["mcp","--agent","a"]}},"projects":{"` + f.orch +
		`":{"mcpServers":{"agent-jobs":{"command":"agent-jobs","args":["mcp","--agent","a"]}}}}}`
	f.write(f.env.ClaudeJSON, claudeJSON, 0o600)
	rep := DoctorFix(f.env, true)
	if !rep.Plugin.Proven {
		t.Fatalf("plugin: %+v", rep.Plugin)
	}
	if f.read(f.userSettings()) != user {
		t.Fatalf("user-wide hooks were removed:\n%s", f.read(f.userSettings()))
	}
	for _, e := range dfEntries(rep, f.userSettings()) {
		if !strings.HasPrefix(e, "keep ") {
			t.Fatalf("user entry %q, want keep", e)
		}
	}
	if got := f.read(local); got != `{"enabledPlugins":{"agent-jobs@agent-jobs":true}}` {
		t.Fatalf("local settings: %s", got)
	}
	wantStrings(t, ".claude.json", dfEntries(rep, f.env.ClaudeJSON), []string{
		"keep mcp mcpServers.agent-jobs",
		"removed mcp projects." + f.orch + ".mcpServers.agent-jobs",
	})
}

// An entry someone adapted (a wider matcher, a condition, odd arguments) or a binary that only starts
// with our name is not provably the block of the guide: listed, never removed.
func TestDoctorFixCustomisedEntriesAreReviewed(t *testing.T) {
	f := newDFHome(t)
	f.write(filepath.Join(f.home, "bin", "agent-jobs-exporter"), "\x7fELF another tool", 0o755)
	settings := `{"enabledPlugins":{"agent-jobs@agent-jobs":true},"hooks":{
 "PreToolUse":[
  {"matcher":"Bash|Write","hooks":[{"type":"command","command":"agent-jobs hook merge-gate --agent a"}]},
  {"matcher":"Bash","hooks":[{"type":"command","command":"agent-jobs hook merge-gate --agent a","if":"Bash(gh pr merge*)"}]},
  {"matcher":"mcp__agent-jobs__job_start|Edit","hooks":[{"type":"command","command":"agent-jobs hook skills-picker"}]}],
 "Stop":[
  {"hooks":[{"type":"command","command":"agent-jobs","args":["hook","stop","--agent",5]}]},
  {"hooks":[{"type":"command","command":"agent-jobs-exporter hook stop --agent a"}]},
  {"matcher":"x","hooks":[{"type":"command","command":"agent-jobs hook stop --agent a"}]}]}}`
	f.write(f.userSettings(), settings, 0o600)
	rep := DoctorFix(f.env, true)
	wantStrings(t, "entries", dfEntries(rep, f.userSettings()), []string{
		"review hook hooks.PreToolUse[0].hooks[0]",
		"review hook hooks.PreToolUse[1].hooks[0]",
		"review hook hooks.PreToolUse[2].hooks[0]",
		"review hook hooks.Stop[0].hooks[0]",
		"review hook hooks.Stop[1].hooks[0]",
		"review hook hooks.Stop[2].hooks[0]",
	})
	if f.read(f.userSettings()) != settings || rep.Removed != 0 {
		t.Fatal("a customised entry was removed")
	}
}

// An unquoted $HOME is split by the shell when the home directory has a space in it: not one plain word.
func TestDoctorFixShellWordsHomeWithSpace(t *testing.T) {
	if _, plain := shellWords("$HOME/bin/agent-jobs hook stop", "/home/a b"); plain {
		t.Fatal("unquoted $HOME with a space in it was read as one word")
	}
	words, plain := shellWords(`"$HOME/bin/agent-jobs" hook stop`, "/home/a b")
	if !plain || len(words) != 3 || words[0] != "/home/a b/bin/agent-jobs" {
		t.Fatalf("quoted: %q %v", words, plain)
	}
	if words, plain := shellWords("~/bin/agent-jobs hook stop", "/home/a b"); !plain || words[0] != "/home/a b/bin/agent-jobs" {
		t.Fatalf("tilde: %q %v", words, plain)
	}
}

// The plugin is switched off in the very file doctor is about to fix: the next try sees it and removes
// nothing.
func TestDoctorFixPluginDisabledBetweenReadAndWrite(t *testing.T) {
	f := newDFHome(t)
	f.write(f.userSettings(), dfLegacy, 0o600)
	off := strings.Replace(dfLegacy, `"agent-jobs@agent-jobs": true`, `"agent-jobs@agent-jobs": false`, 1)
	doctorFixBeforeReplace = func(path string) { f.write(path, off, 0o600) }
	defer func() { doctorFixBeforeReplace = nil }()
	rep := DoctorFix(f.env, true)
	if f.read(f.userSettings()) != off || len(f.backups(f.userSettings())) != 0 || rep.Removed != 0 {
		t.Fatalf("removed %d; file:\n%s", rep.Removed, f.read(f.userSettings()))
	}
	if rep.Plugin.Proven || rep.Refused == "" {
		t.Fatalf("the report still calls the plugin proven: %+v refused %q", rep.Plugin, rep.Refused)
	}
}

// An old version that a settings file still names (another agent's hook) is kept.
func TestDoctorFixOldBinaryNamedInSettingsIsKept(t *testing.T) {
	f := newDFHome(t)
	oldBin, newBin := f.dfBinaries("")
	f.write(filepath.Join(f.env.StateDir, DaemonInfoFile), `{"version":"1.0.0","pid":4242}`, 0o600)
	f.proc(4242, newBin)
	f.write(f.userSettings(), `{"enabledPlugins":{"agent-jobs@agent-jobs":true},"hooks":{"Stop":[{"hooks":[{"type":"command","command":"`+oldBin+` hook stop --agent other"}]}]}}`, 0o600)
	rep := DoctorFix(f.env, true)
	if _, err := os.Stat(oldBin); err != nil || len(rep.Binaries.Removed) != 0 || !strings.Contains(rep.Binaries.Note, "settings") {
		t.Fatalf("old version removed (%v); report %+v", err, rep.Binaries)
	}
}
