// Command plugincheck checks the Claude Code plugin files of this repository without the claude CLI
// and without a network: .claude-plugin/plugin.json, .claude-plugin/marketplace.json and the files they
// rely on. scripts/check.sh runs it; `claude plugin validate` runs next to it when the CLI is installed.
package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
)

func main() {
	root := "."
	if len(os.Args) > 1 {
		root = os.Args[1]
	}
	problems := check(root)
	for _, p := range problems {
		fmt.Fprintln(os.Stderr, p)
	}
	if len(problems) > 0 {
		fmt.Fprintf(os.Stderr, "plugin manifests: %d problem(s)\n", len(problems))
		os.Exit(1)
	}
	fmt.Println("plugin manifests: OK")
}

const (
	pluginFile      = ".claude-plugin/plugin.json"
	marketplaceFile = ".claude-plugin/marketplace.json"
	skillFile       = "skills/agent-jobs/SKILL.md"
	hooksFile       = "hooks/hooks.json"
	pluginRootVar   = "${CLAUDE_PLUGIN_ROOT}/"
)

// pluginKeys are the top-level keys of plugin.json that Claude Code knows. It drops any other key
// without a word, so a misspelt one (mcpServer) would silently switch a component off.
var pluginKeys = map[string]bool{
	"$schema": true, "name": true, "displayName": true, "version": true, "description": true, "author": true,
	"homepage": true, "repository": true, "license": true, "keywords": true, "metadata": true,
	"defaultEnabled": true, "dependencies": true, "settings": true, "userConfig": true, "channels": true,
	"types": true, "skills": true, "commands": true, "agents": true, "hooks": true, "mcpServers": true,
	"lspServers": true, "outputStyles": true, "workflows": true, "experimental": true, "icon": true,
	"documentationUrl": true, "supportUrl": true, "privacyPolicyUrl": true, "termsOfServiceUrl": true,
}

// pathKeys are the plugin.json keys whose string values are paths inside the plugin.
var pathKeys = []string{"skills", "commands", "agents", "hooks", "outputStyles"}

// commandFiles are the commands the plugin ships: /agent-jobs:setup and /agent-jobs:doctor.
var commandFiles = []string{"commands/setup.md", "commands/doctor.md"}

var (
	kebabRE  = regexp.MustCompile(`^[a-z0-9]+(-[a-z0-9]+)*$`)
	semverRE = regexp.MustCompile(`^(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)(-[0-9A-Za-z.-]+)?(\+[0-9A-Za-z.-]+)?$`)
)

// checker collects the problems found under root.
type checker struct {
	root     string
	problems []string
}

func (c *checker) addf(file, format string, args ...any) {
	c.problems = append(c.problems, file+": "+fmt.Sprintf(format, args...))
}

// check returns what is wrong with the plugin under root, one line per problem.
func check(root string) []string {
	c := &checker{root: root}
	name, hasVersion := c.plugin()
	c.marketplace(name, hasVersion)
	c.skill()
	for _, f := range commandFiles {
		c.frontMatter(f, "description")
		c.commandScripts(f)
	}
	c.layout()
	return c.problems
}

// object reads file as one JSON object; ok is false (and the problem recorded) when it is not one.
func (c *checker) object(file string) (map[string]any, bool) {
	b, err := os.ReadFile(filepath.Join(c.root, filepath.FromSlash(file)))
	if err != nil {
		c.addf(file, "cannot read: %v", errors.Unwrap(err))
		return nil, false
	}
	dec := json.NewDecoder(bytes.NewReader(b))
	var v any
	if err := dec.Decode(&v); err != nil {
		c.addf(file, "not valid JSON: %v", err)
		return nil, false
	}
	if _, err := dec.Token(); err != io.EOF {
		c.addf(file, "not valid JSON: content after the first value")
		return nil, false
	}
	obj, ok := v.(map[string]any)
	if !ok {
		c.addf(file, "must be a JSON object")
		return nil, false
	}
	return obj, true
}

