package jobs

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// dfAllHooks are the five hand-installed hooks of dfLegacy with the given action.
func dfAllHooks(action string) []string {
	return []string{
		action + " hook hooks.SessionStart[0].hooks[0]",
		action + " hook hooks.Stop[0].hooks[0]",
		action + " hook hooks.UserPromptSubmit[0].hooks[0]",
		action + " hook hooks.PreToolUse[0].hooks[1]",
		action + " hook hooks.PreToolUse[1].hooks[0]",
	}
}

const dfHandMCP = `{"mcpServers":{"agent-jobs":{"command":"agent-jobs","args":["mcp","--role","orchestrator","--agent","a"]}}}`

// dfReasons returns the reasons of the report's entries, one per line.
func dfReasons(rep DoctorFixReport) string {
	var out []string
	for _, fl := range rep.Files {
		for _, e := range fl.Entries {
			out = append(out, e.Action+" "+e.Where+": "+e.Reason)
		}
	}
	return strings.Join(out, "\n")
}

// F1: against the hooks.json and plugin.json the repository ships, doctor finds all five hand-installed
// hooks and the MCP entry to be provided by the plugin and removes them.
func TestDoctorFixRecognisesShippedPlugin(t *testing.T) {
	f := newDFHome(t)
	if got := f.read(filepath.Join(f.install, "hooks", "hooks.json")); got != dfRepoFile(t, "hooks/hooks.json") || !strings.Contains(got, `plugin-hook.sh\" stop`) {
		t.Fatal("the fixture's hooks.json is not the repository's own")
	}
	f.write(f.userSettings(), dfLegacy, 0o600)
	f.write(f.env.ClaudeJSON, dfHandMCP, 0o600)
	rep := DoctorFix(f.env, true)
	wantStrings(t, "hooks", dfEntries(rep, f.userSettings()), dfAllHooks("removed"))
	wantStrings(t, "mcp", dfEntries(rep, f.env.ClaudeJSON), []string{"removed mcp mcpServers.agent-jobs"})
	if rep.Removed != 6 || rep.Plugin.NotServing != "" {
		t.Fatalf("removed %d, not serving %q", rep.Removed, rep.Plugin.NotServing)
	}
	if got := f.read(f.userSettings()); got != dfLegacyFixed {
		t.Fatalf("fixed file:\n%s", got)
	}
}

// F2: an entry stays while the plugin cannot serve this agent on this machine, and the reason names
// what is in the way and what to do about it.
func TestDoctorFixKeepsWhatThePluginCannotServe(t *testing.T) {
	second := func(f *dfHome) {
		f.write(filepath.Join(f.home, ".agent-jobs", "b", "orchestrator.md"), "duties\n", 0o600)
	}
	for name, tc := range map[string]struct {
		prepare func(f *dfHome)
		reason  []string
	}{
		"two agents and no AGENT_JOBS_AGENT": {second, []string{"2 agents", "AGENT_JOBS_AGENT", `"env"`}},
		"AGENT_JOBS_AGENT names another agent": {func(f *dfHome) {
			second(f)
			f.write(f.userSettings(), strings.Replace(dfLegacy, `"model": "opus",`, `"model": "opus", "env": {"AGENT_JOBS_AGENT": "b"},`, 1), 0o600)
		}, []string{"agent b", "AGENT_JOBS_AGENT"}},
		"no agent with orchestrator.md": {func(f *dfHome) {
			if err := os.Remove(filepath.Join(f.home, ".agent-jobs", "a", "orchestrator.md")); err != nil {
				t.Fatal(err)
			}
		}, []string{"orchestrator.md", "agent-jobs setup --agent a"}},
		"no launcher": {func(f *dfHome) {
			if err := os.Remove(f.env.Launcher); err != nil {
				t.Fatal(err)
			}
		}, []string{filepath.Join(".agent-jobs", "bin", "agent-jobs"), "/agent-jobs:setup"}},
		"launcher that cannot run": {func(f *dfHome) {
			if err := os.Chmod(f.env.Launcher, 0o644); err != nil {
				t.Fatal(err)
			}
		}, []string{filepath.Join(".agent-jobs", "bin", "agent-jobs"), "/agent-jobs:setup"}},
	} {
		t.Run(name, func(t *testing.T) {
			f := newDFHome(t)
			f.write(f.userSettings(), dfLegacy, 0o600)
			f.write(f.env.ClaudeJSON, dfHandMCP, 0o600)
			tc.prepare(f)
			settings := f.read(f.userSettings())
			rep := DoctorFix(f.env, true)
			wantStrings(t, "hooks", dfEntries(rep, f.userSettings()), dfAllHooks("keep"))
			wantStrings(t, "mcp", dfEntries(rep, f.env.ClaudeJSON), []string{"keep mcp mcpServers.agent-jobs"})
			if rep.Removed != 0 || f.read(f.userSettings()) != settings || f.read(f.env.ClaudeJSON) != dfHandMCP {
				t.Fatalf("something was removed (%d)", rep.Removed)
			}
			for _, fl := range rep.Files {
				for _, e := range fl.Entries {
					for _, want := range tc.reason {
						if !strings.Contains(e.Reason, want) {
							t.Fatalf("%s: reason lacks %q: %s", e.Where, want, e.Reason)
						}
					}
				}
			}
			if rep.Plugin.NotServing == "" || !rep.Plugin.Proven {
				t.Fatalf("the report does not say the plugin cannot serve: %+v", rep.Plugin)
			}
		})
	}
}

