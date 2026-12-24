package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// validTree is the smallest plugin tree the check accepts.
func validTree() map[string]string {
	return map[string]string{
		".claude-plugin/plugin.json": `{
  "name": "agent-jobs",
  "version": "1.2.3",
  "description": "Background jobs.",
  "homepage": "https://example.com/agent-jobs",
  "mcpServers": {
    "agent-jobs": {"command": "sh", "args": ["${CLAUDE_PLUGIN_ROOT}/scripts/plugin-mcp.sh"]}
  }
}`,
		".claude-plugin/marketplace.json": `{
  "name": "agent-jobs",
  "owner": {"name": "someone"},
  "plugins": [{"name": "agent-jobs", "source": "./", "description": "Background jobs."}]
}`,
		"skills/agent-jobs/SKILL.md": "---\nname: agent-jobs\ndescription: Run background jobs.\n---\n\nbody\n",
		"commands/setup.md":          "---\ndescription: Set up agent-jobs.\n---\n\nbody\n",
		"commands/doctor.md":         "---\ndescription: Check agent-jobs.\n---\n\nbody\n",
		"scripts/plugin-mcp.sh":      "#!/bin/sh\nexit 0\n",
	}
}

func writeTree(t *testing.T, files map[string]string) string {
	t.Helper()
	root := t.TempDir()
	for name, body := range files {
		p := filepath.Join(root, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return root
}

func TestValidTreePasses(t *testing.T) {
	if problems := check(writeTree(t, validTree())); len(problems) != 0 {
		t.Fatalf("a valid tree is refused:\n%s", strings.Join(problems, "\n"))
	}
}

// The repository's own manifests pass: this is what scripts/check.sh runs.
func TestRepositoryPasses(t *testing.T) {
	if problems := check(filepath.Join("..", "..")); len(problems) != 0 {
		t.Fatalf("the repository's plugin is refused:\n%s", strings.Join(problems, "\n"))
	}
}

// [R02] A broken manifest fails the check, and the message names the file and what is wrong.
func TestBrokenTreesAreRefused(t *testing.T) {
	plugin, market := ".claude-plugin/plugin.json", ".claude-plugin/marketplace.json"
	replace := func(file, old, new string) func(map[string]string) {
		return func(f map[string]string) {
			if !strings.Contains(f[file], old) {
				panic("test bug: " + file + " lacks " + old)
			}
			f[file] = strings.Replace(f[file], old, new, 1)
		}
	}
	remove := func(file string) func(map[string]string) {
		return func(f map[string]string) { delete(f, file) }
	}
	set := func(file, body string) func(map[string]string) {
		return func(f map[string]string) { f[file] = body }
	}
	cases := []struct {
		name   string
		mutate func(map[string]string)
		want   []string // every one must be in the problems
	}{
		{"plugin.json is not JSON", replace(plugin, `"name": "agent-jobs",`, `"name": "agent-jobs"`), []string{plugin, "JSON"}},
		{"plugin.json is missing", remove(plugin), []string{plugin}},
		{"plugin.json is an array", set(plugin, `[]`), []string{plugin, "object"}},
		{"plugin.json has a trailing value", func(f map[string]string) { f[plugin] += " {}" }, []string{plugin, "JSON"}},
		{"plugin name missing", replace(plugin, `"name": "agent-jobs",`, ``), []string{plugin, "name"}},
		{"plugin name not kebab-case", replace(plugin, `"name": "agent-jobs"`, `"name": "Agent Jobs"`), []string{plugin, "name"}},
		{"plugin name reserved", replace(plugin, `"name": "agent-jobs"`, `"name": "claude-jobs"`), []string{plugin, "reserved"}},
		{"plugin name is a number", replace(plugin, `"name": "agent-jobs"`, `"name": 7`), []string{plugin, "name"}},
		{"version missing", replace(plugin, `"version": "1.2.3",`, ``), []string{plugin, "version"}},
		{"version not semver", replace(plugin, `"1.2.3"`, `"v1"`), []string{plugin, "version"}},
		{"description empty", replace(plugin, `"Background jobs."`, `""`), []string{plugin, "description"}},
		{"homepage not a URL", replace(plugin, `"https://example.com/agent-jobs"`, `"example"`), []string{plugin, "homepage"}},
		{"unknown top-level key (the CLI strips it silently)", replace(plugin, `"version"`, `"mcpServer": {}, "version"`), []string{plugin, "mcpServer"}},
		{"no MCP server", replace(plugin, `"mcpServers"`, `"metadata"`), []string{plugin, "mcpServers"}},
		{"MCP server without a command", replace(plugin, `"command": "sh", `, ``), []string{plugin, "command"}},
		{"MCP args not strings", replace(plugin, `["${CLAUDE_PLUGIN_ROOT}/scripts/plugin-mcp.sh"]`, `[1]`), []string{plugin, "args"}},
		{"MCP script is not shipped", remove("scripts/plugin-mcp.sh"), []string{plugin, "scripts/plugin-mcp.sh"}},
		{"MCP script escapes the plugin", replace(plugin, `/scripts/plugin-mcp.sh`, `/../x.sh`), []string{plugin, "inside"}},
		{"component path without ./", replace(plugin, `"version"`, `"commands": "commands", "version"`), []string{plugin, "commands", "./"}},
		{"marketplace.json is not JSON", set(market, `{"name": `), []string{market, "JSON"}},
		{"marketplace.json is missing", remove(market), []string{market}},
		{"marketplace name missing", replace(market, `"name": "agent-jobs",`, ``), []string{market, "name"}},
		{"marketplace owner missing", replace(market, `"owner": {"name": "someone"},`, ``), []string{market, "owner"}},
		{"marketplace owner without a name", replace(market, `{"name": "someone"}`, `{}`), []string{market, "owner"}},
		{"marketplace without plugins", replace(market, `[{"name": "agent-jobs", "source": "./", "description": "Background jobs."}]`, `[]`), []string{market, "plugins"}},
		{"marketplace entry without a source", replace(market, `"source": "./", `, ``), []string{market, "source"}},
		{"marketplace does not list this plugin", replace(market, `[{"name": "agent-jobs"`, `[{"name": "other"`), []string{market, "agent-jobs"}},
		{"marketplace entry points elsewhere", replace(market, `"source": "./"`, `"source": "./plugin"`), []string{market, "source"}},
		{"version in both manifests", replace(market, `"source": "./"`, `"source": "./", "version": "1.2.3"`), []string{market, "version"}},
		{"skill missing", remove("skills/agent-jobs/SKILL.md"), []string{"skills/agent-jobs/SKILL.md"}},
		{"skill named differently", replace("skills/agent-jobs/SKILL.md", "name: agent-jobs", "name: jobs"), []string{"skills/agent-jobs/SKILL.md", "name"}},
		{"skill without front matter", set("skills/agent-jobs/SKILL.md", "# skill\n"), []string{"skills/agent-jobs/SKILL.md", "front matter"}},
		{"setup command missing", remove("commands/setup.md"), []string{"commands/setup.md"}},
		{"doctor command without a description", set("commands/doctor.md", "---\nargument-hint: x\n---\nbody\n"), []string{"commands/doctor.md", "description"}},
		{"top-level bin/ (refused by other hosts)", func(f map[string]string) { f["bin/tool"] = "x" }, []string{"bin/"}},
		{"hooks file without the hooks wrapper", func(f map[string]string) { f["hooks/hooks.json"] = `{"SessionStart": []}` }, []string{"hooks/hooks.json", "hooks"}},
		{"PluginHook script is not shipped", set("hooks/hooks.json", hooksWith(`sh \"${CLAUDE_PLUGIN_ROOT}/scripts/gone.sh\" stop`)), []string{"hooks/hooks.json", "scripts/gone.sh"}},
		{"PluginHook script escapes the plugin", set("hooks/hooks.json", hooksWith(`${CLAUDE_PLUGIN_ROOT}/../x.sh`)), []string{"hooks/hooks.json", "inside"}},
		{"PluginHook without a command", set("hooks/hooks.json", `{"hooks": {"Stop": [{"hooks": [{"type": "command"}]}]}}`), []string{"hooks/hooks.json", "command"}},
		{"PluginHook event is not a list of groups", set("hooks/hooks.json", `{"hooks": {"Stop": {"hooks": []}}}`), []string{"hooks/hooks.json", "Stop"}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			files := validTree()
			c.mutate(files)
			got := strings.Join(check(writeTree(t, files)), "\n")
			if got == "" {
				t.Fatal("accepted")
			}
			for _, want := range c.want {
				if !strings.Contains(got, want) {
					t.Errorf("problems lack %q:\n%s", want, got)
				}
			}
		})
	}
}

// hooksWith is a hooks file with one Stop hook that runs command (already escaped for JSON).
func hooksWith(command string) string {
	return `{"hooks": {"Stop": [{"hooks": [{"type": "command", "command": "` + command + `", "timeout": 5}]}]}}`
}

// A hooks file in the documented shape is fine, also one whose command runs a shipped script.
func TestHooksFileWithWrapperPasses(t *testing.T) {
	for _, body := range []string{`{"hooks": {}}`, hooksWith(`sh \"${CLAUDE_PLUGIN_ROOT}/scripts/plugin-mcp.sh\" stop`)} {
		files := validTree()
		files["hooks/hooks.json"] = body
		if problems := check(writeTree(t, files)); len(problems) != 0 {
			t.Fatalf("refused:\n%s", strings.Join(problems, "\n"))
		}
	}
}

// A command file that runs a script of the plugin (/agent-jobs:setup fetches the program that way) is
// refused when that script is not shipped, and passes when it is.
func TestCommandScriptsMustBeShipped(t *testing.T) {
	files := validTree()
	files["commands/setup.md"] += "\n```bash\nsh \"${CLAUDE_PLUGIN_ROOT}/scripts/plugin-fetch.sh\" \"${CLAUDE_PLUGIN_DATA}\"\n```\n"
	got := strings.Join(check(writeTree(t, files)), "\n")
	for _, want := range []string{"commands/setup.md", "scripts/plugin-fetch.sh", "not a file of the plugin"} {
		if !strings.Contains(got, want) {
			t.Errorf("problems lack %q:\n%s", want, got)
		}
	}
	files["scripts/plugin-fetch.sh"] = "#!/bin/sh\nexit 0\n"
	if problems := check(writeTree(t, files)); len(problems) != 0 {
		t.Fatalf("refused with the script shipped:\n%s", strings.Join(problems, "\n"))
	}
	files["commands/setup.md"] += "\n`${CLAUDE_PLUGIN_ROOT}/../outside.sh`\n"
	if got := strings.Join(check(writeTree(t, files)), "\n"); !strings.Contains(got, "must stay inside the plugin") {
		t.Errorf("a path out of the plugin is accepted:\n%s", got)
	}
}
