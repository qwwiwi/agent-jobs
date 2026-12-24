package jobs

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// dfHome is a temporary home for the doctor --fix tests: Claude Code's config directory with the
// agent-jobs plugin installed and enabled, an orchestrator directory, a fake agent-jobs binary on PATH
// and a fake /proc. Nothing here touches the real home.
type dfHome struct {
	t                        *testing.T
	home, cfg, orch, install string
	env                      DoctorFixEnv
}

const dfPluginID = "agent-jobs@agent-jobs"

// dfForeignHooks is a hooks.json the plugin does not ship (a foreign or a future format): the binary
// called directly, exec form and shell form, all five hooks. Every other test uses the repository's own
// hooks/hooks.json (dfShipped).
const dfForeignHooks = `{"hooks":{
  "SessionStart":[{"matcher":"startup|resume","hooks":[{"type":"command","command":"${CLAUDE_PLUGIN_ROOT}/scripts/aj","args":["hook","session-start"]}]}],
  "UserPromptSubmit":[{"hooks":[{"type":"command","command":"${CLAUDE_PLUGIN_ROOT}/scripts/aj","args":["hook","prompt"]}]}],
  "Stop":[{"hooks":[{"type":"command","command":"${CLAUDE_PLUGIN_ROOT}/scripts/aj","args":["hook","stop"]},
                    {"type":"command","command":"${CLAUDE_PLUGIN_ROOT}/scripts/aj","args":["hook","wait"],"asyncRewake":true}]}],
  "PreToolUse":[{"matcher":"Bash","hooks":[{"type":"command","command":"${CLAUDE_PLUGIN_ROOT}/scripts/aj hook merge-gate"}]},
                {"matcher":"x","hooks":[{"type":"command","command":"${CLAUDE_PLUGIN_ROOT}/scripts/aj","args":["hook","skills-picker"]}]}]
}}`

func newDFHome(t *testing.T) *dfHome {
	t.Helper()
	home := t.TempDir()
	if r, err := filepath.EvalSymlinks(home); err == nil {
		home = r
	}
	f := &dfHome{t: t, home: home, cfg: filepath.Join(home, ".claude"), orch: filepath.Join(home, "work")}
	f.install = filepath.Join(f.cfg, "plugins", "cache", "agent-jobs", "agent-jobs", "1.0.0")
	// The plugin as the repository ships it: the tests prove doctor against the real files.
	for _, rel := range dfShipped {
		f.write(filepath.Join(f.install, rel), dfRepoFile(t, rel), 0o644)
	}
	f.write(filepath.Join(f.install, "skills", "agent-jobs", "SKILL.md"), "---\nname: agent-jobs\n---\n", 0o644)
	f.write(filepath.Join(f.cfg, "plugins", "installed_plugins.json"),
		fmt.Sprintf(`{"version":2,"plugins":{%q:[{"scope":"user","installPath":%q,"version":"1.0.0"}]}}`, dfPluginID, f.install), 0o600)
	// A native binary as far as doctor can tell without running it: the ELF magic.
	f.write(filepath.Join(home, "bin", "agent-jobs"), "\x7fELF fake binary", 0o755)
	if err := os.MkdirAll(f.orch, 0o755); err != nil {
		t.Fatal(err)
	}
	// What the plugin needs to serve agent "a" here: the launcher and the agent's orchestrator.md.
	f.write(filepath.Join(home, ".agent-jobs", "bin", "agent-jobs"), "\x7fELF fake binary", 0o755)
	f.write(filepath.Join(home, ".agent-jobs", "a", "orchestrator.md"), "duties\n", 0o600)
	f.env = DoctorFixEnv{
		Agent: "a", Home: home, ClaudeConfigDir: f.cfg, ClaudeJSON: filepath.Join(home, ".claude.json"),
		OrchestratorDir: f.orch, StateDir: filepath.Join(home, ".agent-jobs", "a"),
		Launcher: filepath.Join(home, ".agent-jobs", "bin", "agent-jobs"),
		PathEnv:  filepath.Join(home, "bin"), ProcRoot: filepath.Join(home, "proc"),
		RunningJobs: func() (int, error) { return 0, nil },
		Now:         func() time.Time { return time.Date(2026, 12, 24, 10, 0, 0, 0, time.UTC) },
	}
	return f
}

// dfShipped are the plugin's files a doctor test installs, copied from the repository.
var dfShipped = []string{".claude-plugin/plugin.json", "hooks/hooks.json", "scripts/plugin-hook.sh", "scripts/plugin-mcp.sh"}

// dfRepoFile reads a file of this repository (the tests run in internal/jobs).
func dfRepoFile(t *testing.T, rel string) string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join("..", "..", filepath.FromSlash(rel)))
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func (f *dfHome) write(path, content string, mode os.FileMode) {
	f.t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		f.t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), mode); err != nil {
		f.t.Fatal(err)
	}
	if err := os.Chmod(path, mode); err != nil {
		f.t.Fatal(err)
	}
}

func (f *dfHome) read(path string) string {
	f.t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		f.t.Fatal(err)
	}
	return string(b)
}

func (f *dfHome) userSettings() string { return filepath.Join(f.cfg, "settings.json") }

// backups lists the backup files next to path.
func (f *dfHome) backups(path string) []string {
	f.t.Helper()
	m, err := filepath.Glob(path + ".agent-jobs-backup-*")
	if err != nil {
		f.t.Fatal(err)
	}
	return m
}

// entries returns "action kind where" of every entry of the report's file at path.
func dfEntries(rep DoctorFixReport, path string) []string {
	var out []string
	for _, fl := range rep.Files {
		if fl.Path != path {
			continue
		}
		for _, e := range fl.Entries {
			out = append(out, e.Action+" "+e.Kind+" "+e.Where)
		}
	}
	return out
}

func dfFile(t *testing.T, rep DoctorFixReport, path string) DoctorFile {
	t.Helper()
	for _, fl := range rep.Files {
		if fl.Path == path {
			return fl
		}
	}
	t.Fatalf("the report has no file %s: %+v", path, rep.Files)
	return DoctorFile{}
}