// text returns obj[key] as a non-empty string, recording a problem when it is missing or something else.
func (c *checker) text(file string, obj map[string]any, key, what string) string {
	s, ok := obj[key].(string)
	if !ok || strings.TrimSpace(s) == "" {
		c.addf(file, "%s must be a non-empty string", what)
		return ""
	}
	return s
}

// plugin checks plugin.json and returns the plugin's name and whether it pins a version.
func (c *checker) plugin() (string, bool) {
	obj, ok := c.object(pluginFile)
	if !ok {
		return "", false
	}
	for _, k := range sortedKeys(obj) {
		if !pluginKeys[k] {
			c.addf(pluginFile, "unknown key %q: Claude Code drops it without a word", k)
		}
	}
	name := c.text(pluginFile, obj, "name", `"name"`)
	if name != "" {
		c.name(pluginFile, name)
	}
	_, hasVersion := obj["version"]
	if v := c.text(pluginFile, obj, "version", `"version"`); v != "" && !semverRE.MatchString(v) {
		c.addf(pluginFile, `"version" %q is not MAJOR.MINOR.PATCH`, v)
	}
	c.text(pluginFile, obj, "description", `"description"`)
	if h, ok := obj["homepage"]; ok {
		s, _ := h.(string)
		if u, err := url.Parse(s); err != nil || (u.Scheme != "https" && u.Scheme != "http") || u.Host == "" {
			c.addf(pluginFile, `"homepage" %q is not a URL`, s)
		}
	}
	for _, k := range pathKeys {
		c.paths(k, obj[k])
	}
	c.mcpServers(obj["mcpServers"])
	return name, hasVersion
}

// name checks a plugin or marketplace name: kebab-case, and for a plugin not one of the reserved ones.
func (c *checker) name(file, name string) {
	if !kebabRE.MatchString(name) {
		c.addf(file, `"name" %q is not kebab-case (lower-case letters, digits, single hyphens)`, name)
		return
	}
	for _, p := range []string{"claude-", "anthropic-", "cc-plugin-"} {
		if strings.HasPrefix(name, p) {
			c.addf(file, `"name" %q starts with the reserved prefix %q`, name, p)
		}
	}
}

// paths checks a component path key of plugin.json: a string or a list of strings, each starting
// with ./ and staying inside the plugin. Other shapes (inline hooks, an object) are left to the CLI.
func (c *checker) paths(key string, v any) {
	var list []string
	switch t := v.(type) {
	case string:
		list = []string{t}
	case []any:
		for _, e := range t {
			if s, ok := e.(string); ok {
				list = append(list, s)
			}
		}
	}
	for _, p := range list {
		if !strings.HasPrefix(p, "./") {
			c.addf(pluginFile, `%q path %q must start with ./`, key, p)
		} else if !inside(p) {
			c.addf(pluginFile, `%q path %q must stay inside the plugin`, key, p)
		}
	}
}

// mcpServers checks that the plugin declares at least one MCP server, each with a command and string
// arguments, and that every ${CLAUDE_PLUGIN_ROOT}/ file an argument names is shipped.
func (c *checker) mcpServers(v any) {
	servers, ok := v.(map[string]any)
	if !ok || len(servers) == 0 {
		c.addf(pluginFile, `"mcpServers" must declare the plugin's MCP server`)
		return
	}
	for _, name := range sortedKeys(servers) {
		srv, ok := servers[name].(map[string]any)
		if !ok {
			c.addf(pluginFile, `"mcpServers" entry %q must be an object`, name)
			continue
		}
		if s, ok := srv["command"].(string); !ok || strings.TrimSpace(s) == "" {
			c.addf(pluginFile, `"mcpServers" entry %q needs a "command"`, name)
		}
		args, isList := srv["args"].([]any)
		if _, has := srv["args"]; has && !isList {
			c.addf(pluginFile, `"mcpServers" entry %q: "args" must be a list of strings`, name)
		}
		for _, a := range args {
			s, ok := a.(string)
			if !ok {
				c.addf(pluginFile, `"mcpServers" entry %q: "args" must be a list of strings`, name)
				break
			}
			rel, ok := strings.CutPrefix(s, pluginRootVar)
			if !ok {
				continue
			}
			if !inside(rel) {
				c.addf(pluginFile, `"mcpServers" entry %q: %q must stay inside the plugin`, name, s)
			} else if st, err := os.Stat(filepath.Join(c.root, filepath.FromSlash(rel))); err != nil || st.IsDir() {
				c.addf(pluginFile, `"mcpServers" entry %q runs %s, which is not a file of the plugin`, name, rel)
			}
		}
	}
}

