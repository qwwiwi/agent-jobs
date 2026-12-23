package jobs

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/qwwiwi/agent-jobs/internal/store"
)

func (f auditFixture) wantVerdict(t *testing.T, id, want string) {
	t.Helper()
	repo, err := filepath.EvalSymlinks(f.repo)
	if err != nil {
		t.Fatal(err)
	}
	got, err := f.m.Store.WatcherAuditVerdicts(t.Context(), f.m.Now().Add(-auditLookback))
	if verdict := got[[2]string{repo, id}].Verdict; err != nil || verdict != want {
		t.Fatalf("%s verdict = %q, want %q (rows=%d err=%v)", id, verdict, want, len(got), err)
	}
}

func TestWatcherAuditFetchHeadRequiresOriginMain(t *testing.T) {
	for _, kind := range []string{"failed", "other-branch", "appended-branch", "other-remote", "wrong-tip", "empty", "missing"} {
		t.Run(kind, func(t *testing.T) {
			f := newAuditFixture(t, 20)
			f.afterBaseline(t)
			f.job(t, "result-one", "fix", "accepted", 72*time.Hour)
			remote := newRepo(t)
			gitT(t, remote, "branch", "topic")
			gitT(t, f.repo, "remote", "add", "origin", remote)
			gitT(t, f.repo, "remote", "add", "mirror", newRepo(t))
			gitT(t, f.repo, "update-ref", "refs/remotes/origin/main", f.base)
			file := filepath.Join(f.repo, ".git", "FETCH_HEAD")
			switch kind {
			case "failed":
				if _, err := git(f.repo, "fetch", "origin", "missing-branch"); err == nil {
					t.Fatal("missing branch fetched")
				}
			case "other-branch":
				gitT(t, f.repo, "fetch", "origin", "topic")
			case "appended-branch":
				gitT(t, f.repo, "fetch", "origin", "main")
				gitT(t, f.repo, "fetch", "--append", "origin", "topic")
			case "other-remote":
				gitT(t, f.repo, "fetch", "mirror", "main")
			case "wrong-tip":
				gitT(t, f.repo, "fetch", "origin", "main")
				gitT(t, f.repo, "update-ref", "refs/remotes/origin/main", f.head)
			case "empty":
				if err := os.WriteFile(file, nil, 0o600); err != nil {
					t.Fatal(err)
				}
			}
			if kind != "missing" {
				auditSetMtime(t, file, f.m.Now().Add(-time.Hour))
			}
			f.run(t)
			f.wantVerdict(t, "result-one", "unknown")
			f.wantNone(t)
		})
	}
}

func auditSetMtime(t *testing.T, path string, at time.Time) {
	t.Helper()
	if err := os.Chtimes(path, at, at); err != nil {
		t.Fatal(err)
	}
}

func TestWatcherAuditSquashThenChangedIsUnknown(t *testing.T) {
	for _, kind := range []string{"rename-new", "reindent-existing"} {
		t.Run(kind, func(t *testing.T) {
			f := newAuditFixture(t, 20)
			f.afterBaseline(t)
			file := "result.txt"
			gitT(t, f.repo, "switch", "-q", "result")
			if kind == "reindent-existing" {
				file = "tracked.txt"
				gitT(t, f.repo, "rm", "result.txt")
			}
			body := auditLines(24)
			auditCommit(t, f.repo, file, body, "Complete result")
			f.head = gitT(t, f.repo, "rev-parse", "HEAD")
			gitT(t, f.repo, "switch", "-q", "main")
			f.job(t, "result-one", "fix", "accepted", 72*time.Hour)
			auditCommit(t, f.repo, "main.txt", "Separate main work\n", "Advance main")
			gitT(t, f.repo, "merge", "--squash", "result")
			gitT(t, f.repo, "commit", "-qm", "Land result")
			switch kind {
			case "rename-new":
				gitT(t, f.repo, "mv", file, "renamed.txt")
				gitT(t, f.repo, "commit", "-qm", "Move result")
			case "reindent-existing":
				auditCommit(t, f.repo, file, "  "+strings.ReplaceAll(strings.TrimSuffix(body, "\n"), "\n", "\n  ")+"\n", "Reindent result")
			}
			f.run(t)
			f.wantVerdict(t, "result-one", "unknown")
			f.wantNone(t)
		})
	}
}

