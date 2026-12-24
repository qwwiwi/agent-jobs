package jobs

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"regexp"
	"strings"

	"github.com/qwwiwi/agent-jobs/internal/casefold"
)

// Which directories the nested-repository scan of a codex commit may leave unread (issue 235: installed
// dependencies ran it over its entry limit). A directory is skipped only when git itself never enters
// it, and no rule the job wrote can bring that about:
//   - the index names nothing at or under it (git checks tracked files and submodules wherever they are;
//     names compared case-folded when core.ignoreCase is set, as git then does);
//   - it is not below a submodule entry (check-ignore fails on such a path, so it is not asked: what
//     the job made inside a submodule that is not checked out is scanned);
//   - the worktree's ignore rules, the ones `git status` and `git add` are about to use, ignore it (so a
//     negation the job wrote keeps it scanned);
//   - the .gitignore files of the job's base commit (with info/exclude and the excludes file of the git
//     config, none of which the job writes) ignore it too (so a rule the job added does not count).

// codexTreeListMax caps the output of the git commands that list the index or the base commit's tree.
const codexTreeListMax = 64 << 20

var gitObjectID = regexp.MustCompile(`^(?:[0-9a-f]{40}|[0-9a-f]{64})$`)

// codexGit runs git on the job's repository with tree as work tree and working directory, stdin as its
// input and at most limit bytes of output.
type codexGit func(tree, stdin string, limit int, args ...string) (string, error)

// codexIgnore answers which directories of a codex job's worktree the scan may skip. It reads the index
// and builds the base rules only when first needed.
type codexIgnore struct {
	git     codexGit
	jobDir  string
	work    string
	tracked map[string]bool // index paths and their parent directories, as key returns them
	modules map[string]bool // the index's submodule entries (mode 160000), as key returns them
	fold    bool            // core.ignoreCase: git takes names that differ only in case for one
	base    string          // a scratch tree holding the base commit's .gitignore files
}

// close removes the scratch tree.
func (c *codexIgnore) close() {
	if c.base != "" {
		_ = os.RemoveAll(c.base)
	}
}

// key is path p as tracked holds it.
func (c *codexIgnore) key(p string) string {
	if c.fold {
		return casefold.Fold(p)
	}
	return p
}

// readIndex fills tracked and modules.
func (c *codexIgnore) readIndex() error {
	v, err := c.git(c.work, "", 4<<10, "config", "--type=bool", "--get", "core.ignoreCase")
	var exit *exec.ExitError
	if err != nil && !(errors.As(err, &exit) && exit.ExitCode() == 1) { // 1: not set
		return err
	}
	c.fold = strings.TrimSpace(v) == "true"
	out, err := c.git(c.work, "", codexTreeListMax, "ls-files", "-s", "-z")
	if err != nil {
		return err
	}
	c.tracked, c.modules = map[string]bool{}, map[string]bool{}
	for _, rec := range strings.Split(out, "\x00") {
		meta, p, ok := strings.Cut(rec, "\t") // «mode object stage<TAB>path»
		if !ok {
			continue
		}
		if strings.HasPrefix(meta, "160000 ") {
			c.modules[c.key(p)] = true
		}
		for p = c.key(p); p != "" && p != "." && !c.tracked[p]; p = path.Dir(p) {
			c.tracked[p] = true
		}
	}
	return nil
}

// inModule reports whether directory d is below a submodule entry of the index.
func (c *codexIgnore) inModule(d string) bool {
	for p := path.Dir(c.key(d)); p != "."; p = path.Dir(p) {
		if c.modules[p] {
			return true
		}
	}
	return false
}

// skip returns those of dirs (relative to the worktree, slash-separated) that the scan may leave unread.
// It runs no filter and enters no submodule: ls-files reads the index, check-ignore the ignore files.
func (c *codexIgnore) skip(dirs []string) (map[string]bool, error) {
	if c.tracked == nil {
		if err := c.readIndex(); err != nil {
			return nil, err
		}
	}
	var untracked []string
	for _, d := range dirs {
		if !c.tracked[c.key(d)] && !c.inModule(d) {
			untracked = append(untracked, d)
		}
	}
	// With the index, as `git add` and `git status` read the rules: a .gitignore that a sparse checkout left
	// out of the worktree (skip-worktree) counts, from its index entry. --no-index would miss it.
	now, err := c.ignored(c.work, untracked, "check-ignore", "--stdin", "-z")
	if err != nil || len(now) == 0 {
		return nil, err
	}
	if c.base == "" {
		if err := c.writeBaseRules(); err != nil {
			return nil, fmt.Errorf("the base commit's ignore rules: %w", err)
		}
	}
	// check-ignore matches a directory rule only against a directory that exists. (A trailing slash
	// instead would make "dir/*" ignore dir itself.) One that cannot be made is scanned.
	var made []string
	for _, d := range now {
		if os.MkdirAll(filepath.Join(c.base, filepath.FromSlash(d)), 0o700) == nil {
			made = append(made, d)
		}
	}
	// Without the index, which describes the worktree and not this tree of base rules.
	both, err := c.ignored(c.base, made, "check-ignore", "--no-index", "--stdin", "-z")
	if err != nil {
		return nil, err
	}
	skip := make(map[string]bool, len(both))
	for _, d := range both {
		skip[d] = true
	}
	return skip, nil
}

