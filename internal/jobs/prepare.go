package jobs

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	agentjobs "github.com/qwwiwi/agent-jobs/assets"
	"github.com/qwwiwi/agent-jobs/internal/checklist"
	"github.com/qwwiwi/agent-jobs/internal/guard"
	"github.com/qwwiwi/agent-jobs/internal/store"
	"golang.org/x/sys/unix"
)

// denyRules is «Ничего наружу»: deny rules hold even under bypassPermissions.
var denyRules = []string{
	"Bash(git push:*)",
	"Bash(git tag:*)",
	"Bash(gh release:*)",
	"Bash(gh api:*)",
	"Bash(gh pr create:*)",
	"Bash(gh pr new:*)",
	"Bash(gh pr comment:*)",
	"Bash(gh pr edit:*)",
	"Bash(gh pr merge:*)",
	"Bash(gh pr review:*)",
	"Bash(gh issue create:*)",
	"Bash(gh issue new:*)",
	"Bash(gh issue comment:*)",
	"Bash(gh issue edit:*)",
	// close/reopen take --comment / -c: a job may not publish comments in any form.
	"Bash(gh pr close:*)",
	"Bash(gh pr reopen:*)",
	"Bash(gh issue close:*)",
	"Bash(gh issue reopen:*)",
	"Bash(gh gist create:*)",
	"Bash(gh gist new:*)",
	"Bash(gh gist edit:*)",
	// Attached / string forms the guard rejects as unverifiable (`git -cuser.name=x`, `env -S '…'`).
	"Bash(git -c*)",
	"Bash(git --config-env*)",
	"Bash(git --exec-path*)",
	"Bash(env -S*)",
	"Bash(env --split-string*)",
	// Prefix rules miss spellings like `git -C x push` or `gh pr -R o/r create`;
	// the guard hook parses every Bash command and blocks those too (fail closed).
	"Bash(git send-pack:*)",
	"Bash(git http-push:*)",
	// A job is a leaf: no nested agents (also rejected by the guard in any spelling).
	"Bash(claude:*)",
	"Bash(codex:*)",
	"Bash(gemini:*)",
	"Bash(aider:*)",
	"Bash(cursor-agent:*)",
	"Bash(claude-code:*)",
	"Bash(gemini-cli:*)",
	"Bash(aider-chat:*)",
	// The user's service manager and session bus would start processes outside the job's cgroup scope
	// (also rejected by the guard in any spelling).
	"Bash(systemd-run:*)",
	"Bash(systemctl --user:*)",
	"Bash(busctl:*)",
	"Bash(dbus-send:*)",
	"Bash(gdbus:*)",
	"Bash(qdbus:*)",
	"Bash(dbus-run-session:*)",
	"Bash(qdbus-qt5:*)",
	"Bash(qdbus6:*)",
	// Daemons and schedulers that run a command in their own cgroup, outside the job's scope, and new
	// namespaces (owner decision 2026-10-17; also rejected by the guard).
	"Bash(crontab:*)",
	"Bash(at:*)",
	"Bash(batch:*)",
	"Bash(tmux:*)",
	"Bash(screen:*)",
	"Bash(pm2:*)",
	"Bash(docker:*)",
	"Bash(docker-compose:*)",
	"Bash(podman:*)",
	"Bash(podman-compose:*)",
	"Bash(ssh:*)",
	"Bash(machinectl:*)",
	"Bash(loginctl:*)",
	"Bash(unshare:*)",
	"Bash(nsenter:*)",
	// Package runners fetch and run a package by name (also rejected by the guard).
	"Bash(npx:*)",
	"Bash(pnpx:*)",
	"Bash(bunx:*)",
	"Bash(uvx:*)",
	"Bash(npm exec:*)",
	"Bash(pnpm dlx:*)",
	"Bash(yarn dlx:*)",
	"Bash(bun x:*)",
	"Bash(pipx run:*)",
	"Bash(uv tool run:*)",
	// File tools never write inside a .git directory (also checked by the guard, symlinks resolved).
	"Edit(**/.git/**)",
	"Write(**/.git/**)",
	"MultiEdit(**/.git/**)",
	"NotebookEdit(**/.git/**)",
	// Tools that reach a person or another session (messages, notifications, questions), that schedule
	// or wake the job (its lifetime belongs to the daemon), or that run commands outside the Bash
	// guard's checks (Monitor runs its own command or opens a WebSocket; worktrees). The guard refuses
	// every tool outside its allowlist (guard.ToolAllowed); these rules name the known ones.
	"CronCreate",
	"CronDelete",
	"CronList",
	"ScheduleWakeup",
	"RemoteTrigger",
	"PushNotification",
	"SendMessage",
	"ListAgents",
	"Monitor",
	"Workflow",
	"EnterWorktree",
	"ExitWorktree",
	"AskUserQuestion",
	"ExitPlanMode",
	"Artifact",
	"ArtifactData",
	"ArtifactComments",
	"ArtifactCheck",
}

// webTools are closed for every kind except research.
var webTools = []string{"WebFetch", "WebSearch"}