func TestWatcherAuditEarlierAttemptWhenUnjudgedResumeMerged(t *testing.T) {
	f := newAuditFixture(t, 20)
	f.afterBaseline(t)
	f.job(t, "result-one", "fix", "extended", 72*time.Hour)
	gitT(t, f.repo, "switch", "-q", "result")
	gitT(t, f.repo, "rm", "result.txt")
	auditCommit(t, f.repo, "replacement.txt", auditLines(22), "Replace attempt")
	f.head = gitT(t, f.repo, "rev-parse", "HEAD")
	f.job(t, "result-two", "fix", "", 60*time.Hour, func(j *store.Job) { j.Parent = "result-one" })
	gitT(t, f.repo, "switch", "-q", "main")
	auditCommit(t, f.repo, "main.txt", "Separate main work\n", "Advance main")
	gitT(t, f.repo, "merge", "--squash", "result")
	gitT(t, f.repo, "commit", "-qm", "Land resumed attempt")
	f.run(t)
	f.wantVerdict(t, "result-two", "merged")
	f.wantVerdict(t, "result-one", "unknown")
	f.wantNone(t)
}

func TestWatcherAuditFetchUsesSSHAndFallsBack(t *testing.T) {
	for _, kind := range []string{"success", "failure", "timeout"} {
		t.Run(kind, func(t *testing.T) {
			f := newAuditFixture(t, 20)
			f.afterBaseline(t)
			f.job(t, "result-one", "fix", "accepted", 72*time.Hour)
			remote := auditOriginAtBase(t, f)
			auditCommit(t, remote, "main.txt", "Separate main work\n", "Advance main")
			gitT(t, f.repo, "remote", "set-url", "origin", "sample.invalid:"+remote)
			auditStamp(t, f.repo, f.m.Now().Add(-time.Hour))
			dir := t.TempDir()
			ssh, marker := filepath.Join(dir, "ssh"), filepath.Join(dir, "called")
			t.Setenv("AUDIT_MARKER", marker)
			t.Setenv("AUDIT_REMOTE", remote)
			t.Setenv("AUDIT_SSH_MODE", kind)
			t.Setenv("GIT_SSH_VARIANT", "ssh")
			script := `#!/bin/sh
[ "$GIT_TERMINAL_PROMPT" = 0 ] && [ "$SSH_ASKPASS_REQUIRE" = never ] || exit 4
echo called >> "$AUDIT_MARKER"
case "$AUDIT_SSH_MODE" in
failure) exit 5;;
timeout) sleep 8;;
esac
exec git-upload-pack "$AUDIT_REMOTE"
`
			if err := os.WriteFile(ssh, []byte(script), 0o700); err != nil {
				t.Fatal(err)
			}
			gitT(t, f.repo, "config", "core.sshCommand", shellQuote(ssh))
			gitT(t, f.repo, "config", "credential.helper", "synthetic-helper")
			auditGitShim(t, `case " $* " in
*' fetch '*)
  [ "$("$AUDIT_REAL_GIT" -C "$2" config --get credential.helper)" = synthetic-helper ] || exit 6;;
*' remote get-url '*)
  [ -z "$("$AUDIT_REAL_GIT" -C "$2" config --get credential.helper)" ] || exit 7
  [ "$("$AUDIT_REAL_GIT" -C "$2" config --get core.sshCommand)" = false ] || exit 8
  [ -z "${GIT_SSH_VARIANT+x}" ] || exit 9;;
esac`)
			f.m.Cfg.Watcher.Fetch = true
			if kind == "timeout" {
				saved := auditFetchTimeout
				auditFetchTimeout = 400 * time.Millisecond
				t.Cleanup(func() { auditFetchTimeout = saved })
			}
			start := time.Now()
			err := f.m.runWatcherParts(t.Context(), []string{"audit"})
			if got, readErr := os.ReadFile(marker); readErr != nil || string(got) != "called\n" {
				t.Fatalf("fetch did not start configured ssh once: %q, %v", got, readErr)
			}
			if kind == "timeout" {
				if err == nil || time.Since(start) >= 7*time.Second {
					t.Fatalf("want bounded ssh timeout, got %v after %v", err, time.Since(start))
				}
				f.wantNone(t)
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if kind == "success" {
				if got, want := gitT(t, f.repo, "rev-parse", "origin/main"), gitT(t, remote, "rev-parse", "main"); got != want {
					t.Fatal("fetch did not refresh main")
				}
			}
			f.want(t, "open", "lost", "result-one")
		})
	}
}

func auditOriginAtBase(t *testing.T, f auditFixture) string {
	t.Helper()
	remote := t.TempDir()
	gitT(t, remote, "init", "-qb", "main")
	gitT(t, remote, "config", "user.name", "Synthetic")
	gitT(t, remote, "config", "user.email", "fixture@example.invalid")
	gitT(t, remote, "fetch", f.repo, f.base)
	gitT(t, remote, "switch", "-c", "main", "FETCH_HEAD")
	gitT(t, f.repo, "remote", "add", "origin", remote)
	gitT(t, f.repo, "update-ref", "refs/remotes/origin/main", f.base)
	return remote
}

func TestWatcherAuditFetchRefreshesDeployedRef(t *testing.T) {
	f := newAuditFixture(t, 20)
	f.afterBaseline(t)
	f.job(t, "result-one", "fix", "accepted", 72*time.Hour)
	gitT(t, f.repo, "merge", "--ff-only", "result")
	remote := auditOriginAtBase(t, f)
	gitT(t, remote, "fetch", f.repo, "main")
	gitT(t, remote, "merge", "--ff-only", "FETCH_HEAD")
	gitT(t, remote, "branch", "production", f.base)
	gitT(t, f.repo, "update-ref", "refs/remotes/origin/main", f.head)
	gitT(t, f.repo, "update-ref", "refs/remotes/origin/production", f.base)
	f.m.Cfg.Watcher.Fetch = true
	f.m.Cfg.Watcher.Deployed = []WatcherDeployed{{RepoGlob: "*", Ref: "origin/production"}}
	f.run(t)
	gitT(t, remote, "branch", "-f", "production", "main")
	f.next(25 * time.Hour)
	f.run(t)
	if got := gitT(t, f.repo, "rev-parse", "origin/production"); got != f.head {
		t.Fatalf("deployed tracking ref did not refresh: %s", got)
	}
	f.wantNone(t)
}

func TestWatcherAuditTimeoutStopsOnlyThatClone(t *testing.T) {
	f := newAuditFixture(t, 20)
	f.afterBaseline(t)
	f.job(t, "judged-first", "fix", "", 8*24*time.Hour)
	gitT(t, f.repo, "merge", "--ff-only", "result")
	f.job(t, "hangs", "fix", "accepted", 9*24*time.Hour)
	f.job(t, "must-skip", "fix", "accepted", 10*24*time.Hour)
	other := newAuditFixture(t, 20)
	other.m = f.m
	if other.repo < f.repo {
		t.Fatal("fixtures must sort in scan order")
	}
	other.job(t, "healthy", "fix", "accepted", 72*time.Hour)
	saved := auditGitTimeout
	auditGitTimeout = 400 * time.Millisecond
	t.Cleanup(func() { auditGitTimeout = saved })
	log := filepath.Join(t.TempDir(), "git-calls")
	hung, err := filepath.EvalSymlinks(f.repo)
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("AUDIT_HUNG", hung)
	t.Setenv("AUDIT_LOG", log)
	auditGitShim(t, `if [ "$2" = "$AUDIT_HUNG" ]; then
	printf '%s\n' "$*" >> "$AUDIT_LOG"
	case " $* " in *refs/agent-jobs/jobs/hangs*) sleep 8;; esac
fi`)
	if err := f.m.runWatcherParts(t.Context(), []string{"audit"}); err == nil {
		t.Fatal("want partial pass after timeout")
	}
	calls, err := os.ReadFile(log)
	if err != nil {
		t.Fatal(err)
	}
	last := strings.TrimSpace(string(calls))
	last = last[strings.LastIndex(last, "\n")+1:]
	if strings.Contains(string(calls), "must-skip") || !strings.Contains(last, "refs/agent-jobs/jobs/hangs") {
		t.Errorf("hung clone received another Git call after the timeout: %s", last)
	}
	findings := f.findings(t, "open")
	if len(findings) != 2 || findings[0].Word != "unjudged" || findings[0].JobID != "judged-first" ||
		findings[1].Word != "lost" || findings[1].JobID != "healthy" {
		t.Fatalf("partial pass lost completed findings: %+v", findings)
	}
	f.wantVerdict(t, "judged-first", "merged")
	other.wantVerdict(t, "healthy", "lost")
}

func TestWatcherAuditRewriteDayProtectsNewAbsence(t *testing.T) {
	f := newAuditFixture(t, 20)
	f.afterBaseline(t)
	auditCommit(t, f.repo, "old-main.txt", "First history\n", "Advance main")
	f.job(t, "result-one", "fix", "accepted", 24*time.Hour)
	f.run(t)
	f.next(24*time.Hour + time.Second)
	gitT(t, f.repo, "reset", "--keep", f.base)
	auditCommit(t, f.repo, "new-main.txt", "Rewritten history\n", "Rewrite main")
	f.run(t)
	f.wantVerdict(t, "result-one", "unknown")
	f.wantNone(t)
}

func TestWatcherAuditDiscardsMovedMainSnapshot(t *testing.T) {
	f := newAuditFixture(t, 20)
	f.afterBaseline(t)
	f.job(t, "result-one", "fix", "accepted", 72*time.Hour)
	t.Setenv("AUDIT_HEAD", f.head)
	auditGitShim(t, `case " $* " in
*' for-each-ref '*)
	"$AUDIT_REAL_GIT" -C "$2" update-ref refs/heads/main "$AUDIT_HEAD" || exit 3
;;
esac`)
	if err := f.m.runWatcherParts(t.Context(), []string{"audit"}); err == nil {
		t.Error("main movement should make the pass partial")
	}
	f.wantVerdict(t, "result-one", "")
	f.wantNone(t)
}

func TestWatcherAuditDropsLostAfterLaterGitFailure(t *testing.T) {
	f := newAuditFixture(t, 20)
	f.afterBaseline(t)
	f.job(t, "result-one", "fix", "accepted", 72*time.Hour)
	f.job(t, "result-two", "fix", "accepted", 73*time.Hour)
	auditGitShim(t, `case " $* " in *'refs/agent-jobs/jobs/result-two'^*) exit 7;; esac`)
	if err := f.m.runWatcherParts(t.Context(), []string{"audit"}); err == nil {
		t.Error("git failure should make the pass partial")
	}
	f.wantVerdict(t, "result-one", "unknown")
	f.wantNone(t)
}

func TestWatcherAuditAbsenceNeedsBaseInMain(t *testing.T) {
	f := newAuditFixture(t, 20)
	f.afterBaseline(t)
	auditCommit(t, f.repo, "main.txt", "Separate main work\n", "Advance main")
	gitT(t, f.repo, "switch", "-qc", "alternate-base", f.base)
	auditCommit(t, f.repo, "base.txt", "Job-only base\n", "Make job base")
	f.base = gitT(t, f.repo, "rev-parse", "HEAD")
	auditCommit(t, f.repo, "result.txt", auditLines(20), "Synthetic result")
	f.head = gitT(t, f.repo, "rev-parse", "HEAD")
	gitT(t, f.repo, "switch", "-q", "main")
	f.job(t, "result-one", "fix", "accepted", 72*time.Hour)
	f.run(t)
	f.wantVerdict(t, "result-one", "unknown")
}

func TestWatcherAuditRenameOfExistingPathIsUnknown(t *testing.T) {
	f := newAuditFixture(t, 20)
	f.afterBaseline(t)
	gitT(t, f.repo, "switch", "-qc", "edit-existing")
	auditCommit(t, f.repo, "tracked.txt", auditLines(20), "Edit existing file")
	f.head = gitT(t, f.repo, "rev-parse", "HEAD")
	gitT(t, f.repo, "switch", "-q", "main")
	gitT(t, f.repo, "mv", "tracked.txt", "renamed.txt")
	gitT(t, f.repo, "commit", "-qm", "Move existing file")
	f.job(t, "result-one", "fix", "accepted", 72*time.Hour)
	f.run(t)
	f.wantVerdict(t, "result-one", "unknown")
}

func TestWatcherAuditCherryCannotProveMergeResolution(t *testing.T) {
	f := newAuditFixture(t, 20)
	f.afterBaseline(t)
	gitT(t, f.repo, "switch", "-qc", "side", f.base)
	auditCommit(t, f.repo, "side.txt", "Independent side\n", "Side change")
	side := gitT(t, f.repo, "rev-parse", "HEAD")
	gitT(t, f.repo, "switch", "-q", "result")
	gitT(t, f.repo, "merge", "--no-ff", "--no-commit", "side")
	auditCommit(t, f.repo, "merge.txt", auditLines(30), "Merge adds resolution work")
	merged := gitT(t, f.repo, "rev-parse", "HEAD")
	gitT(t, f.repo, "switch", "-q", "main")
	auditCommit(t, f.repo, "main.txt", "Separate main work\n", "Advance main")
	gitT(t, f.repo, "cherry-pick", f.head, side)
	f.head = merged
	f.job(t, "result-one", "fix", "accepted", 72*time.Hour)
	f.run(t)
	f.wantVerdict(t, "result-one", "unknown")
}

func TestWatcherAuditIncompleteCloneIsUnknown(t *testing.T) {
	for _, kind := range []string{"shallow", "partial"} {
		t.Run(kind, func(t *testing.T) {
			f := newAuditFixture(t, 20)
			f.afterBaseline(t)
			f.job(t, "result-one", "fix", "accepted", 72*time.Hour)
			switch kind {
			case "shallow":
				if err := os.WriteFile(filepath.Join(f.repo, ".git", "shallow"), []byte(f.base+"\n"), 0o600); err != nil {
					t.Fatal(err)
				}
			case "partial":
				f.remote(t, true)
				gitT(t, f.repo, "config", "remote.origin.promisor", "true")
			}
			f.run(t)
			f.wantVerdict(t, "result-one", "unknown")
			f.wantNone(t)
		})
	}
}

func TestWatcherAuditStaleDeployedRefGivesNoAnswer(t *testing.T) {
	f := newAuditFixture(t, 20)
	f.afterBaseline(t)
	f.job(t, "result-one", "fix", "accepted", 72*time.Hour)
	gitT(t, f.repo, "merge", "--ff-only", "result")
	remote := auditOriginAtBase(t, f)
	gitT(t, remote, "fetch", f.repo, "main")
	gitT(t, remote, "merge", "--ff-only", "FETCH_HEAD")
	gitT(t, f.repo, "update-ref", "refs/remotes/origin/production", f.base)
	f.m.Cfg.Watcher.Deployed = []WatcherDeployed{{RepoGlob: "*", Ref: "refs/remotes/origin/production"}}
	for range 2 {
		gitT(t, f.repo, "fetch", "origin", "main")
		auditSetMtime(t, filepath.Join(f.repo, ".git", "FETCH_HEAD"), f.m.Now().Add(-time.Hour))
		f.run(t)
		f.wantVerdict(t, "result-one", "merged")
		f.wantNone(t)
		f.next(25 * time.Hour)
	}
}