// marketplace checks marketplace.json: its own fields and the entry of this plugin, served from the
// repository root. A version is pinned in plugin.json only, never in both places.
func (c *checker) marketplace(plugin string, pluginHasVersion bool) {
	obj, ok := c.object(marketplaceFile)
	if !ok {
		return
	}
	if name := c.text(marketplaceFile, obj, "name", `"name"`); name != "" && !kebabRE.MatchString(name) {
		c.addf(marketplaceFile, `"name" %q is not kebab-case (lower-case letters, digits, single hyphens)`, name)
	}
	if owner, ok := obj["owner"].(map[string]any); !ok {
		c.addf(marketplaceFile, `"owner" must be an object with a "name"`)
	} else {
		c.text(marketplaceFile, owner, "name", `"owner" needs a "name": it`)
	}
	plugins, ok := obj["plugins"].([]any)
	if !ok || len(plugins) == 0 {
		c.addf(marketplaceFile, `"plugins" must be a non-empty list`)
		return
	}
	found := false
	for i, e := range plugins {
		entry, ok := e.(map[string]any)
		if !ok {
			c.addf(marketplaceFile, `"plugins" entry %d must be an object`, i)
			continue
		}
		name := c.text(marketplaceFile, entry, "name", fmt.Sprintf(`"plugins" entry %d: "name"`, i))
		src, hasSource := entry["source"]
		if !hasSource {
			c.addf(marketplaceFile, `"plugins" entry %d needs a "source"`, i)
		}
		if plugin == "" || name != plugin {
			continue
		}
		found = true
		if s, _ := src.(string); hasSource && s != "./" && s != "." {
			c.addf(marketplaceFile, `the "source" of %q must be "./": the plugin is this repository's root`, plugin)
		}
		if _, has := entry["version"]; has && pluginHasVersion {
			c.addf(marketplaceFile, `%q has a "version" here and in %s: keep it in %s only`, plugin, pluginFile, pluginFile)
		}
	}
	if plugin != "" && !found {
		c.addf(marketplaceFile, `"plugins" has no entry for the plugin %q`, plugin)
	}
}

// skill checks that the agent-jobs skill is where the plugin format looks for it, under its own name.
func (c *checker) skill() {
	fm := c.frontMatter(skillFile, "name", "description")
	if name, ok := fm["name"]; ok && name != "agent-jobs" {
		c.addf(skillFile, `front matter "name" is %q, want "agent-jobs"`, name)
	}
}

// frontMatter reads the YAML front matter of a markdown file as flat `key: value` lines and records
// a problem for a missing file, missing front matter and each missing or empty key.
func (c *checker) frontMatter(file string, keys ...string) map[string]string {
	b, err := os.ReadFile(filepath.Join(c.root, filepath.FromSlash(file)))
	if err != nil {
		c.addf(file, "cannot read: %v", errors.Unwrap(err))
		return nil
	}
	body, ok := strings.CutPrefix(string(b), "---\n")
	head, _, closed := strings.Cut(body, "\n---")
	if !ok || !closed {
		c.addf(file, "must start with front matter between --- lines")
		return nil
	}
	fm := map[string]string{}
	for _, line := range strings.Split(head, "\n") {
		if k, v, ok := strings.Cut(line, ":"); ok && !strings.HasPrefix(k, " ") {
			fm[strings.TrimSpace(k)] = strings.Trim(strings.TrimSpace(v), `"'`)
		}
	}
	for _, k := range keys {
		if fm[k] == "" {
			c.addf(file, "front matter needs a %q", k)
		}
	}
	return fm
}

