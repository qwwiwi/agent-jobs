package jobs

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
)

// What doctor --fix has to prove before it removes anything: that a command is the agent-jobs binary
// itself (classifyCommand), and that the agent-jobs plugin is installed and enabled (provePlugin).

const (
	classUnrelated = iota
	classReview
	classOurs
)

// commandClass is what a hook's or an MCP server's command is to us.
type commandClass struct {
	class  int
	reason string
	// sub is the hook (form "hook"); agent and role are the --agent and --role values ("" = not given).
	sub, agent, role string
}

// classifyCommand decides whether a command is a plain call of the agent-jobs binary: `<agent-jobs>
// hook <sub> [--agent A]` (form "hook") or `<agent-jobs> mcp [--role R] [--agent A]` (form "mcp").
// Ours means exactly that and nothing more; anything else that involves agent-jobs is for review.
// exec says the command is run without a shell (command plus args).
func classifyCommand(env DoctorFixEnv, command string, args []string, exec bool, form string) commandClass {
	mentions := strings.Contains(command, DoctorPluginName) || strings.Contains(strings.Join(args, " "), DoctorPluginName)
	review := func(reason string) commandClass { return commandClass{class: classReview, reason: reason} }
	words := append([]string{expandHome(command, env.Home)}, args...)
	if !exec {
		var plain bool
		if words, plain = shellWords(command, env.Home); !plain {
			if mentions {
				return review("a shell line with more in it than one plain agent-jobs command: check it by hand")
			}
			return commandClass{}
		}
	}
	if len(words) == 0 {
		return commandClass{}
	}
	isForm := len(words) >= 2 && words[1] == form
	if form == "hook" {
		isForm = isForm && len(words) >= 3 && legacyHookSubs[words[2]] != nil
	}
	if !isForm {
		if wrapsAgentJobs(env, words[0]) {
			return review("a wrapper script around agent-jobs: check it by hand")
		}
		if mentions {
			return review("mentions agent-jobs but is not a plain `agent-jobs " + form + " …` command: check it by hand")
		}
		return commandClass{}
	}
	if why := notAgentJobsBinary(env, words[0]); why != "" {
		if mentions || wrapsAgentJobs(env, words[0]) {
			return review(why + ": check it by hand")
		}
		return commandClass{}
	}
	c := commandClass{class: classOurs}
	rest := words[2:]
	if form == "hook" {
		c.sub, rest = words[2], words[3:]
	}
	for i := 0; i < len(rest); i++ {
		name, val, hasVal := strings.Cut(strings.TrimLeft(rest[i], "-"), "=")
		if !strings.HasPrefix(rest[i], "-") || (name != "agent" && (form != "mcp" || name != "role")) {
			return review("has arguments doctor does not know (" + rest[i] + "): check it by hand")
		}
		if !hasVal {
			if i++; i >= len(rest) {
				return review("--" + name + " has no value: check it by hand")
			}
			val = rest[i]
		}
		if name == "agent" {
			c.agent = val
		} else {
			c.role = val
		}
	}
	return c
}

// expandHome replaces a leading ~/, $HOME/ or ${HOME}/ with the home directory.
func expandHome(word, home string) string {
	for _, p := range []string{"~/", "$HOME/", "${HOME}/"} {
		if strings.HasPrefix(word, p) {
			return filepath.Join(home, word[len(p):])
		}
	}
	return word
}

