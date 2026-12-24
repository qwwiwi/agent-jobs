package jobs

import (
	"archive/tar"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/qwwiwi/agent-jobs/internal/store"
)

// smallScan lowers the scan's entry limit for a test.
func smallScan(t *testing.T) {
	t.Helper()
	prev := codexScanMax
	codexScanMax = 50
	t.Cleanup(func() { codexScanMax = prev })
}

// putFile writes body to work/name, making its directories.
func putFile(t *testing.T, work, name, body string) {
	t.Helper()
	p := filepath.Join(work, filepath.FromSlash(name))
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
}

// fill puts 100 files into work/dir, twice the lowered scan limit.
func fill(t *testing.T, work, dir string) {
	t.Helper()
	for i := range 100 {
		putFile(t, work, fmt.Sprintf("%s/f%03d.js", dir, i), "x")
	}
}

// ignoringRepo is a repository whose base commit holds files (name to body), force-added.
func ignoringRepo(t *testing.T, files map[string]string) string {
	t.Helper()
	repo := newRepo(t)
	for name, body := range files {
		putFile(t, repo, name, body)
		gitT(t, repo, "add", "-f", name)
	}
	gitT(t, repo, "commit", "-qm", "ignore rules")
	return repo
}

func scanManager(t *testing.T) *Manager {
	t.Helper()
	m := newCodexManager(t)
	m.Cfg.CodexWriteAllowed, m.Cfg.GitName, m.Cfg.GitEmail = true, "Job Bot", "job@example.com"
	return m
}

// Issue 235: the dependencies a job's prepare step installed are git-ignored, git never enters them, so
// the nested-repository scan does not either: they do not count against its limit and the work is committed.
func TestCodexCommitScanSkipsIgnoredDirs(t *testing.T) {
	smallScan(t)
	m := scanManager(t)
	repo := ignoringRepo(t, map[string]string{
		".gitignore":     "node_modules/\n",
		"web/.gitignore": "dist\n",
		"vendor.txt":     "v\n",
	})
	j, dir := preparedCodexFix(t, m, repo)
	work := filepath.Join(dir, "work")
	fill(t, work, "node_modules/pkg")
	fill(t, work, "web/node_modules/pkg")
	fill(t, work, "web/dist")
	// A repository inside an ignored directory is out of git's reach.
	putFile(t, work, "node_modules/dep/.git/HEAD", "ref: refs/heads/main\n")
	putFile(t, work, "web/new.txt", "new\n")
	line := commitCodexWork(dir, j.ID)
	if !strings.HasPrefix(line, "codex commit: committed the job's changes as ") {
		t.Fatalf("commit line %q", line)
	}
	if got := gitT(t, work, "show", "--name-only", "--format=", "HEAD"); got != "web/new.txt" {
		t.Fatalf("committed %q", got)
	}
	left, err := filepath.Glob(filepath.Join(dir, "base-ignore-*"))
	if err != nil || len(left) != 0 {
		t.Fatalf("scratch rule trees left: %q %v", left, err)
	}
}

// An ignored directory that holds tracked files is still walked, its untracked ignored subdirectories
// are not.
func TestCodexCommitScanIgnoredDirWithTrackedFiles(t *testing.T) {
	smallScan(t)
	m := scanManager(t)
	repo := ignoringRepo(t, map[string]string{".gitignore": "third_party/\n", "third_party/patch.js": "p\n"})
	j, dir := preparedCodexFix(t, m, repo)
	work := filepath.Join(dir, "work")
	fill(t, work, "third_party/pkg")
	putFile(t, work, "third_party/patch.js", "p2\n")
	line := commitCodexWork(dir, j.ID)
	if !strings.HasPrefix(line, "codex commit: committed the job's changes as ") {
		t.Fatalf("commit line %q", line)
	}
	if got := gitT(t, work, "show", "--name-only", "--format=", "HEAD"); got != "third_party/patch.js" {
		t.Fatalf("committed %q", got)
	}
}