func wantStrings(t *testing.T, what string, got, want []string) {
	t.Helper()
	if strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Fatalf("%s:\n got:\n  %s\nwant:\n  %s", what, strings.Join(got, "\n  "), strings.Join(want, "\n  "))
	}
}

// dfLegacy is a hand-installed settings.json: the block of the guide, other tools' hooks grouped with
// ours, unknown keys in an order encoding/json would not keep.
const dfLegacy = `{
  "model": "opus",
  "hooks": {
    "SessionStart": [
      { "hooks": [ { "type": "command", "command": "agent-jobs hook bind --agent a" } ] }
    ],
    "Stop": [
      { "hooks": [ { "type": "command", "command": "agent-jobs hook stop --agent a" }, { "type": "command", "command": "other-tool notify" } ] }
    ],
    "UserPromptSubmit": [
      { "hooks": [ { "type": "command", "command": "agent-jobs hook brief-reminder --agent=a" } ] }
    ],
    "PreToolUse": [
      { "matcher": "Bash", "hooks": [ { "type": "command", "command": "other-tool guard", "timeout": 5 }, { "type": "command", "command": "agent-jobs hook merge-gate --agent a" } ] },
      { "matcher": "mcp__agent-jobs__milestone_create|mcp__agent-jobs__job_start", "hooks": [ { "type": "command", "command": "agent-jobs hook skills-picker --agent a" } ] }
    ]
  },
  "zzUnknown": {"b": 1, "a": [1,2]},
  "enabledPlugins": { "agent-jobs@agent-jobs": true }
}
`

const dfLegacyFixed = `{
  "model": "opus",
  "hooks": {
    "Stop": [
      { "hooks": [ { "type": "command", "command": "other-tool notify" } ] }
    ],
    "PreToolUse": [
      { "matcher": "Bash", "hooks": [ { "type": "command", "command": "other-tool guard", "timeout": 5 } ] }
    ]
  },
  "zzUnknown": {"b": 1, "a": [1,2]},
  "enabledPlugins": { "agent-jobs@agent-jobs": true }
}
`

// Without --fix doctor names every duplicate by file and entry and changes nothing.
func TestDoctorFixReportOnlyChangesNothing(t *testing.T) {
	f := newDFHome(t)
	f.write(f.userSettings(), dfLegacy, 0o600)
	rep := DoctorFix(f.env, false)
	if !rep.Plugin.Proven || rep.Plugin.ID != dfPluginID {
		t.Fatalf("plugin not proven: %+v", rep.Plugin)
	}
	wantStrings(t, "entries", dfEntries(rep, f.userSettings()), []string{
		"remove hook hooks.SessionStart[0].hooks[0]",
		"remove hook hooks.Stop[0].hooks[0]",
		"remove hook hooks.UserPromptSubmit[0].hooks[0]",
		"remove hook hooks.PreToolUse[0].hooks[1]",
		"remove hook hooks.PreToolUse[1].hooks[0]",
	})
	if rep.Removable != 5 || rep.Removed != 0 {
		t.Fatalf("removable %d removed %d, want 5 and 0", rep.Removable, rep.Removed)
	}
	if got := f.read(f.userSettings()); got != dfLegacy {
		t.Fatalf("report-only run changed the file:\n%s", got)
	}
	if b := f.backups(f.userSettings()); len(b) != 0 {
		t.Fatalf("report-only run wrote a backup: %v", b)
	}
}

// --fix removes exactly our entries; other tools' hooks under the same matcher, unknown keys, key order
// and formatting stay byte for byte; the backup holds the old file; the mode is kept.
func TestDoctorFixRemovesOnlyOurEntries(t *testing.T) {
	f := newDFHome(t)
	f.write(f.userSettings(), dfLegacy, 0o640)
	rep := DoctorFix(f.env, true)
	if rep.Refused != "" {
		t.Fatalf("refused: %s", rep.Refused)
	}
	if got := f.read(f.userSettings()); got != dfLegacyFixed {
		t.Fatalf("fixed file:\n%s\nwant:\n%s", got, dfLegacyFixed)
	}
	fl := dfFile(t, rep, f.userSettings())
	if !fl.Changed || rep.Removed != 5 {
		t.Fatalf("changed %v removed %d, want true and 5", fl.Changed, rep.Removed)
	}
	b := f.backups(f.userSettings())
	if len(b) != 1 || b[0] != fl.Backup || !strings.HasSuffix(b[0], "20261224T100000Z") {
		t.Fatalf("backups %v, report says %q", b, fl.Backup)
	}
	if got := f.read(b[0]); got != dfLegacy {
		t.Fatalf("the backup is not the old file:\n%s", got)
	}
	for _, p := range []string{f.userSettings(), b[0]} {
		st, err := os.Stat(p)
		if err != nil {
			t.Fatal(err)
		}
		if st.Mode().Perm() != 0o640 {
			t.Fatalf("%s has mode %v, want 0640", p, st.Mode().Perm())
		}
	}
	left, err := os.ReadDir(f.cfg)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range left {
		if strings.Contains(e.Name(), ".tmp") {
			t.Fatalf("temporary file left behind: %s", e.Name())
		}
	}
}

// A second --fix finds nothing, writes nothing and makes no second backup.
func TestDoctorFixSecondRunChangesNothing(t *testing.T) {
	f := newDFHome(t)
	f.write(f.userSettings(), dfLegacy, 0o600)
	DoctorFix(f.env, true)
	st1, err := os.Stat(f.userSettings())
	if err != nil {
		t.Fatal(err)
	}
	f.env.Now = func() time.Time { return time.Date(2026, 12, 24, 11, 0, 0, 0, time.UTC) }
	rep := DoctorFix(f.env, true)
	st2, err := os.Stat(f.userSettings())
	if err != nil {
		t.Fatal(err)
	}
	if rep.Removable != 0 || rep.Removed != 0 || rep.Refused != "" {
		t.Fatalf("second run: %+v", rep)
	}
	if f.read(f.userSettings()) != dfLegacyFixed || !os.SameFile(st1, st2) {
		t.Fatal("the second run rewrote the file")
	}
	if b := f.backups(f.userSettings()); len(b) != 1 {
		t.Fatalf("backups after the second run: %v", b)
	}
}