// ignored returns those of dirs that the ignore rules of tree ignore, as the check-ignore command args says.
func (c *codexIgnore) ignored(tree string, dirs []string, args ...string) ([]string, error) {
	if len(dirs) == 0 {
		return nil, nil
	}
	// "./" keeps a name that starts with ':' from being read as pathspec magic.
	var in strings.Builder
	for _, d := range dirs {
		in.WriteString("./" + d + "\x00")
	}
	out, err := c.git(tree, in.String(), in.Len(), args...)
	var exit *exec.ExitError
	if errors.As(err, &exit) && exit.ExitCode() == 1 { // none is ignored
		return nil, nil
	} else if err != nil {
		return nil, err
	}
	var ignored []string
	for _, p := range strings.Split(out, "\x00") {
		if p != "" {
			ignored = append(ignored, strings.TrimPrefix(p, "./"))
		}
	}
	return ignored, nil
}

// writeBaseRules makes the scratch tree (in the job dir, which the job cannot write) with the .gitignore
// files of the job's base commit as prepare recorded it: not HEAD, which holds what an earlier attempt
// wrote. A .gitignore that is a link is left out, as git does not follow one.
func (c *codexIgnore) writeBaseRules() error {
	b, err := readSmall(filepath.Join(c.jobDir, "base_commit"), 100)
	if err != nil {
		return err
	}
	commit := strings.TrimSpace(b)
	if !gitObjectID.MatchString(commit) {
		return errors.New("base_commit is not a commit id")
	}
	out, err := c.git(c.work, "", codexTreeListMax, "ls-tree", "-r", "-z", "--full-tree", commit)
	if err != nil {
		return err
	}
	if c.base, err = os.MkdirTemp(c.jobDir, "base-ignore-"); err != nil {
		return err
	}
	for _, rec := range strings.Split(out, "\x00") {
		meta, name, ok := strings.Cut(rec, "\t")
		f := strings.Fields(meta)
		if !ok || len(f) != 3 || path.Base(name) != ".gitignore" || (f[0] != "100644" && f[0] != "100755") {
			continue
		}
		if !filepath.IsLocal(filepath.FromSlash(name)) {
			return fmt.Errorf("unsafe path %s in the base commit", Printable(name, 200))
		}
		text, err := c.git(c.work, "", codexCommitOutputMax, "cat-file", "blob", f[2])
		if err != nil {
			return err
		}
		p := filepath.Join(c.base, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
			return err
		}
		if err := os.WriteFile(p, []byte(text), 0o600); err != nil {
			return err
		}
	}
	return nil
}

// Prefixes of commitCodexWork's lines for work it did not commit.
const (
	codexSkippedPrefix = "codex commit skipped: "
	codexFailedPrefix  = "codex commit failed, "
)

// codexSkipReason is why line, commitCodexWork's, says the job's changes were not committed, as one field
// of the job-done line: redacted, on one line, without the separators " · " and ";" (it holds file names
// and git's messages, which the job chooses). "" = committed, or nothing to commit.
func codexSkipReason(line string) string {
	reason, ok := strings.CutPrefix(line, codexSkippedPrefix)
	if !ok {
		reason, ok = strings.CutPrefix(line, codexFailedPrefix)
	}
	if !ok {
		return ""
	}
	return commitSkipField(reason)
}

// commitSkipField makes reason fit the job-done line (see codexSkipReason).
func commitSkipField(reason string) string {
	return strings.NewReplacer("·", "-", ";", ",").Replace(RedactPrintable(reason, 200))
}

// commitSkippedMark starts the field of the job-done line for a job whose changes were not committed. Its
// reason has a column of its own (store.Job.CommitSkipped, from the wrapper's record only) and is never
// put into the job's error, which is searched for other notes (spellsNote).
const commitSkippedMark = "commit skipped: "

// spellsNote reports whether text the job chose holds a note that is looked for in a job's error, so that
// recorded there it would read as the wrapper's or the daemon's own.
func spellsNote(text string) bool {
	return strings.Contains(text, ReasonSurvivors) || strings.Contains(text, ReviewChangedWarning) ||
		strings.Contains(text, NotLoggedInNote) || OffContractNote(text) != ""
}