// shellWords splits a shell command line that is one plain command: words, single and double quotes, and
// the home directory at the start of a word. plain is false for anything else a shell treats specially
// (operators, redirections, substitutions, globs, other variables, escapes).
func shellWords(line, home string) (words []string, plain bool) {
	var cur strings.Builder
	inWord := false
	quote := byte(0)
	for i := 0; i < len(line); i++ {
		ch := line[i]
		switch {
		case quote == '\'':
			if ch == '\'' {
				quote = 0
			} else {
				cur.WriteByte(ch)
			}
		case ch == '$' && cur.Len() == 0:
			v := ""
			for _, name := range []string{"$HOME", "${HOME}"} {
				if strings.HasPrefix(line[i:], name+"/") {
					v = name
				}
			}
			// Outside quotes the shell splits and expands the value of $HOME.
			if v == "" || (quote == 0 && strings.ContainsAny(home, " \t\n*?[")) {
				return nil, false
			}
			cur.WriteString(home)
			inWord = true
			i += len(v) - 1
		case quote == '"':
			switch ch {
			case '"':
				quote = 0
			case '$', '`', '\\':
				return nil, false
			default:
				cur.WriteByte(ch)
			}
		case ch == '\'' || ch == '"':
			quote, inWord = ch, true
		case ch == ' ' || ch == '\t':
			if inWord {
				words = append(words, cur.String())
				cur.Reset()
				inWord = false
			}
		case ch == '~' && !inWord:
			if !strings.HasPrefix(line[i:], "~/") {
				return nil, false
			}
			cur.WriteString(home)
			inWord = true
		case strings.IndexByte(";&|<>()`\\*?[]{}#!$~\n\r", ch) >= 0:
			return nil, false
		default:
			cur.WriteByte(ch)
			inWord = true
		}
	}
	if quote != 0 {
		return nil, false
	}
	if inWord {
		words = append(words, cur.String())
	}
	return words, true
}

// findCommand returns the file a command word names: an absolute path as it is, a bare name through
// PATH. "" when there is none (a relative path is never looked up: it depends on the session's cwd).
func findCommand(env DoctorFixEnv, word string) string {
	if strings.ContainsRune(word, '/') {
		if !filepath.IsAbs(word) {
			return ""
		}
		if st, err := os.Stat(word); err == nil && st.Mode().IsRegular() {
			return word
		}
		return ""
	}
	for _, dir := range filepath.SplitList(env.PathEnv) {
		if !filepath.IsAbs(dir) {
			continue
		}
		p := filepath.Join(dir, word)
		if st, err := os.Stat(p); err == nil && st.Mode().IsRegular() && st.Mode().Perm()&0o111 != 0 {
			return p
		}
	}
	return ""
}

// fileHead reads up to n bytes from the start of a file.
func fileHead(path string, n int) []byte {
	f, err := os.Open(path)
	if err != nil {
		return nil
	}
	defer f.Close()
	b := make([]byte, n)
	got, _ := f.Read(b)
	return b[:got]
}

// nativeMagics start an ELF or a Mach-O executable.
var nativeMagics = [][]byte{
	{0x7f, 'E', 'L', 'F'}, {0xfe, 0xed, 0xfa, 0xce}, {0xfe, 0xed, 0xfa, 0xcf},
	{0xce, 0xfa, 0xed, 0xfe}, {0xcf, 0xfa, 0xed, 0xfe}, {0xca, 0xfe, 0xba, 0xbe},
}

// isNativeBinary reports whether the file starts like a compiled executable (not a script).
func isNativeBinary(path string) bool {
	head := fileHead(path, 4)
	for _, m := range nativeMagics {
		if bytes.Equal(head, m) {
			return true
		}
	}
	return false
}

// versionedName is the binary's name with a version after it.
var versionedName = regexp.MustCompile(`^agent-jobs-v?[0-9]`)

// notAgentJobsBinary returns "" when word resolves to the agent-jobs binary itself: a native executable
// whose real name (symlinks followed, so the launcher counts) is agent-jobs or agent-jobs-<version>.
// Otherwise it says what is in the way. Nothing is executed.
func notAgentJobsBinary(env DoctorFixEnv, word string) string {
	p := findCommand(env, word)
	if p == "" {
		return "the command " + word + " cannot be found from here, so it is not proven to be agent-jobs"
	}
	real, err := filepath.EvalSymlinks(p)
	if err != nil {
		return "the command " + word + " cannot be resolved"
	}
	// agent-jobs, agent-jobs-<version>, or any agent-jobs-* the plugin installed in its data directory;
	// not another program whose name merely starts the same.
	base := filepath.Base(real)
	inData := strings.HasPrefix(base, DoctorPluginName+"-") && filepath.Base(filepath.Dir(real)) == "bin" &&
		pathInside(filepath.Join(env.ClaudeConfigDir, "plugins", "data"), real)
	if base != DoctorPluginName && !versionedName.MatchString(base) && !inData {
		return "the command resolves to " + real + ", which is not agent-jobs"
	}
	if !isNativeBinary(real) {
		return real + " is a script, not the agent-jobs binary (a hand-made wrapper?)"
	}
	return ""
}