// Without a plugin that is proven installed and enabled nothing is removed: the hand-installed hooks
// are then the only ones.
func TestDoctorFixRefusesWithoutProvenPlugin(t *testing.T) {
	cases := map[string]func(f *dfHome){
		"not installed": func(f *dfHome) {
			if err := os.Remove(filepath.Join(f.cfg, "plugins", "installed_plugins.json")); err != nil {
				f.t.Fatal(err)
			}
		},
		"installed_plugins.json is not JSON": func(f *dfHome) {
			f.write(filepath.Join(f.cfg, "plugins", "installed_plugins.json"), "{", 0o600)
		},
		"install path is gone": func(f *dfHome) {
			if err := os.RemoveAll(f.install); err != nil {
				f.t.Fatal(err)
			}
		},
		"another plugin's manifest at the install path": func(f *dfHome) {
			f.write(filepath.Join(f.install, ".claude-plugin", "plugin.json"), `{"name":"other"}`, 0o644)
		},
		"installed for another project": func(f *dfHome) {
			f.write(filepath.Join(f.cfg, "plugins", "installed_plugins.json"),
				fmt.Sprintf(`{"version":2,"plugins":{%q:[{"scope":"project","projectPath":"/elsewhere","installPath":%q}]}}`, dfPluginID, f.install), 0o600)
		},
		"one of two installs that apply here is broken": func(f *dfHome) {
			f.write(filepath.Join(f.cfg, "plugins", "installed_plugins.json"),
				fmt.Sprintf(`{"version":2,"plugins":{%q:[{"scope":"user","installPath":%q},{"scope":"project","projectPath":%q,"installPath":"/nowhere/agent-jobs"}]}}`,
					dfPluginID, f.install, f.orch), 0o600)
		},
		"not in enabledPlugins": func(f *dfHome) {
			f.write(f.userSettings(), strings.Replace(dfLegacy, `"agent-jobs@agent-jobs": true`, `"other@x": true`, 1), 0o600)
		},
		"disabled": func(f *dfHome) {
			f.write(f.userSettings(), strings.Replace(dfLegacy, `"agent-jobs@agent-jobs": true`, `"agent-jobs@agent-jobs": false`, 1), 0o600)
		},
		"disabled in the local settings of the orchestrator directory": func(f *dfHome) {
			f.write(filepath.Join(f.orch, ".claude", "settings.local.json"), `{"enabledPlugins":{"agent-jobs@agent-jobs":false}}`, 0o600)
		},
		"disabled by managed settings": func(f *dfHome) {
			f.env.ManagedSettings = filepath.Join(f.home, "managed-settings.json")
			f.write(f.env.ManagedSettings, `{"enabledPlugins":{"agent-jobs@agent-jobs":false}}`, 0o644)
		},
		"local settings cannot be read as JSON": func(f *dfHome) {
			f.write(filepath.Join(f.orch, ".claude", "settings.local.json"), `{"enabledPlugins":`, 0o600)
		},
	}
	for name, breakIt := range cases {
		t.Run(name, func(t *testing.T) {
			f := newDFHome(t)
			f.write(f.userSettings(), dfLegacy, 0o600)
			breakIt(f)
			before := f.read(f.userSettings())
			rep := DoctorFix(f.env, true)
			if rep.Plugin.Proven || rep.Plugin.Reason == "" {
				t.Fatalf("plugin: %+v, want not proven with a reason", rep.Plugin)
			}
			if rep.Refused == "" || rep.Removed != 0 || rep.Removable != 0 {
				t.Fatalf("refused %q removed %d removable %d", rep.Refused, rep.Removed, rep.Removable)
			}
			if f.read(f.userSettings()) != before || len(f.backups(f.userSettings())) != 0 {
				t.Fatal("the file was changed or a backup was written")
			}
			for _, e := range dfEntries(rep, f.userSettings()) {
				if !strings.HasPrefix(e, "keep ") {
					t.Fatalf("entry %q, want keep", e)
				}
			}
		})
	}
}

// Only a hook the installed plugin provides is removed: with a plugin that has just the Stop hook, the
// other four stay.
func TestDoctorFixKeepsHookThePluginLacks(t *testing.T) {
	f := newDFHome(t)
	f.write(filepath.Join(f.install, "hooks", "hooks.json"),
		`{"hooks":{"Stop":[{"hooks":[{"type":"command","command":"sh \"${CLAUDE_PLUGIN_ROOT}/scripts/plugin-hook.sh\" stop || true"}]}]}}`, 0o644)
	f.write(f.userSettings(), dfLegacy, 0o600)
	rep := DoctorFix(f.env, true)
	wantStrings(t, "entries", dfEntries(rep, f.userSettings()), []string{
		"keep hook hooks.SessionStart[0].hooks[0]",
		"removed hook hooks.Stop[0].hooks[0]",
		"keep hook hooks.UserPromptSubmit[0].hooks[0]",
		"keep hook hooks.PreToolUse[0].hooks[1]",
		"keep hook hooks.PreToolUse[1].hooks[0]",
	})
	got := f.read(f.userSettings())
	if strings.Contains(got, "hook stop") || !strings.Contains(got, "hook bind") || !strings.Contains(got, "hook merge-gate") {
		t.Fatalf("fixed file:\n%s", got)
	}
}

// A plugin without hooks/hooks.json (the skeleton) provides no hook, so nothing is removed.
func TestDoctorFixPluginWithoutHooksRemovesNothing(t *testing.T) {
	f := newDFHome(t)
	if err := os.Remove(filepath.Join(f.install, "hooks", "hooks.json")); err != nil {
		t.Fatal(err)
	}
	f.write(f.userSettings(), dfLegacy, 0o600)
	rep := DoctorFix(f.env, true)
	if rep.Removed != 0 || f.read(f.userSettings()) != dfLegacy {
		t.Fatalf("removed %d", rep.Removed)
	}
}

