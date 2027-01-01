package land

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"
)

func cleanEnv() []string {
	var env []string
	for _, key := range []string{"PATH", "LANG", "LC_ALL", "TZ"} {
		if v, ok := os.LookupEnv(key); ok {
			env = append(env, key+"="+v)
		}
	}
	return env
}

func addEnv(env []string, keys ...string) []string {
	for _, key := range keys {
		if v, ok := os.LookupEnv(key); ok {
			env = append(env, key+"="+v)
		}
	}
	return env
}

const commandOutputLimit = 16 << 20

type boundedOutput struct {
	buf      bytes.Buffer
	exceeded bool
}

func (w *boundedOutput) Write(p []byte) (int, error) {
	remaining := commandOutputLimit - w.buf.Len()
	if len(p) > remaining {
		w.exceeded = true
		p = p[:remaining]
		n, _ := w.buf.Write(p)
		return n, errors.New("command output limit exceeded")
	}
	return w.buf.Write(p)
}

func command(ctx context.Context, dir string, env []string, input []byte, exe string, args ...string) ([]byte, int) {
	ctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	cmd := exec.CommandContext(ctx, exe, args...)
	cmd.Dir, cmd.Env = dir, env
	cmd.Stdin = bytes.NewReader(input)
	cmd.Stderr = io.Discard
	cmd.WaitDelay = 2 * time.Second
	var out boundedOutput
	cmd.Stdout = &out
	err := cmd.Run()
	if out.exceeded {
		return nil, 125
	}
	if err == nil {
		return out.buf.Bytes(), 0
	}
	return nil, commandExit(ctx, err)
}

func commandExit(ctx context.Context, err error) int {
	if ctx.Err() != nil {
		return 124
	}
	if err == nil {
		return 0
	}
	var exit *exec.ExitError
	if errors.As(err, &exit) {
		return exit.ExitCode()
	}
	return 127
}

type git struct {
	dir    string
	frozen bool
	hooks  string
}

func (g git) invoke(ctx context.Context, input []byte, identity Identity, args ...string) ([]byte, int) {
	env := addEnv(cleanEnv(), "HOME", "XDG_CONFIG_HOME")
	if g.frozen {
		env = append(addEnv(cleanEnv(), "SSH_AUTH_SOCK"),
			"GIT_CONFIG_GLOBAL="+os.DevNull, "GIT_CONFIG_NOSYSTEM=1", "GIT_TERMINAL_PROMPT=0",
			"GIT_ALLOW_PROTOCOL=file:https:ssh", "GIT_SSH_COMMAND=ssh -F "+os.DevNull+" -oBatchMode=yes -oStrictHostKeyChecking=yes")
	}
	if identity.Name != "" {
		env = append(env, "GIT_AUTHOR_NAME="+identity.Name, "GIT_AUTHOR_EMAIL="+identity.Email,
			"GIT_COMMITTER_NAME="+identity.Name, "GIT_COMMITTER_EMAIL="+identity.Email,
			"GIT_AUTHOR_DATE=2000-01-01T00:00:00Z", "GIT_COMMITTER_DATE=2000-01-01T00:00:00Z")
	}
	hooks := g.hooks
	if hooks == "" {
		hooks = os.DevNull
	}
	opts := []string{"--no-replace-objects", "-c", "core.hooksPath=" + hooks, "-c", "core.fsmonitor=false",
		"-c", "http.followRedirects=false", "-c", "credential.helper="}
	return command(ctx, g.dir, env, input, "git", append(opts, args...)...)
}

func (g git) read(ctx context.Context, args ...string) (string, error) {
	out, code := g.invoke(ctx, nil, Identity{}, args...)
	if code != 0 {
		return "", fmt.Errorf("git %s exit=%d", args[0], code)
	}
	return strings.TrimSuffix(string(out), "\n"), nil
}

var landingRef = regexp.MustCompile(`^refs/heads/land/[a-f0-9]{32}-[1-9][0-9]*$`)