// MaxWebAllowHosts caps config web_allow_hosts.
const MaxWebAllowHosts = 50

// webFetchKind is a kind whose claude job may get WebFetch on the owner's allowlisted hosts (v0.8.2
// G07): the code and review kinds. Research already has the web tools; the gate kinds get nothing but
// their input.
func webFetchKind(kind string) bool { return kind == "fix" || kind == "general" || kind == "review" }

// webFetchHosts are the hosts WebFetch may reach in a job of this kind: the authorized web_allow_hosts
// (authorizedWebHosts: a host removed on disk is gone) for a kind that may use them, none otherwise or
// when the config file cannot be read (then WebFetch stays denied).
func (m *Manager) webFetchHosts(kind string) []string {
	if !webFetchKind(kind) {
		return nil
	}
	hosts, err := m.authorizedWebHosts()
	if err != nil {
		m.Log.Printf("WebFetch stays denied: %v", err)
		return nil
	}
	return hosts
}

// reviewWriteRules are the first layer of a claude review job's read-only mode, as the codex sandbox
// makes a codex one read-only: no edit tools, no git writes to the worktree's history or index, no
// rm/mv. Reads, search and test runners stay allowed. Prefix rules do not catch every shell write
// (sed -i, redirections): the guard, told the worktree with --read-only, refuses those.
var reviewWriteRules = []string{
	"Edit", "Write", "MultiEdit", "NotebookEdit",
	"Bash(git commit:*)", "Bash(git merge:*)", "Bash(git rebase:*)", "Bash(git reset:*)",
	"Bash(git checkout -b:*)", "Bash(git stash:*)", "Bash(rm:*)", "Bash(mv:*)",
}

