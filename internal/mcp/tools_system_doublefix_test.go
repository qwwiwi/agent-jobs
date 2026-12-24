package mcp

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// system_doctor reports the double install like `agent-jobs doctor` and never fixes it.
func TestSystemDoctorDoctorFixIsReadOnly(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	cfg := filepath.Join(home, ".claude")
	t.Setenv("CLAUDE_CONFIG_DIR", cfg)
	t.Setenv("PATH", filepath.Join(home, "bin")+string(os.PathListSeparator)+os.Getenv("PATH"))
	write := func(path, content string, mode os.FileMode) {
		t.Helper()
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(content), mode); err != nil {
			t.Fatal(err)
		}
	}
	install := filepath.Join(cfg, "plugins", "cache", "agent-jobs", "agent-jobs", "1.0.0")
	// The plugin as the repository ships it (dfShipped in internal/jobs): doctor proves only those hooks.
	for _, rel := range []string{".claude-plugin/plugin.json", "hooks/hooks.json", "scripts/plugin-hook.sh", "scripts/plugin-mcp.sh"} {
		b, err := os.ReadFile(filepath.Join("..", "..", filepath.FromSlash(rel)))
		if err != nil {
			t.Fatal(err)
		}
		write(filepath.Join(install, rel), string(b), 0o644)
	}
	write(filepath.Join(cfg, "plugins", "installed_plugins.json"),
		fmt.Sprintf(`{"version":2,"plugins":{"agent-jobs@agent-jobs":[{"scope":"user","installPath":%q,"version":"1.0.0"}]}}`, install), 0o600)
	write(filepath.Join(home, "bin", "agent-jobs"), "\x7fELF fake binary", 0o755)
	settings := filepath.Join(cfg, "settings.json")
	content := `{"enabledPlugins":{"agent-jobs@agent-jobs":true},"hooks":{"Stop":[{"hooks":[{"type":"command","command":"agent-jobs hook stop --agent test"}]}]}}`
	write(settings, content, 0o600)

	m := newManager(t)
	// What the plugin needs to serve the manager's agent here: the launcher and its orchestrator.md.
	write(filepath.Join(home, ".agent-jobs", "bin", "agent-jobs"), "\x7fELF fake binary", 0o755)
	write(filepath.Join(m.StateDir, "orchestrator.md"), "duties\n", 0o600)
	m.SelfBin = selfBin
	cs := connect(t, mustServer(t, m))
	var out SystemDoctorOutput
	call(t, cs, "system_doctor", map[string]any{}, &out)
	d := out.DoubleInstall
	if d == nil || !d.Plugin.Proven || d.Removable != 1 || d.Removed != 0 || len(d.Files) != 1 || d.Files[0].Path != settings {
		t.Fatalf("double_install: %+v", d)
	}
	if e := d.Files[0].Entries[0]; e.Action != "remove" || e.Where != "hooks.Stop[0].hooks[0]" {
		t.Fatalf("entry: %+v", e)
	}
	if !slices.ContainsFunc(out.Warnings, func(w string) bool { return strings.Contains(w, "doctor --fix --agent test") }) {
		t.Fatalf("warnings: %v", out.Warnings)
	}
	if b, _ := os.ReadFile(settings); string(b) != content {
		t.Fatalf("system_doctor changed the file:\n%s", b)
	}
	if bk, _ := filepath.Glob(settings + ".agent-jobs-backup-*"); len(bk) != 0 {
		t.Fatalf("system_doctor wrote a backup: %v", bk)
	}
}
