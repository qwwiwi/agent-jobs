package jobs

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"golang.org/x/sys/unix"
)

const auditGitMaxOutput = 8 << 20

var (
	auditGitTimeout = 30 * time.Second
	errAuditGit     = errors.New("audit git unable to verify repository data")
)

type auditMatch uint8

const (
	auditUnknown auditMatch = iota
	auditAbsent
	auditPresent
)

type auditGit struct {
	ctx  context.Context
	repo string
}

func (g auditGit) run(args ...string) (string, int, error) {
	out, err := g.command(auditGitTimeout, false, args...)
	if g.ctx.Err() == nil && err == nil {
		return out, 0, nil
	}
	var exit *exec.ExitError
	if errors.As(err, &exit) {
		return "", exit.ExitCode(), nil
	}
	return "", -1, errAuditGit
}

func (g auditGit) command(timeout time.Duration, fetch bool, args ...string) (string, error) {
	ctx, cancel := context.WithTimeout(g.ctx, timeout)
	defer cancel()
	if ctx.Err() != nil {
		return "", errAuditGit
	}
	protocols := ""
	if fetch {
		protocols = "file:git:http:https:ssh"
	}
	// A nonexistent graft file disables grafts without Git's deprecated-file advice.
	env := append(daemonGitEnv(), "GIT_GRAFT_FILE="+filepath.Join(os.DevNull, "agent-jobs-grafts"), "GIT_OPTIONAL_LOCKS=0",
		"GIT_NO_LAZY_FETCH=1", "GIT_ALLOW_PROTOCOL="+protocols, "GIT_ASKPASS="+os.DevNull,
		"SSH_ASKPASS="+os.DevNull, "GIT_SSH_VARIANT=ssh")
	out := &limitedBuffer{max: auditGitMaxOutput + 1}
	diagnostic := &limitedBuffer{max: 1}
	argv := append([]string{"-C", g.repo, noReplace, "--literal-pathspecs",
		"-c", "core.commitGraph=false"}, args...)
	p, err := startDaemonCommand(exec.Command("git", argv...), "watcher audit git", "", env,
		func(c *exec.Cmd) {
			c.Stdout = out
			if !fetch {
				c.Stderr = diagnostic
			}
		}, false)
	if err != nil {
		return "", errAuditGit
	}
	p.mu.Lock()
	if !p.reaped {
		_ = unix.Setpriority(unix.PRIO_PROCESS, p.cmd.Process.Pid, 10)
	}
	p.mu.Unlock()
	err = p.wait(ctx)
	if errors.Is(err, errGitTimeout) {
		return "", err
	}
	if ctx.Err() != nil || len(out.Bytes()) > auditGitMaxOutput || len(diagnostic.Bytes()) != 0 {
		return "", errAuditGit
	}
	return out.String(), err
}

func (g auditGit) output(args ...string) (string, error) {
	out, code, err := g.run(args...)
	if err != nil || code != 0 {
		return "", errAuditGit
	}
	return out, nil
}

func (g auditGit) commit(ref string) (string, error) {
	out, code, err := g.run("rev-parse", "--verify", "-q", "--end-of-options", ref+"^{commit}")
	if err == nil && code == 1 {
		return "", nil
	}
	sha := strings.TrimSpace(out)
	if err != nil || code != 0 || !commitSHARe.MatchString(sha) {
		return "", errAuditGit
	}
	return sha, nil
}

func (g auditGit) ancestor(ancestor, tip string) (bool, error) {
	_, code, err := g.run("merge-base", "--is-ancestor", ancestor, tip)
	if err != nil || (code != 0 && code != 1) {
		return false, errAuditGit
	}
	return code == 0, nil
}

// Keep the originDefaultRef order. With no remote, a named local default is evidence
// even when the owner has another branch checked out.
func (g auditGit) mainRef(origin bool) (string, error) {
	prefix := "refs/heads/"
	var candidates []string
	if origin {
		prefix = "refs/remotes/origin/"
		out, code, err := g.run("symbolic-ref", "-q", prefix+"HEAD")
		if err != nil || (code != 0 && code != 1) {
			return "", errAuditGit
		}
		if ref := strings.TrimSpace(out); code == 0 && strings.HasPrefix(ref, prefix) {
			candidates = append(candidates, ref)
		}
	} else {
		out, code, err := g.run("config", "--get", "init.defaultBranch")
		if err != nil || (code != 0 && code != 1) {
			return "", errAuditGit
		}
		if name := strings.TrimSpace(out); code == 0 && name != "" {
			candidates = append(candidates, prefix+name)
		}
	}
	for _, ref := range append(candidates, prefix+"main", prefix+"master") {
		if sha, err := g.commit(ref); err != nil || sha != "" {
			return ref, err
		}
	}
	return "", nil
}