// What is not provably ours is listed for a look by hand and never removed: a wrapper script, a shell
// line with more in it, a command that cannot be found, a script named agent-jobs, another agent's hook.
func TestDoctorFixReportsWhatIsNotProvablyOurs(t *testing.T) {
	f := newDFHome(t)
	wrapper := filepath.Join(f.home, "scripts", "my-hooks.sh")
	f.write(wrapper, "#!/bin/sh\nexec agent-jobs hook stop --agent a\n", 0o755)
	script := filepath.Join(f.home, "scripts", "agent-jobs")
	f.write(script, "#!/bin/sh\nexec /opt/real/agent-jobs \"$@\"\n", 0o755)
	settings := `{
  "enabledPlugins": {"agent-jobs@agent-jobs": true},
  "hooks": {"Stop": [{"hooks": [
    {"type": "command", "command": "` + wrapper + `"},
    {"type": "command", "command": "agent-jobs hook stop --agent a || true"},
    {"type": "command", "command": "cd /tmp && agent-jobs hook stop --agent a"},
    {"type": "command", "command": "/nowhere/agent-jobs hook stop --agent a"},
    {"type": "command", "command": "` + script + ` hook stop --agent a"},
    {"type": "command", "command": "agent-jobs hook stop --agent b"},
    {"type": "command", "command": "agent-jobs hook stop --agent a --verbose"},
    {"type": "command", "command": "AGENT_JOBS_HOME=/x agent-jobs hook stop --agent a"},
    {"type": "command", "command": "unrelated-tool stop"},
    {"type": "command", "command": "~/bin/agent-jobs hook stop --agent a"},
    {"type": "command", "command": "\"$HOME/bin/agent-jobs\" hook stop"}
  ]}]}
}
`
	f.write(f.userSettings(), settings, 0o600)
	rep := DoctorFix(f.env, true)
	wantStrings(t, "entries", dfEntries(rep, f.userSettings()), []string{
		"review hook hooks.Stop[0].hooks[0]",
		"review hook hooks.Stop[0].hooks[1]",
		"review hook hooks.Stop[0].hooks[2]",
		"review hook hooks.Stop[0].hooks[3]",
		"review hook hooks.Stop[0].hooks[4]",
		"keep hook hooks.Stop[0].hooks[5]",
		"review hook hooks.Stop[0].hooks[6]",
		"review hook hooks.Stop[0].hooks[7]",
		"removed hook hooks.Stop[0].hooks[9]",
		"removed hook hooks.Stop[0].hooks[10]",
	})
	got := f.read(f.userSettings())
	for _, keep := range []string{wrapper, "|| true", "cd /tmp", "/nowhere/", script, "--agent b", "--verbose", "AGENT_JOBS_HOME=/x", "unrelated-tool stop"} {
		if !strings.Contains(got, keep) {
			t.Fatalf("%q was removed:\n%s", keep, got)
		}
	}
	if strings.Contains(got, "~/bin/agent-jobs") || strings.Contains(got, "$HOME/bin") {
		t.Fatalf("a plain agent-jobs hook stayed:\n%s", got)
	}
	for _, e := range dfFile(t, rep, f.userSettings()).Entries {
		if e.Action == "review" && e.Reason == "" {
			t.Fatalf("review entry without a reason: %+v", e)
		}
	}
}

// Invalid JSON is refused with a clear line; the file is not touched and the other files still are.
func TestDoctorFixRefusesInvalidJSON(t *testing.T) {
	f := newDFHome(t)
	f.write(f.userSettings(), dfLegacy, 0o600)
	local := filepath.Join(f.orch, ".claude", "settings.json")
	broken := `{"hooks": {"Stop": [{"hooks": [{"type":"command","command":"agent-jobs hook stop --agent a"}]}]},}`
	f.write(local, broken, 0o600)
	rep := DoctorFix(f.env, true)
	fl := dfFile(t, rep, local)
	if !strings.Contains(fl.Refused, "not valid JSON") || fl.Changed {
		t.Fatalf("file: %+v", fl)
	}
	if f.read(local) != broken || len(f.backups(local)) != 0 {
		t.Fatal("the invalid file was touched")
	}
	// The project file sits between the user file and nothing else here: its content could not be
	// read, so the plugin's enabled state is not proven and the user file stays as well.
	if rep.Plugin.Proven || f.read(f.userSettings()) != dfLegacy {
		t.Fatalf("plugin %+v; user file changed: %v", rep.Plugin, f.read(f.userSettings()) != dfLegacy)
	}
}

// A file with the same key twice is ambiguous (which one Claude Code reads is not ours to guess): refused.
func TestDoctorFixRefusesDuplicateKeys(t *testing.T) {
	f := newDFHome(t)
	dup := `{"enabledPlugins":{"agent-jobs@agent-jobs":true},"hooks":{},"hooks":{"Stop":[{"hooks":[{"type":"command","command":"agent-jobs hook stop --agent a"}]}]}}`
	f.write(f.userSettings(), dup, 0o600)
	rep := DoctorFix(f.env, true)
	fl := dfFile(t, rep, f.userSettings())
	if !strings.Contains(fl.Refused, "twice") || f.read(f.userSettings()) != dup {
		t.Fatalf("file: %+v", fl)
	}
}