// Git passes the server's advertised old SHA to pre-push and uses that same
// SHA in the server-side update transaction. Permit only the expected creation
// or deletion, including when a ref changes between ls-remote and push.
func (g git) changeLandingRef(ctx context.Context, dst, ref, old, next string) error {
	if !g.frozen || !landingRef.MatchString(ref) ||
		!(old == "" && fullSHA.MatchString(next) || fullSHA.MatchString(old) && next == "") {
		return errors.New("invalid landing ref change")
	}
	refspec := next + ":" + ref
	status := "*"
	zero := strings.Repeat("0", 40)
	if old == "" {
		old = zero
	} else {
		next, status = zero, "-"
	}
	dir, err := os.MkdirTemp(g.dir, "landing-hook-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(dir)
	hook := fmt.Sprintf(`#!/bin/sh
IFS=' ' read -r local_ref local_sha remote_ref remote_sha || exit 1
[ "$local_sha" = '%s' ] && [ "$remote_ref" = '%s' ] && [ "$remote_sha" = '%s' ] || exit 1
if IFS= read -r extra; then exit 1; fi
exit 0
`, next, ref, old)
	if err := os.WriteFile(filepath.Join(dir, "pre-push"), []byte(hook), 0700); err != nil {
		return err
	}
	g.hooks = dir
	out, err := g.read(ctx, "push", "--porcelain", "--", dst, refspec)
	if err != nil {
		return err
	}
	for line := range strings.SplitSeq(out, "\n") {
		if strings.HasPrefix(line, status+"\t") {
			return nil
		}
	}
	return errors.New("provider did not acknowledge a landing ref change")
}

func checkoutRoot(ctx context.Context, dir string) (string, error) {
	dir, err := filepath.Abs(dir)
	if err != nil {
		return "", err
	}
	top, err := (git{dir: dir}).read(ctx, "rev-parse", "--show-toplevel")
	if err != nil {
		return "", errors.New("source must be a Git checkout")
	}
	return filepath.EvalSymlinks(top)
}

func verifyBranch(ctx context.Context, r Request, p Profile) error {
	if r.Branch == p.Target || strings.HasPrefix(r.Branch, "land/") || !safeText(r.Branch) ||
		strings.HasPrefix(r.Branch, "-") || !fullSHA.MatchString(r.Head) {
		return errors.New("invalid source branch or full head SHA")
	}
	src := git{dir: r.Repo}
	for _, branch := range []string{r.Branch, p.Target} {
		if _, err := src.read(ctx, "check-ref-format", "refs/heads/"+branch); err != nil {
			return errors.New("invalid branch name")
		}
	}
	tip, err := src.read(ctx, "show-ref", "--verify", "--hash", "refs/heads/"+r.Branch)
	if err != nil || tip != r.Head {
		return errors.New("source branch no longer matches the requested head")
	}
	return nil
}

// Git expands insteadOf and pushInsteadOf here. These reads never make a network
// connection. No later transport command uses a remote name or this config.
func verifyDestinations(ctx context.Context, r Request, p Profile) error {
	src := git{dir: r.Repo}
	fetch, err := src.read(ctx, "remote", "get-url", "--all", "--", p.Remote)
	if err != nil || fetch != p.FetchURL {
		return errors.New("effective fetch URL differs from landing profile")
	}
	push, err := src.read(ctx, "remote", "get-url", "--push", "--all", "--", p.Remote)
	if err != nil || !slices.Equal(strings.Split(push, "\n"), p.PushURLs) {
		return errors.New("effective push URLs differ from landing profile")
	}
	for _, u := range append([]string{p.FetchURL}, p.PushURLs...) {
		if filepath.IsAbs(u) {
			resolved, err := filepath.EvalSymlinks(u)
			if err != nil || resolved != u {
				return errors.New("local landing destination is missing or redirected")
			}
		}
	}
	return nil
}

func openBare(ctx context.Context, parent string) (git, func(), error) {
	dir, err := os.MkdirTemp(parent, "transport-")
	if err != nil {
		return git{}, nil, err
	}
	remove := func() { _ = os.RemoveAll(dir) }
	g := git{dir: dir, frozen: true}
	if _, err = g.read(ctx, "init", "--bare", "--template=", "--object-format=sha1", "."); err != nil {
		remove()
		return git{}, nil, err
	}
	return g, remove, nil
}

func (g git) fetch(ctx context.Context, url, src, dst string) error {
	_, err := g.read(ctx, "fetch", "--no-tags", "--no-recurse-submodules", "--no-write-fetch-head", "--", url, src+":"+dst)
	return err
}

func (g git) remoteRef(ctx context.Context, url, ref string) (string, error) {
	out, code := g.invoke(ctx, nil, Identity{}, "ls-remote", "--exit-code", "--refs", "--", url, ref)
	if code == 2 {
		return "", nil
	}
	sha, suffix, ok := strings.Cut(strings.TrimSuffix(string(out), "\n"), "\t")
	if code != 0 || !ok || suffix != ref || !fullSHA.MatchString(sha) {
		return "", fmt.Errorf("read remote ref failed (exit=%d)", code)
	}
	return sha, nil
}

func (g git) ancestor(ctx context.Context, base, head string) (bool, error) {
	_, code := g.invoke(ctx, nil, Identity{}, "merge-base", "--is-ancestor", base, head)
	if code > 1 || code < 0 {
		return false, errors.New("cannot establish commit ancestry")
	}
	return code == 0, nil
}

type overlapError struct{}

func (overlapError) Error() string {
	return "base and reviewed branch changed the same files or Go package; review the integration before landing"
}

func (g git) integration(ctx context.Context, base, head string, author Identity) (string, string, error) {
	bases, err := g.read(ctx, "merge-base", "--all", base, head)
	if err != nil || !fullSHA.MatchString(bases) {
		return "", "", errors.New("integration requires one merge base")
	}
	if bases == head {
		return "", "", errors.New("requested head is already on target")
	}
	if bases == base {
		tree, err := g.read(ctx, "rev-parse", head+"^{tree}")
		return head, tree, err
	}
	paths := func(sha string) ([]string, error) {
		raw, err := g.read(ctx, "diff", "--name-only", "--no-renames", "-z", bases, sha, "--")
		return strings.Split(strings.TrimSuffix(raw, "\x00"), "\x00"), err
	}
	left, err := paths(base)
	if err != nil {
		return "", "", err
	}
	right, err := paths(head)
	if err != nil {
		return "", "", err
	}
	files := make(map[string]bool)
	baseDirs := make(map[string]bool)
	for _, name := range left {
		if name != "" {
			files[name] = true
			dir := path.Dir(name)
			baseDirs[dir] = baseDirs[dir] || path.Ext(name) == ".go"
		}
	}
	sharedDirs := make(map[string]bool)
	for _, name := range right {
		if name == "" {
			continue
		}
		dir := path.Dir(name)
		touchedGo, sameDir := baseDirs[dir]
		if files[name] || sameDir && (touchedGo || path.Ext(name) == ".go") {
			return "", "", overlapError{}
		}
		if sameDir {
			sharedDirs[dir] = true
		}
	}
	for dir := range sharedDirs {
		args := []string{"ls-tree", "--name-only", "-z", bases}
		if dir != "." {
			args = append(args, "--", ":(literal)"+dir+"/")
		}
		entries, err := g.read(ctx, args...)
		if err != nil {
			return "", "", err
		}
		for entry := range strings.SplitSeq(entries, "\x00") {
			if path.Dir(entry) == dir && path.Ext(entry) == ".go" {
				return "", "", overlapError{}
			}
		}
	}
	tree, err := g.read(ctx, "merge-tree", "--write-tree", base, head)
	if err != nil || !fullSHA.MatchString(tree) {
		return "", "", errors.New("cannot integrate the reviewed branch cleanly")
	}
	out, code := g.invoke(ctx, []byte("Integrate reviewed branch\n"), author, "-c", "commit.gpgSign=false",
		"commit-tree", tree, "-p", base, "-p", head)
	sha := strings.TrimSpace(string(out))
	if code != 0 || !fullSHA.MatchString(sha) {
		return "", "", errors.New("cannot write integration commit")
	}
	return sha, tree, nil
}

func (g git) checkPublicCommits(ctx context.Context, base, head string, p Profile) error {
	raw, err := g.read(ctx, "log", "--format=%ae%x00%ce%x00%(trailers:only,unfold,key_value_separator=%x3a%x20,separator=%x1f)%x00", base+".."+head, "--")
	if err != nil {
		return err
	}
	fields := strings.Split(raw, "\x00")
	if len(fields)%3 != 1 {
		return errors.New("invalid commit identity output")
	}
	allowed := append(slices.Clone(p.AllowedEmails), p.Author.Email)
	for i := 0; i+2 < len(fields); i += 3 {
		if !slices.Contains(allowed, strings.TrimPrefix(fields[i], "\n")) || !slices.Contains(allowed, fields[i+1]) {
			return errors.New("a published commit has an unapproved author or committer email")
		}
		for trailer := range strings.SplitSeq(fields[i+2], "\x1f") {
			key, value, ok := strings.Cut(trailer, ": ")
			if !ok {
				continue
			}
			identityTrailer := strings.HasSuffix(strings.ToLower(key), "-by")
			_, address, hasAddress := strings.Cut(value, "<")
			if !identityTrailer && !hasAddress && !strings.Contains(value, "@") {
				continue
			}
			if !hasAddress || !strings.HasSuffix(address, ">") || !slices.Contains(allowed, strings.TrimSuffix(address, ">")) {
				return errors.New("a published commit has an unapproved identity trailer")
			}
		}
	}
	return nil
}