func (g auditGit) canFetch(common string) bool {
	// Fetching through a shared object directory is outside the opt-in. The command also
	// drops all inherited GIT_* overrides, including GIT_OBJECT_DIRECTORY and alternates.
	objects := filepath.Join(common, "objects")
	resolved, err := filepath.EvalSymlinks(objects)
	if err != nil || resolved != objects {
		return false
	}
	for _, name := range []string{"alternates", "http-alternates"} {
		if _, err := os.Lstat(filepath.Join(objects, "info", name)); !errors.Is(err, os.ErrNotExist) {
			return false
		}
	}
	return true
}

func (g auditGit) fetch(ref string) error {
	branch, ok := strings.CutPrefix(ref, "refs/remotes/origin/")
	if !ok || branch == "" || branch == "HEAD" {
		return errAuditGit
	}
	_, err := g.command(40*time.Second, true, "fetch", "--atomic", "--no-tags", "--no-prune",
		"--no-prune-tags", "--no-recurse-submodules", "--no-auto-maintenance", "--no-write-commit-graph",
		"--no-write-fetch-head", "--refmap=", "--upload-pack=git-upload-pack", "--",
		"origin", "+refs/heads/"+branch+":"+ref)
	if err != nil {
		return errAuditGit
	}
	return nil
}

// contains applies ancestry, the same history/tree test as shippedOn, then cherry and
// current file text. It propagates unexpected Git exits, since a false answer could open lost.
func (g auditGit) contains(base, head, tip string) (auditMatch, error) {
	ancestor, err := g.ancestor(head, tip)
	if err != nil || ancestor {
		if ancestor {
			return auditPresent, nil
		}
		return auditUnknown, err
	}
	tree, err := g.output("rev-parse", "--verify", head+"^{tree}")
	if err != nil {
		return auditUnknown, err
	}
	history, err := g.output("log", "--no-show-signature", "--format=%T", tip, "^"+head)
	if err != nil {
		return auditUnknown, err
	}
	for line := range strings.SplitSeq(history, "\n") {
		if line == strings.TrimSpace(tree) {
			return auditPresent, nil
		}
	}
	if base == "" || base == head {
		return auditUnknown, nil
	}
	ancestor, err = g.ancestor(base, head)
	if err != nil || !ancestor {
		return auditUnknown, err
	}
	cherry, err := g.output("cherry", tip, head, base)
	if err != nil {
		return auditUnknown, err
	}
	if cherry = strings.TrimSpace(cherry); cherry != "" {
		all := true
		for line := range strings.SplitSeq(cherry, "\n") {
			mark, sha, ok := strings.Cut(line, " ")
			if !ok || (mark != "+" && mark != "-") || !commitSHARe.MatchString(sha) {
				return auditUnknown, errAuditGit
			}
			all = all && mark == "-"
		}
		if all {
			// Git cherry omits merges, including changes introduced by a merge resolution.
			merges, err := g.output("rev-list", "--merges", "--max-count=1", base+".."+head)
			if err != nil {
				return auditUnknown, err
			}
			if merges == "" {
				return auditPresent, nil
			}
		}
	}
	match, err := g.matchLines(base, head, tip)
	if match == auditAbsent && err == nil {
		// If the original base vanished from main's history, a small line overlap
		// could be a rewrite of the surrounding work rather than a missing result.
		sharedBase, err := g.ancestor(base, tip)
		if !sharedBase {
			return auditUnknown, err
		}
	}
	return match, err
}

func auditRegularMode(mode string) bool {
	return mode == "000000" || mode == "100644" || mode == "100755"
}

func (g auditGit) matchLines(base, head, tip string) (auditMatch, error) {
	raw, err := g.output("diff", "--raw", "-z", "--no-abbrev", "--no-renames",
		"--no-ext-diff", "--no-textconv", "--ignore-submodules=none", base, head, "--")
	if err != nil {
		return auditUnknown, err
	}
	count, present, possible := 0, 0, 0
	for raw != "" {
		header, rest, ok := strings.Cut(raw, "\x00")
		if !ok {
			return auditUnknown, errAuditGit
		}
		path, remaining, ok := strings.Cut(rest, "\x00")
		fields := strings.Fields(header)
		if !ok || len(fields) != 5 || path == "" || !strings.HasPrefix(fields[0], ":") {
			return auditUnknown, errAuditGit
		}
		raw = remaining
		before, after := strings.TrimPrefix(fields[0], ":"), fields[1]
		if !auditRegularMode(before) || !auditRegularMode(after) || after == "000000" ||
			(before != "000000" && before != after) {
			return auditUnknown, nil
		}
		added, err := g.addedLines(base, head, path)
		if err != nil || len(added) == 0 {
			return auditUnknown, err
		}

		lines, exists, err := g.treeLines(tip, path)
		if err != nil {
			return auditUnknown, err
		}
		if !exists && before != "000000" {
			// A previously existing path may have been renamed on the target branch.
			return auditUnknown, nil
		}
		var old map[string]int
		if before != "000000" {
			blob, err := g.output("cat-file", "blob", fields[2])
			if err != nil {
				return auditUnknown, err
			}
			old = auditLineCounts(blob)
		}
		for line, n := range added {
			count += n
			present += min(n, max(0, lines[line]-old[line]))
			possible += min(n, lines[line])
		}
	}
	switch {
	case count < 10:
		return auditUnknown, nil
	case present*10 >= count*9:
		return auditPresent, nil
	case possible*10 <= count:
		return auditAbsent, nil
	default:
		return auditUnknown, nil
	}
}

