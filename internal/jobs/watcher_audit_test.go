package jobs

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/qwwiwi/agent-jobs/internal/store"
)

type auditFixture struct {
	m                *Manager
	repo, base, head string
}

func newAuditFixture(t *testing.T, lines int) auditFixture {
	t.Helper()
	m := newWatcher(t)
	m.Cfg.Watcher.Parts = []string{"audit"}
	m.Cfg.NotifyTmuxTarget = ""
	repo := newRepo(t)
	base := gitT(t, repo, "rev-parse", "HEAD")
	gitT(t, repo, "switch", "-qc", "result")
	auditCommit(t, repo, "result.txt", auditLines(lines), "Synthetic result")
	head := gitT(t, repo, "rev-parse", "HEAD")
	gitT(t, repo, "switch", "-q", "main")
	return auditFixture{m, repo, base, head}
}

func auditLines(n int) string {
	var lines strings.Builder
	for i := 1; i <= n; i++ {
		fmt.Fprintf(&lines, "Result line %d\n", i)
	}
	return lines.String()
}

func auditCommit(t *testing.T, repo, name, content, message string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(repo, name), []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	gitT(t, repo, "add", "--", name)
	gitT(t, repo, "commit", "-qm", message)
}

func (f auditFixture) job(t *testing.T, id, kind, outcome string, age time.Duration, edit ...func(*store.Job)) *store.Job {
	t.Helper()
	finished := f.m.Now().Add(-age)
	j := &store.Job{
		ID: id, Agent: f.m.Agent, RepoPath: f.repo, BaseCommit: f.base, Kind: kind,
		Status: store.StatusSucceeded, Outcome: outcome, FinishedAt: &finished,
		CreatedAt: finished.Add(-time.Hour), Title: "Title must stay private",
	}
	for _, fn := range edit {
		fn(j)
	}
	if err := f.m.Store.Insert(j); err != nil {
		t.Fatal(err)
	}
	gitT(t, f.repo, "update-ref", "refs/agent-jobs/jobs/"+id, f.head)
	return j
}

func (f auditFixture) run(t *testing.T) {
	t.Helper()
	if err := f.m.runWatcherParts(context.Background(), []string{"audit"}); err != nil {
		t.Fatal(err)
	}
}

func (f auditFixture) next(d time.Duration) {
	now := f.m.Now().Add(d)
	f.m.Now = func() time.Time { return now }
}

func (f auditFixture) afterBaseline(t *testing.T) {
	t.Helper()
	f.run(t)
	f.next(24 * time.Hour)
}

func (f auditFixture) findings(t *testing.T, status string) []store.Finding {
	t.Helper()
	got, err := f.m.Store.Findings(status, "audit")
	if err != nil {
		t.Fatal(err)
	}
	return got
}

func (f auditFixture) want(t *testing.T, status, word, jobID string) store.Finding {
	t.Helper()
	got := f.findings(t, status)
	if len(got) != 1 || got[0].Word != word || got[0].JobID != jobID {
		t.Fatalf("want one %s %s finding for %q, got %+v", status, word, jobID, got)
	}
	return got[0]
}

func (f auditFixture) wantNone(t *testing.T) {
	t.Helper()
	if got := f.findings(t, "open"); len(got) != 0 {
		t.Fatalf("unexpected open findings: %+v", got)
	}
}

func (f auditFixture) pass(t *testing.T) *store.WatcherPass {
	t.Helper()
	p, err := f.m.Store.LastWatcherPass("audit")
	if err != nil || p == nil {
		t.Fatalf("want recorded audit pass, got %v, %v", p, err)
	}
	return p
}

func (f auditFixture) remote(t *testing.T, fresh bool) {
	t.Helper()
	gitT(t, f.repo, "remote", "add", "origin", filepath.Join(t.TempDir(), "unused.git"))
	gitT(t, f.repo, "update-ref", "refs/remotes/origin/main", f.base)
	at := f.m.Now().Add(-25 * time.Hour)
	if fresh {
		at = f.m.Now().Add(-time.Hour)
	}
	auditStamp(t, f.repo, at)
}

