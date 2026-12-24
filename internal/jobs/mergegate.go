package jobs

import (
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/qwwiwi/agent-jobs/internal/checklist"
	"github.com/qwwiwi/agent-jobs/internal/guard"
	"github.com/qwwiwi/agent-jobs/internal/store"
)

// The merge hook (Wave F, F9 (b)): `agent-jobs hook merge-gate`, a PreToolUse hook on Bash in the
// orchestrator session. In a repository with an approved brief/CHECKLIST.md, `gh pr merge` is allowed
// only with `--match-head-commit <full sha>` (GitHub refuses the merge if the head moved) and only when
// release_check passed on exactly that sha at the checklist as it is (store.ReleasePass); `--auto` is
// refused (auto-merge merges a later head), and so is a pass older than evidence release_check would fail
// on (a newer verdict for the sha, a red manifest-check run). A repository whose checklist was never
// approved is not gated; one whose approval is void now (the checklist or brief edited by hand or gone, a
// newer slicing check, an unreadable file) stays gated and is refused until it is approved again (fail
// closed: a void approval never lifts the gate) until the owner retires it (`agent-jobs gate retire`).
// One whose valid latest approval shipped (#99: release_check passed at it on a sha now on origin's
// default branch, recorded by the daemon's tick, mergegate_shipped.go) is not gated until a new approval.
// Another clone of a gated repository (a shared OWNER/REPO remote) is gated with it: the names of a gated
// repository's remotes are stored (store.GateRepo, by checklist_set at the approval, by release_check on a
// pass and by the daemon's backfill at its start), so a gated work tree that is gone or moved is still
// matched by name and never makes other merges unreadable (one without stored names and with unreadable
// remotes makes a merge by name or in another work tree unsure, never one into an identified gated
// repository: that one is still checked). A gh pr merge written in the Bash command whose form or target
// the reader cannot tell passes with a one-line warning while some repository is gated (owner decision
// 2026-10-25: only a parsed gh pr merge in a gated repository without a release pass is blocked); a
// merge whose target resolves to a gated repository and whose only unreadable part is a variable or
// substitution word (the sha, the PR number) is refused: write them literally. A command that runs
// `agent-jobs gate retire` is always refused (RetireRefusal). It reads the store, git remotes and the
// brief files only.
// A merge through the API (#107) gets the same decision as gh pr merge: `gh api` PUT to
// repos/OWNER/REPO/pulls/N/merge (the repository from the endpoint, or with {owner}/{repo} from GH_REPO
// or the directory; the pin is the sha field) and `gh api graphql` mergePullRequest (the repository
// from GH_REPO or the directory, the pin expectedHeadOid; one that resolves to no gated repository warns
// while some repository is gated, since its node id names none); enablePullRequestAutoMerge is refused
// like --auto. An API merge the hook cannot fully read (guard.GhMerge.Opaque: an endpoint from a variable,
// a body from --input, a -F field from a file, a query from a variable, a field given twice, a $variable
// pin at a GraphQL endpoint other than `graphql`) is refused in a gated repository, its context (the
// endpoint's OWNER/REPO, else GH_REPO and the directory) resolved first; elsewhere it warns as other
// unreadable merges. A release_check pass whose verdicts list suspect tests (#106) lets the merge run with a
// needs-live-check warning.
// It sees only the command text: a script or program that runs gh pr merge itself (`make merge`,
// `./scripts/ship.sh`), `git push` to the base branch and the web UI pass by it, and so
// does the auto-merge or merge queue gh may enable on a protected branch (PLAN Wave F, Risks): it catches
// honest mistakes, it is not a boundary.

// MergeGatePrefix starts the hook's refusal line; MergeGateWarnPrefix its warning line (the command runs).
const (
	MergeGatePrefix     = "agent-jobs merge-gate: blocked: "
	MergeGateWarnPrefix = "agent-jobs merge-gate: warning: "
)

// fullSHA1Re is the full commit id --match-head-commit must carry (GitHub's ids are sha1).
var fullSHA1Re = regexp.MustCompile(`^[0-9a-f]{40}$`)

// PreToolUseInput is the part of Claude Code's PreToolUse-hook input the merge hook reads.
type PreToolUseInput struct {
	SessionID string
	Cwd       string
	ToolName  string
	// Command is tool_input.command of a Bash call ("" for another tool).
	Command string
}