// A settings file that is a symlink out of the config directory is refused; one that stays inside is
// fixed through the link, which stays a link.
func TestDoctorFixSymlinks(t *testing.T) {
	t.Run("leaves the config directory", func(t *testing.T) {
		f := newDFHome(t)
		outside := filepath.Join(f.home, "dotfiles", "settings.json")
		f.write(outside, dfLegacy, 0o600)
		if err := os.Symlink(outside, f.userSettings()); err != nil {
			t.Fatal(err)
		}
		rep := DoctorFix(f.env, true)
		fl := dfFile(t, rep, f.userSettings())
		if !strings.Contains(fl.Refused, "symlink") || fl.Changed {
			t.Fatalf("file: %+v", fl)
		}
		if f.read(outside) != dfLegacy || len(f.backups(outside)) != 0 || len(f.backups(f.userSettings())) != 0 {
			t.Fatal("the symlink's target was touched")
		}
	})
	t.Run("stays inside the config directory", func(t *testing.T) {
		f := newDFHome(t)
		inside := filepath.Join(f.cfg, "shared", "settings.json")
		f.write(inside, dfLegacy, 0o600)
		if err := os.Symlink(inside, f.userSettings()); err != nil {
			t.Fatal(err)
		}
		rep := DoctorFix(f.env, true)
		if fl := dfFile(t, rep, f.userSettings()); !fl.Changed || fl.Refused != "" {
			t.Fatalf("file: %+v", fl)
		}
		if st, err := os.Lstat(f.userSettings()); err != nil || st.Mode()&os.ModeSymlink == 0 {
			t.Fatalf("the link was replaced by a file: %v %v", st, err)
		}
		if f.read(inside) != dfLegacyFixed || len(f.backups(inside)) != 1 {
			t.Fatalf("target:\n%s", f.read(inside))
		}
	})
}

// Claude Code rewrites its settings while doctor works: the change is never lost. Once: doctor plans
// again on the new content. Every time: doctor gives up and leaves the file to Claude Code.
func TestDoctorFixFileChangedBetweenReadAndWrite(t *testing.T) {
	t.Run("once", func(t *testing.T) {
		f := newDFHome(t)
		f.write(f.userSettings(), dfLegacy, 0o600)
		changed := strings.Replace(dfLegacy, `"model": "opus"`, `"model": "sonnet"`, 1)
		n := 0
		doctorFixBeforeReplace = func(path string) {
			if n++; n == 1 {
				f.write(path, changed, 0o600)
			}
		}
		defer func() { doctorFixBeforeReplace = nil }()
		rep := DoctorFix(f.env, true)
		want := strings.Replace(dfLegacyFixed, `"model": "opus"`, `"model": "sonnet"`, 1)
		if got := f.read(f.userSettings()); got != want {
			t.Fatalf("file:\n%s\nwant:\n%s", got, want)
		}
		b := f.backups(f.userSettings())
		if len(b) != 1 || f.read(b[0]) != changed {
			t.Fatalf("backups %v: want one, of the content that was replaced", b)
		}
		if fl := dfFile(t, rep, f.userSettings()); !fl.Changed {
			t.Fatalf("file: %+v", fl)
		}
	})
	t.Run("every time", func(t *testing.T) {
		f := newDFHome(t)
		f.write(f.userSettings(), dfLegacy, 0o600)
		n := 0
		last := ""
		doctorFixBeforeReplace = func(path string) {
			n++
			last = strings.Replace(dfLegacy, `"model": "opus"`, fmt.Sprintf(`"model": "m%d"`, n), 1)
			f.write(path, last, 0o600)
		}
		defer func() { doctorFixBeforeReplace = nil }()
		rep := DoctorFix(f.env, true)
		fl := dfFile(t, rep, f.userSettings())
		if fl.Changed || !strings.Contains(fl.Refused, "changed while") {
			t.Fatalf("file: %+v", fl)
		}
		if f.read(f.userSettings()) != last || len(f.backups(f.userSettings())) != 0 {
			t.Fatal("the concurrent writer's content was replaced, or a backup was left")
		}
	})
}

// Project and local settings of the orchestrator directory are fixed like the user's.
func TestDoctorFixProjectAndLocalScope(t *testing.T) {
	f := newDFHome(t)
	f.write(f.userSettings(), `{"enabledPlugins":{"agent-jobs@agent-jobs":true}}`, 0o600)
	one := `{"hooks":{"Stop":[{"hooks":[{"type":"command","command":"agent-jobs hook stop --agent a"}]}]},"x":1}`
	project := filepath.Join(f.orch, ".claude", "settings.json")
	local := filepath.Join(f.orch, ".claude", "settings.local.json")
	f.write(project, one, 0o644)
	f.write(local, one, 0o600)
	rep := DoctorFix(f.env, true)
	for _, p := range []string{project, local} {
		if got := f.read(p); got != `{"x":1}` {
			t.Fatalf("%s: %s", p, got)
		}
		if len(f.backups(p)) != 1 {
			t.Fatalf("%s: no backup", p)
		}
	}
	if rep.Removed != 2 {
		t.Fatalf("removed %d, want 2", rep.Removed)
	}
	if got := dfFile(t, rep, project).Scope + "/" + dfFile(t, rep, local).Scope; got != "project/local" {
		t.Fatalf("scopes %s", got)
	}
}

// With the home directory as orchestrator_dir the user settings and the project settings are one file:
// it is read once and its entries are counted once.
func TestDoctorFixSameFileInTwoScopesIsReadOnce(t *testing.T) {
	f := newDFHome(t)
	f.env.OrchestratorDir = f.home
	f.write(f.userSettings(), dfLegacy, 0o600)
	rep := DoctorFix(f.env, false)
	if rep.Removable != 5 || len(rep.Files) != 1 {
		t.Fatalf("removable %d in %d files, want 5 in 1", rep.Removable, len(rep.Files))
	}
	rep = DoctorFix(f.env, true)
	if rep.Removed != 5 || len(f.backups(f.userSettings())) != 1 || f.read(f.userSettings()) != dfLegacyFixed {
		t.Fatalf("removed %d, backups %v", rep.Removed, f.backups(f.userSettings()))
	}
}