func shellQuote(s string) string { return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'" }

// GuardCommand is the PreToolUse hook command line for this agent's config and the job's git dirs,
// without a subagent log (every subagent refused). Jobs get JobGuardCommand.
func (m *Manager) GuardCommand(gitDirs ...string) string {
	return m.guardCommand("", "", nil, nil, nil, gitDirs...)
}

// JobGuardCommand is GuardCommand with the job's subagent log, so the guard can hold the cap of
// guard.MaxSubagentsPerJob subagents per job.
func (m *Manager) JobGuardCommand(id string, gitDirs ...string) string {
	return m.guardCommand(id, "", m.skillProtected(nil), nil, nil, gitDirs...)
}

// ProtectedPaths are the agent-jobs state a job never writes: every job's subagent log, the job
// database (with its WAL files) that holds the monotonic subagent counter, and the configuration the
// daemon and the MCP server load: <state>/config.json (hot-reloaded each tick: max_running, models,
// skill_roots, ...), the owner rules and the project cards glued into every brief (wherever
// owner_rules_path and cards_dir point).
func (m *Manager) ProtectedPaths() []string {
	db := filepath.Join(m.StateDir, "jobs.db")
	out := []string{filepath.Join(m.StateDir, "subagents"), db, db + "-wal", db + "-shm", db + "-journal",
		filepath.Join(m.StateDir, "config.json")}
	for _, p := range []string{m.Config().OwnerRulesPath, m.Config().CardsDir} {
		if p != "" {
			out = append(out, filepath.Clean(p))
		}
	}
	return out
}

// jobOwnProtected are the files of job id's folder that set up how it runs: <jobdir>/gitconfig (its
// GIT_CONFIG_GLOBAL) and <jobdir>/no-hooks (its core.hooksPath), whose 0400/0500 modes do not hold a
// job back (it owns them and may chmod them; a changed diff.external or a planted hook makes git run
// a program), and <jobdir>/settings.json and mcp.json (its guard hook, permissions and MCP servers,
// read again when the job is resumed), and <jobdir>/prior (the reports of the task's dependencies,
// read-only for the job).
func (m *Manager) jobOwnProtected(id string) []string {
	dir := m.JobDir(id)
	return []string{filepath.Join(dir, gitConfigFile), filepath.Join(dir, noHooksDir),
		filepath.Join(dir, "settings.json"), filepath.Join(dir, "mcp.json"), filepath.Join(dir, PriorDir),
		filepath.Join(dir, jobPluginsFile)}
}

// SubagentLogPath is <state>/subagents/<id>.log: one line per subagent the guard allowed. It lies
// outside the job directory (the job's --add-dir), so the job is not told to write there.
func (m *Manager) SubagentLogPath(id string) string {
	return filepath.Join(m.StateDir, "subagents", id+".log")
}

// guardCommand builds the hook command line; readOnly is the work dir of a read-only kind ("" = none),
// extraNoRead are directories the job never reads (a gate job's repository), readAllow the only paths it
// reads (a gate job, gateReadAllow; none = no allowlist).
func (m *Manager) guardCommand(jobID, readOnly string, extraProtected, extraNoRead, readAllow []string, gitDirs ...string) string {
	parts := []string{shellQuote(m.SelfBin), "guard"}
	for _, n := range m.Config().OwnerNames {
		parts = append(parts, "--owner-name", shellQuote(n))
	}
	if m.Config().GitName != "" {
		parts = append(parts, "--git-name", shellQuote(m.Config().GitName))
	}
	if m.Config().GitEmail != "" {
		parts = append(parts, "--git-email", shellQuote(m.Config().GitEmail))
	}
	for _, d := range gitDirs {
		parts = append(parts, "--git-dir", shellQuote(d))
	}
	if jobID != "" {
		parts = append(parts, "--subagent-log", shellQuote(m.SubagentLogPath(jobID)),
			"--subagent-db", shellQuote(filepath.Join(m.StateDir, "jobs.db")), "--subagent-job", shellQuote(jobID))
		for _, p := range append(append(m.ProtectedPaths(), m.jobOwnProtected(jobID)...), extraProtected...) {
			parts = append(parts, "--protect", shellQuote(p))
		}
		// Jobs cannot access checklist or landing locks.
		parts = append(parts, "--no-read", shellQuote(m.ChecklistLockDir()), "--no-read", shellQuote(m.LandLockDir()))
		if o := m.Config().Providers.OpenRouter; o != nil {
			// The OpenRouter key file (issue #136): only the wrapper reads it, before claude starts.
			parts = append(parts, "--no-read", shellQuote(o.KeyFile))
		}
		for _, p := range extraNoRead {
			parts = append(parts, "--no-read", shellQuote(p))
		}
		for _, p := range readAllow {
			parts = append(parts, "--read-allow", shellQuote(p))
		}
	}
	if readOnly != "" {
		parts = append(parts, "--read-only", shellQuote(readOnly))
	}
	return strings.Join(parts, " ")
}

// Settings builds the job's only settings.json: deny rules + the guard hook (told the job's git dirs),
// with no subagent log (subagents refused). Jobs get JobSettings.
func (m *Manager) Settings(kind string, gitDirs ...string) map[string]any {
	return m.settings(kind, m.GuardCommand(gitDirs...))
}

// JobSettings is the settings.json of job j: Settings plus the job's subagent log in the guard hook.
// The subagent tool (Agent, formerly Task) is not denied: a job may use up to three subagents, which
// run inside the job's process, under these settings and this hook, within the job's limits.
// The catalog roots and the job's skill links are protected (deny rules for file tools, --protect for
// the guard): a job reads its skills but never changes the catalog through them. The work dir of a
// review job (its worktree) and of a gate job (Wave F) is read-only (--read-only for the guard), and a
// gate job never reads its repository (--no-read, gateNoRead) and reads nothing outside its read
// allowlist (--read-allow, gateReadAllow). The job's session transcript directories are
// protected through the same deny rules and --protect flags as skills, and so are a repository job's
// brief/BRIEF.md and brief/CHECKLIST.md (briefProtected).
func (m *Manager) JobSettings(j *store.Job, gitDirs ...string) map[string]any {
	protected := append(append(m.skillProtected(j), m.sessionProtected(j)...), m.briefProtected(j)...)
	protected = append(protected, m.ChecklistLockDir(), m.LandLockDir())
	protected = append(protected, m.pluginProtected(j)...)
	if j.AffectedProfileVersion != "" {
		protected = append(protected, filepath.Join(m.JobDir(j.ID), affectedSettingsFile))
	}
	if len(j.SourceFiles) > 0 || len(j.Docs) > 0 {
		protected = append(protected, filepath.Join(m.JobDir(j.ID), SourcesDir))
	}
	readOnly := ""
	if readOnlyKind(j.Kind) {
		readOnly = filepath.Join(m.JobDir(j.ID), "work")
	}
	guardCmd := m.guardCommand(j.ID, readOnly, protected, gateNoRead(j), m.gateReadAllow(j), gitDirs...)
	deny := append(skillDenyRules(protected), m.pluginDenyRules(j)...)
	web := m.webFetchHosts(j.Kind)
	for _, h := range web {
		guardCmd += " --web-allow " + shellQuote(h)
	}
	if len(j.Sources) == 0 {
		return m.settingsWeb(j.Kind, guardCmd, web, deny...)
	}
	// A job with sources (G02): file tools never write its clones, and the guard is told the clones (no
	// write, no host execution) and the sandbox dir, whose copies are the only mounts of a `docker run`.
	src, box := filepath.Join(m.JobDir(j.ID), SourcesDir), filepath.Join(m.JobDir(j.ID), SandboxDir)
	guardCmd += " --sources " + shellQuote(src) + " --sandbox " + shellQuote(box)
	s := m.settingsWeb(j.Kind, guardCmd, web, append(deny, skillDenyRules([]string{src})...)...)
	// docker stays refused by the guard except the sandbox form, which the prefix rule would deny too.
	perms := s["permissions"].(map[string]any)
	perms["deny"] = slices.DeleteFunc(perms["deny"].([]string), func(r string) bool { return r == "Bash(docker:*)" })
	return s
}

// GuardHookTimeout is the guard hook's timeout in seconds. Claude Code lets a tool call run when its
// PreToolUse hook times out, so it is set well above guard.DecideBudget, the most time the guard
// takes before it refuses a call as too complex to verify.
const GuardHookTimeout = int(3 * guard.DecideBudget / time.Second)

func (m *Manager) settings(kind, guardCmd string, extraDeny ...string) map[string]any {
	return m.settingsWeb(kind, guardCmd, nil, extraDeny...)
}

// settingsWeb is settings for a job whose WebFetch may reach webHosts: given hosts, WebFetch is not
// denied (the guard, started with --web-allow for them, checks every call) and WebSearch stays denied.
func (m *Manager) settingsWeb(kind, guardCmd string, webHosts []string, extraDeny ...string) map[string]any {
	deny := append(append([]string{}, denyRules...), extraDeny...)
	switch {
	case kind == "research":
	case len(webHosts) > 0:
		deny = append(deny, "WebSearch")
	default:
		deny = append(deny, webTools...)
	}
	if readOnlyKind(kind) {
		deny = append(deny, reviewWriteRules...)
	}
	return map[string]any{
		// Settings given with --settings outrank project settings: a .claude/settings.json in the work dir
		// (the repository's, or one the job wrote before a resume) cannot turn the guard hook off.
		"disableAllHooks": false,
		"permissions":     map[string]any{"deny": deny},
		"hooks": map[string]any{
			"PreToolUse": []any{
				map[string]any{
					"matcher": "*",
					"hooks":   []any{map[string]any{"type": "command", "command": guardCmd, "timeout": GuardHookTimeout}},
				},
			},
		},
	}
}

// briefProtected are brief/BRIEF.md and brief/CHECKLIST.md in a repository job's worktree (as written
// and with the job dir's symlinks resolved), Wave F: the orchestrator's checklist tools are their only
// writers, so a job never creates, edits or removes them. Reads stay allowed.
func (m *Manager) briefProtected(j *store.Job) []string {
	if j.RepoPath == "" {
		return nil
	}
	dir := m.JobDir(j.ID)
	works := []string{filepath.Join(dir, "work")}
	if r, err := filepath.EvalSymlinks(dir); err == nil && r != dir {
		works = append(works, filepath.Join(r, "work"))
	}
	var out []string
	for _, w := range works {
		for _, rel := range []string{checklist.BriefRel, checklist.ChecklistRel} {
			out = append(out, filepath.Join(w, filepath.FromSlash(rel)))
		}
	}
	return out
}

// UICheckToolRel is where prepare puts the shipped browser check (scripts/ui-check.mjs) in the job dir:
// the fix and general checklists tell a job whose diff touches UI to run it, whatever its repository.
const UICheckToolRel = "tools/ui-check.mjs"

func writeUICheckTool(dir string) error {
	b, err := agentjobs.Templates.ReadFile("scripts/ui-check.mjs")
	if err != nil {
		return fmt.Errorf("template scripts/ui-check.mjs: %w", err)
	}
	tools, err := ensureJobSubdir(dir, filepath.Dir(UICheckToolRel))
	if err != nil {
		return fmt.Errorf("create job tools dir: %w", err)
	}
	return writeJobFileOnce(tools, filepath.Base(UICheckToolRel), b)
}

// writeJobFileOnce creates name in dir with content b, never through a symlink and never over an
// existing file: the job dir is writable by the job, so a planted symlink or hard link at name could
// otherwise redirect or truncate a file outside it. dir is opened with O_NOFOLLOW|O_DIRECTORY and name
// is created relative to it with O_CREAT|O_EXCL|O_NOFOLLOW. An existing regular file with one link and
// exactly content b is kept, so repeated calls are idempotent (the writer runs on a job's first attempt
// only: a resumed attempt goes through prepareResume, which does not call it); a symlink, a hard link,
// another file type or differing content is an error.
func writeJobFileOnce(dir, name string, b []byte) error {
	dfd, err := unix.Open(dir, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if err != nil {
		return &os.PathError{Op: "open", Path: dir, Err: err}
	}
	defer unix.Close(dfd)
	p := filepath.Join(dir, name)
	fd, err := unix.Openat(dfd, name, unix.O_WRONLY|unix.O_CREAT|unix.O_EXCL|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0o600)
	if errors.Is(err, unix.EEXIST) {
		return checkJobFileSame(dfd, name, p, b)
	}
	if err != nil {
		return &os.PathError{Op: "create", Path: p, Err: err}
	}
	f := os.NewFile(uintptr(fd), p)
	if _, err := f.Write(b); err != nil {
		_ = f.Close()
		return fmt.Errorf("write %s: %w", p, err)
	}
	return f.Close()
}

// checkJobFileSame accepts the existing name under dfd only when it is a regular file with one link
// whose content equals b.
func checkJobFileSame(dfd int, name, p string, b []byte) error {
	var st unix.Stat_t
	if err := unix.Fstatat(dfd, name, &st, unix.AT_SYMLINK_NOFOLLOW); err != nil {
		return &os.PathError{Op: "lstat", Path: p, Err: err}
	}
	switch {
	case st.Mode&unix.S_IFMT == unix.S_IFLNK:
		return fmt.Errorf("%s exists and is a symlink: refusing to write through it", p)
	case st.Mode&unix.S_IFMT != unix.S_IFREG:
		return fmt.Errorf("%s exists and is not a regular file (mode %o)", p, st.Mode&unix.S_IFMT)
	case uint64(st.Nlink) != 1:
		return fmt.Errorf("%s exists and is a hard link (%d links): refusing to keep or overwrite it", p, st.Nlink)
	}
	rfd, err := unix.Openat(dfd, name, unix.O_RDONLY|unix.O_NOFOLLOW|unix.O_NONBLOCK|unix.O_CLOEXEC, 0)
	if err != nil {
		return &os.PathError{Op: "open", Path: p, Err: err}
	}
	f := os.NewFile(uintptr(rfd), p)
	defer f.Close()
	var st2 unix.Stat_t
	if err := unix.Fstat(rfd, &st2); err != nil {
		return &os.PathError{Op: "fstat", Path: p, Err: err}
	}
	if st2.Ino != st.Ino || st2.Dev != st.Dev || st2.Mode&unix.S_IFMT != unix.S_IFREG || uint64(st2.Nlink) != 1 {
		return fmt.Errorf("%s changed while it was checked", p)
	}
	got, err := io.ReadAll(io.LimitReader(f, int64(len(b))+1))
	if err != nil {
		return fmt.Errorf("read %s: %w", p, err)
	}
	if !bytes.Equal(got, b) {
		return fmt.Errorf("%s exists with different content: refusing to overwrite it", p)
	}
	return nil
}

func template(name string) (string, error) {
	b, err := agentjobs.Templates.ReadFile(name)
	if err != nil {
		return "", fmt.Errorf("template %s: %w", name, err)
	}
	return strings.TrimSpace(string(b)), nil
}

// readOwnerRules returns the owner rules or an error that stops the job from starting.
func (m *Manager) readOwnerRules() (string, error) {
	p := m.Config().OwnerRulesPath
	fi, err := os.Stat(p)
	if err != nil {
		return "", fmt.Errorf("owner rules %s unreadable: %w", p, err)
	}
	if fi.Size() > MaxOwnerRulesBytes {
		return "", fmt.Errorf("owner rules %s is %d bytes, limit is %d", p, fi.Size(), MaxOwnerRulesBytes)
	}
	b, err := os.ReadFile(p)
	if err != nil {
		return "", fmt.Errorf("owner rules %s unreadable: %w", p, err)
	}
	if strings.TrimSpace(string(b)) == "" {
		return "", fmt.Errorf("owner rules %s is empty", p)
	}
	return strings.TrimSpace(string(b)), nil
}

// BuildPrompt assembles prompt.md: preamble, subagent rules, owner rules (the job profile), the
// project cards that match the job's repository, the memory notes, task, the covered requirements (a
// job with covers, F4), kind checklist, report contract.
func (m *Manager) BuildPrompt(j *store.Job, ownerRules string, cards []Card, notes MemoryNotes) (string, error) {
	return m.buildPrompt(j, ownerRules, cards, notes, m.priorSnapshot(j), m.sourcesOnDisk(j))
}

// buildPrompt is BuildPrompt with the job's prior results taken from prior, the snapshot its prior/
// folder is written from, and its sources section from sources (the clones of this or an earlier attempt).
func (m *Manager) buildPrompt(j *store.Job, ownerRules string, cards []Card, notes MemoryNotes, prior priorSnapshot,
	sources []sourceResult, promptConfig ...Config) (string, error) {
	cfg := m.Config()
	if len(promptConfig) > 0 {
		cfg = promptConfig[0] // The launcher's authorized snapshot, including on-disk revocations.
	}
	pre, err := template("prompts/preamble.md")
	if err != nil {
		return "", err
	}
	if pre, err = codexPreamble(pre, j, m.JobDir(j.ID), cfg); err != nil {
		return "", err
	}
	sub, err := template("prompts/subagents.md")
	if err != nil {
		return "", err
	}
	check, err := template("prompts/kind-" + j.Kind + ".md")
	if err != nil {
		return "", err
	}
	if j.Runner == store.RunnerCodex && cfg.codexPromptSettings(j.Kind).sandbox == CodexSandboxWrite {
		check = strings.Replace(check, "and create a local commit.", "and leave files for the wrapper to commit.", 1)
	}
	if j.Review != "" {
		extra, err := fixReviewChecklist()
		if err != nil {
			return "", err
		}
		check = strings.TrimRight(check, "\n") + "\n" + extra
	}
	if extra := cardChecklistFor(j, cards); extra != "" {
		check = strings.TrimRight(check, "\n") + "\n" + extra
	}
	contract, err := template("prompts/report-contract.md")
	if err != nil {
		return "", err
	}
	if j.Runner == store.RunnerCodex && cfg.codexPromptSettings(j.Kind).sandbox == CodexSandboxWrite {
		contract = strings.Replace(contract, "commit hashes", "commit message (the wrapper commits after the run)", 1)
	}
	cover := ""
	if j.CoverContract != nil {
		rules, err := template("prompts/requirements.md")
		if err != nil {
			return "", err
		}
		cover = RenderCoverContract(j.CoverContract, rules)
	}
	work := "Your working directory is an empty directory."
	if j.RepoPath != "" {
		commit := "Commit locally; never push."
		if j.Runner == store.RunnerCodex {
			switch {
			case CodexSandbox(j.Kind) == CodexSandboxReadOnly:
				commit = "Read-only task; no commits."
			case cfg.codexPromptSettings(j.Kind).sandbox == CodexSandboxWrite:
				commit = "Write files only; the wrapper commits. Never push."
			}
		}
		work = fmt.Sprintf("Your working directory is a git worktree of the repository at base commit %s (detached HEAD). "+
			"%s The diff is measured from that base.", j.BaseCommit, commit)
	}
	if j.AffectedProfileVersion != "" {
		work += "\n\n" + affectedPromptLine
	}
	var b strings.Builder
	fmt.Fprintf(&b, "%s\n\n%s%s%s%s%s\n\n## Owner rules\n\n%s\n\n", pre, cfg.codexSandboxSection(j), codexReadDirsSection(j, cfg.CodexReadDirs),
		skillsLine(j), m.pluginsPromptSection(j), sub, ownerRules)
	if IsGateKind(j.Kind) {
		// A gate job's input is the daemon's (Wave F): never the brief column, cards or memory notes.
		if j.Gate == nil {
			return "", fmt.Errorf("job %s (kind %s) has no gate input", j.ID, j.Kind)
		}
		var withheld []string
		if j.Kind == KindJudge {
			if _, _, withheld, err = judgeTree(j.Gate.CommitRepo(), j.Gate.SHA, skipInJudgeTree); err != nil {
				return "", fmt.Errorf("judge: list the files at %s: %w", j.Gate.SHA, err)
			}
		}
		fmt.Fprintf(&b, "## Task: %s\n\nJob id: %s · kind: %s\n\n%s\n\n%s%s\n\n%s\n",
			j.Title, j.ID, j.Kind, gateWorkLine(j, withheld), RenderGateInput(j), check, contract)
		return b.String(), nil
	}
	b.WriteString(RenderCards(cards))
	b.WriteString(RenderMemoryNotes(notes))
	fmt.Fprintf(&b, "## Task: %s\n\nJob id: %s · kind: %s\n\n%s\n\n%s\n\n%s%s%s%s\n\n%s\n",
		j.Title, j.ID, j.Kind, work, strings.TrimSpace(j.Brief), renderSourceFiles(j.SourceFiles)+m.renderJobDocs(j)+renderSources(m.JobDir(j.ID), sources),
		m.priorResults(j, prior), cover+renderReviewBlocking(j), check, contract)
	return b.String(), nil
}

// renderJobDocs is the docs section of j's prompt. A missing or unreadable docs.json never fails the
// prompt: the section then says every doc is unavailable.
func (m *Manager) renderJobDocs(j *store.Job) string {
	res, err := m.docResults(j)
	if err != nil {
		m.Log.Printf("job %s: %v", j.ID, err)
		for _, u := range j.Docs {
			res = append(res, docResult{URL: u, Err: "not fetched: the daemon's fetch result is missing"})
		}
	}
	return renderDocs(res)
}

func writeJSON(path string, v any) error {
	b, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return err
	}
	return writeFileReplace(path, append(b, '\n'))
}

// writeFileReplace writes data to path through replaceFile: whatever the job left at path (a FIFO, a
// link) is replaced, never opened.
func writeFileReplace(path string, data []byte) error {
	return replaceFile(filepath.Dir(path), filepath.Base(path), func(w io.Writer) error {
		_, err := w.Write(data)
		return err
	})
}

// JobMCPAdvisorFlag is the job-role server's switch (in a crew job's mcp.json args) that makes it offer
// advisor_ask. The daemon checks the job's crew on every call anyway.
const JobMCPAdvisorFlag = "--advisor"

// JobMCPServerName is the job-role server's key in the job's mcp.json.
const JobMCPServerName = "agent-jobs"

// JobMCPConfig is the mcp.json of a job of kind: one stdio server, `agent-jobs mcp --role job --agent
// <agent>`, which exposes only the tools allow-listed for jobs and refuses every other call. A gate job
// (Wave F) gets no server at all: memory notes are not its input, and a read-only judge neither writes
// notes nor calls the owner (the daemon's proxy refuses a gate job's calls too).
func (m *Manager) JobMCPConfig(kind string) map[string]any {
	if IsGateKind(kind) {
		return map[string]any{"mcpServers": map[string]any{}}
	}
	return map[string]any{"mcpServers": map[string]any{
		JobMCPServerName: map[string]any{
			"type":    "stdio",
			"command": m.SelfBin,
			"args":    []string{"mcp", "--role", "job", "--agent", m.Agent},
		},
	}}
}

// jobMCPConfigFor is JobMCPConfig for job j: a crew job with an advisor (issue #169) gets
// JobMCPAdvisorFlag on its server's command line, so its server offers advisor_ask (an argument, not
// an env block: the server sees it whatever the client does with env).
func (m *Manager) jobMCPConfigFor(j *store.Job) map[string]any {
	c := m.JobMCPConfig(j.Kind)
	if !j.Crew.HasAdvisor() || j.Runner == store.RunnerCodex {
		return c
	}
	if srv, ok := c["mcpServers"].(map[string]any)[JobMCPServerName].(map[string]any); ok {
		if args, ok := srv["args"].([]string); ok {
			srv["args"] = append(slices.Clone(args), JobMCPAdvisorFlag)
		}
	}
	return c
}

// prepare creates the job directory: prompt.md, settings.json, mcp.json, work/, base_commit.
func (m *Manager) prepare(j *store.Job, token, dir string, promptConfig ...Config) error {
	rules, err := m.readOwnerRules()
	if err != nil {
		return err
	}
	var cards []Card
	var notes MemoryNotes
	if !IsGateKind(j.Kind) {
		if cards, err = m.CardsFor(j.RepoPath); err != nil {
			return err
		}
		// Memory notes never block the job: an unreachable brain is written into the brief instead.
		notes = m.LookupMemoryNotes(j)
		if notes.Err != nil {
			m.Log.Printf("job %s: memory notes unavailable: %v", j.ID, notes.Err)
		}
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return fmt.Errorf("create job dir: %w", err)
	}
	if _, err := ensureJobTmp(dir); err != nil {
		return fmt.Errorf("create job temp dir: %w", err)
	}
	if codexProgressWritable(j) {
		if _, err := ensureJobSubdir(dir, CodexProgressDir); err != nil {
			return fmt.Errorf("create codex progress dir: %w", err)
		}
	}
	// The sources were cloned while the job was queued (prefetchSources, outside the lifecycle lock): the
	// prompt says where each clone is, or why it is not.
	sources, err := m.clonedSources(j)
	if err != nil {
		return err
	}
	// The plugins are resolved before the prompt: its bootstrap section comes from them.
	if err := m.preparePlugins(j, dir); err != nil {
		return err
	}
	// One read of the dependencies feeds both the prompt's prior results and the prior/ folder.
	prior := m.priorSnapshot(j)
	prompt, err := m.buildPrompt(j, rules, cards, notes, prior, sources, promptConfig...)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(m.SubagentLogPath(j.ID)), 0o700); err != nil {
		return fmt.Errorf("create subagent log dir: %w", err)
	}
	if err := os.WriteFile(filepath.Join(dir, "prompt.md"), []byte(prompt), 0o600); err != nil {
		return err
	}
	// The job's gate timeout and box slots, for `agent-jobs gate run` inside it (RunnerEnv).
	if err := writeGateSettings(dir, gateSettingsFor(m.Config(), cards)); err != nil {
		return fmt.Errorf("write %s: %w", GateSettingsFile, err)
	}
	if err := m.writePriorReports(prior, dir); err != nil {
		return err
	}
	if err := writeUICheckTool(dir); err != nil {
		return err
	}
	if err := m.writeGitFiles(dir, j.RepoPath); err != nil {
		return err
	}
	// The job's only MCP server is agent-jobs itself in the job role (allow-listed tools only), none for a
	// gate job; --strict-mcp-config makes this the complete list.
	if err := writeJSON(filepath.Join(dir, "mcp.json"), m.jobMCPConfigFor(j)); err != nil {
		return err
	}
	work := filepath.Join(dir, "work")
	settings := filepath.Join(dir, "settings.json")
	if j.RepoPath == "" {
		if err := os.MkdirAll(work, 0o700); err != nil {
			return err
		}
		if j.Kind == KindJudge {
			// The judge's code: the files at the sha, nothing of the repository's history or other work.
			if j.Gate == nil {
				return fmt.Errorf("judge job %s has no gate input", j.ID)
			}
			if err := materializeTree(j.Gate.CommitRepo(), j.Gate.SHA, work, skipInJudgeTree); err != nil {
				return fmt.Errorf("judge: copy the files at %s: %w", j.Gate.SHA, err)
			}
		}
		if err := m.deliverSkills(j, token, work); err != nil {
			return err
		}
		if IsGateKind(j.Kind) {
			if len(j.Skills) > 0 {
				return fmt.Errorf("gate job %s has skills: a gate job gets nothing but its input", j.ID)
			}
			if err := checkGateWork(work); err != nil {
				return err
			}
		}
		return writeJSON(settings, m.JobSettings(j))
	}
	if _, err := os.Stat(work); err == nil {
		return fmt.Errorf("work dir %s already exists", work)
	}
	if _, err := gitLong(j.RepoPath, "worktree", "add", "--detach", work, j.BaseCommit); err != nil {
		return err
	}
	if err := m.markWorktree(j, work); err != nil {
		return err
	}
	// The guard learns the worktree's real git dirs (its admin dir and the common dir), which need
	// not be named .git, so file tools cannot write there.
	gitDir, err := git(work, "rev-parse", "--absolute-git-dir")
	if err != nil {
		return err
	}
	common, err := git(work, "rev-parse", "--path-format=absolute", "--git-common-dir")
	if err != nil {
		return err
	}
	if err := m.deliverSkills(j, token, work); err != nil {
		return err
	}
	if err := writeJSON(settings, m.JobSettings(j, gitDir, common)); err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(dir, "base_commit"), []byte(j.BaseCommit+"\n"), 0o600)
}

