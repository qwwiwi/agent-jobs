package jobs

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"time"
)

// DoctorPluginName is the plugin's name in its manifest and in Claude Code's plugin ids (name@marketplace).
const DoctorPluginName = "agent-jobs"

// doctorMaxFileBytes bounds a file doctor reads (~/.claude.json grows with use).
const doctorMaxFileBytes = 64 << 20

// doctorFixTries is how often a file that changed under doctor is planned again before it is left alone.
const doctorFixTries = 3

// legacyHookSubs are the hooks of the hand-installed block, each with the names the plugin may provide
// it under (the plugin's SessionStart hook does the bind, its UserPromptSubmit hook the reminder).
var legacyHookSubs = map[string][]string{
	"bind":           {"bind", "session-start"},
	"stop":           {"stop"},
	"brief-reminder": {"brief-reminder", "prompt"},
	"merge-gate":     {"merge-gate"},
	"skills-picker":  {"skills-picker"},
}

// legacyToolPrefix is how rules and matchers name the tools of the hand-added MCP server.
const legacyToolPrefix = "mcp__agent-jobs"

// managedSettingsPath returns Claude Code's managed settings file on this system.
func managedSettingsPath() string {
	if runtime.GOOS == "darwin" {
		return "/Library/Application Support/ClaudeCode/managed-settings.json"
	}
	return "/etc/claude-code/managed-settings.json"
}

// DoctorFixEnv returns where doctor looks for this agent on this machine.
func (m *Manager) DoctorFixEnv() (DoctorFixEnv, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return DoctorFixEnv{}, err
	}
	cfg, err := ClaudeConfigDir()
	if err != nil {
		return DoctorFixEnv{}, err
	}
	env := DoctorFixEnv{
		Agent: m.Agent, Home: home, ClaudeConfigDir: cfg, ClaudeJSON: filepath.Join(home, ".claude.json"),
		OrchestratorDir: m.Config().OrchestratorDir, ManagedSettings: managedSettingsPath(),
		StateDir: m.StateDir, Launcher: filepath.Join(home, ".agent-jobs", "bin", "agent-jobs"),
		PathEnv: os.Getenv("PATH"), ProcRoot: procRoot, Now: m.Now,
		RunningJobs: func() (int, error) {
			q, err := m.Queue()
			return q.Running, err
		},
	}
	if os.Getenv("CLAUDE_CONFIG_DIR") != "" {
		env.ClaudeJSON = filepath.Join(cfg, ".claude.json")
	}
	return env, nil
}

// DoctorFix reports the double install; with fix it also removes what is provably ours.
func DoctorFix(env DoctorFixEnv, fix bool) DoctorFixReport {
	if env.Now == nil {
		env.Now = time.Now
	}
	d := &doctorRun{env: env, fix: fix, plug: provePlugin(env)}
	rep := DoctorFixReport{Files: []DoctorFile{}}
	for _, t := range d.targets() {
		if df := d.file(t); df != nil && (len(df.Entries) > 0 || df.Refused != "") {
			rep.Files = append(rep.Files, *df)
		}
	}
	// The proof is the last one made: a file that changed under doctor makes it prove again.
	rep.Plugin = d.plug.DoctorPlugin
	if d.plug.Proven {
		rep.Plugin.NotServing = d.plug.notServing(env, false)
	}
	rep.Files = append(rep.Files, d.skills()...)
	rep.Binaries = d.binaries()
	for _, f := range rep.Files {
		for _, e := range f.Entries {
			switch e.Action {
			case "remove":
				rep.Removable++
			case "removed":
				rep.Removed++
			}
		}
	}
	if fix && !d.plug.Proven {
		rep.Refused = "the agent-jobs plugin is not proven installed and enabled (" + d.plug.Reason +
			"): nothing was changed, the hand-installed entries are the only ones"
	}
	return rep
}

type doctorRun struct {
	env  DoctorFixEnv
	fix  bool
	plug pluginProof
}

