package main

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/qwwiwi/agent-jobs/internal/jobs"
)

// doctorFixHome builds a temporary home with a hand-installed Stop hook next to another tool's, and
// the plugin installed and enabled. It returns the doctor environment of agent "a" and the settings file.
func doctorFixHome(t *testing.T, enabled bool) (jobs.DoctorFixEnv, string) {
	t.Helper()
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("AGENT_JOBS_HOME", filepath.Join(home, ".agent-jobs"))
	t.Setenv("CLAUDE_CONFIG_DIR", "")
	t.Setenv("PATH", filepath.Join(home, "bin"))
	write := func(path, content string, mode os.FileMode) {
		t.Helper()
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(content), mode); err != nil {
			t.Fatal(err)
		}
	}
	install := filepath.Join(home, ".claude", "plugins", "cache", "agent-jobs", "agent-jobs", "1.0.0")
	// The plugin as the repository ships it, the launcher, and the agent's orchestrator.md: what the
	// plugin needs to serve agent "a" in a session.
	for _, rel := range []string{".claude-plugin/plugin.json", "hooks/hooks.json", "scripts/plugin-hook.sh", "scripts/plugin-mcp.sh"} {
		b, err := os.ReadFile(filepath.Join(pluginRoot, filepath.FromSlash(rel)))
		if err != nil {
			t.Fatal(err)
		}
		write(filepath.Join(install, rel), string(b), 0o644)
	}
	write(filepath.Join(home, ".agent-jobs", "bin", "agent-jobs"), "\x7fELF fake binary", 0o755)
	write(filepath.Join(home, ".agent-jobs", "a", "orchestrator.md"), "duties\n", 0o600)
	write(filepath.Join(home, ".claude", "plugins", "installed_plugins.json"),
		fmt.Sprintf(`{"version":2,"plugins":{"agent-jobs@agent-jobs":[{"scope":"user","installPath":%q,"version":"1.0.0"}]}}`, install), 0o600)
	write(filepath.Join(home, "bin", "agent-jobs"), "\x7fELF fake binary", 0o755)
	settings := filepath.Join(home, ".claude", "settings.json")
	write(settings, fmt.Sprintf(`{
  "enabledPlugins": {"agent-jobs@agent-jobs": %v},
  "hooks": {"Stop": [{"hooks": [{"type": "command", "command": "agent-jobs hook stop --agent a"}, {"type": "command", "command": "other-tool notify"}]}]}
}
`, enabled), 0o600)
	m, err := jobs.Open("a")
	if err != nil {
		t.Fatal(err)
	}
	defer m.Close()
	env, err := m.DoctorFixEnv()
	if err != nil {
		t.Fatal(err)
	}
	if env.ClaudeConfigDir != filepath.Join(home, ".claude") || env.Agent != "a" || env.Launcher != filepath.Join(home, ".agent-jobs", "bin", "agent-jobs") {
		t.Fatalf("environment does not come from the temporary home: %+v", env)
	}
	// The machine's managed settings are not part of the test.
	env.ManagedSettings = ""
	env.RunningJobs = func() (int, error) { return 0, nil }
	return env, settings
}

// `doctor` names the duplicate by file and entry and says what --fix would do; it changes nothing.
func TestDoctorFixCLIReportsWithoutTheFlag(t *testing.T) {
	env, settings := doctorFixHome(t, true)
	before, _ := os.ReadFile(settings)
	var out bytes.Buffer
	t.Setenv("AGENT_JOBS_CGROUP_SCOPE", jobs.ScopeOff)
	check := (jobs.Config{}).ProcessLimitCheck()
	if err := doctorFix(env, false, false, &out, &check); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		"job process limit: no process cap",
		"plugin: agent-jobs@agent-jobs 1.0.0, installed and enabled",
		settings + " (user)",
		"remove  hooks.Stop[0].hooks[0]  agent-jobs hook stop --agent a",
		"1 entry is installed twice",
		"agent-jobs doctor --fix --agent a",
	} {
		if !strings.Contains(out.String(), want) {
			t.Fatalf("output lacks %q:\n%s", want, out.String())
		}
	}
	if strings.Contains(out.String(), "other-tool") {
		t.Fatalf("another tool's hook is listed:\n%s", out.String())
	}
	if after, _ := os.ReadFile(settings); !bytes.Equal(before, after) {
		t.Fatal("doctor without --fix changed the file")
	}
}