// Managed settings are reported and never written.
func TestDoctorFixManagedSettingsAreReportOnly(t *testing.T) {
	f := newDFHome(t)
	f.write(f.userSettings(), `{"enabledPlugins":{"agent-jobs@agent-jobs":true}}`, 0o600)
	f.env.ManagedSettings = filepath.Join(f.home, "managed-settings.json")
	managed := `{"hooks":{"Stop":[{"hooks":[{"type":"command","command":"agent-jobs hook stop --agent a"}]}]}}`
	f.write(f.env.ManagedSettings, managed, 0o644)
	rep := DoctorFix(f.env, true)
	wantStrings(t, "entries", dfEntries(rep, f.env.ManagedSettings), []string{"review hook hooks.Stop[0].hooks[0]"})
	if f.read(f.env.ManagedSettings) != managed {
		t.Fatal("managed settings were written")
	}
}

// The hand-added MCP server is removed from ~/.claude.json (user and this project) and from the
// project's .mcp.json; other servers, other projects and a job-role or foreign entry stay.
func TestDoctorFixMCPServerEntry(t *testing.T) {
	f := newDFHome(t)
	f.write(f.userSettings(), `{"enabledPlugins":{"agent-jobs@agent-jobs":true}}`, 0o600)
	claudeJSON := `{
  "numStartups": 7,
  "mcpServers": {
    "agent-jobs": { "type": "stdio", "command": "agent-jobs", "args": ["mcp", "--role", "orchestrator", "--agent", "a"] },
    "other": { "command": "npx", "args": ["other-mcp"] },
    "wrapped": { "command": "sh", "args": ["-c", "agent-jobs mcp --role orchestrator --agent a"] },
    "jobrole": { "command": "agent-jobs", "args": ["mcp", "--role", "job", "--agent", "a"] },
    "otherhome": { "command": "agent-jobs", "args": ["mcp", "--agent", "a"], "env": {"AGENT_JOBS_HOME": "/x"} }
  },
  "projects": {
    "` + f.orch + `": { "mcpServers": { "aj": { "command": "` + f.home + `/bin/agent-jobs", "args": ["mcp", "--role=orchestrator"], "env": {"AGENT_JOBS_AGENT": "a"} } }, "hasTrust": true },
    "/elsewhere": { "mcpServers": { "agent-jobs": { "command": "agent-jobs", "args": ["mcp", "--agent", "a"] } } }
  }
}
`
	f.write(f.env.ClaudeJSON, claudeJSON, 0o600)
	mcpJSON := `{"mcpServers":{"agent-jobs":{"command":"agent-jobs","args":["mcp","--role","orchestrator","--agent","a"]}}}`
	f.write(filepath.Join(f.orch, ".mcp.json"), mcpJSON, 0o644)

	rep := DoctorFix(f.env, false)
	wantStrings(t, "entries", dfEntries(rep, f.env.ClaudeJSON), []string{
		"remove mcp mcpServers.agent-jobs",
		"review mcp mcpServers.wrapped",
		"keep mcp mcpServers.jobrole",
		"review mcp mcpServers.otherhome",
		"remove mcp projects." + f.orch + ".mcpServers.aj",
	})
	rep = DoctorFix(f.env, true)
	want := `{
  "numStartups": 7,
  "mcpServers": {
    "other": { "command": "npx", "args": ["other-mcp"] },
    "wrapped": { "command": "sh", "args": ["-c", "agent-jobs mcp --role orchestrator --agent a"] },
    "jobrole": { "command": "agent-jobs", "args": ["mcp", "--role", "job", "--agent", "a"] },
    "otherhome": { "command": "agent-jobs", "args": ["mcp", "--agent", "a"], "env": {"AGENT_JOBS_HOME": "/x"} }
  },
  "projects": {
    "` + f.orch + `": { "mcpServers": {}, "hasTrust": true },
    "/elsewhere": { "mcpServers": { "agent-jobs": { "command": "agent-jobs", "args": ["mcp", "--agent", "a"] } } }
  }
}
`
	if got := f.read(f.env.ClaudeJSON); got != want {
		t.Fatalf(".claude.json:\n%s\nwant:\n%s", got, want)
	}
	if got := f.read(filepath.Join(f.orch, ".mcp.json")); got != `{"mcpServers":{}}` {
		t.Fatalf(".mcp.json: %s", got)
	}
	if rep.Removed != 3 || len(f.backups(f.env.ClaudeJSON)) != 1 {
		t.Fatalf("removed %d, backups %v", rep.Removed, f.backups(f.env.ClaudeJSON))
	}
}

// Rules and matchers that name the old server's tools, and a hand-copied skill, are listed for a look
// by hand; doctor does not rewrite them.
func TestDoctorFixListsToolNamesAndSkill(t *testing.T) {
	f := newDFHome(t)
	settings := `{"enabledPlugins":{"agent-jobs@agent-jobs":true},
 "permissions":{"allow":["Bash(ls:*)","mcp__agent-jobs__job_start","mcp__agent-jobs"],"deny":["mcp__agent-jobs__trash_move"]},
 "hooks":{"PreToolUse":[{"matcher":"mcp__agent-jobs__job_start","hooks":[{"type":"command","command":"other-tool audit"}]}]}}`
	f.write(f.userSettings(), settings, 0o600)
	skill := filepath.Join(f.cfg, "skills", "agent-jobs", "SKILL.md")
	f.write(skill, "---\nname: agent-jobs\n---\n", 0o644)
	rep := DoctorFix(f.env, true)
	wantStrings(t, "entries", dfEntries(rep, f.userSettings()), []string{
		"review tool-name hooks.PreToolUse[0].matcher",
		"review tool-name permissions.allow[1]",
		"review tool-name permissions.allow[2]",
		"review tool-name permissions.deny[0]",
	})
	wantStrings(t, "skill", dfEntries(rep, skill), []string{"review skill SKILL.md"})
	if f.read(f.userSettings()) != settings || rep.Removed != 0 {
		t.Fatal("the file was changed")
	}
	if _, err := os.Stat(skill); err != nil {
		t.Fatalf("the skill was removed: %v", err)
	}
}