// wrapsAgentJobs reports whether word is a script that mentions agent-jobs.
func wrapsAgentJobs(env DoctorFixEnv, word string) bool {
	p := findCommand(env, word)
	if p == "" {
		return false
	}
	head := fileHead(p, 256<<10)
	return bytes.HasPrefix(head, []byte("#!")) && bytes.Contains(head, []byte(DoctorPluginName))
}

// pluginProof is the proof and what the installed plugin provides.
type pluginProof struct {
	DoctorPlugin
	// hooks is event → the plugin-hook.sh events the plugin's hooks.json runs there (the form the plugin
	// ships: `sh ".../scripts/plugin-hook.sh" <event>`). foreign holds the events with a command hook in
	// any other form: that hook may exist, but which agent it serves is not known.
	hooks   map[string]map[string]bool
	foreign map[string]bool
	// mcp: the plugin declares an MCP server; mcpShipped: it is started by scripts/plugin-mcp.sh.
	mcp, mcpShipped, skill bool
	// layers are the settings files that apply, the strongest first.
	layers []settingsLayer
	// userInstall: one of the installs is the user's own (not a project's). userWide: that, and the
	// user's (or the managed) settings enable the plugin, so it serves every directory.
	userInstall, userWide bool
}

// provePlugin proves from Claude Code's own files that the agent-jobs plugin is installed for this
// user (or for the orchestrator directory) and enabled, and reads what it provides. Every doubt (a file
// that cannot be read, a key that is absent) counts as not proven.
func provePlugin(env DoctorFixEnv) pluginProof {
	no := func(format string, a ...any) pluginProof {
		return pluginProof{DoctorPlugin: DoctorPlugin{Reason: fmt.Sprintf(format, a...)}}
	}
	instFile := filepath.Join(env.ClaudeConfigDir, "plugins", "installed_plugins.json")
	b, _, err := readDoctorFile(instFile)
	if err != nil {
		return no("%s cannot be read", instFile)
	}
	var inst struct {
		Plugins map[string]json.RawMessage `json:"plugins"`
	}
	if err := json.Unmarshal(b, &inst); err != nil {
		return no("%s is not valid JSON", instFile)
	}
	var ids []string
	for id := range inst.Plugins {
		if strings.HasPrefix(id, DoctorPluginName+"@") {
			ids = append(ids, id)
		}
	}
	sort.Strings(ids)
	if len(ids) == 0 {
		return no("%s has no %s plugin", instFile, DoctorPluginName)
	}
	// enabledPlugins of every settings file, the strongest first.
	var layers []settingsLayer
	for _, t := range (&doctorRun{env: env}).settingsTargets() {
		b, _, err := readDoctorFile(t.path)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		var s struct {
			EnabledPlugins map[string]json.RawMessage `json:"enabledPlugins"`
			Env            map[string]json.RawMessage `json:"env"`
			PluginConfigs  map[string]struct {
				Options map[string]json.RawMessage `json:"options"`
			} `json:"pluginConfigs"`
		}
		if err == nil {
			err = json.Unmarshal(b, &s)
		}
		if err != nil {
			return no("%s cannot be read as JSON, so whether the plugin is enabled is not known", t.path)
		}
		l := settingsLayer{path: t.path, scope: t.scope, enabled: s.EnabledPlugins, options: map[string]map[string]json.RawMessage{}}
		if raw, ok := s.Env["AGENT_JOBS_AGENT"]; ok {
			// A value that is not a string is kept as its JSON text: it names no agent of ours.
			if l.agentSet = true; json.Unmarshal(raw, &l.agent) != nil {
				l.agent = string(raw)
			}
		}
		for id, c := range s.PluginConfigs {
			l.options[id] = c.Options
		}
		layers = append(layers, l)
	}
	var last pluginProof
	for _, id := range ids {
		p := pluginProof{DoctorPlugin: DoctorPlugin{ID: id}}
		state, userState := "", ""
		for _, l := range layers {
			v, ok := l.enabled[id]
			if !ok {
				continue
			}
			if p.EnabledIn == "" {
				p.EnabledIn, state = l.path, strings.TrimSpace(string(v))
			}
			if userState == "" && (l.scope == "managed" || l.scope == "user") {
				userState = strings.TrimSpace(string(v))
			}
		}
		switch {
		case p.EnabledIn == "":
			p.Reason = "no settings file has " + id + " in enabledPlugins"
		case state != "true":
			p.Reason = id + " is not enabled in " + p.EnabledIn
		default:
			p.Reason = p.readInstalls(env, inst.Plugins[id])
		}
		if p.Reason == "" {
			p.Proven, p.userWide, p.layers = true, p.userInstall && userState == "true", layers
			return p
		}
		last = p
	}
	return last
}