// `doctor --fix` shows the plan, then removes the entry and prints where the backup is.
func TestDoctorFixCLIFixes(t *testing.T) {
	env, settings := doctorFixHome(t, true)
	var out bytes.Buffer
	if err := doctorFix(env, true, false, &out, nil); err != nil {
		t.Fatal(err)
	}
	backups, _ := filepath.Glob(settings + ".agent-jobs-backup-*")
	if len(backups) != 1 {
		t.Fatalf("backups: %v", backups)
	}
	s := out.String()
	t.Logf("output of doctor --fix:\n%s", s)
	plan, done := strings.Index(s, "remove  hooks.Stop[0].hooks[0]"), strings.Index(s, "removed hooks.Stop[0].hooks[0]")
	if plan < 0 || done < plan || !strings.Contains(s, "backup: "+backups[0]) || !strings.Contains(s, "1 entry removed") {
		t.Fatalf("output:\n%s", s)
	}
	after, _ := os.ReadFile(settings)
	if strings.Contains(string(after), "agent-jobs hook") || !strings.Contains(string(after), "other-tool notify") {
		t.Fatalf("settings after the fix:\n%s", after)
	}
	// A second run has nothing to do and says so.
	out.Reset()
	if err := doctorFix(env, true, false, &out, nil); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), "nothing is installed twice") {
		t.Fatalf("second run:\n%s", out.String())
	}
	if again, _ := filepath.Glob(settings + ".agent-jobs-backup-*"); len(again) != 1 {
		t.Fatalf("backups after the second run: %v", again)
	}
}

// With the plugin disabled `doctor --fix` fails, says why and leaves the hook in place.
func TestDoctorFixCLIRefusesWithoutThePlugin(t *testing.T) {
	env, settings := doctorFixHome(t, false)
	before, _ := os.ReadFile(settings)
	var out bytes.Buffer
	err := doctorFix(env, true, false, &out, nil)
	if err == nil || !strings.Contains(err.Error(), "not proven installed and enabled") {
		t.Fatalf("error %v; output:\n%s", err, out.String())
	}
	if !strings.Contains(out.String(), "plugin: not proven") {
		t.Fatalf("output:\n%s", out.String())
	}
	if after, _ := os.ReadFile(settings); !bytes.Equal(before, after) {
		t.Fatal("the file was changed")
	}
}

// --json prints the report as JSON, and `doctor procs` still works as before.
func TestDoctorFixCLIJSONAndUsage(t *testing.T) {
	env, _ := doctorFixHome(t, true)
	var out bytes.Buffer
	t.Setenv("AGENT_JOBS_CGROUP_SCOPE", jobs.ScopeOff)
	check := (jobs.Config{}).ProcessLimitCheck()
	if err := doctorFix(env, false, true, &out, &check); err != nil {
		t.Fatal(err)
	}
	for _, field := range []string{`"removable": 1`, `"proven": true`, `"process_limit": {`, "no process cap"} {
		if !strings.Contains(out.String(), field) {
			t.Fatalf("JSON missing %q:\n%s", field, out.String())
		}
	}
	if err := cmdDoctor([]string{"nonsense"}); err == nil || !strings.Contains(err.Error(), "doctor [--fix]") {
		t.Fatalf("usage error: %v", err)
	}
}

// F2: with a second agent and no AGENT_JOBS_AGENT the plugin serves neither, so `doctor --fix` keeps the
// hand-installed hook and says, on the plugin line and on the entry, why and what to do.
func TestDoctorFixCLIKeepsWhatThePluginCannotServe(t *testing.T) {
	env, settings := doctorFixHome(t, true)
	second := filepath.Join(filepath.Dir(env.StateDir), "b", "orchestrator.md")
	if err := os.MkdirAll(filepath.Dir(second), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(second, []byte("duties\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	before, _ := os.ReadFile(settings)
	var out bytes.Buffer
	if err := doctorFix(env, true, false, &out, nil); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		"installed and enabled",
		"  but it does not serve agent a in a session here: there are 2 agents here (a, b)",
		"keep    hooks.Stop[0].hooks[0]",
		`set "env": {"AGENT_JOBS_AGENT": "a"}`,
		"nothing is installed twice that doctor can remove",
	} {
		if !strings.Contains(out.String(), want) {
			t.Fatalf("output lacks %q:\n%s", want, out.String())
		}
	}
	if after, _ := os.ReadFile(settings); !bytes.Equal(before, after) {
		t.Fatal("the file was changed")
	}
}