// dfBinaries lays out the plugin's data directory with an old and a new version, the launcher on the
// new one and a daemon (pid 4242 in the fake /proc) running exe.
func (f *dfHome) dfBinaries(daemonExe string) (oldBin, newBin string) {
	f.t.Helper()
	f.write(f.userSettings(), `{"enabledPlugins":{"agent-jobs@agent-jobs":true}}`, 0o600)
	bin := filepath.Join(f.cfg, "plugins", "data", "agent-jobs-agent-jobs", "bin")
	oldBin, newBin = filepath.Join(bin, "agent-jobs-0.9.0"), filepath.Join(bin, "agent-jobs-1.0.0")
	f.write(oldBin, "\x7fELF old", 0o755)
	f.write(newBin, "\x7fELF new", 0o755)
	// Installed long ago: a file written within the last hour may be an install in progress.
	for _, p := range []string{oldBin, newBin} {
		if err := os.Chtimes(p, f.env.Now().Add(-48*time.Hour), f.env.Now().Add(-48*time.Hour)); err != nil {
			f.t.Fatal(err)
		}
	}
	f.write(filepath.Join(bin, ".download-failed"), "", 0o644)
	if err := os.MkdirAll(filepath.Dir(f.env.Launcher), 0o755); err != nil {
		f.t.Fatal(err)
	}
	_ = os.Remove(f.env.Launcher) // the fixture's plain launcher gives way to the plugin's link
	if err := os.Symlink(newBin, f.env.Launcher); err != nil {
		f.t.Fatal(err)
	}
	if daemonExe != "" {
		f.write(filepath.Join(f.env.StateDir, DaemonInfoFile), `{"version":"1.0.0","pid":4242}`, 0o600)
		f.proc(4242, strings.ReplaceAll(daemonExe, "OLD", oldBin))
	}
	return oldBin, newBin
}

// proc adds a process to the fake /proc.
func (f *dfHome) proc(pid int, exe string) {
	f.t.Helper()
	dir := filepath.Join(f.env.ProcRoot, fmt.Sprint(pid))
	if err := os.MkdirAll(dir, 0o755); err != nil {
		f.t.Fatal(err)
	}
	if err := os.Symlink(exe, filepath.Join(dir, "exe")); err != nil {
		f.t.Fatal(err)
	}
	f.write(filepath.Join(dir, "cmdline"), exe+"\x00daemon\x00", 0o644)
}

// Old versions in the plugin's data directory go only when the launcher points at the new one, the
// daemon runs the new one, no job runs and no process runs an old one.
func TestDoctorFixOldBinaries(t *testing.T) {
	exists := func(p string) bool { _, err := os.Lstat(p); return err == nil }
	t.Run("removed when nothing uses them", func(t *testing.T) {
		f := newDFHome(t)
		oldBin, newBin := f.dfBinaries("")
		f.write(filepath.Join(f.env.StateDir, DaemonInfoFile), `{"version":"1.0.0","pid":4242}`, 0o600)
		f.proc(4242, newBin)
		rep := DoctorFix(f.env, false)
		wantStrings(t, "removable", rep.Binaries.Removable, []string{oldBin})
		if !exists(oldBin) {
			t.Fatal("a report-only run removed the old version")
		}
		rep = DoctorFix(f.env, true)
		wantStrings(t, "removed", rep.Binaries.Removed, []string{oldBin})
		if exists(oldBin) || !exists(newBin) || !exists(filepath.Join(filepath.Dir(newBin), ".download-failed")) {
			t.Fatalf("old %v new %v", exists(oldBin), exists(newBin))
		}
	})
	keep := map[string]func(f *dfHome, oldBin, newBin string){
		"the daemon still runs the old version": func(f *dfHome, oldBin, newBin string) {
			f.write(filepath.Join(f.env.StateDir, DaemonInfoFile), `{"version":"0.9.0","pid":4242}`, 0o600)
			f.proc(4242, oldBin)
		},
		"the daemon's old binary was already unlinked": func(f *dfHome, oldBin, newBin string) {
			f.write(filepath.Join(f.env.StateDir, DaemonInfoFile), `{"version":"0.9.0","pid":4242}`, 0o600)
			f.proc(4242, "/somewhere/agent-jobs (deleted)")
		},
		"no daemon is running": func(f *dfHome, oldBin, newBin string) {},
		"the daemon's pid is dead": func(f *dfHome, oldBin, newBin string) {
			f.write(filepath.Join(f.env.StateDir, DaemonInfoFile), `{"version":"1.0.0","pid":4242}`, 0o600)
		},
		"a job is running": func(f *dfHome, oldBin, newBin string) {
			f.write(filepath.Join(f.env.StateDir, DaemonInfoFile), `{"version":"1.0.0","pid":4242}`, 0o600)
			f.proc(4242, newBin)
			f.env.RunningJobs = func() (int, error) { return 1, nil }
		},
		"the running jobs cannot be counted": func(f *dfHome, oldBin, newBin string) {
			f.write(filepath.Join(f.env.StateDir, DaemonInfoFile), `{"version":"1.0.0","pid":4242}`, 0o600)
			f.proc(4242, newBin)
			f.env.RunningJobs = func() (int, error) { return 0, fmt.Errorf("store closed") }
		},
		"another process runs the old version": func(f *dfHome, oldBin, newBin string) {
			f.write(filepath.Join(f.env.StateDir, DaemonInfoFile), `{"version":"1.0.0","pid":4242}`, 0o600)
			f.proc(4242, newBin)
			f.proc(77, oldBin)
		},
		"a process was started with the old version's path": func(f *dfHome, oldBin, newBin string) {
			f.write(filepath.Join(f.env.StateDir, DaemonInfoFile), `{"version":"1.0.0","pid":4242}`, 0o600)
			f.proc(4242, newBin)
			f.proc(78, "/bin/sh")
			f.write(filepath.Join(f.env.ProcRoot, "78", "cmdline"), "sh\x00-c\x00"+oldBin+" hook stop\x00", 0o644)
		},
		"the launcher is not the plugin's": func(f *dfHome, oldBin, newBin string) {
			f.write(filepath.Join(f.env.StateDir, DaemonInfoFile), `{"version":"1.0.0","pid":4242}`, 0o600)
			f.proc(4242, newBin)
			if err := os.Remove(f.env.Launcher); err != nil {
				f.t.Fatal(err)
			}
			f.write(f.env.Launcher, "\x7fELF copied by hand", 0o755)
		},
		"there is no /proc": func(f *dfHome, oldBin, newBin string) {
			f.write(filepath.Join(f.env.StateDir, DaemonInfoFile), `{"version":"1.0.0","pid":4242}`, 0o600)
			f.env.ProcRoot = filepath.Join(f.home, "no-proc")
		},
		"the old version was written within the last hour": func(f *dfHome, oldBin, newBin string) {
			f.write(filepath.Join(f.env.StateDir, DaemonInfoFile), `{"version":"1.0.0","pid":4242}`, 0o600)
			f.proc(4242, newBin)
			if err := os.Chtimes(oldBin, f.env.Now().Add(-10*time.Minute), f.env.Now().Add(-10*time.Minute)); err != nil {
				f.t.Fatal(err)
			}
		},
		"the plugin is not proven": func(f *dfHome, oldBin, newBin string) {
			f.write(filepath.Join(f.env.StateDir, DaemonInfoFile), `{"version":"1.0.0","pid":4242}`, 0o600)
			f.proc(4242, newBin)
			f.write(f.userSettings(), `{}`, 0o600)
		},
	}
	for name, setup := range keep {
		t.Run("kept when "+name, func(t *testing.T) {
			f := newDFHome(t)
			oldBin, newBin := f.dfBinaries("")
			setup(f, oldBin, newBin)
			rep := DoctorFix(f.env, true)
			if !exists(oldBin) || !exists(newBin) {
				t.Fatalf("removed: old %v new %v; report %+v", !exists(oldBin), !exists(newBin), rep.Binaries)
			}
			if len(rep.Binaries.Removed) != 0 || len(rep.Binaries.Removable) != 0 || rep.Binaries.Note == "" {
				t.Fatalf("report does not say why the old version was kept: %+v", rep.Binaries)
			}
		})
	}
	t.Run("a symlinked bin directory is left alone", func(t *testing.T) {
		f := newDFHome(t)
		oldBin, newBin := f.dfBinaries("")
		f.write(filepath.Join(f.env.StateDir, DaemonInfoFile), `{"version":"1.0.0","pid":4242}`, 0o600)
		bin := filepath.Dir(oldBin)
		moved := filepath.Join(f.home, "elsewhere-bin")
		if err := os.Rename(bin, moved); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(moved, bin); err != nil {
			t.Fatal(err)
		}
		if err := os.Remove(f.env.Launcher); err != nil {
			t.Fatal(err)
		}
		_ = os.Remove(f.env.Launcher)
		if err := os.Symlink(newBin, f.env.Launcher); err != nil {
			t.Fatal(err)
		}
		f.proc(4242, filepath.Join(moved, "agent-jobs-1.0.0"))
		rep := DoctorFix(f.env, true)
		if !exists(filepath.Join(moved, "agent-jobs-0.9.0")) || rep.Binaries.Note == "" {
			t.Fatalf("report %+v", rep.Binaries)
		}
	})
}

