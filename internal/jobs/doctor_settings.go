package jobs

import "time"

// doctor --fix (#238): a user who installed agent-jobs by hand and now has the plugin as well runs the
// hooks, the MCP server and the skill twice. DoctorFix finds the hand-installed copies in Claude Code's
// own files and, with fix, removes the ones that are provably ours and that the plugin now provides.

// DoctorFixEnv is where DoctorFix looks; Manager.DoctorFixEnv fills it for the real home.
type DoctorFixEnv struct {
	// Agent is the agent whose hand-installed entries are meant (`--agent` of the hook commands).
	Agent string
	// Home is the user's home (for ~ and $HOME in a hook command).
	Home string
	// ClaudeConfigDir is Claude Code's config directory (~/.claude) and ClaudeJSON its ~/.claude.json.
	ClaudeConfigDir, ClaudeJSON string
	// OrchestratorDir is config orchestrator_dir ("" = unset: project and local scope are not read).
	OrchestratorDir string
	// ManagedSettings is the managed settings file ("" = none): read, never written.
	ManagedSettings string
	// StateDir is the agent's state directory (daemon.json) and Launcher the stable launcher path.
	StateDir, Launcher string
	// PathEnv is the PATH a bare command name is looked up in.
	PathEnv string
	// ProcRoot is /proc.
	ProcRoot string
	// RunningJobs counts the agent's running jobs.
	RunningJobs func() (int, error)
	// Now is the clock (backup names).
	Now func() time.Time
}

// DoctorFixReport is what doctor found and, with --fix, did.
type DoctorFixReport struct {
	Plugin DoctorPlugin `json:"plugin"`
	// Files are the files with at least one entry, or that could not be read.
	Files    []DoctorFile   `json:"files"`
	Binaries DoctorBinaries `json:"old_binaries"`
	// Removable counts the entries --fix would remove; Removed the ones this run removed.
	Removable int `json:"removable"`
	Removed   int `json:"removed"`
	// Refused says why --fix changed nothing at all ("" otherwise).
	Refused string `json:"refused,omitempty"`
}

// DoctorPlugin is the proof, from Claude Code's own files, that the plugin is installed and enabled.
type DoctorPlugin struct {
	Proven      bool   `json:"proven"`
	ID          string `json:"id,omitempty"`
	Version     string `json:"version,omitempty"`
	InstallPath string `json:"install_path,omitempty"`
	// EnabledIn is the settings file whose enabledPlugins decides.
	EnabledIn string `json:"enabled_in,omitempty"`
	// Reason says what could not be proven.
	Reason string `json:"reason,omitempty"`
	// NotServing says why the proven plugin cannot serve this agent in a session here ("" = it can):
	// no launcher, or another agent or none picked. The hand-installed entries stay while it is set.
	NotServing string `json:"not_serving,omitempty"`
}

// DoctorFile is one file doctor read.
type DoctorFile struct {
	Path string `json:"path"`
	// Scope is user, project, local, managed, or skill.
	Scope   string        `json:"scope"`
	Entries []DoctorEntry `json:"entries"`
	// Refused says why this file is not fixed (invalid JSON, a symlink out of the config directory, …).
	Refused string `json:"refused,omitempty"`
	// Backup is the copy of the file as it was, written before the change.
	Backup  string `json:"backup,omitempty"`
	Changed bool   `json:"changed,omitempty"`
}

// DoctorEntry is one entry of a file.
type DoctorEntry struct {
	// Where is the entry's place in the file, e.g. hooks.Stop[0].hooks[1].
	Where string `json:"where"`
	// Kind is hook, mcp, tool-name or skill.
	Kind string `json:"kind"`
	// Text is the command (or the rule, or the matcher).
	Text string `json:"text"`
	// Action is remove (--fix would remove it), removed, review (not provably ours: look by hand) or
	// keep (ours, and it has to stay).
	Action string `json:"action"`
	Reason string `json:"reason"`
}

// DoctorBinaries are the versions in the plugin's data directory.
type DoctorBinaries struct {
	Dir    string `json:"dir,omitempty"`
	Active string `json:"active,omitempty"`
	// Removable are the old versions --fix would remove, Removed the ones it removed, Kept the ones
	// that stay; Note says why.
	Removable []string `json:"removable,omitempty"`
	Removed   []string `json:"removed,omitempty"`
	Kept      []string `json:"kept,omitempty"`
	Note      string   `json:"note,omitempty"`
}

// doctorFixBeforeReplace, when set (tests), runs right before a fixed file replaces the old one.
var doctorFixBeforeReplace func(path string)