// doctorTarget is a file doctor reads.
type doctorTarget struct {
	path, scope string
	// root is the directory a symlinked file must stay inside ("" = a symlink is refused).
	root string
	// kind is settings, claude.json or mcp.json.
	kind     string
	readOnly bool
}

// settingsTargets lists the settings files, the strongest first (the order Claude Code applies them in).
func (d *doctorRun) settingsTargets() []doctorTarget {
	var ts []doctorTarget
	if d.env.ManagedSettings != "" {
		ts = append(ts, doctorTarget{path: d.env.ManagedSettings, scope: "managed", kind: "settings", readOnly: true})
	}
	if o := d.env.OrchestratorDir; o != "" {
		ts = append(ts,
			doctorTarget{path: filepath.Join(o, ".claude", "settings.local.json"), scope: "local", root: filepath.Join(o, ".claude"), kind: "settings"},
			doctorTarget{path: filepath.Join(o, ".claude", "settings.json"), scope: "project", root: filepath.Join(o, ".claude"), kind: "settings"})
	}
	return append(ts, doctorTarget{path: filepath.Join(d.env.ClaudeConfigDir, "settings.json"), scope: "user", root: d.env.ClaudeConfigDir, kind: "settings"})
}

// targets lists the files in the order of the report: managed and user settings, then the
// orchestrator directory's, then the MCP configuration.
func (d *doctorRun) targets() []doctorTarget {
	s := d.settingsTargets()
	rank := map[string]int{"managed": 0, "user": 1, "project": 2, "local": 3}
	sort.SliceStable(s, func(i, j int) bool { return rank[s[i].scope] < rank[s[j].scope] })
	s = append(s, doctorTarget{path: d.env.ClaudeJSON, scope: "user", kind: "claude.json"})
	if o := d.env.OrchestratorDir; o != "" {
		s = append(s, doctorTarget{path: filepath.Join(o, ".mcp.json"), scope: "project", kind: "mcp.json"})
	}
	// With the home directory as orchestrator_dir two scopes name one file: it is read once.
	seen := map[string]bool{}
	var out []doctorTarget
	for _, t := range s {
		if p := filepath.Clean(t.path); !seen[p] {
			seen[p] = true
			out = append(out, t)
		}
	}
	return out
}

// resolve returns the file a target really is. exists is false when there is none; refuse says why the
// file may be read but not written.
func (t doctorTarget) resolve() (real, refuse string, exists bool) {
	st, err := os.Lstat(t.path)
	if err != nil {
		return "", "", false
	}
	real = t.path
	if st.Mode()&os.ModeSymlink != 0 {
		r, err := filepath.EvalSymlinks(t.path)
		if err != nil {
			return "", "", false
		}
		real = r
		if t.root == "" {
			return real, "is a symlink: doctor does not write through it", true
		}
		root, err := filepath.EvalSymlinks(t.root)
		if err != nil || !pathInside(root, real) {
			return real, "is a symlink that leaves " + t.root + ": doctor does not write through it", true
		}
	}
	return real, "", true
}

// pathInside reports whether p is strictly inside dir (both cleaned).
func pathInside(dir, p string) bool {
	rel, err := filepath.Rel(dir, p)
	return err == nil && rel != "." && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}

// readDoctorFile reads a regular file of bounded size.
func readDoctorFile(path string) ([]byte, os.FileInfo, error) {
	st, err := os.Stat(path)
	if err != nil {
		return nil, nil, err
	}
	if !st.Mode().IsRegular() {
		return nil, nil, errors.New("not a regular file")
	}
	if st.Size() > doctorMaxFileBytes {
		return nil, nil, fmt.Errorf("larger than %d bytes", doctorMaxFileBytes)
	}
	b, err := os.ReadFile(path)
	return b, st, err
}

