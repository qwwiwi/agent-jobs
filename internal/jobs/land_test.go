package jobs

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/qwwiwi/agent-jobs/internal/land"
	"github.com/qwwiwi/agent-jobs/internal/store"
)

func TestLandReviewAcceptedHeadAndFollowUps(t *testing.T) {
	m, repo := newManager(t), newRepo(t)
	report := readFixtureFile(t, "review-ship.md")
	old := finishedReview(t, m, repo, report, nil)
	if err := m.Store.SetOutcome(old.ID, m.Agent, "accepted", "", m.Now()); err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(repo, "landing.txt")
	if err := os.WriteFile(file, []byte("follow-up\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := git(repo, "add", "landing.txt"); err != nil {
		t.Fatal(err)
	}
	if _, err := git(repo, "commit", "-m", "Follow up"); err != nil {
		t.Fatal(err)
	}
	current := finishedReview(t, m, repo, report, nil)
	req := land.Request{Repo: repo, Head: current.BaseCommit, Reviews: []string{old.ID, current.ID}}
	profile := land.Profile{Reviews: 2, FollowUps: []string{req.Head}}
	ctx := context.Background()
	if err := m.landReview(ctx, req, profile, repo); err == nil {
		t.Fatal("accepted a review without an orchestrator outcome")
	}
	if err := m.Store.SetOutcome(current.ID, m.Agent, "accepted", "", m.Now()); err != nil {
		t.Fatal(err)
	}
	if err := m.landReview(ctx, req, profile, repo); err != nil {
		t.Fatalf("accepted review pair: %v", err)
	}
	if err := m.landReview(ctx, req, land.Profile{Reviews: 2}, repo); err == nil {
		t.Fatal("accepted an unlisted follow-up")
	}
	req.Reviews = []string{old.ID}
	if err := m.landReview(ctx, req, profile, repo); err == nil {
		t.Fatal("accepted an ancestor review by itself")
	}
	blocking := finishedReview(t, m, repo, readFixtureFile(t, "review-blocking.md"), nil)
	if err := m.Store.SetOutcome(blocking.ID, m.Agent, "accepted", "", m.Now()); err != nil {
		t.Fatal(err)
	}
	req.Reviews = []string{blocking.ID}
	if err := m.landReview(ctx, req, land.Profile{Reviews: 1}, repo); err == nil {
		t.Fatal("accepted a review with blocking findings")
	}
}

func TestLandChecklistJudgeUsesDetachedObjects(t *testing.T) {
	m := acceptanceManager(t, "")
	repo, _ := gateRepo(t)
	gitT(t, repo, "remote", "add", "origin", "git@github.com:example/project.git")
	approveBrief(t, m, repo)
	insertCoder(t, m, repo, "land-coder", store.StatusSucceeded, SizeLarge, store.RunnerClaude, "opus", "R01", "R02", "R03i")

	clone := filepath.Join(t.TempDir(), "integration")
	gitT(t, repo, "clone", "--no-local", repo, clone)
	gitT(t, clone, "config", "user.email", "release@example.invalid")
	gitT(t, clone, "config", "user.name", "Release Bot")
	if err := os.WriteFile(filepath.Join(clone, "integration.txt"), []byte("integration\n"), 0600); err != nil {
		t.Fatal(err)
	}
	gitT(t, clone, "add", "integration.txt")
	gitT(t, clone, "commit", "-m", "Build landing integration")
	head := gitT(t, clone, "rev-parse", "HEAD")
	objects := filepath.Join(t.TempDir(), "integration.git")
	gitT(t, clone, "clone", "--bare", clone, objects)
	if err := CheckCommit(repo, head); err == nil {
		t.Fatal("fixture integration unexpectedly exists in the source checkout")
	}
	req := land.Request{Repo: repo}
	profile := land.Profile{ProviderRepo: "example/project"}
	ctx := context.Background()
	for range 2 {
		if _, err := m.authorizeLand(ctx, req, profile, head, objects, ""); !errors.Is(err, land.ErrEvidencePending) {
			t.Fatalf("land did not wait for a judge: %v", err)
		}
	}
	jobs, err := m.Store.List(100)
	if err != nil {
		t.Fatal(err)
	}
	var judge *store.Job
	for _, j := range jobs {
		if j.Kind != KindJudge {
			continue
		}
		if judge != nil {
			t.Fatal("replayed gate authorization queued another judge")
		}
		judge = j
	}
	if judge == nil || judge.Gate.Repo != mainWorktree(repo) || judge.Gate.CommitRepo() != objects || judge.Gate.SHA != head {
		t.Fatalf("wrong judge binding: %+v", judge)
	}
	if err := m.Store.Claim(judge.ID, "failed-judge", m.Now()); err != nil {
		t.Fatal(err)
	}
	if err := m.Store.Finish(judge.ID, "failed-judge", store.StatusFailed, 0, 0, 1, "fixture failure", m.Now()); err != nil {
		t.Fatal(err)
	}
	var unavailable land.EvidenceUnavailable
	if _, err := m.authorizeLand(ctx, req, profile, head, objects, ""); !errors.As(err, &unavailable) {
		t.Fatalf("expected the original judge failure, got %v", err)
	}
	var pending land.EvidencePending
	if _, err := m.authorizeLand(ctx, req, profile, head, objects, "owner-retry"); !errors.As(err, &pending) || pending.JudgeID == judge.ID {
		t.Fatalf("owner retry did not queue a fresh judge: %+v, %v", pending, err)
	}
	judge, err = m.Store.Get(pending.JudgeID)
	if err != nil {
		t.Fatal(err)
	}

	gateReport(t, judgeBlock(judge.Gate))
	finished := runToEnd(t, m, judge.ID)
	if finished.Status != store.StatusSucceeded {
		t.Fatalf("judge %s: %s", finished.Status, finished.Error)
	}
	if _, err := m.authorizeLand(ctx, req, profile, head, objects, "owner-retry"); err != nil {
		t.Fatalf("prepared integration was refused after judge: %v", err)
	}
	if err := m.notifyPending(); err != nil {
		t.Fatal(err)
	}
	delivery, err := m.Store.SessionDelivery(judge.ID)
	if err != nil || delivery != nil {
		t.Fatalf("internal judge generated its own session notice: %+v %v", delivery, err)
	}
	seen, err := os.ReadFile(filepath.Join(m.JobDir(judge.ID), "work-seen.txt"))
	if err != nil || !strings.Contains(string(seen), "./integration.txt") {
		t.Fatalf("judge did not see the integration checkout: %s %v", seen, err)
	}
}

func TestLandPersistentAdvanceErrorNotifiesOnce(t *testing.T) {
	m := newManager(t)
	r, err := m.Store.LandPut(store.LandRequest{
		ID: "unreadable-request", Agent: m.Agent, RepoID: 17, Target: "main",
		Key: "broken", State: "queued", Session: "session", Spec: json.RawMessage("{"),
	})
	if err != nil {
		t.Fatal(err)
	}
	executor := m.LandExecutor()
	m.advanceLandTarget(context.Background(), executor, r)
	wake := ReadSessionWake(m.StateDir)
	if wake == "" {
		t.Fatal("the first failure did not wake the session")
	}
	m.advanceLandTarget(context.Background(), executor, r)
	if got := ReadSessionWake(m.StateDir); got != wake {
		t.Fatal("the persistent error woke the session twice")
	}
	lines, err := m.Store.ClaimSessionLines("session", "", "test", "advance-error", time.Now(), time.Minute)
	if err != nil || len(lines) != 1 || !strings.Contains(lines[0].Line, "advance failed") {
		t.Fatalf("advance notice = %v, %v", lines, err)
	}
}