func (g auditGit) addedLines(base, head, path string) (map[string]int, error) {
	patch, err := g.output("diff", "--no-ext-diff", "--no-textconv", "--no-color", "--no-renames",
		"--no-indent-heuristic", "--diff-algorithm=myers", "--output-indicator-new=+",
		"--output-indicator-old=-", "--output-indicator-context= ", "--inter-hunk-context=0",
		"-U0", base, head, "--", path)
	if err != nil {
		return nil, err
	}
	if strings.ContainsRune(patch, 0) {
		return nil, nil
	}
	added := make(map[string]int)
	hunk := false
	for line := range strings.SplitSeq(patch, "\n") {
		if strings.HasPrefix(line, "@@ ") {
			hunk = true
		}
		if hunk && strings.HasPrefix(line, "+") {
			added[line[1:]]++
		}
	}
	return added, nil
}

func (g auditGit) treeLines(tip, path string) (map[string]int, bool, error) {
	entry, err := g.output("ls-tree", "-z", tip, "--", path)
	if err != nil || entry == "" {
		return nil, false, err
	}
	meta, name, ok := strings.Cut(entry, "\t")
	modeSHA := strings.Fields(meta)
	if !ok || name != path+"\x00" || len(modeSHA) != 3 || modeSHA[1] != "blob" ||
		!auditRegularMode(modeSHA[0]) || !commitSHARe.MatchString(modeSHA[2]) {
		return nil, false, errAuditGit
	}
	out, err := g.output("cat-file", "blob", modeSHA[2])
	if err != nil {
		return nil, false, err
	}
	if strings.ContainsRune(out, 0) {
		return nil, false, errAuditGit
	}
	return auditLineCounts(out), true, nil
}

func auditLineCounts(text string) map[string]int {
	counts := make(map[string]int)
	for line := range strings.SplitSeq(strings.TrimSuffix(text, "\n"), "\n") {
		if text != "" {
			counts[line]++
		}
	}
	return counts
}

func (g auditGit) remoteContains(head, mainRef string) (bool, error) {
	out, err := g.output("for-each-ref", "--contains="+head, "--format=%(refname)%09%(symref)", "refs/remotes/")
	if err != nil {
		return false, err
	}
	for line := range strings.SplitSeq(strings.TrimSuffix(out, "\n"), "\n") {
		ref, target, _ := strings.Cut(line, "\t")
		if ref != "" && ref != mainRef && target == "" {
			return true, nil
		}
	}
	return false, nil
}

func (g auditGit) mergeBase(main, head string) (string, error) {
	out, code, err := g.run("merge-base", "--all", main, head)
	if err == nil && code == 1 {
		return "", nil
	}
	if err != nil || code != 0 {
		return "", errAuditGit
	}
	base := strings.TrimSpace(out)
	if !commitSHARe.MatchString(base) {
		return "", nil
	}
	return base, nil
}

// Deployment helpers are trusted owner configuration. Keep their output out of logs and
// accept exactly one full commit ID which also resolves in this clone.
func (g auditGit) deployedCommand(argv []string) string {
	ctx, cancel := context.WithTimeout(g.ctx, 20*time.Second)
	defer cancel()
	out := &limitedBuffer{max: 513}
	p, err := startDaemonCommand(exec.Command(argv[0], argv[1:]...), "watcher deployed command",
		g.repo, daemonGitEnv(), func(c *exec.Cmd) { c.Stdout = out }, false)
	if err != nil || p.wait(ctx) != nil || ctx.Err() != nil || len(out.Bytes()) > 512 {
		return ""
	}
	sha := strings.TrimSpace(out.String())
	if !commitSHARe.MatchString(sha) {
		return ""
	}
	if commit, err := g.commit(sha); err == nil && commit == sha {
		return commit
	}
	return ""
}

func (g auditGit) clone() (common string, err error) {
	if _, err := os.Lstat(filepath.Join(g.repo, ".git")); err != nil {
		return "", nil
	}
	out, err := g.output("rev-parse", "--path-format=absolute", "--show-toplevel", "--git-common-dir", "--is-shallow-repository")
	if err != nil {
		return "", err
	}
	info := strings.Split(strings.TrimSuffix(out, "\n"), "\n")
	if len(info) != 3 || info[0] != g.repo || info[2] != "false" || !filepath.IsAbs(info[1]) {
		return "", nil
	}
	out, code, err := g.run("config", "--get-regexp", `^(extensions\.partialclone|remote\..*\.promisor)$`)
	if err != nil || (code != 0 && code != 1) {
		return "", errAuditGit
	}
	if out != "" {
		return "", nil
	}
	common, err = filepath.EvalSymlinks(info[1])
	if err != nil {
		return "", fmt.Errorf("%w: git common directory", errAuditGit)
	}
	return common, nil
}