// file reads one target, lists its entries and, with fix, removes the removable ones. nil = no such file.
func (d *doctorRun) file(t doctorTarget) *DoctorFile {
	real, refuse, exists := t.resolve()
	if !exists {
		return nil
	}
	if t.readOnly {
		refuse = "is managed: doctor only reports it"
	}
	df := &DoctorFile{Path: t.path, Scope: t.scope}
	for try := 1; ; try++ {
		if try > 1 {
			// The file changed under doctor; it may be the one that enables the plugin.
			d.plug = provePlugin(d.env)
		}
		src, st, err := readDoctorFile(real)
		if err != nil {
			df.Refused = "cannot be read (" + err.Error() + "): nothing in this file is checked or changed"
			return df
		}
		root, err := parseJSONNodes(src)
		if err != nil {
			df.Refused = err.Error() + ": nothing in this file is checked or changed"
			return df
		}
		var gone map[*jsonNode]bool
		df.Entries, gone = d.plan(t, root)
		if refuse != "" {
			for i := range df.Entries {
				if df.Entries[i].Action == "remove" {
					df.Entries[i].Action, df.Entries[i].Reason = "review", "ours, but the file "+refuse
				}
			}
			if !t.readOnly {
				df.Refused = refuse
			}
			return df
		}
		if !d.fix || len(gone) == 0 {
			return df
		}
		out := cutJSONNodes(src, root, gone)
		if check, err := parseJSONNodes(out); err != nil {
			df.Refused = "the planned change would not be valid JSON (" + err.Error() + "): nothing written"
			return df
		} else if _, again := d.plan(t, check); len(again) != 0 {
			df.Refused = "the planned change did not remove what it should: nothing written"
			return df
		}
		backup, err := writeDoctorBackup(real, src, st.Mode().Perm(), d.env.Now())
		if err != nil {
			df.Refused = "no backup could be written (" + err.Error() + "): nothing changed"
			return df
		}
		replaced, err := replaceDoctorFile(real, src, out, st.Mode().Perm())
		if err != nil {
			_ = os.Remove(backup)
			df.Refused = "could not be written (" + err.Error() + "): nothing changed"
			return df
		}
		if !replaced {
			// Someone (Claude Code) wrote the file after it was read: that content wins.
			_ = os.Remove(backup)
			if try < doctorFixTries {
				continue
			}
			df.Refused = fmt.Sprintf("changed while doctor was working (%d tries): nothing written; run doctor --fix again", doctorFixTries)
			return df
		}
		for i := range df.Entries {
			if df.Entries[i].Action == "remove" {
				df.Entries[i].Action = "removed"
			}
		}
		df.Backup, df.Changed = backup, true
		return df
	}
}

// writeDoctorBackup writes the old content next to the file, under a name with the time in it, and
// never over an existing file.
func writeDoctorBackup(path string, src []byte, mode os.FileMode, now time.Time) (string, error) {
	base := path + ".agent-jobs-backup-" + now.UTC().Format("20060102T150405Z")
	for n := 1; n < 100; n++ {
		name := base
		if n > 1 {
			name = fmt.Sprintf("%s-%d", base, n)
		}
		f, err := os.OpenFile(name, os.O_WRONLY|os.O_CREATE|os.O_EXCL, mode)
		if errors.Is(err, os.ErrExist) {
			continue
		}
		if err != nil {
			return "", err
		}
		if err := writeSyncClose(f, src, mode); err != nil {
			_ = os.Remove(name)
			return "", err
		}
		return name, nil
	}
	return "", errors.New("too many backups with this time")
}

// writeSyncClose writes b to f with the given mode (whatever the umask), syncs and closes it.
func writeSyncClose(f *os.File, b []byte, mode os.FileMode) error {
	err := f.Chmod(mode)
	if err == nil {
		_, err = f.Write(b)
	}
	if err == nil {
		err = f.Sync()
	}
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	return err
}