// ParsePreToolUseInput reads the PreToolUse-hook JSON: a PreToolUse event with a tool_name; a Bash call
// must carry tool_input.command as a string.
func ParsePreToolUseInput(r io.Reader) (PreToolUseInput, error) {
	raw, err := readHookInput(r)
	if err != nil {
		return PreToolUseInput{}, err
	}
	if *raw.HookEventName != "PreToolUse" {
		return PreToolUseInput{}, fmt.Errorf("hook input: event %q, want PreToolUse", Printable(*raw.HookEventName, 64))
	}
	if raw.ToolName == nil || *raw.ToolName == "" {
		return PreToolUseInput{}, errors.New("hook input: PreToolUse event without tool_name")
	}
	in := PreToolUseInput{ToolName: *raw.ToolName}
	if raw.SessionID != nil {
		in.SessionID = *raw.SessionID
	}
	if raw.Cwd != nil {
		in.Cwd = *raw.Cwd
	}
	if in.ToolName != "Bash" {
		return in, nil
	}
	var ti struct {
		Command *string `json:"command"`
	}
	if len(raw.ToolInput) == 0 || json.Unmarshal(raw.ToolInput, &ti) != nil || ti.Command == nil {
		return PreToolUseInput{}, errors.New("hook input: Bash call without a tool_input.command string")
	}
	in.Command = *ti.Command
	return in, nil
}

// MergeGateNeeded reports whether the command runs, or may run, `gh pr merge` or a merge through the API:
// only then does the hook open the store.
func MergeGateNeeded(command string) bool {
	calls, unsure := guard.GhPrMerges(command, "")
	return len(calls) > 0 || unsure != ""
}

// gatedRepo is the checklist state of one repository's main work tree.
type gatedRepo struct {
	// names are the OWNER/REPO names of a gated repository: its stored ones and those of its remotes now
	// (read once, namesRead); namesUnknown says it has no stored names and its remotes are unreadable
	// (approved before names were stored, its work tree gone before the backfill read it).
	names        []string
	namesRead    bool
	namesUnknown bool
	main         string
	// gated: the checklist is approved now, or it was approved once and the approval is void (void says
	// why; every merge is refused then).
	gated   bool
	void    string
	id      string
	version int
	hash    string
	// seq is the approval's when it is valid now; retired says the owner retired it; shipped is the sha
	// its release shipped on (#99, mergegate_shipped.go): neither is gated.
	seq       int64
	retired   bool
	shipped   string
	shippedAt time.Time
}

// mergeGate is one hook call: the repositories it has read, by main work tree.
type mergeGate struct {
	m     *Manager
	repos map[string]*gatedRepo
	all   []*gatedRepo // the gated stored repositories (nil = not read yet)
}

// MergeGateAnswer is the hook's answer: Refusal blocks the command ("" = it runs); Warning is one line
// for stderr when the command runs although the reader could not tell what it merges, or when the
// release_check pass it merges on lists tests that need a live check (#106).
type MergeGateAnswer struct {
	Refusal string
	Warning string
}

// MergeGate is the hook's refusal line for a Bash command run at cwd ("" = allowed); see MergeGateCheck.
func (m *Manager) MergeGate(cwd, command, envRepo string) (string, error) {
	a, err := m.MergeGateCheck(cwd, command, envRepo)
	return a.Refusal, err
}

// MergeGateCheck is the hook's answer for a Bash command run at cwd. envRepo is GH_REPO of the session's
// environment. An error (unreadable store or brief files) is returned as is; the caller refuses on it.
func (m *Manager) MergeGateCheck(cwd, command, envRepo string) (MergeGateAnswer, error) {
	var a MergeGateAnswer
	calls, unsure := guard.GhPrMerges(command, cwd)
	if len(calls) == 0 && unsure == "" {
		return a, nil
	}
	g := &mergeGate{m: m, repos: map[string]*gatedRepo{}}
	warn := func(why string) error {
		w, err := g.warnUnsure(why)
		if a.Warning == "" {
			a.Warning = w
		}
		return err
	}
	if unsure != "" {
		if err := warn(unsure); err != nil {
			return MergeGateAnswer{}, err
		}
	}
	for _, call := range calls {
		if call.Opaque != "" {
			// An API merge the reader cannot fully read (#107): the gated context first, refused in it.
			targets, why, err := g.targets(cwd, call, envRepo)
			if err != nil {
				return MergeGateAnswer{}, err
			}
			if len(targets) > 0 {
				return MergeGateAnswer{Refusal: opaqueRefusal(targets[0], call)}, nil
			}
			if why == "" {
				why = call.Unsure
			}
			if call.API == guard.APIMergeGraphQL && why == "" {
				why = "gh api graphql mergePullRequest names its pull request by node id, and neither GH_REPO nor the directory " +
					"is a gated repository"
			}
			if why != "" {
				if err := warn(why); err != nil {
					return MergeGateAnswer{}, err
				}
			}
			continue
		}
		if call.Unsure != "" && (call.Unsure != guard.DynamicWordUnsure || dynamicWord(call.Repo)) {
			if err := warn(call.Unsure); err != nil {
				return MergeGateAnswer{}, err
			}
			continue
		}
		// Every identified target is checked, also when another candidate is unreadable (why): an
		// unreadable other repository never lifts the gate of a known one.
		targets, why, err := g.targets(cwd, call, envRepo)
		if err != nil {
			return MergeGateAnswer{}, err
		}
		for _, t := range targets {
			if call.Unsure != "" {
				// Only a variable or substitution among the words the target does not depend on (the sha, the PR
				// number, a flag): the merge runs in this gated repository, so it is refused, not waved through.
				// Also with a literal sha that has a pass: the call does not tell which word is dynamic, and an
				// unquoted one may split into flags (`--body $B` with B="x --auto").
				return MergeGateAnswer{Refusal: dynamicWordRefusal(t, call)}, nil
			}
			r, w, err := g.check(t, call)
			if r != "" || err != nil {
				return MergeGateAnswer{Refusal: r}, err
			}
			if a.Warning == "" {
				a.Warning = w
			}
		}
		if call.Unsure != "" && why == "" {
			why = call.Unsure
		}
		if call.API == guard.APIMergeGraphQL && len(targets) == 0 && why == "" {
			why = "gh api graphql mergePullRequest names its pull request by node id, and neither GH_REPO nor the directory " +
				"is a gated repository"
		}
		if why != "" {
			if err := warn(why); err != nil {
				return MergeGateAnswer{}, err
			}
		}
	}
	return a, nil
}