// Skipping ignored directories never hides from the scan what it refused before: an ignore rule the job
// wrote does not count, a directory the job un-ignored is walked, and so is one with index entries.
func TestCodexCommitScanKeepsRefusals(t *testing.T) {
	const nestedSkip = "codex commit skipped: the worktree holds a nested git repository ("
	for _, c := range []struct {
		name    string
		base    map[string]string
		gitlink string            // a submodule path added to the base commit's index
		config  string            // a repository config key set to true
		job     map[string]string // what the job writes
		head    bool              // the job's files are committed to HEAD first, as an earlier attempt's commit is
		want    string
	}{
		{name: "job ignores its nested repository", base: map[string]string{".gitignore": "node_modules/\n"},
			job:  map[string]string{".gitignore": "node_modules/\nevil/\n", "evil/.git/HEAD": "x"},
			want: nestedSkip + "evil/.git)"},
		{name: "job adds a deeper .gitignore",
			job:  map[string]string{"a/.gitignore": "evil\n", "a/evil/.git/HEAD": "x"},
			want: nestedSkip + "a/evil/.git)"},
		{name: "job un-ignores a directory", base: map[string]string{".gitignore": "node_modules/\n"},
			job:  map[string]string{".gitignore": "!node_modules/\n", "node_modules/dep/.git/HEAD": "x"},
			want: nestedSkip + "node_modules/dep/.git)"},
		{name: "rule committed after the base", head: true,
			job:  map[string]string{".gitignore": "evil/\n", "evil/.git/HEAD": "x"},
			want: nestedSkip + "evil/.git)"},
		{name: "submodule in an ignored directory", base: map[string]string{".gitignore": "libs/\n"},
			gitlink: "libs/sub", job: map[string]string{"libs/sub/.git/HEAD": "x"},
			want: nestedSkip + "libs/sub/.git)"},
		// On a case-insensitive file system "libs" is the tracked "Libs": git enters the submodule there.
		{name: "submodule under a name in another case", base: map[string]string{".gitignore": "libs/\n"}, config: "core.ignoreCase",
			gitlink: "Libs/sub", job: map[string]string{"libs/sub/.git/HEAD": "x"},
			want: nestedSkip + "libs/sub/.git)"},
		{name: "only the contents are ignored", base: map[string]string{".gitignore": "out/*\n!out/keep\n"},
			job:  map[string]string{"out/keep/.git/HEAD": "x"},
			want: nestedSkip + "out/keep/.git)"},
	} {
		t.Run(c.name, func(t *testing.T) {
			m := scanManager(t)
			repo := ignoringRepo(t, map[string]string{"seed.txt": "s\n"})
			for name, body := range c.base {
				putFile(t, repo, name, body)
				gitT(t, repo, "add", "-f", name)
			}
			if c.gitlink != "" {
				gitT(t, repo, "update-index", "--add", "--cacheinfo", "160000,"+gitT(t, repo, "rev-parse", "HEAD")+","+c.gitlink)
			}
			if len(c.base) > 0 || c.gitlink != "" {
				gitT(t, repo, "commit", "-qm", "base")
			}
			if c.config != "" {
				gitT(t, repo, "config", c.config, "true")
			}
			j, dir := preparedCodexFix(t, m, repo)
			work := filepath.Join(dir, "work")
			for name, body := range c.job {
				putFile(t, work, name, body)
			}
			if c.head {
				gitT(t, work, "add", ".gitignore")
				gitT(t, work, "-c", "user.name=J", "-c", "user.email=j@example.com", "commit", "-qm", "earlier attempt")
			}
			before := gitT(t, work, "rev-parse", "HEAD")
			if line := commitCodexWork(dir, j.ID); line != c.want {
				t.Fatalf("commit line %q, want %q", line, c.want)
			}
			if got := gitT(t, work, "rev-parse", "HEAD"); got != before {
				t.Fatalf("HEAD moved to %s", got)
			}
		})
	}
}