// jobIdentity is a job's git identity, both fields or neither: config git_name / git_email when both
// are set, the repository's local identity when neither is (repoIdentity; repo "" = none), else none.
// A half configured identity (config validation refuses it) is never completed from the repository.
func (m *Manager) jobIdentity(repo string) (name, email string) {
	name, email = m.Config().GitName, m.Config().GitEmail
	switch {
	case name != "" && email != "":
		return name, email
	case name != "" || email != "":
		m.Log.Printf("config git_name / git_email: only one is set; the job gets no identity")
		return "", ""
	case repo != "":
		return m.repoIdentity(repo)
	}
	return "", ""
}

// repoIdentity is the repository's local user.name and user.email together, or neither: none when
// either is missing or either names one of config owner_names (the guard refuses those in a job's
// commit).
func (m *Manager) repoIdentity(repo string) (name, email string) {
	name, email = repoLocalIdentity(repo, "user.name"), repoLocalIdentity(repo, "user.email")
	if name == "" || email == "" {
		return "", ""
	}
	if namesOwner(m.Config().OwnerNames, name, email) {
		m.Log.Printf("repository %s: local user.name/user.email names the owner; not used as the job's identity", repo)
		return "", ""
	}
	return name, email
}

// namesOwner reports whether any of values contains one of owners (case-insensitive), the guard's rule
// for a commit.
func namesOwner(owners []string, values ...string) bool {
	low := strings.ToLower(strings.Join(values, "\n"))
	for _, name := range owners {
		if n := strings.ToLower(strings.TrimSpace(name)); n != "" && strings.Contains(low, n) {
			return true
		}
	}
	return false
}