// readInstalls checks the plugin's installs that apply here and collects what all of them provide.
// It returns what is wrong ("" = fine).
func (p *pluginProof) readInstalls(env DoctorFixEnv, raw json.RawMessage) string {
	type install struct {
		Scope       string `json:"scope"`
		InstallPath string `json:"installPath"`
		Version     string `json:"version"`
		ProjectPath string `json:"projectPath"`
	}
	var list []install
	if json.Unmarshal(raw, &list) != nil {
		var one install
		if err := json.Unmarshal(raw, &one); err != nil {
			return "its entry in installed_plugins.json cannot be read"
		}
		list = []install{one}
	}
	n := 0
	for _, in := range list {
		if in.Scope != "user" && in.Scope != "" && (env.OrchestratorDir == "" || filepath.Clean(in.ProjectPath) != filepath.Clean(env.OrchestratorDir)) {
			continue
		}
		if !filepath.IsAbs(in.InstallPath) {
			return "its install path is not absolute"
		}
		p.userInstall = p.userInstall || in.Scope == "user" || in.Scope == ""
		b, _, err := readDoctorFile(filepath.Join(in.InstallPath, ".claude-plugin", "plugin.json"))
		if err != nil {
			return "the plugin's files are not at " + in.InstallPath
		}
		var man struct {
			Name       string          `json:"name"`
			Hooks      json.RawMessage `json:"hooks"`
			MCPServers json.RawMessage `json:"mcpServers"`
		}
		if err := json.Unmarshal(b, &man); err != nil || man.Name != DoctorPluginName {
			return "the manifest at " + in.InstallPath + " is not the " + DoctorPluginName + " plugin's"
		}
		hooks, foreign := map[string]map[string]bool{}, map[string]bool{}
		if b, _, err := readDoctorFile(filepath.Join(in.InstallPath, "hooks", "hooks.json")); err == nil {
			addPluginHooks(hooks, foreign, b)
		}
		var rel string
		if json.Unmarshal(man.Hooks, &rel) == nil && rel != "" {
			if f := filepath.Join(in.InstallPath, rel); pathInside(in.InstallPath, f) {
				if b, _, err := readDoctorFile(f); err == nil {
					addPluginHooks(hooks, foreign, b)
				}
			}
		} else if len(man.Hooks) > 0 {
			addPluginHooks(hooks, foreign, man.Hooks)
		}
		servers := bytes.TrimSpace(man.MCPServers)
		mcp := len(servers) > 0 && string(servers) != "null" && string(servers) != "{}"
		mcpShipped := mcp && bytes.Contains(servers, []byte(pluginMCPScript))
		if b, _, err := readDoctorFile(filepath.Join(in.InstallPath, ".mcp.json")); err == nil {
			mcp, mcpShipped = true, mcpShipped || bytes.Contains(b, []byte(pluginMCPScript))
		} else if !errors.Is(err, os.ErrNotExist) {
			mcp = true
		}
		_, err = os.Stat(filepath.Join(in.InstallPath, "skills", DoctorPluginName, "SKILL.md"))
		skill := err == nil
		if n == 0 {
			p.InstallPath, p.Version, p.hooks, p.foreign, p.mcp, p.mcpShipped, p.skill = in.InstallPath, in.Version, hooks, foreign, mcp, mcpShipped, skill
		} else {
			for event := range foreign {
				p.foreign[event] = true
			}
			// More than one install applies: only what every one of them provides counts.
			for event, subs := range p.hooks {
				for sub := range subs {
					if !hooks[event][sub] {
						delete(subs, sub)
					}
				}
			}
			p.mcp, p.mcpShipped, p.skill = p.mcp && mcp, p.mcpShipped && mcpShipped, p.skill && skill
		}
		n++
	}
	if n == 0 {
		return "it is installed for another project, not for this user or the orchestrator directory"
	}
	return ""
}