// layout checks the files the format treats specially: no top-level bin/ (other hosts refuse such a
// plugin), and a hooks file, once there is one, in the shape that loads, with commands that run shipped files.
func (c *checker) layout() {
	if _, err := os.Stat(filepath.Join(c.root, "bin")); err == nil {
		c.addf("bin/", "a plugin must not have a top-level bin/ directory")
	}
	if _, err := os.Stat(filepath.Join(c.root, filepath.FromSlash(hooksFile))); err != nil {
		return
	}
	obj, ok := c.object(hooksFile)
	if !ok {
		return
	}
	events, ok := obj["hooks"].(map[string]any)
	if !ok {
		c.addf(hooksFile, `the events must sit under a top-level "hooks" object, or the file does not load`)
		return
	}
	for _, event := range sortedKeys(events) {
		groups, ok := events[event].([]any)
		if !ok {
			c.addf(hooksFile, `event %q must be a list of matcher groups`, event)
			continue
		}
		for _, g := range groups {
			group, _ := g.(map[string]any)
			hooks, _ := group["hooks"].([]any)
			for _, h := range hooks {
				c.hookCommand(event, h)
			}
		}
	}
}

// pluginRootFileRE finds the plugin files a hook command names: ${CLAUDE_PLUGIN_ROOT}/<path>.
var pluginRootFileRE = regexp.MustCompile(`\$\{CLAUDE_PLUGIN_ROOT\}/([^"'\s]+)`)

// hookCommand checks one command hook of the hooks file: it has a command, and every plugin file the
// command names is shipped. A command that points at a missing script fails at every event it serves.
func (c *checker) hookCommand(event string, v any) {
	hook, _ := v.(map[string]any)
	if t, _ := hook["type"].(string); t != "command" {
		return
	}
	cmd, _ := hook["command"].(string)
	if strings.TrimSpace(cmd) == "" {
		c.addf(hooksFile, `a %s hook of type "command" needs a "command"`, event)
		return
	}
	for _, m := range pluginRootFileRE.FindAllStringSubmatch(cmd, -1) {
		rel := m[1]
		if !inside(rel) {
			c.addf(hooksFile, `a %s hook runs %q, which must stay inside the plugin`, event, m[0])
		} else if st, err := os.Stat(filepath.Join(c.root, filepath.FromSlash(rel))); err != nil || st.IsDir() {
			c.addf(hooksFile, `a %s hook runs %s, which is not a file of the plugin`, event, rel)
		}
	}
}

// commandScripts checks that every plugin file a command file names (${CLAUDE_PLUGIN_ROOT}/<path>, which
// Claude Code fills in when it shows the command to the model) is shipped: the session would be told
// to run a script that is not there.
func (c *checker) commandScripts(file string) {
	b, err := os.ReadFile(filepath.Join(c.root, filepath.FromSlash(file)))
	if err != nil {
		return // frontMatter has said so
	}
	for _, m := range pluginRootFileRE.FindAllStringSubmatch(string(b), -1) {
		rel := strings.TrimRight(m[1], "`.,;:)")
		if !inside(rel) {
			c.addf(file, `the command names %q, which must stay inside the plugin`, m[0])
		} else if st, err := os.Stat(filepath.Join(c.root, filepath.FromSlash(rel))); err != nil || st.IsDir() {
			c.addf(file, `the command runs %s, which is not a file of the plugin`, rel)
		}
	}
}

// inside reports whether the slash-separated relative path p stays inside the plugin root.
func inside(p string) bool {
	clean := path.Clean(p)
	return !path.IsAbs(clean) && clean != ".." && !strings.HasPrefix(clean, "../")
}

func sortedKeys(m map[string]any) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}