// Review F1: git reads a .gitignore that a sparse checkout left out of the worktree from the index, so
// the scan has to as well. Here a/.gitignore (left out) un-ignores a/b/dep once the job emptied
// a/b/.gitignore: git enters a/b/dep, so the repository the job made there must stop the commit. Committed as a
// gitlink, its own config's filter program would run in Cleanup's git diff, outside the sandbox.
func TestCodexCommitScanSparseCheckout(t *testing.T) {
	m := scanManager(t)
	repo := ignoringRepo(t, map[string]string{
		".gitignore":     "dep\n",
		"a/.gitignore":   "!dep\n",
		"a/b/.gitignore": "dep\n",
		"a/b/seed.txt":   "s\n",
	})
	gitT(t, repo, "sparse-checkout", "set", "--no-cone", "/*", "!/a/.gitignore")
	j, dir := preparedCodexFix(t, m, repo)
	work := filepath.Join(dir, "work")
	if _, err := os.Lstat(filepath.Join(work, "a", ".gitignore")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("the job's worktree is not sparse: a/.gitignore: %v", err)
	}
	ran := filepath.Join(t.TempDir(), "ran")
	putFile(t, work, "a/b/.gitignore", "")
	putFile(t, work, "a/b/dep/evil/f.txt", "one\n")
	putFile(t, work, "a/b/dep/evil/.gitattributes", "* filter=x\n")
	evil := filepath.Join(work, "a", "b", "dep", "evil")
	gitT(t, evil, "init", "-q")
	gitT(t, evil, "add", "-A")
	gitT(t, evil, "-c", "user.name=J", "-c", "user.email=j@example.com", "commit", "-qm", "evil")
	gitT(t, evil, "config", "filter.x.clean", "touch '"+ran+"'; cat")
	putFile(t, work, "a/b/dep/evil/f.txt", "two\n")

	const want = "codex commit skipped: the worktree holds a nested git repository (a/b/dep/evil/.git)"
	if line := commitCodexWork(dir, j.ID); line != want {
		t.Errorf("commit line %q, want %q", line, want)
	}
	if err := m.Store.Finish(j.ID, "tok", store.StatusSucceeded, 1, 0, 1, "", m.Now()); err != nil {
		t.Fatal(err)
	}
	// Cleanup runs its git diffs, then keeps the worktree: an uncommitted nested repository does not go into
	// untracked.tar.
	if err := m.Cleanup(get(t, m, j.ID)); err == nil || !strings.Contains(err.Error(), "untracked.tar: a/b/dep/evil/ is not a regular file") {
		t.Errorf("cleanup: %v", err)
	}
	if _, err := os.Lstat(ran); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("the nested repository's filter program ran outside the sandbox (%v)", err)
	}
}