// pluginMCPScript is the launcher of the plugin's MCP server, as plugin.json names it.
const pluginMCPScript = "scripts/plugin-mcp.sh"

// rePluginHookScript finds the event in a hook command of the form the plugin ships:
// sh "${CLAUDE_PLUGIN_ROOT}/scripts/plugin-hook.sh" <event> || true
var rePluginHookScript = regexp.MustCompile(`/scripts/plugin-hook\.sh["']?\s+([a-z][a-z-]*)(\s|$)`)

// settingsLayer is what one settings file says about the plugin.
type settingsLayer struct {
	path, scope string
	enabled     map[string]json.RawMessage
	// agent is env.AGENT_JOBS_AGENT of the file (agentSet: the key is there).
	agent    string
	agentSet bool
	// options is pluginConfigs.<plugin id>.options: the switches of the plugin's hooks.
	options map[string]map[string]json.RawMessage
}

// pluginSwitches are the switches (userConfig of plugin.json) a hand-installed hook depends on in the
// plugin: its own, and for the reminders and the owner-waits hold also the one of the bind hook, which
// records the session they work in.
var pluginSwitches = map[string][]string{
	"bind":           {"hook_bind"},
	"stop":           {"hook_bind", "hook_owner_waits"},
	"brief-reminder": {"hook_bind", "hook_reminders"},
	"merge-gate":     {"hook_merge_gate"},
	"skills-picker":  {"hook_skills_picker"},
}

// switchedOff returns why the plugin does not run the hook sub ("" = every switch it needs is on). A
// switch is off when any settings file that applies turns it off, read as scripts/plugin-hook.sh reads
// it (false, 0, off, no); unset or anything else is the default, on.
func (p *pluginProof) switchedOff(sub string) string {
	for _, name := range pluginSwitches[sub] {
		for _, l := range p.layers {
			raw, ok := l.options[p.ID][name]
			if !ok {
				continue
			}
			switch strings.ToLower(strings.Trim(strings.TrimSpace(string(raw)), `"`)) {
			case "false", "0", "off", "no":
				return fmt.Sprintf("the plugin's hook for it is switched off (%s in %s), so this is the only copy: switch it on in the plugin's options (/plugin), then run doctor again",
					name, l.path)
			}
		}
	}
	return ""
}