// dynamicWord reports a word the shell expands ($VAR, ${VAR}, $(…), `…`).
func dynamicWord(w string) bool {
	return strings.ContainsAny(w, "$`")
}

// dynamicWordRefusal refuses a merge in gated repository r whose sha, PR number or another word is a
// variable or substitution: the hook cannot tell which sha, PR or flags it merges with.
func dynamicWordRefusal(r *gatedRepo, call guard.GhMerge) string {
	return MergeGatePrefix + fmt.Sprintf("%s in %s (a repo with an approved checklist) has a variable or "+
		"substitution in its words, so the hook cannot tell which sha, PR or flags it merges with, also when the "+
		"sha has a release_check pass; write every word of %s literally (no variables or $(...)).",
		call.Form(), Printable(r.main, 200), call.Form())
}

// opaqueRefusal refuses an API merge in gated repository r whose request the hook cannot fully read
// (guard.GhMerge.Opaque): it cannot tell which pull request, sha or body GitHub gets.
func opaqueRefusal(r *gatedRepo, call guard.GhMerge) string {
	return MergeGatePrefix + fmt.Sprintf("%s in %s (a repo with an approved checklist): the hook cannot read this merge "+
		"request (%s), so it cannot tell which pull request or sha GitHub merges. Merge with gh pr merge <N> "+
		"--match-head-commit <sha> (the full sha release_check passed on), or a literal gh api -X PUT "+
		"repos/OWNER/REPO/pulls/N/merge -f sha=<full sha> (no variables, files, --input or repeated fields).",
		call.Form(), Printable(r.main, 200), Printable(call.Opaque, 200))
}

// warnUnsure is the warning for a merge the hook cannot read while some stored repository has an
// approved checklist ("" when none has: nothing is gated). It no longer refuses (owner decision
// 2026-10-25): an unreadable form blocked harmless commands and caught no defect.
func (g *mergeGate) warnUnsure(why string) (string, error) {
	all, err := g.approvedRepos()
	if err != nil || len(all) == 0 {
		return "", err
	}
	names := make([]string, 0, len(all))
	for _, r := range all {
		names = append(names, Printable(r.main, 200))
	}
	return MergeGateWarnPrefix + "cannot tell whether this command runs gh pr merge in a repo with an approved checklist (" +
		Printable(why, 200) + "; gated: " + strings.Join(names, ", ") + "); not checked: run release_check before merging, and " +
		"write gh pr merge as a plain command with -R OWNER/REPO and --match-head-commit <full sha> to be checked.", nil
}