// Cutting entries out of the bytes gives the same document as deleting them from the parsed value, for
// every subset of the members and elements, whatever the layout: strings with quotes, braces and
// commas in them, escapes, nested containers, no whitespace, a lot of whitespace.
func TestDoctorFixJSONCutMatchesSemanticDelete(t *testing.T) {
	docs := []string{
		`{"a":1,"b":"x,\"}]","c":[1,2,{"d":null}],"e":{"f":"\\"}}`,
		"{\n\t\"a\" : 1 ,\n\t\"b\" : \"x\" ,\n\t\"c\" : [ ] ,\n\t\"é\\u00e9\" : -1.5e3\n}\n",
		`[1,"two",[3],{"four":4},true,null]`,
		"[\r\n  {\"k\": \"v\"}\r\n  ,\r\n  \"}\"\r\n]",
		`{"only":{"x":[{"y":"z"}]}}`,
	}
	for _, doc := range docs {
		root, err := parseJSONNodes([]byte(doc))
		if err != nil {
			t.Fatalf("%s: %v", doc, err)
		}
		n := len(root.kids)
		for mask := 0; mask < 1<<n; mask++ {
			gone := map[*jsonNode]bool{}
			var want any
			if root.kind == '{' {
				m := map[string]json.RawMessage{}
				for i, k := range root.kids {
					if mask&(1<<i) != 0 {
						gone[k] = true
					} else {
						m[root.keys[i]] = json.RawMessage(doc[k.start:k.end])
					}
				}
				want = m
			} else {
				l := []json.RawMessage{}
				for i, k := range root.kids {
					if mask&(1<<i) != 0 {
						gone[k] = true
					} else {
						l = append(l, json.RawMessage(doc[k.start:k.end]))
					}
				}
				want = l
			}
			out := cutJSONNodes([]byte(doc), root, gone)
			var got, exp any
			if err := json.Unmarshal(out, &got); err != nil {
				t.Fatalf("%q without %b is not JSON: %q", doc, mask, out)
			}
			wb, _ := json.Marshal(want)
			_ = json.Unmarshal(wb, &exp)
			gb, _ := json.Marshal(got)
			eb, _ := json.Marshal(exp)
			if string(gb) != string(eb) {
				t.Fatalf("%q without %b:\n got %s\nwant %s\n(bytes %q)", doc, mask, gb, eb, out)
			}
			if mask == 0 && string(out) != doc {
				t.Fatalf("removing nothing changed the bytes: %q", out)
			}
		}
	}
	if _, err := parseJSONNodes([]byte(`{"a":1,}`)); err == nil {
		t.Fatal("a trailing comma was accepted")
	}
}