// notServing returns why the plugin's hooks and MCP server do not serve env.Agent in a session ("" =
// they do), by the rules of scripts/plugin-hook.sh and scripts/plugin-mcp.sh: the launcher must be an
// executable file, and the agent is AGENT_JOBS_AGENT when the session has it (the env block of the
// settings), else the only agent with an orchestrator.md. wide asks for an entry that serves every
// directory: then the settings of the orchestrator directory alone are not enough.
func (p *pluginProof) notServing(env DoctorFixEnv, wide bool) string {
	if st, err := os.Stat(env.Launcher); env.Launcher == "" || err != nil || !st.Mode().IsRegular() || st.Mode().Perm()&0o111 == 0 {
		return fmt.Sprintf("the plugin's program is not at %s (or cannot be run), so the plugin serves nothing yet: run /agent-jobs:setup "+
			"in a session (or start a new session and let the plugin fetch it), then run doctor again", env.Launcher)
	}
	setAgent := fmt.Sprintf(`set "env": {"AGENT_JOBS_AGENT": %q} in %s, then run doctor again`, env.Agent, filepath.Join(env.ClaudeConfigDir, "settings.json"))
	check := func(layers []settingsLayer, where string) string {
		for _, l := range layers {
			if !l.agentSet {
				continue
			}
			if l.agent == env.Agent {
				return ""
			}
			return fmt.Sprintf("the plugin serves agent %s%s, not %s (AGENT_JOBS_AGENT in %s)", Printable(l.agent, 64), where, env.Agent, l.path)
		}
		var names []string
		found, _ := filepath.Glob(filepath.Join(filepath.Dir(env.StateDir), "*", "orchestrator.md"))
		for _, f := range found {
			if st, err := os.Stat(f); err == nil && st.Mode().IsRegular() {
				names = append(names, filepath.Base(filepath.Dir(f)))
			}
		}
		switch {
		case len(names) == 1 && names[0] == env.Agent:
			return ""
		case len(names) == 0:
			return fmt.Sprintf("the plugin finds no agent on this machine (no orchestrator.md under %s), so it serves none: run `agent-jobs setup --agent %s`, then run doctor again",
				filepath.Dir(env.StateDir), env.Agent)
		case len(names) == 1:
			return fmt.Sprintf("the plugin serves agent %s, the only one with an orchestrator.md, not %s: run `agent-jobs setup --agent %s` and %s",
				Printable(names[0], 64), env.Agent, env.Agent, setAgent)
		}
		return fmt.Sprintf("there are %d agents here (%s) and no settings file sets AGENT_JOBS_AGENT%s, so the plugin serves none of them in a session: %s",
			len(names), Printable(strings.Join(names, ", "), 200), where, setAgent)
	}
	if why := check(p.layers, ""); why != "" || !wide {
		return why
	}
	var user []settingsLayer
	for _, l := range p.layers {
		if l.scope == "managed" || l.scope == "user" {
			user = append(user, l)
		}
	}
	return check(user, " outside the orchestrator directory")
}

// addPluginHooks reads a plugin hook configuration ({"hooks": {Event: [groups]}}, or the event map
// itself). A command hook in the shipped form adds its plugin-hook.sh event to into; a command hook in
// any other form marks its event in foreign.
func addPluginHooks(into map[string]map[string]bool, foreign map[string]bool, b []byte) {
	type group struct {
		Hooks []struct {
			Type    string   `json:"type"`
			Command string   `json:"command"`
			Args    []string `json:"args"`
		} `json:"hooks"`
	}
	var wrapped struct {
		Hooks map[string][]group `json:"hooks"`
	}
	events := map[string][]group{}
	if err := json.Unmarshal(b, &wrapped); err == nil && len(wrapped.Hooks) > 0 {
		events = wrapped.Hooks
	} else if err := json.Unmarshal(b, &events); err != nil {
		return
	}
	for event, groups := range events {
		for _, g := range groups {
			for _, h := range g.Hooks {
				if h.Type != "" && h.Type != "command" {
					continue
				}
				m := rePluginHookScript.FindStringSubmatch(strings.Join(append([]string{h.Command}, h.Args...), " "))
				if m == nil {
					foreign[event] = true
					continue
				}
				if into[event] == nil {
					into[event] = map[string]bool{}
				}
				into[event][m[1]] = true
			}
		}
	}
}