// targets are the gated repositories a call may merge in. A repository the call names (PR URL, -R) is
// the one gh uses; without one, every candidate counts (each GH_REPO value and every directory the call
// may run in, guard.GhMerge.Dirs), since the reader cannot tell which one gh takes. why is set when a
// candidate cannot be read; out still holds every gated repository identified (the caller checks them
// before it warns about why).
func (g *mergeGate) targets(cwd string, call guard.GhMerge, envRepo string) (out []*gatedRepo, why string, err error) {
	add := func(r *gatedRepo) {
		if r.gated && !slices.Contains(out, r) {
			out = append(out, r)
		}
	}
	unsure := func(w string) {
		if why == "" {
			why = w
		}
	}
	named := []string{call.Repo}
	if call.Repo == "" {
		named = append(slices.Clone(call.GHRepos), envRepo)
	}
	for _, n := range named {
		if n == "" {
			continue
		}
		name := gitHubRepoName(n)
		if name == "" {
			unsure(fmt.Sprintf("repository %q is not OWNER/REPO", n))
			continue
		}
		all, err := g.approvedRepos()
		if err != nil {
			return nil, "", err
		}
		for _, r := range all {
			names, err := g.gatedNames(r)
			if err != nil {
				return nil, "", err
			}
			if slices.Contains(names, name) {
				add(r)
			}
		}
		w, err := g.unknownNames()
		if err != nil {
			return nil, "", err
		}
		unsure(w)
	}
	if call.Repo != "" {
		return out, why, nil
	}
	if cwd == "" || !filepath.IsAbs(cwd) {
		unsure("the hook input has no absolute cwd")
		return out, why, nil
	}
	skipped := 0
	for _, d := range call.Dirs {
		if _, err := os.Stat(d); err != nil {
			// A relative cd from another candidate to a directory missing now fails there: the call does not
			// run in it. Else the command may create it before the call (git clone, mkdir, ln -s): what is
			// there then is unknown.
			if slices.Contains(call.RelDirs, d) {
				skipped++
				continue
			}
			unsure(fmt.Sprintf("the directory %s does not exist now", d))
			continue
		}
		// Inside a .git directory git has no work tree, gh still finds the repository's remotes.
		if i := strings.Index(d+"/", "/.git/"); i > 0 {
			d = d[:i]
		}
		_, main, err := ChecklistRepo(d)
		if err != nil {
			continue // not a git work tree: gh has no repository there
		}
		r, err := g.repo(main)
		if err != nil {
			return nil, "", err
		}
		if r.gated {
			add(r)
			continue
		}
		// Another clone of a gated repository merges the same pull requests: match it by its remotes.
		w, err := g.byRemotes(r, add)
		if err != nil {
			return nil, "", err
		}
		unsure(w)
		if w, err = g.unknownNames(); err != nil {
			return nil, "", err
		}
		unsure(w)
	}
	if skipped > 0 && skipped == len(call.Dirs) {
		unsure("every directory the call may run in is missing now (the command may create it before the call)")
	}
	return out, why, nil
}

// byRemotes adds every gated repository that shares an OWNER/REPO name with work tree r (not gated
// itself); why is set when r's remotes are unreadable (what the call merges is then unknown).
func (g *mergeGate) byRemotes(r *gatedRepo, add func(*gatedRepo)) (string, error) {
	all, err := g.approvedRepos()
	if err != nil || len(all) == 0 {
		return "", err
	}
	mine, err := remoteRepoNames(r.main)
	if err != nil {
		return fmt.Sprintf("the remotes of %s are unreadable: %v", r.main, err), nil
	}
	for _, gr := range all {
		names, err := g.gatedNames(gr)
		if err != nil {
			return "", err
		}
		if slices.ContainsFunc(mine, func(n string) bool { return slices.Contains(names, n) }) {
			add(gr)
		}
	}
	return "", nil
}

// gatedNames are gated repository r's OWNER/REPO names (cached): those stored for it and those of its
// remotes now. A work tree that is gone, moved or whose remotes are unreadable has its stored names only:
// it is never a reason to refuse a merge elsewhere.
func (g *mergeGate) gatedNames(r *gatedRepo) ([]string, error) {
	if r.namesRead {
		return r.names, nil
	}
	rec, err := g.m.Store.GateRepoOf(r.main)
	if err != nil {
		return nil, err
	}
	names := slices.Clone(rec.Names)
	live, err := remoteRepoNames(r.main)
	if err == nil {
		for _, n := range live {
			if !slices.Contains(names, n) {
				names = append(names, n)
			}
		}
	}
	r.names, r.namesRead, r.namesUnknown = names, true, len(rec.Names) == 0 && err != nil
	return names, nil
}

// unknownNames is why a merge that names a repository or runs in another work tree cannot be told apart
// from one in a gated repository whose names are unknown (gatedRepo.namesUnknown; "" = none is).
func (g *mergeGate) unknownNames() (string, error) {
	all, err := g.approvedRepos()
	if err != nil {
		return "", err
	}
	for _, r := range all {
		if _, err := g.gatedNames(r); err != nil {
			return "", err
		}
		if r.namesUnknown {
			return fmt.Sprintf("gated %s has no stored names and unreadable remotes: restore it and restart the daemon, "+
				"or retire it", Printable(r.main, 120)), nil
		}
	}
	return "", nil
}

// RecordGateNames stores the OWNER/REPO names of main's remotes for the merge hook (checklist_set calls it
// when it stores an approval, release_check on a pass, BackfillGateNames at the daemon's start; the hook
// itself opens the store read-only), so the hook still knows them once the work tree is gone or moved.
func (m *Manager) RecordGateNames(main string) error {
	names, err := remoteRepoNames(main)
	if err != nil || len(names) == 0 {
		return err
	}
	return m.Store.AddGateRepoNames(main, names)
}