func auditStamp(t *testing.T, repo string, at time.Time) {
	t.Helper()
	path := filepath.Join(repo, ".git", "FETCH_HEAD")
	sha := gitT(t, repo, "rev-parse", "origin/main")
	url := gitT(t, repo, "remote", "get-url", "origin")
	receipt := fmt.Sprintf("%s\t\tbranch 'main' of %s\n", sha, strings.TrimSuffix(url, ".git"))
	if err := os.WriteFile(path, []byte(receipt), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(path, at, at); err != nil {
		t.Fatal(err)
	}
}

func TestWatcherAuditLostAfter48hOnly(t *testing.T) {
	f := newAuditFixture(t, 20)
	f.afterBaseline(t)
	f.job(t, "result-one", "fix", "accepted", 48*time.Hour)
	f.run(t)
	f.wantNone(t)
	f.next(24 * time.Hour)
	f.run(t)
	f.want(t, "open", "lost", "result-one")
}

func auditProvesMerged(t *testing.T, land func(*testing.T, auditFixture)) {
	t.Helper()
	f := newAuditFixture(t, 20)
	f.afterBaseline(t)
	f.job(t, "result-one", "general", "extended", 72*time.Hour)
	f.run(t)
	land(t, f)
	f.next(24 * time.Hour)
	f.run(t)
	f.want(t, "resolved", "lost", "result-one")
}

func TestWatcherAuditMergedByAncestry(t *testing.T) {
	auditProvesMerged(t, func(t *testing.T, f auditFixture) {
		gitT(t, f.repo, "merge", "--ff-only", "result")
	})
}

func TestWatcherAuditMergedBySquashSameTree(t *testing.T) {
	// Fewer than ten lines ensures only history/tree evidence can settle this result.
	f := newAuditFixture(t, 3)
	f.afterBaseline(t)
	f.job(t, "result-one", "fix", "accepted", 72*time.Hour)
	auditCommit(t, f.repo, "result.txt", auditLines(3), "Squashed result")
	h := gitT(t, f.repo, "rev-parse", "HEAD")
	auditCommit(t, f.repo, "unrelated.txt", "Later change\n", "Later change")
	f.m.Cfg.Watcher.Deployed = []WatcherDeployed{{RepoGlob: "*", Ref: f.base}}
	f.run(t)
	f.next(25 * time.Hour)
	f.run(t)
	f.want(t, "open", "undeployed", "result-one")
	if h == f.head {
		t.Fatal("squash must create a different commit")
	}
}

func TestWatcherAuditMergedByCherryPick(t *testing.T) {
	f := newAuditFixture(t, 3)
	f.afterBaseline(t)
	f.job(t, "result-one", "fix", "accepted", 72*time.Hour)
	auditCommit(t, f.repo, "unrelated.txt", "Independent change\n", "Independent change")
	gitT(t, f.repo, "cherry-pick", f.head)
	f.m.Cfg.Watcher.Deployed = []WatcherDeployed{{RepoGlob: "*", Ref: f.base}}
	f.run(t)
	f.next(25 * time.Hour)
	f.run(t)
	f.want(t, "open", "undeployed", "result-one")
}

func TestWatcherAuditMergedBySquashWithEdits(t *testing.T) {
	auditProvesMerged(t, func(t *testing.T, f auditFixture) {
		auditCommit(t, f.repo, "result.txt", auditLines(18)+"Edited line A\nEdited line B\n", "Squash with edits")
	})
}

func TestWatcherAuditPartialIsUnknown(t *testing.T) {
	f := newAuditFixture(t, 20)
	f.afterBaseline(t)
	f.job(t, "result-one", "fix", "accepted", 72*time.Hour)
	auditCommit(t, f.repo, "result.txt", auditLines(10), "Partial result")
	f.run(t)
	f.wantNone(t)
	f.pass(t)
}

func TestWatcherAuditSmallJobIsUnknownByLinesAlone(t *testing.T) {
	f := newAuditFixture(t, 9)
	f.afterBaseline(t)
	f.job(t, "result-one", "fix", "accepted", 72*time.Hour)
	f.run(t)
	f.wantNone(t)
	f.pass(t)
}

func TestWatcherAuditStaleMainIsUnknown(t *testing.T) {
	f := newAuditFixture(t, 20)
	f.afterBaseline(t)
	f.remote(t, false)
	f.job(t, "result-one", "fix", "accepted", 72*time.Hour)
	f.run(t)
	f.wantNone(t)
	st, err := f.m.WatcherStatus()
	if err != nil || len(st.RepositoriesNotFresh) != 1 || st.RepositoriesNotFresh[0] != filepath.Base(f.repo) {
		t.Fatalf("want stale repository in status, got %+v, %v", st, err)
	}
}

func TestWatcherAuditNoRemoteIsFresh(t *testing.T) {
	f := newAuditFixture(t, 20)
	f.afterBaseline(t)
	f.job(t, "result-one", "fix", "accepted", 72*time.Hour)
	f.run(t)
	f.want(t, "open", "lost", "result-one")
}

func TestWatcherAuditOnRemoteBranchIsWip(t *testing.T) {
	f := newAuditFixture(t, 20)
	f.afterBaseline(t)
	f.job(t, "result-one", "fix", "accepted", 72*time.Hour)
	f.run(t)
	f.next(24 * time.Hour)
	f.remote(t, true)
	gitT(t, f.repo, "update-ref", "refs/remotes/origin/contribution", f.head)
	f.run(t)
	f.want(t, "resolved", "lost", "result-one")
}

func TestWatcherAuditResearchAndReviewNeverLost(t *testing.T) {
	f := newAuditFixture(t, 20)
	f.afterBaseline(t)
	for _, kind := range []string{"research", "review", "judge", "fix"} {
		f.job(t, kind, kind, "accepted", 72*time.Hour)
	}
	f.run(t)
	f.want(t, "open", "lost", "fix")
}

func TestWatcherAuditEarlierAttemptIsUnknown(t *testing.T) {
	for _, via := range []string{"parent", "same-task"} {
		t.Run(via, func(t *testing.T) {
			f := newAuditFixture(t, 20)
			f.afterBaseline(t)
			var milestone int64
			if via == "same-task" {
				var err error
				milestone, err = f.m.Store.CreateMilestone(&store.Milestone{Title: "Example", Repo: f.repo}, nil, f.m.Now())
				if err != nil {
					t.Fatal(err)
				}
			}
			f.job(t, "earlier", "fix", "accepted", 96*time.Hour, func(j *store.Job) {
				j.MilestoneID, j.TaskKey = milestone, "T1"
			})
			f.run(t)
			f.want(t, "open", "lost", "earlier")
			f.next(24 * time.Hour)
			auditCommit(t, f.repo, "replacement.txt", "A different implementation\n", "Replace earlier work")
			f.head = gitT(t, f.repo, "rev-parse", "HEAD")
			f.job(t, "later", "fix", "accepted", 72*time.Hour, func(j *store.Job) {
				j.MilestoneID, j.TaskKey = milestone, "T1"
				if via == "parent" {
					j.Parent = "earlier"
				}
			})
			f.run(t)
			// Unknown preserves the already-open finding but cannot create or reopen it.
			f.want(t, "open", "lost", "earlier")
			before := f.findings(t, "open")[0]
			if _, err := f.m.Store.SetFinding(before.ID, "dismissed", new("Reviewed"), nil, f.m.Now()); err != nil {
				t.Fatal(err)
			}
			f.job(t, "earliest", "fix", "accepted", 120*time.Hour, func(j *store.Job) {
				j.MilestoneID, j.TaskKey = milestone, "T1"
			})
			gitT(t, f.repo, "update-ref", "refs/agent-jobs/jobs/earliest", "result")
			if via == "parent" {
				f.job(t, "latest", "fix", "accepted", 25*time.Hour, func(j *store.Job) {
					j.Parent = "earliest"
				})
			}
			f.next(24 * time.Hour)
			f.run(t)
			f.wantNone(t)
		})
	}
}

func TestWatcherAuditUnjudgedAfter7Days(t *testing.T) {
	f := newAuditFixture(t, 20)
	f.afterBaseline(t)
	f.job(t, "result-one", "fix", "", 7*24*time.Hour)
	f.run(t)
	f.wantNone(t)
	f.next(24 * time.Hour)
	f.run(t)
	f.want(t, "open", "unjudged", "result-one")
	if err := f.m.Store.SetOutcome("result-one", f.m.Agent, "discarded", "", f.m.Now()); err != nil {
		t.Fatal(err)
	}
	f.next(24 * time.Hour)
	f.run(t)
	f.want(t, "resolved", "unjudged", "result-one")
}

func TestWatcherAuditMilestoneDoneBranchNotInMain(t *testing.T) {
	f := newAuditFixture(t, 20)
	f.afterBaseline(t)
	id, err := f.m.Store.CreateMilestone(&store.Milestone{Title: "Example", Repo: f.repo, Branch: "result"}, nil, f.m.Now())
	if err != nil {
		t.Fatal(err)
	}
	at := f.m.Now().Add(-48 * time.Hour)
	err = f.m.Store.UpdateMilestone(context.Background(), id, at, func(ms *store.Milestone, _ []store.MilestoneTask, _ []*store.Job) (*store.Milestone, []store.MilestoneTask, error) {
		ms.Status, ms.ClosedAt = store.MilestoneDone, &at
		return ms, nil, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	f.run(t)
	f.wantNone(t)
	f.next(24 * time.Hour)
	f.run(t)
	got := f.want(t, "open", "lost", "")
	if got.MilestoneID != fmt.Sprint(id) {
		t.Fatalf("missing milestone ID: %+v", got)
	}
}

func TestWatcherAuditBaselineOpensNothing(t *testing.T) {
	f := newAuditFixture(t, 20)
	f.job(t, "result-one", "fix", "accepted", 72*time.Hour)
	f.run(t)
	f.wantNone(t)
	if got := f.pass(t).Recorded; got != 1 {
		t.Fatalf("want one recorded baseline key, got %d", got)
	}
	f.next(24 * time.Hour)
	f.job(t, "result-two", "fix", "accepted", 72*time.Hour)
	f.run(t)
	f.want(t, "open", "lost", "result-two")
}

func TestWatcherAuditResolvesItselfWhenLanded(t *testing.T) {
	auditProvesMerged(t, func(t *testing.T, f auditFixture) {
		gitT(t, f.repo, "merge", "--ff-only", "result")
	})
}

func TestWatcherAuditUnknownResolvesNothing(t *testing.T) {
	f := newAuditFixture(t, 20)
	f.afterBaseline(t)
	f.job(t, "result-one", "fix", "accepted", 72*time.Hour)
	f.run(t)
	f.want(t, "open", "lost", "result-one")
	gitT(t, f.repo, "update-ref", "-d", "refs/agent-jobs/jobs/result-one")
	f.next(24 * time.Hour)
	f.run(t)
	f.want(t, "open", "lost", "result-one")
}

func TestWatcherAuditDismissedKeyNeverReturns(t *testing.T) {
	f := newAuditFixture(t, 20)
	f.afterBaseline(t)
	f.job(t, "result-one", "fix", "accepted", 72*time.Hour)
	f.run(t)
	got := f.want(t, "open", "lost", "result-one")
	if _, err := f.m.Store.SetFinding(got.ID, "dismissed", new("Checked"), nil, f.m.Now()); err != nil {
		t.Fatal(err)
	}
	f.next(24 * time.Hour)
	f.run(t)
	f.wantNone(t)
	f.want(t, "dismissed", "lost", "result-one")
}

func TestWatcherAuditUndeployedNeedsConfigAnd24h(t *testing.T) {
	f := newAuditFixture(t, 20)
	f.afterBaseline(t)
	f.job(t, "result-one", "fix", "accepted", 72*time.Hour)
	gitT(t, f.repo, "merge", "--ff-only", "result")
	gitT(t, f.repo, "branch", "production", f.base)
	f.run(t)
	f.next(24 * time.Hour)
	f.run(t)
	f.wantNone(t)
	f.m.Cfg.Watcher.Deployed = []WatcherDeployed{{RepoGlob: "*", Ref: "refs/heads/production"}}
	f.next(24 * time.Hour)
	f.run(t)
	f.want(t, "open", "undeployed", "result-one")
	gitT(t, f.repo, "update-ref", "refs/heads/production", f.head)
	f.next(24 * time.Hour)
	f.run(t)
	f.want(t, "resolved", "undeployed", "result-one")
}

func TestWatcherAuditDeployedCommandArgvOnly(t *testing.T) {
	f := newAuditFixture(t, 20)
	f.afterBaseline(t)
	f.job(t, "result-one", "fix", "accepted", 72*time.Hour)
	gitT(t, f.repo, "merge", "--ff-only", "result")
	dir := t.TempDir()
	program := filepath.Join(dir, "deployed commit")
	marker := filepath.Join(dir, "interpreted")
	arg := "$(touch " + marker + "); *"
	script := "#!/bin/sh\n[ \"$#\" = 2 ] || exit 1\n[ \"$2\" = '" + arg + "' ] || exit 2\nprintf '%s\\n' \"$1\"\n"
	if err := os.WriteFile(program, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	f.m.Cfg.Watcher.Deployed = []WatcherDeployed{{RepoGlob: filepath.Join(filepath.Dir(f.repo), "*"), Command: []string{program, f.base, arg}}}
	f.run(t)
	f.next(25 * time.Hour)
	f.run(t)
	f.want(t, "open", "undeployed", "result-one")
	if _, err := os.Stat(marker); !os.IsNotExist(err) {
		t.Fatalf("argv interpreted as shell syntax: %v", err)
	}
}

func TestWatcherAuditFetchOffByDefault(t *testing.T) {
	f := newAuditFixture(t, 20)
	f.afterBaseline(t)
	f.remote(t, false)
	f.job(t, "result-one", "fix", "accepted", 72*time.Hour)
	executable := auditGitShim(t, "case \" $* \" in *' fetch '*) printf '%s\\n' called > \"$AUDIT_MARKER\"; exit 1;; esac")
	marker := filepath.Join(filepath.Dir(executable), "fetch-called")
	t.Setenv("AUDIT_MARKER", marker)
	f.run(t)
	f.wantNone(t)
	f.pass(t)
	if _, err := os.Stat(marker); !os.IsNotExist(err) {
		t.Fatalf("fetch ran without opt-in: %v", err)
	}
}

func auditGitShim(t *testing.T, prelude string) string {
	t.Helper()
	dir := t.TempDir()
	real, err := exec.LookPath("git")
	if err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(dir, "git")
	script := "#!/bin/sh\n" + prelude + "\nexec \"$AUDIT_REAL_GIT\" \"$@\"\n"
	if err := os.WriteFile(file, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("AUDIT_REAL_GIT", real)
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	return file
}

func TestWatcherAuditFindingHoldsNoTitle(t *testing.T) {
	f := newAuditFixture(t, 20)
	f.afterBaseline(t)
	f.job(t, "result-one", "fix", "accepted", 72*time.Hour)
	f.run(t)
	got := f.want(t, "open", "lost", "result-one")
	b, err := json.Marshal(got)
	if err != nil {
		t.Fatal(err)
	}
	if got.Repo != filepath.Base(f.repo) || strings.Contains(string(b), "Title must stay private") ||
		strings.Contains(string(b), "Synthetic result") || strings.Contains(string(b), f.repo) {
		t.Fatalf("finding contains data outside fixed references: %s", b)
	}
}

func TestWatcherAuditRetriedAtMostThreeTimesADay(t *testing.T) {
	f := newAuditFixture(t, 20)
	f.afterBaseline(t)
	f.remote(t, true)
	f.job(t, "result-one", "fix", "accepted", 72*time.Hour)
	auditGitShim(t, "case \" $* \" in *' merge-base '*) exit 128;; esac")
	last := f.pass(t).ID
	for i := 1; i <= 5; i++ {
		_ = f.m.runWatcherParts(context.Background(), []string{"audit"})
		p := f.pass(t)
		if want := last + int64(min(i, 3)); p.ID != want {
			t.Fatalf("tick %d: audit pass ID = %d, want %d", i, p.ID, want)
		}
	}
	f.wantNone(t)
	f.next(24 * time.Hour)
	_ = f.m.runWatcherParts(context.Background(), []string{"audit"})
	if got := f.pass(t).ID; got != last+4 {
		t.Fatalf("next day: audit pass ID = %d, want %d", got, last+4)
	}
}

func TestWatcherAuditMissingCloneIsUnknown(t *testing.T) {
	f := newAuditFixture(t, 20)
	f.afterBaseline(t)
	f.job(t, "result-one", "fix", "accepted", 72*time.Hour)
	if err := os.Rename(f.repo, f.repo+"-moved"); err != nil {
		t.Fatal(err)
	}
	f.run(t)
	f.wantNone(t)
	st, err := f.m.WatcherStatus()
	if err != nil || len(st.RepositoriesNotFresh) != 1 {
		t.Fatalf("want missing clone in status, got %+v, %v", st, err)
	}
}

func TestWatcherAuditRewrittenMainIsUnknownAfterMerge(t *testing.T) {
	f := newAuditFixture(t, 20)
	f.afterBaseline(t)
	f.job(t, "result-one", "fix", "accepted", 72*time.Hour)
	gitT(t, f.repo, "merge", "--ff-only", "result")
	f.run(t)
	gitT(t, f.repo, "switch", "-qd", f.base)
	auditCommit(t, f.repo, "rewrite.txt", "New main history\n", "Rewrite main")
	gitT(t, f.repo, "branch", "-f", "main", "HEAD")
	for range 2 {
		f.next(24 * time.Hour)
		f.run(t)
		f.wantNone(t)
	}
	f.pass(t)
}

func TestWatcherAuditConcurrentRunUsesSharedLock(t *testing.T) {
	f := newAuditFixture(t, 20)
	f.afterBaseline(t)
	f.job(t, "result-one", "fix", "accepted", 72*time.Hour)
	last := f.pass(t).ID
	unlock, err := f.m.watcherLock("watcher.lock")
	if err != nil || unlock == nil {
		t.Fatalf("hold audit lock: %v", err)
	}
	f.run(t)
	unlock()
	if got := f.pass(t).ID; got != last {
		t.Fatalf("contending runner started pass %d", got)
	}
	f.run(t)
	f.want(t, "open", "lost", "result-one")
}

func TestWatcherAuditFetchOnlyMainAndNoAlternateObjects(t *testing.T) {
	for _, alternate := range []bool{false, true} {
		t.Run(fmt.Sprint(alternate), func(t *testing.T) {
			f := newAuditFixture(t, 20)
			f.afterBaseline(t)
			f.job(t, "result-one", "fix", "accepted", 72*time.Hour)
			f.m.Cfg.Watcher.Fetch = true
			remote := newRepo(t)
			auditCommit(t, remote, "remote.txt", "Remote main\n", "Advance main")
			gitT(t, f.repo, "remote", "add", "origin", remote)
			gitT(t, f.repo, "update-ref", "refs/remotes/origin/main", f.base)
			gitT(t, remote, "branch", "side")
			objects := filepath.Join(remote, ".git", "objects")
			t.Setenv("GIT_ALTERNATE_OBJECT_DIRECTORIES", objects)
			if alternate {
				path := filepath.Join(f.repo, ".git", "objects", "info", "alternates")
				if err := os.WriteFile(path, []byte(objects+"\n"), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			shim := auditGitShim(t, `case " $* " in
*' fetch '*)
  [ -z "${GIT_ALTERNATE_OBJECT_DIRECTORIES+x}" ] || exit 98
  [ -z "${GIT_OBJECT_DIRECTORY+x}" ] || exit 99
  printf '%s\n' fetch >> "$AUDIT_MARKER"
;;
esac`)
			marker := filepath.Join(filepath.Dir(shim), "fetch-called")
			t.Setenv("AUDIT_MARKER", marker)
			f.run(t)
			if alternate {
				f.wantNone(t)
				if _, err := os.Stat(marker); !os.IsNotExist(err) {
					t.Fatalf("fetch ran with an on-disk alternate: %v", err)
				}
				return
			}
			f.run(t)
			got, err := os.ReadFile(marker)
			if err != nil || string(got) != "fetch\n" {
				t.Fatalf("want exactly one scrubbed fetch, got %q, %v", got, err)
			}
			if got, want := gitT(t, f.repo, "rev-parse", "origin/main"), gitT(t, remote, "rev-parse", "main"); got != want {
				t.Fatalf("main was not fetched: %s vs %s", got, want)
			}
			if got := gitT(t, f.repo, "for-each-ref", "--format=%(refname)", "refs/remotes"); got != "refs/remotes/origin/main" {
				t.Fatalf("unexpected tracking refs: %s", got)
			}
			if got := gitT(t, f.repo, "rev-parse", "main"); got != f.base {
				t.Fatalf("local main was changed: %s", got)
			}
		})
	}
}

func TestWatcherAuditDeploymentCommandCacheExpires(t *testing.T) {
	for _, elapsed := range []time.Duration{25 * time.Hour, 37 * time.Hour} {
		t.Run(elapsed.String(), func(t *testing.T) {
			f := newAuditFixture(t, 20)
			f.afterBaseline(t)
			f.job(t, "result-one", "fix", "accepted", 72*time.Hour)
			gitT(t, f.repo, "merge", "--ff-only", "result")
			dir := t.TempDir()
			program, answer := filepath.Join(dir, "deployed"), filepath.Join(dir, "answer")
			if err := os.WriteFile(program, []byte("#!/bin/sh\ncat -- \"$1\"\n"), 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(answer, []byte(f.base+"\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			f.m.Cfg.Watcher.Deployed = []WatcherDeployed{{RepoGlob: "*", Command: []string{program, answer}}}
			f.run(t)
			if err := os.Rename(answer, answer+"-unavailable"); err != nil {
				t.Fatal(err)
			}
			f.next(elapsed)
			f.run(t)
			f.pass(t)
			if elapsed < 36*time.Hour {
				f.want(t, "open", "undeployed", "result-one")
			} else {
				f.wantNone(t)
			}
		})
	}
}

func TestWatcherAuditGitTimeoutLeavesFindingsAlone(t *testing.T) {
	f := newAuditFixture(t, 20)
	f.afterBaseline(t)
	f.job(t, "result-one", "fix", "accepted", 72*time.Hour)
	f.run(t)
	f.want(t, "open", "lost", "result-one")
	f.next(24 * time.Hour)
	saved := auditGitTimeout
	auditGitTimeout = 400 * time.Millisecond
	t.Cleanup(func() { auditGitTimeout = saved })
	auditGitShim(t, "case \" $* \" in *' merge-base '*) sleep 8;; esac")
	start := time.Now()
	err := f.m.runWatcherParts(context.Background(), []string{"audit"})
	if err == nil || time.Since(start) >= 7*time.Second {
		t.Fatalf("want bounded Git failure, got %v after %v", err, time.Since(start))
	}
	f.want(t, "open", "lost", "result-one")
	if p := f.pass(t); p.Result != "partial" || p.ErrorClass != "git" {
		t.Fatalf("want a retryable classified pass, got %+v", p)
	}
}

func TestWatcherAuditDryRunPrintsBaselineCandidatesWithoutFetch(t *testing.T) {
	f := newAuditFixture(t, 20)
	f.job(t, "result-one", "fix", "accepted", 72*time.Hour)
	f.remote(t, true)
	f.m.Cfg.Watcher.Fetch = true
	shim := auditGitShim(t, "case \" $* \" in *' fetch '*) printf '%s\\n' called > \"$AUDIT_MARKER\"; exit 1;; esac")
	marker := filepath.Join(filepath.Dir(shim), "fetch-called")
	t.Setenv("AUDIT_MARKER", marker)
	runs, err := f.m.RunWatcherNow(context.Background(), "audit", true)
	if err != nil || len(runs) != 1 {
		t.Fatalf("audit preview: %+v, %v", runs, err)
	}
	got := runs[0].Audit
	if len(got) != 1 || got[0].Word != "lost" || got[0].Key == "" || got[0].JobID != "result-one" {
		t.Fatalf("want one candidate with its key, got %+v", got)
	}
	p, err := f.m.Store.LastWatcherPass("audit")
	if err != nil || p != nil {
		t.Fatalf("dry run wrote an audit pass: %+v, %v", p, err)
	}
	f.wantNone(t)
	if _, err := os.Stat(marker); !os.IsNotExist(err) {
		t.Fatalf("dry run attempted fetch: %v", err)
	}
}

func TestWatcherAuditOpenMilestoneBranchIsWip(t *testing.T) {
	f := newAuditFixture(t, 20)
	f.afterBaseline(t)
	f.job(t, "result-one", "fix", "accepted", 72*time.Hour)
	f.run(t)
	f.want(t, "open", "lost", "result-one")
	f.next(24 * time.Hour)
	if _, err := f.m.Store.CreateMilestone(&store.Milestone{
		Title: "Example", Repo: f.repo, Branch: "result",
	}, nil, f.m.Now()); err != nil {
		t.Fatal(err)
	}
	f.run(t)
	f.want(t, "resolved", "lost", "result-one")
}