// With several agents the plugin serves the one AGENT_JOBS_AGENT names in the env block of the settings:
// then the hand-installed entries of that agent are duplicates. Set only for the orchestrator directory,
// it does not cover an entry that serves every directory.
func TestDoctorFixSeveralAgentsWithAgentInSettings(t *testing.T) {
	f := newDFHome(t)
	f.write(filepath.Join(f.home, ".agent-jobs", "b", "orchestrator.md"), "duties\n", 0o600)
	f.write(f.userSettings(), strings.Replace(dfLegacy, `"model": "opus",`, `"model": "opus", "env": {"AGENT_JOBS_AGENT": "a"},`, 1), 0o600)
	rep := DoctorFix(f.env, false)
	wantStrings(t, "user-wide env", dfEntries(rep, f.userSettings()), dfAllHooks("remove"))

	f.write(f.userSettings(), dfLegacy, 0o600)
	f.write(filepath.Join(f.orch, ".claude", "settings.json"), `{"env":{"AGENT_JOBS_AGENT":"a"}}`, 0o600)
	f.write(filepath.Join(f.orch, ".mcp.json"), dfHandMCP, 0o600)
	rep = DoctorFix(f.env, false)
	wantStrings(t, "env of the orchestrator directory, user-wide hooks", dfEntries(rep, f.userSettings()), dfAllHooks("keep"))
	wantStrings(t, "env of the orchestrator directory, its own MCP entry", dfEntries(rep, filepath.Join(f.orch, ".mcp.json")),
		[]string{"remove mcp mcpServers.agent-jobs"})
}

// A hook whose switch is off in the plugin's options is not provided by the plugin: the hand-installed
// copy is the only one and stays. The reminders and the owner-waits hold also need the bind hook.
func TestDoctorFixKeepsHookWhoseSwitchIsOff(t *testing.T) {
	for option, want := range map[string][]string{
		"hook_merge_gate": {"removed", "removed", "removed", "keep", "removed"},
		"hook_bind":       {"keep", "keep", "keep", "removed", "removed"},
		"hook_reminders":  {"removed", "removed", "keep", "removed", "removed"},
	} {
		t.Run(option, func(t *testing.T) {
			f := newDFHome(t)
			f.write(f.userSettings(), strings.Replace(dfLegacy, `"model": "opus",`,
				`"model": "opus", "pluginConfigs": {"agent-jobs@agent-jobs": {"options": {"`+option+`": false}}},`, 1), 0o600)
			rep := DoctorFix(f.env, true)
			all := dfAllHooks("")
			for i := range all {
				all[i] = want[i] + all[i]
			}
			wantStrings(t, "entries", dfEntries(rep, f.userSettings()), all)
			for _, fl := range rep.Files {
				for _, e := range fl.Entries {
					if e.Action == "keep" && (!strings.Contains(e.Reason, "switched off") || !strings.Contains(e.Reason, "hook_")) {
						t.Fatalf("%s: reason does not name the switch: %s", e.Where, e.Reason)
					}
				}
			}
		})
	}
}

// A hooks.json in a form the plugin does not ship (a foreign or a future format) proves nothing about
// which agent its hooks serve: every hand-installed hook stays, and doctor says that this is why.
func TestDoctorFixForeignHookFormatIsNotProven(t *testing.T) {
	f := newDFHome(t)
	f.write(filepath.Join(f.install, "hooks", "hooks.json"), dfForeignHooks, 0o644)
	f.write(f.userSettings(), dfLegacy, 0o600)
	rep := DoctorFix(f.env, true)
	wantStrings(t, "entries", dfEntries(rep, f.userSettings()), dfAllHooks("keep"))
	if reasons := dfReasons(rep); strings.Count(reasons, "a form doctor does not know") != 5 || f.read(f.userSettings()) != dfLegacy {
		t.Fatalf("reasons:\n%s", reasons)
	}
}

// N4: the plugin's merge gate lets a merge run with a warning when it cannot check it, where the
// hand-installed one blocked. Doctor says so on the entry it removes.
func TestDoctorFixSaysThePluginGateWarns(t *testing.T) {
	f := newDFHome(t)
	f.write(f.userSettings(), dfLegacy, 0o600)
	rep := DoctorFix(f.env, false)
	for _, e := range dfFile(t, rep, f.userSettings()).Entries {
		if warns := strings.Contains(e.Reason, "runs with a warning"); warns != strings.Contains(e.Text, "merge-gate") {
			t.Fatalf("%s: %s", e.Text, e.Reason)
		}
	}
}