// BackfillGateNames stores the remote names of every repository with a stored approval, not retired,
// whose main work tree is readable now (the daemon runs it at start): an approval stored before names
// were recorded is then matched by name once its work tree is gone. A work tree that is gone, moved or
// unreadable is skipped; a store error is returned.
func (m *Manager) BackfillGateNames() error {
	mains, err := m.Store.ApprovalRepos()
	if err != nil {
		return err
	}
	for _, main := range mains {
		last, err := m.Store.LatestApproval(main)
		if err != nil {
			return err
		}
		rec, err := m.Store.GateRepoOf(main)
		if err != nil {
			return err
		}
		if last == nil || last.Seq <= rec.RetiredSeq {
			continue
		}
		// Only the stored main work tree itself: a directory inside another repository is not it.
		if _, got, err := ChecklistRepo(main); err != nil || got != main {
			continue
		}
		names, err := remoteRepoNames(main)
		if err != nil || len(names) == 0 {
			continue
		}
		if err := m.Store.AddGateRepoNames(main, names); err != nil {
			return err
		}
	}
	return nil
}

// RetireRefusal is the refusal of the merge hook of agent's session for a Bash command that runs
// `agent-jobs gate retire` ("" = it does not, or its one call carries the owner's word). The plain form is
// the owner's, in a terminal outside the agent session. The agent's form names the owner's word,
// `--owner-word "<message id>: <verbatim quote>"`, and passes only when the call is the whole command,
// one standalone simple command of plain words (guard.GateRetire.Literal), the CLI's own flag parser
// (ParseGateRetireArgs) reads the word from it, the word is well-formed (ParseOwnerWord) and --agent
// names agent, the session's own (a hook registered without an agent passes none). The hook cannot check
// the message itself: that the word is the owner's, from his direct chat and not relayed, is the agent's
// own rule (its CLAUDE.md); the CLI records it for audit.
//
// The hook is a diagnostic, not the boundary: it reads the command as text, and a shell can deliver the
// words `gate retire` in ways no reader of the text sees (an alias, `env -S`, ANSI-C quoting, a script
// file). The boundary is the CLI itself, which refuses the plain form inside any agent session
// (DetectAgentSession) and records a session's retirement as the agent's.
func RetireRefusal(command, agent string) string {
	calls, tooLong := guard.GateRetires(command)
	refuse := func(why string) string {
		return MergeGatePrefix + "agent-jobs gate retire takes a repository out of the merge gate; " + why +
			" The owner runs the plain form in a terminal outside the agent session; the agent runs it only on the " +
			"owner's own word from his direct chat (never a relayed one), as one standalone command with every word " +
			"written out and its own --agent: " + GateRetireOwnerWordForm + "."
	}
	if tooLong {
		return refuse("this command is too long to read.")
	}
	for _, c := range calls {
		args, err := ParseGateRetireArgs(c.Args)
		switch {
		case err != nil:
			return refuse("its arguments cannot be read (" + Printable(err.Error(), 200) + ").")
		case !args.HasOwnerWord:
			return refuse("without --owner-word only the owner runs it.")
		case !c.Literal:
			return refuse("with --owner-word it must be the whole command: one standalone simple command of plain or " +
				"quoted words (no chain, newline, subshell, pipe, redirection, variable, substitution, glob, brace, " +
				"tilde, backslash, $'…', sh -c, eval, go run, wrapper or assignment).")
		}
		if _, err := ParseOwnerWord(args.OwnerWord); err != nil {
			return refuse(err.Error() + ".")
		}
		switch {
		case agent == "":
			return refuse("this hook is registered without --agent, so it cannot tell whose session this is (with the " +
				"plugin, set AGENT_JOBS_AGENT in the env block of the Claude Code settings and restart the session; a " +
				"hand-registered hook is agent-jobs hook merge-gate --agent A).")
		case args.Agent != agent:
			return refuse("with --owner-word, --agent must be given and name this session's own agent (" +
				Printable(agent, 80) + "), not " + Printable(fmt.Sprintf("%q", args.Agent), 80) + ".")
		}
	}
	return ""
}

// GateRetireOwnerWordForm is the agent's form of gate retire, for messages.
const GateRetireOwnerWordForm = `agent-jobs gate retire --agent A --owner-word "<message id>: <verbatim quote>" REPO`

// GateRetireArgs are the arguments of `agent-jobs gate retire`.
type GateRetireArgs struct {
	// Agent is --agent ("" when not given: the CLI falls back to AGENT_JOBS_AGENT).
	Agent string
	// OwnerWord is --owner-word; HasOwnerWord says the flag was given (also with an empty value).
	OwnerWord    string
	HasOwnerWord bool
	// Repos are the positional arguments (the CLI wants exactly one).
	Repos []string
}