// replaceDoctorFile puts next in place of the file at path, atomically (a temporary file in the same
// directory, then rename) and with the same mode, but only while the file still holds old: replaced is
// false, and nothing is written, when it changed since it was read. The check and the rename are two
// system calls; a writer that lands exactly between them would be overwritten, which no file API can
// rule out without the other side's lock, so the check sits directly before the rename.
func replaceDoctorFile(path string, old, next []byte, mode os.FileMode) (replaced bool, err error) {
	f, err := os.CreateTemp(filepath.Dir(path), filepath.Base(path)+".tmp-*")
	if err != nil {
		return false, err
	}
	tmp := f.Name()
	defer func() {
		if !replaced {
			_ = os.Remove(tmp)
		}
	}()
	if err := writeSyncClose(f, next, mode); err != nil {
		return false, err
	}
	if doctorFixBeforeReplace != nil {
		doctorFixBeforeReplace(path)
	}
	cur, st, err := readDoctorFile(path)
	if err != nil || !bytes.Equal(cur, old) || st.Mode().Perm() != mode {
		return false, nil
	}
	if err := os.Rename(tmp, path); err != nil {
		return false, err
	}
	if dir, err := os.Open(filepath.Dir(path)); err == nil {
		_ = dir.Sync()
		_ = dir.Close()
	}
	return true, nil
}

// plan lists a file's entries; gone holds the nodes --fix removes (each "remove" entry, and every
// group, event list or hooks object that would be left empty).
func (d *doctorRun) plan(t doctorTarget, root *jsonNode) ([]DoctorEntry, map[*jsonNode]bool) {
	gone := map[*jsonNode]bool{}
	var entries []DoctorEntry
	switch t.kind {
	case "settings":
		entries = d.planHooks(root, gone, t.scope == "user" || t.scope == "managed")
		for _, list := range []string{"allow", "deny", "ask"} {
			for i, rule := range root.get("permissions").get(list).items() {
				if rule.kind == '"' && (rule.str == legacyToolPrefix || strings.HasPrefix(rule.str, legacyToolPrefix+"__")) {
					entries = append(entries, DoctorEntry{Where: fmt.Sprintf("permissions.%s[%d]", list, i), Kind: "tool-name", Text: rule.str,
						Action: "review", Reason: "names a tool of the hand-added MCP server; the plugin's server has another name (see /mcp), so update this rule by hand"})
				}
			}
		}
	case "claude.json":
		entries = d.planMCP(root.get("mcpServers"), "mcpServers", gone, true)
		if o := d.env.OrchestratorDir; o != "" {
			entries = append(entries, d.planMCP(root.get("projects").get(o).get("mcpServers"), "projects."+o+".mcpServers", gone, false)...)
		}
	case "mcp.json":
		entries = d.planMCP(root.get("mcpServers"), "mcpServers", gone, false)
	}
	return entries, gone
}