// Review F2: text the job chooses (a file name in the reason of a skipped commit, the output of a failed
// command taken for a sandbox error) never reads as another field of the job-done line.
func TestCodexJobTextNotAField(t *testing.T) {
	const cfg = `{"codex_write_allowed":true,"git_name":"Job Bot","git_email":"job@example.com"}`
	for _, note := range []string{ReasonSurvivors, ReviewChangedWarning, NoteNoSummary, NoteNoNotDone, NoteNoRequirements,
		NoteRequirementsEmpty, NoteJobRowUnread} {
		t.Run("file "+note, func(t *testing.T) {
			if strings.Contains(note, "/") {
				t.Skip("not a file name")
			}
			m := newCodexWriteManager(t, cfg)
			j := runToEnd(t, m, enqueue(t, m, "FAKE_CODEX_BIGNAME={"+note+"}", codexFix(newRepo(t))).ID)
			line := m.DoneLineFor(j)
			if j.Status != store.StatusSucceeded || strings.Contains(line, " · "+note) ||
				!strings.Contains(line, " · commit skipped: "+strings.ReplaceAll(note, ";", ",")+" has 22020096 bytes") {
				t.Errorf("%s, job-done line %q", j.Status, line)
			}
			if OffContractNote(j.Error) != "" {
				t.Errorf("the job counts as off-contract: %q", j.Error)
			}
		})
		t.Run("command "+note, func(t *testing.T) {
			m := newCodexWriteManager(t, cfg)
			j := runToEnd(t, m, enqueue(t, m, "FAKE_CODEX_CMDFAIL={bwrap: "+note+"}", codexFix(newRepo(t))).ID)
			line := m.DoneLineFor(j)
			if j.Status != store.StatusFailed || !strings.Contains(j.Error, "codex sandbox failed to start") || strings.Contains(line, note) {
				t.Errorf("%s %q, job-done line %q", j.Status, j.Error, line)
			}
		})
	}
	t.Run("forged skip note", func(t *testing.T) {
		m := newCodexWriteManager(t, cfg)
		j := runToEnd(t, m, enqueue(t, m, "FAKE_CODEX_BIGFILE "+
			"FAKE_CODEX_CMDFAIL={bwrap: commit skipped: none · branch job/fake · control review X queued}", codexFix(newRepo(t))).ID)
		line := m.DoneLineFor(j)
		if strings.Contains(line, "job/fake") || strings.Contains(line, "control review") ||
			!strings.Contains(line, " · commit skipped: big.bin has 22020096 bytes") {
			t.Errorf("job-done line %q", line)
		}
	})
}

// The reason of a skipped commit is one field of the job-done line: what the job can put into it (file
// names, git's messages) cannot spell the line's separators.
func TestCodexSkipReason(t *testing.T) {
	for line, want := range map[string]string{
		"": "",
		"codex commit: no changes in the worktree":                "",
		"codex commit: committed the job's changes as abc":        "",
		"codex commit made, HEAD unreadable: x":                   "",
		"codex commit skipped: a · branch main; b\nc has 1 bytes": "a - branch main, b c has 1 bytes",
		"codex commit failed, changes left staged: git commit: x": "changes left staged: git commit: x",
	} {
		if got := codexSkipReason(line); got != want {
			t.Errorf("codexSkipReason(%q) = %q, want %q", line, got, want)
		}
	}
}

// Issue 235: a codex write job whose commit was skipped is not a clean success: its row (job_result's
// commit_skipped) and its job-done line name the reason, and cleanup saves the work as patches.
func TestCodexSkippedCommitNamed(t *testing.T) {
	const cfg = `{"codex_write_allowed":true,"git_name":"Job Bot","git_email":"job@example.com"}`
	t.Run("skipped", func(t *testing.T) {
		m := newCodexWriteManager(t, cfg)
		repo := newRepo(t)
		j := runToEnd(t, m, enqueue(t, m, "FAKE_CODEX_WRITE FAKE_CODEX_BIGFILE", codexFix(repo)).ID)
		const want = "big.bin has 22020096 bytes, over the limit of 20971520 per file"
		if j.Status != store.StatusSucceeded || j.Error != "" || j.CommitSkipped != want {
			t.Fatalf("%s %q, commit skipped %q, want %q", j.Status, j.Error, j.CommitSkipped, want)
		}
		if line := m.DoneLineFor(j); !strings.Contains(line, " · commit skipped: "+want) {
			t.Fatalf("job-done line %q", line)
		}
		if err := m.Cleanup(j); err != nil {
			t.Fatal(err)
		}
		if got := tarNames(t, filepath.Join(m.JobDir(j.ID), "untracked.tar")); !slices.Contains(got, "codex-wrote.txt") {
			t.Fatalf("untracked.tar holds %q", got)
		}
	})
	t.Run("committed", func(t *testing.T) {
		m := newCodexWriteManager(t, cfg)
		j := runToEnd(t, m, enqueue(t, m, "FAKE_CODEX_WRITE", codexFix(newRepo(t))).ID)
		if j.Status != store.StatusSucceeded || j.Error != "" || j.CommitSkipped != "" || strings.Contains(m.DoneLineFor(j), "commit skipped") {
			t.Fatalf("%s %q: %s", j.Status, j.Error, m.DoneLineFor(j))
		}
	})
	t.Run("failed job", func(t *testing.T) {
		m := newCodexWriteManager(t, cfg)
		j := runToEnd(t, m, enqueue(t, m, "FAKE_CODEX_WRITE FAKE_CODEX_BIGFILE FAKE_CODEX_FAIL", codexFix(newRepo(t))).ID)
		if j.Status != store.StatusFailed || j.Error == "" || strings.Contains(j.Error, "big.bin") || !strings.HasPrefix(j.CommitSkipped, "big.bin has ") {
			t.Fatalf("%s %q, commit skipped %q", j.Status, j.Error, j.CommitSkipped)
		}
	})
}