// ParseGateRetireArgs parses the words after `agent-jobs gate retire`, flags and positionals in any
// order. The CLI and the merge hook both use it, so the hook sees the owner's word exactly when the CLI
// does.
func ParseGateRetireArgs(args []string) (GateRetireArgs, error) {
	var out GateRetireArgs
	fs := flag.NewFlagSet("gate retire", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	fs.StringVar(&out.Agent, "agent", "", "agent name (env AGENT_JOBS_AGENT)")
	fs.StringVar(&out.OwnerWord, "owner-word", "", `the owner's word the agent retires on: "<message id>: <verbatim quote>"`)
	for {
		if err := fs.Parse(args); err != nil {
			return GateRetireArgs{}, err
		}
		if args = fs.Args(); len(args) == 0 {
			break
		}
		out.Repos = append(out.Repos, args[0])
		args = args[1:]
	}
	fs.Visit(func(f *flag.Flag) { out.HasOwnerWord = out.HasOwnerWord || f.Name == "owner-word" })
	return out, nil
}

// OwnerWord is the owner's word an agent retires a repository on: the id of his message and its
// verbatim quote.
type OwnerWord struct {
	MessageID string
	Quote     string
}

// maxOwnerQuote bounds the quote of an owner word, in bytes.
const maxOwnerQuote = 1000

// ParseOwnerWord reads "<message id>: <verbatim quote>": the message id a positive decimal number, the
// quote one line of at most maxOwnerQuote bytes with at least two letters or digits (so not empty, not
// only quote marks or dots). It checks the form only: nothing here can tell that the owner wrote it.
func ParseOwnerWord(s string) (OwnerWord, error) {
	bad := func(why string) (OwnerWord, error) {
		return OwnerWord{}, fmt.Errorf(`--owner-word must be "<message id>: <verbatim quote>" of the owner's message: %s`, why)
	}
	// Before anything is trimmed: a line break or another control character anywhere, also at an end.
	if !utf8.ValidString(s) || strings.ContainsFunc(s, func(r rune) bool { return unicode.IsControl(r) || r == '\u2028' || r == '\u2029' }) {
		return bad("the word must be one line of text (no line break, tab or other control character)")
	}
	id, quote, ok := strings.Cut(s, ":")
	id, quote = strings.TrimSpace(id), strings.TrimSpace(quote)
	if !ok {
		return bad("it has no colon after the message id")
	}
	if len(id) == 0 || len(id) > 18 || id[0] == '0' || strings.Trim(id, "0123456789") != "" {
		return bad("the message id is not a positive number")
	}
	if len(quote) > maxOwnerQuote {
		return bad(fmt.Sprintf("the quote is longer than %d bytes", maxOwnerQuote))
	}
	if !utf8.ValidString(quote) || strings.ContainsFunc(quote, unicode.IsControl) {
		return bad("the quote must be one line of text")
	}
	said := 0
	for _, r := range quote {
		if unicode.IsLetter(r) || unicode.IsDigit(r) {
			said++
		}
	}
	if said < 2 {
		return bad("the quote is empty")
	}
	return OwnerWord{MessageID: id, Quote: quote}, nil
}

// check is the refusal for a merge in gated repository r ("" = allowed); warning is the needs-live-check
// line when it is allowed on a pass whose verdicts list suspect tests (#106).
func (g *mergeGate) check(r *gatedRepo, call guard.GhMerge) (refusal, warning string, err error) {
	form := call.Form()
	if r.void != "" {
		return MergeGatePrefix + fmt.Sprintf("%s in %s: its checklist approval is void (%s); approve the checklist "+
			"again (checklist_set) and run release_check on the sha first.", form, Printable(r.main, 200), RedactPrintable(r.void, 200)), "", nil
	}
	where := fmt.Sprintf("%s (checklist %s v%d is approved)", Printable(r.main, 200), Printable(r.id, 80), r.version)
	switch {
	case call.DisableAuto && !call.Auto:
		return "", "", nil // gh only turns auto-merge off
	case call.Auto && call.API == guard.APIMergeGraphQL:
		return MergeGatePrefix + "gh api graphql enablePullRequestAutoMerge in " + where + ": auto-merge merges a later head; " +
			"merge without auto-merge, with expectedHeadOid of a commit release_check passed on.", "", nil
	case call.Auto:
		return MergeGatePrefix + "gh pr merge --auto in " + where + ": auto-merge merges a later head; merge without --auto, " +
			"with --match-head-commit <sha> of a commit release_check passed on.", "", nil
	case !call.HasMatchHead:
		return MergeGatePrefix + form + " in " + where + " without " + call.PinForm() + "; add the 40-hex sha " +
			"release_check passed on.", "", nil
	}
	sha := strings.ToLower(call.MatchHead)
	if !fullSHA1Re.MatchString(sha) {
		pin := map[string]string{guard.APIMergeREST: "sha", guard.APIMergeGraphQL: "expectedHeadOid"}[call.API]
		if pin == "" {
			pin = "--match-head-commit"
		}
		return MergeGatePrefix + fmt.Sprintf("%s in %s: %s %q is not a full 40-hex sha.", form, where, pin,
			Printable(call.MatchHead, 80)), "", nil
	}
	p, err := g.m.Store.ReleasePassed(r.main, sha, r.id, r.version, r.hash)
	if err != nil {
		return "", "", err
	}
	if p == nil {
		// A pass on another sha (the checklist's release) lifts the gate once it is on origin's default
		// branch: say so, a later fix PR is the usual case here.
		shipped := ""
		if s, err := g.shippedPass(r); err != nil {
			return "", "", err
		} else if s != "" {
			shipped = fmt.Sprintf(" release_check passed on %s at this checklist: once that sha is on origin's default "+
				"branch (a merge commit or a fast forward; a squash merge counts only for a branch that was up to date with "+
				"its base (the identical tree)) and fetched into %s (git fetch origin), the daemon's next tick marks the "+
				"checklist shipped and merges are no longer gated; otherwise release_check must pass on a sha on that "+
				"branch, or the owner lifts the gate with agent-jobs gate retire (owner only).", s, Printable(r.main, 200))
		}
		return MergeGatePrefix + fmt.Sprintf("%s in %s: release_check has not passed on %s at this checklist; "+
			"run release_check(repo, sha) first.%s", form, where, sha, shipped), "", nil
	}
	// Evidence stored after the pass that release_check would fail on: a newer verdict for the sha, or a
	// red manifest-check run. The pass then no longer counts until release_check runs again.
	stale, err := g.m.passStale(r, p)
	if err != nil {
		return "", "", err
	}
	if stale != "" {
		return MergeGatePrefix + fmt.Sprintf("%s in %s: the release_check pass on %s is stale (%s); run "+
			"release_check(repo, sha) again.", form, where, sha, RedactPrintable(stale, 200)), "", nil
	}
	live, err := g.m.passLiveChecks(r, p)
	if err != nil || len(live) == 0 {
		return "", "", err
	}
	return "", MergeGateWarnPrefix + RedactPrintable(fmt.Sprintf("%s in %s: release_check passed on %s; live check needed: %d test(s) "+
		"the judge could not prove offline (%s); check them on a live run.", form, Printable(r.main, 200), sha, len(live),
		quoteList(live[:min(len(live), 3)])), 900), nil
}

// repo reads the checklist state of a main work tree (cached), without the checklist lock like the
// brief reminder: a read that races a checklist_set can misjudge one call. A repository never approved,
// or retired by the owner since its latest approval, or whose valid latest approval shipped (#99), is
// not gated; one approved once stays gated (void when its checklist is not approved now, also when the
// file or the work tree is gone, and also when it shipped); a store error is returned.
func (g *mergeGate) repo(main string) (*gatedRepo, error) {
	if r, ok := g.repos[main]; ok {
		return r, nil
	}
	last, err := g.m.Store.LatestApproval(main)
	if err != nil {
		return nil, err
	}
	r := &gatedRepo{main: main}
	var rec store.GateRepo
	if last != nil {
		if rec, err = g.m.Store.GateRepoOf(main); err != nil {
			return nil, err
		}
		if last.Seq <= rec.RetiredSeq {
			r.retired = true
			g.repos[main] = r // retired: out of the gate until it is approved again
			return r, nil
		}
	}
	voided := func(why string) (*gatedRepo, error) {
		r.gated, r.void = last != nil, why
		g.repos[main] = r
		return r, nil
	}
	f, err := checklist.Read(main)
	switch {
	case err != nil:
		return voided("the brief files are unreadable: " + err.Error())
	case f.Checklist == nil && last == nil:
		g.repos[main] = r
		return r, nil
	case f.Checklist == nil:
		return voided("the work tree has no " + checklist.ChecklistRel)
	case f.Brief == nil:
		return voided("the work tree has no " + checklist.BriefRel)
	}
	text, _ := Redact(string(f.Checklist))
	c, err := checklist.Parse(text)
	if err != nil {
		return voided(checklist.ChecklistRel + " does not parse: " + err.Error())
	}
	approved, hash, reason, cur, err := g.m.ChecklistStatus(main, c, f.Brief)
	if err != nil {
		return nil, err
	}
	r.id, r.version, r.hash = c.ID, c.Version, hash
	if !approved {
		return voided(reason)
	}
	if cur != nil {
		r.seq = cur.Seq
	}
	// Shipped (#99): the daemon saw a pass at this approval on origin's default branch; the pass must still
	// count (stored, not stale), else the approval gates as before.
	if cur != nil && rec.ShippedSeq == cur.Seq && rec.ShippedSHA != "" {
		ok, err := g.m.passCounts(r, rec.ShippedSHA)
		if err != nil {
			return nil, err
		}
		if ok {
			r.shipped, r.shippedAt = rec.ShippedSHA, rec.ShippedAt
			g.repos[main] = r
			return r, nil
		}
	}
	r.gated = true
	g.repos[main] = r
	return r, nil
}

// approvedRepos are the gated repositories among those with a stored approval.
func (g *mergeGate) approvedRepos() ([]*gatedRepo, error) {
	if g.all != nil {
		return g.all, nil
	}
	mains, err := g.m.Store.ApprovalRepos()
	if err != nil {
		return nil, err
	}
	all := []*gatedRepo{}
	for _, main := range mains {
		r, err := g.repo(main)
		if err != nil {
			return nil, err
		}
		if r.gated {
			all = append(all, r)
		}
	}
	g.all = all
	return all, nil
}

// gitHubRepoName is the lower-cased OWNER/REPO of a repository as gh takes it (OWNER/REPO,
// HOST/OWNER/REPO, a URL, an scp-like git remote), "" when it names none.
func gitHubRepoName(s string) string {
	s = strings.TrimSpace(s)
	if i := strings.Index(s, "://"); i >= 0 {
		s = s[i+3:]
		if at := strings.LastIndex(strings.SplitN(s, "/", 2)[0], "@"); at >= 0 {
			s = s[at+1:]
		}
	} else if host, path, ok := strings.Cut(s, ":"); ok && !strings.Contains(host, "/") {
		s = host + "/" + path // git@github.com:owner/repo.git
	}
	s = strings.TrimSuffix(strings.TrimSuffix(s, "/"), ".git")
	parts := strings.Split(s, "/")
	if len(parts) < 2 {
		return ""
	}
	owner, name := parts[len(parts)-2], parts[len(parts)-1]
	if owner == "" || name == "" || len(parts) > 3 {
		return ""
	}
	return strings.ToLower(owner + "/" + name)
}

// remoteRepoNames are the OWNER/REPO names of a work tree's remotes.
func remoteRepoNames(dir string) ([]string, error) {
	out, err := git(dir, "remote", "-v")
	if err != nil {
		return nil, err
	}
	var names []string
	for _, line := range strings.Split(out, "\n") {
		f := strings.Fields(line)
		if len(f) < 2 {
			continue
		}
		if n := gitHubRepoName(f[1]); n != "" && !slices.Contains(names, n) {
			names = append(names, n)
		}
	}
	return names, nil
}

// RetireGate takes a repository out of the merge gate (owner CLI `agent-jobs gate retire`, no MCP tool):
// path is its main work tree as stored, or any work tree of it while one exists. It returns the stored
// repository; store.ErrNotGated when none of path's forms has a stored approval. A later approval of the
// repository gates it again. The retirement is appended to the audit log as the owner's: the caller makes
// sure it is (the CLI refuses this form inside an agent session, DetectAgentSession).
func (m *Manager) RetireGate(path string) (string, error) {
	return m.retireGate(path, func(repo string) error {
		_, err := m.Store.RetireGateRepo(repo)
		return err
	})
}

// RetireGateOnOwnerWord is RetireGate run by this agent on the owner's recorded word (`agent-jobs gate
// retire --owner-word`): the audit log names the agent, the message id, the quote and session, the agent
// session the command ran in as the caller found it (the zero value when it found none). A word that
// ParseOwnerWord would refuse retires nothing.
func (m *Manager) RetireGateOnOwnerWord(path string, w OwnerWord, session AgentSession) (string, error) {
	w, err := ParseOwnerWord(w.MessageID + ": " + w.Quote)
	if err != nil {
		return "", err
	}
	return m.retireGate(path, func(repo string) error {
		_, err := m.Store.RetireGateRepoOnOwnerWord(repo, store.GateOwnerWord{Agent: m.Agent, MessageID: w.MessageID, Quote: w.Quote,
			Session: session.Record()}, m.Now())
		return err
	})
}

// retireGate runs retire on the first form of path (its main work tree, then path as written) that has
// a stored approval.
func (m *Manager) retireGate(path string, retire func(repo string) error) (string, error) {
	if path == "" || !filepath.IsAbs(path) {
		return "", fmt.Errorf("repo %q must be an absolute path", path)
	}
	forms := []string{filepath.Clean(path)}
	if _, main, err := ChecklistRepo(path); err == nil && main != forms[0] {
		forms = append([]string{main}, forms...)
	}
	for _, repo := range forms {
		err := retire(repo)
		if errors.Is(err, store.ErrNotGated) {
			continue
		}
		return repo, err
	}
	return "", fmt.Errorf("%s: %w", Printable(path, 200), store.ErrNotGated)
}