// planHooks walks hooks.<Event>[i].hooks[j] of a settings file.
func (d *doctorRun) planHooks(root *jsonNode, gone map[*jsonNode]bool, wide bool) []DoctorEntry {
	var entries []DoctorEntry
	hooks := root.get("hooks")
	if hooks == nil || hooks.kind != '{' {
		return nil
	}
	eventsGone := 0
	for ei, groups := range hooks.kids {
		event := hooks.keys[ei]
		groupsGone := 0
		for gi, group := range groups.items() {
			list := group.get("hooks").items()
			hooksGone, ours := 0, 0
			for hi, h := range list {
				cmd := h.get("command")
				if cmd == nil || cmd.kind != '"' || (h.get("type") != nil && h.text("type") != "command") {
					continue
				}
				var args []string
				argsNode := h.get("args")
				custom := ""
				for _, a := range argsNode.items() {
					if a.kind != '"' {
						custom = "has an argument that is not a string"
					}
					args = append(args, a.str)
				}
				c := classifyCommand(d.env, cmd.str, args, argsNode != nil, "hook")
				if c.class == classUnrelated {
					continue
				}
				switch m := group.get("matcher"); {
				case custom != "":
				case h.get("if") != nil:
					custom = "has a condition (if) of its own"
				case !legacyMatcher(c.sub, m):
					custom = "sits under a matcher that is not the one of the guide"
				}
				e := DoctorEntry{Where: fmt.Sprintf("hooks.%s[%d].hooks[%d]", event, gi, hi), Kind: "hook",
					Text: strings.TrimSpace(cmd.str + " " + strings.Join(args, " ")), Action: "review", Reason: c.reason}
				if c.class == classOurs {
					ours++
					if e.Action, e.Reason = d.decideHook(event, c, wide); custom != "" {
						e.Action, e.Reason = "review", custom+", so it is not provably the hand-installed block: check it by hand"
					}
					if e.Action == "remove" {
						gone[h] = true
						hooksGone++
					}
				}
				entries = append(entries, e)
			}
			// A matcher that serves only our own hooks goes or stays with them; one that also serves
			// someone else's hook needs a human.
			if m := group.text("matcher"); strings.Contains(m, legacyToolPrefix+"__") && ours < len(list) {
				entries = append(entries, DoctorEntry{Where: fmt.Sprintf("hooks.%s[%d].matcher", event, gi), Kind: "tool-name", Text: m,
					Action: "review", Reason: "matches tools of the hand-added MCP server; the plugin's server has another name (see /mcp), so update this matcher by hand"})
			}
			if len(list) > 0 && hooksGone == len(list) {
				gone[group] = true
				groupsGone++
			}
		}
		if n := len(groups.items()); n > 0 && groupsGone == n {
			gone[groups] = true
			eventsGone++
		}
	}
	if len(hooks.kids) > 0 && eventsGone == len(hooks.kids) {
		gone[hooks] = true
	}
	return entries
}

// decideHook says what happens to a hook that is provably ours.
func (d *doctorRun) decideHook(event string, c commandClass, wide bool) (action, reason string) {
	switch {
	case c.agent != "" && c.agent != d.env.Agent:
		return "keep", "belongs to agent " + c.agent + ", not " + d.env.Agent
	case !d.plug.Proven:
		return "keep", "the plugin is not proven installed and enabled, so this is the only copy"
	case wide && !d.plug.userWide:
		return "keep", onlyHereReason
	}
	provided := ""
	for _, sub := range legacyHookSubs[c.sub] {
		if d.plug.hooks[event][sub] {
			provided = sub
		}
	}
	switch {
	case provided == "" && d.plug.foreign[event]:
		return "keep", "the installed plugin's " + event + " hooks are in a form doctor does not know, so it is not proven that they serve agent " +
			d.env.Agent + ": left alone (update agent-jobs, or remove this entry by hand once the plugin's hook works)"
	case provided == "":
		return "keep", "the installed plugin has no " + event + " hook for it, so this is the only copy"
	}
	// "The plugin provides it" means: it serves this same agent on this machine now.
	if why := d.plug.notServing(d.env, wide); why != "" {
		return "keep", why
	}
	if why := d.plug.switchedOff(c.sub); why != "" {
		return "keep", why
	}
	reason = fmt.Sprintf("the plugin provides it (%s: hook %s)", event, provided)
	if c.sub == "merge-gate" {
		reason += "; mind the difference: when the plugin's gate cannot check a merge, the merge runs with a warning, where this hand-installed gate blocked it"
	}
	return "remove", reason
}

// onlyHereReason keeps an entry that serves every directory while the plugin serves one.
const onlyHereReason = "the plugin is installed and enabled only for the orchestrator directory, and this entry serves every directory"

// legacyMatcher reports whether a hook group's matcher is the one the guide gave for that hook: none for
// the session hooks, Bash for the merge gate, the two MCP tools for the skills picker.
func legacyMatcher(sub string, matcher *jsonNode) bool {
	m := ""
	if matcher != nil {
		if matcher.kind != '"' {
			return false
		}
		m = matcher.str
	}
	switch sub {
	case "merge-gate":
		return m == "Bash"
	case "skills-picker":
		for _, alt := range strings.Split(m, "|") {
			if !strings.HasPrefix(alt, "mcp__") || (!strings.HasSuffix(alt, "__milestone_create") && !strings.HasSuffix(alt, "__job_start")) {
				return false
			}
		}
		return true
	}
	return m == "" || m == "*"
}