// repoLocalIdentity reads key from the repository's own config (`git config --local`), never the
// user's global or the system config: the user's identity is the owner's, not the job's.
func repoLocalIdentity(repo, key string) string {
	v, err := git(repo, "config", "--local", "--get", key)
	if err != nil || strings.ContainsAny(v, "\n\x00") {
		return ""
	}
	return v
}

// worktreeOwnerFile lives in the worktree's admin dir (<repo>/.git/worktrees/<name>/): git leaves
// it alone and deletes it together with the worktree, so it proves which job created the worktree.
const worktreeOwnerFile = "agent-jobs-owner"

// WorktreeInfo is worktree.json: what this job created, recorded at creation.
type WorktreeInfo struct {
	Path   string `json:"path"`
	GitDir string `json:"gitdir"`
	Head   string `json:"head"`
}

func (m *Manager) markWorktree(j *store.Job, work string) error {
	gitDir, err := git(work, "rev-parse", "--absolute-git-dir")
	if err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join(gitDir, worktreeOwnerFile), []byte(j.ID+"\n"), 0o600); err != nil {
		return fmt.Errorf("mark worktree: %w", err)
	}
	return writeJSON(filepath.Join(m.JobDir(j.ID), "worktree.json"), WorktreeInfo{Path: work, GitDir: gitDir, Head: j.BaseCommit})
}