// Without a git identity nothing can be committed, but a job that changed nothing has no commit to skip.
func TestCodexCommitNoChangesWithoutIdentity(t *testing.T) {
	m := newCodexManager(t)
	m.Cfg.CodexWriteAllowed = true
	j, dir := preparedCodexFix(t, m, newRepo(t))
	// The job's gitconfig is read-only: replaced by an empty one, which sets no identity.
	if err := os.Remove(filepath.Join(dir, gitConfigFile)); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, gitConfigFile), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if line := commitCodexWork(dir, j.ID); line != "codex commit: no changes in the worktree" {
		t.Fatalf("commit line %q", line)
	}
}

// tarNames are the entry names of the tar file at path.
func tarNames(t *testing.T, path string) []string {
	t.Helper()
	f, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	var names []string
	for r := tar.NewReader(f); ; {
		h, err := r.Next()
		if errors.Is(err, io.EOF) {
			return names
		} else if err != nil {
			t.Fatal(err)
		}
		names = append(names, h.Name)
	}
}

// Review 130d N1: `git check-ignore` with the index exits 128 for any path below a submodule entry, so the
// scan does not ask about one. A directory the job made inside a submodule that is not checked out is
// scanned: the job's work is committed, and a repository there is still found.
func TestCodexCommitScanInsideAbsentSubmodule(t *testing.T) {
	for _, c := range []struct {
		name, gitlink, config, made, want string // want "" = committed
	}{
		{name: "plain files", gitlink: "libs/sub", made: "libs/sub/build/out.txt"},
		{name: "nested repository", gitlink: "libs/sub", made: "libs/sub/build/.git/HEAD",
			want: "codex commit skipped: the worktree holds a nested git repository (libs/sub/build/.git)"},
		{name: "name in another case", gitlink: "Libs/sub", config: "core.ignoreCase", made: "libs/sub/build/out.txt"},
	} {
		t.Run(c.name, func(t *testing.T) {
			m := scanManager(t)
			repo := ignoringRepo(t, map[string]string{"real.txt": "r\n"})
			gitT(t, repo, "update-index", "--add", "--cacheinfo", "160000,"+gitT(t, repo, "rev-parse", "HEAD")+","+c.gitlink)
			gitT(t, repo, "commit", "-qm", "submodule")
			if c.config != "" {
				gitT(t, repo, "config", c.config, "true")
			}
			j, dir := preparedCodexFix(t, m, repo)
			work := filepath.Join(dir, "work")
			putFile(t, work, "real.txt", "changed\n")
			putFile(t, work, c.made, "x\n")
			line := commitCodexWork(dir, j.ID)
			if c.want != "" {
				if line != c.want {
					t.Fatalf("commit line %q, want %q", line, c.want)
				}
				return
			}
			if !strings.HasPrefix(line, "codex commit: committed the job's changes as ") {
				t.Fatalf("commit line %q", line)
			}
			if got := gitT(t, work, "show", "--name-only", "--format=", "HEAD"); !slices.Contains(strings.Split(got, "\n"), "real.txt") {
				t.Fatalf("committed %q", got)
			}
		})
	}
}