// planMCP walks the entries of an mcpServers object; wide says the entries serve every directory.
func (d *doctorRun) planMCP(servers *jsonNode, where string, gone map[*jsonNode]bool, wide bool) []DoctorEntry {
	var entries []DoctorEntry
	if servers == nil || servers.kind != '{' {
		return nil
	}
	for i, s := range servers.kids {
		cmd := s.get("command")
		if cmd == nil || cmd.kind != '"' {
			continue
		}
		var args []string
		badArgs := false
		for _, a := range s.get("args").items() {
			badArgs = badArgs || a.kind != '"'
			args = append(args, a.str)
		}
		c := classifyCommand(d.env, cmd.str, args, true, "mcp")
		if c.class == classUnrelated {
			continue
		}
		e := DoctorEntry{Where: where + "." + servers.keys[i], Kind: "mcp", Text: strings.TrimSpace(cmd.str + " " + strings.Join(args, " ")),
			Action: "review", Reason: c.reason}
		if c.class == classOurs {
			var other []string
			if env := s.get("env"); env != nil {
				for j, k := range env.keys {
					switch {
					case k != "AGENT_JOBS_AGENT":
						other = append(other, k)
					case c.agent == "":
						c.agent = env.kids[j].str
					}
				}
			}
			switch {
			case badArgs:
				e.Reason = "has an argument that is not a string: check it by hand"
			case len(other) > 0:
				e.Reason = "sets environment variables (" + strings.Join(other, ", ") + "), so it may serve another setup: check it by hand"
			case c.role != "" && c.role != "orchestrator":
				e.Action, e.Reason = "keep", "not the orchestrator's server (role "+c.role+")"
			case c.agent != "" && c.agent != d.env.Agent:
				e.Action, e.Reason = "keep", "belongs to agent "+c.agent+", not "+d.env.Agent
			case !d.plug.Proven:
				e.Action, e.Reason = "keep", "the plugin is not proven installed and enabled, so this is the only copy"
			case wide && !d.plug.userWide:
				e.Action, e.Reason = "keep", onlyHereReason
			case !d.plug.mcp:
				e.Action, e.Reason = "keep", "the installed plugin declares no MCP server, so this is the only copy"
			case !d.plug.mcpShipped:
				e.Action, e.Reason = "keep", "the installed plugin starts its MCP server in a form doctor does not know, so it is not proven that it serves agent "+
					d.env.Agent+": left alone"
			case d.plug.notServing(d.env, wide) != "":
				e.Action, e.Reason = "keep", d.plug.notServing(d.env, wide)
			default:
				e.Action, e.Reason = "remove", "the plugin starts the same MCP server"
				gone[s] = true
			}
		}
		entries = append(entries, e)
	}
	return entries
}

// skills lists a hand-copied agent-jobs skill next to the plugin's (report only: doctor removes
// entries of files, not directories).
func (d *doctorRun) skills() []DoctorFile {
	if !d.plug.Proven || !d.plug.skill {
		return nil
	}
	dirs := []string{filepath.Join(d.env.ClaudeConfigDir, "skills")}
	if o := d.env.OrchestratorDir; o != "" {
		dirs = append(dirs, filepath.Join(o, ".claude", "skills"))
	}
	var out []DoctorFile
	for _, dir := range dirs {
		p := filepath.Join(dir, DoctorPluginName, "SKILL.md")
		if _, err := os.Stat(p); err != nil {
			continue
		}
		out = append(out, DoctorFile{Path: p, Scope: "skill", Entries: []DoctorEntry{{Where: "SKILL.md", Kind: "skill", Text: filepath.Dir(p),
			Action: "review", Reason: "the plugin brings the same skill; remove this directory by hand when you no longer need your copy"}}})
	}
	return out
}