// writeGitFiles writes <jobdir>/gitconfig (the job identity, nothing else) and the empty
// <jobdir>/no-hooks dir; the wrapper points GIT_CONFIG_GLOBAL and core.hooksPath at them (GitEnv).
// The identity is jobIdentity: config git_name / git_email, else the repository's local identity (repo;
// "" = none), so a job's commits do not go without one (#120); both fields or neither.
// GitEnv also sets it as GIT_AUTHOR_* / GIT_COMMITTER_*, which outrank the repository's own config.
func (m *Manager) writeGitFiles(dir, repo string) error {
	cfg := filepath.Join(dir, gitConfigFile)
	if err := os.WriteFile(cfg, nil, 0o600); err != nil {
		return fmt.Errorf("write gitconfig: %w", err)
	}
	name, email := m.jobIdentity(repo)
	for _, kv := range [][2]string{{"user.name", name}, {"user.email", email}} {
		if kv[1] == "" {
			continue
		}
		env := append(os.Environ(), "GIT_CONFIG_NOSYSTEM=1")
		if out, stderr, err := runGitFor(gitTimeout, "", env, "config", "--file", cfg, kv[0], kv[1]); err != nil {
			return fmt.Errorf("write gitconfig %s: %w: %s", kv[0], err, strings.TrimSpace(string(out)+string(stderr)))
		}
	}
	if err := os.Chmod(cfg, 0o400); err != nil {
		return err
	}
	if err := os.Mkdir(filepath.Join(dir, noHooksDir), 0o500); err != nil {
		return fmt.Errorf("create no-hooks dir: %w", err)
	}
	return nil
}
