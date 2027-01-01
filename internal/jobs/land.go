package jobs

import (
	"context"
	"errors"
	"fmt"
	"io"
	"path/filepath"
	"slices"
	"strings"

	"github.com/qwwiwi/agent-jobs/internal/guard"
	"github.com/qwwiwi/agent-jobs/internal/land"
	"github.com/qwwiwi/agent-jobs/internal/store"
)

func (m *Manager) LandExecutor() *land.Executor {
	return &land.Executor{
		Store: m.Store, StateDir: m.StateDir, Agent: m.Agent, Now: m.Now,
		LockDir: m.LandLockDir(),
		Review:  m.landReview, Authorize: m.authorizeLand,
		Redact: func(s string) string { return RedactPrintable(s, 600) },
		Run: func(ctx context.Context, r land.CheckRun) int {
			return RunGate(ctx, GateRun{
				Dir: r.Worktree, Head: r.Head, Argv: r.Argv, Env: r.Env, Timeout: r.Timeout,
				Stdout: io.Discard, Stderr: io.Discard, LockRepo: r.Repo,
				MaxParallel: m.Config().GateMaxParallel,
			})
		},
	}
}

func (m *Manager) LandLockDir() string { return filepath.Join(m.StateDir, "land-locks") }

func (m *Manager) StopLand(id string) error {
	if err := m.LandExecutor().Stop(id); err != nil {
		return err
	}
	m.touchSessionWake()
	return nil
}

func (m *Manager) noticeLandError(r store.LandRequest, err error) {
	if latest, readErr := m.Store.LandGet(m.Agent, r.ID); readErr == nil {
		r = latest
	}
	key := fmt.Sprintf("land-error:%s:%d", r.ID, r.Revision)
	detail := RedactPrintable(err.Error(), 600)
	line := fmt.Sprintf("[jobs:land] %s advance failed · %s", r.ID, detail)
	if inserted, saveErr := m.Store.SessionNoticeOnce(key, r.Session, r.Cwd, line, m.Now()); saveErr != nil {
		m.logf("land %s notice: %v", r.ID, saveErr)
	} else if inserted {
		m.logf("land %s: %s", r.ID, detail)
		m.touchSessionWake()
	}
}

// StartLand starts queued or interrupted targets outside the lifecycle lock.
// The executor takes a target lock before advancing, including across daemons.
func (m *Manager) StartLand(ctx context.Context) {
	requests, err := m.Store.LandPending(m.Agent)
	if err != nil {
		m.logf("land: %v", err)
		return
	}
	executor := m.LandExecutor()
	for _, r := range requests {
		key := fmt.Sprintf("%d/%s", r.RepoID, r.Target)
		if _, running := m.landWorkers.LoadOrStore(key, true); running {
			continue
		}
		m.landWG.Go(func() {
			defer m.landWorkers.Delete(key)
			m.advanceLandTarget(ctx, executor, r)
		})
	}
}

func (m *Manager) advanceLandTarget(ctx context.Context, e *land.Executor, first store.LandRequest) {
	for ctx.Err() == nil {
		requests, err := m.Store.LandPending(m.Agent)
		if err != nil {
			m.logf("land: %v", err)
			return
		}
		progressed := false
		for _, r := range requests {
			if r.RepoID != first.RepoID || r.Target != first.Target {
				continue
			}
			if err := e.Advance(ctx, r.ID); err != nil {
				if !errors.Is(err, land.ErrBusy) && ctx.Err() == nil {
					m.noticeLandError(r, err)
				}
				continue
			}
			latest, err := m.Store.LandGet(m.Agent, r.ID)
			if err == nil && latest.Revision != r.Revision {
				progressed = true
				switch latest.State {
				case "ready", "done", "stopped", "blocked", "blocked_base_race", "blocked_identity", "red", "paused", "paused_unknown", "merged_unverified":
					m.touchSessionWake()
				}
			}
		}
		if !progressed {
			return
		}
	}
}

func (m *Manager) WaitLand() { m.landWG.Wait() }

func isLandJudge(j *store.Job) bool {
	return j.Kind == KindJudge && j.Gate != nil && j.Gate.ObjectRepo != ""
}

// landReview is the compatibility boundary for review records. An accepted
// outcome is orchestrator-owned and BaseCommit is the immutable review input.
func (m *Manager) landReview(ctx context.Context, req land.Request, p land.Profile, objects string) error {
	_, main, err := ChecklistRepo(req.Repo)
	if err != nil {
		return err
	}
	exact := 0
	ancestors := 0
	for _, id := range req.Reviews {
		review, err := m.Store.GetContext(ctx, id)
		if err != nil || review.Agent != m.Agent || review.RepoPath != main ||
			review.Kind != "review" || review.Status != store.StatusSucceeded ||
			review.Outcome != "accepted" || review.OutcomeAt == nil || !fullSHA1Re.MatchString(review.BaseCommit) {
			return fmt.Errorf("review %s is not a succeeded, accepted review of this repository", id)
		}
		report, err := m.readSourceFile("job:" + id)
		if err != nil {
			return fmt.Errorf("review %s report unavailable", id)
		}
		verdict := ReviewVerdict(string(report))
		if _, _, err := ParseBlocking(string(report)); !errors.Is(err, ErrNothingToFix) ||
			(verdict != "SHIP" && verdict != "SHIP WITH FIXES") {
			return fmt.Errorf("review %s lacks a ship verdict with an empty Blocking section", id)
		}
		if review.BaseCommit == req.Head {
			exact++
			continue
		}
		if err := landFollowUps(ctx, objects, review.BaseCommit, req.Head, p.FollowUps); err != nil {
			return fmt.Errorf("review %s does not cover the requested head: %w", id, err)
		}
		ancestors++
	}
	if exact == 0 || exact+ancestors < p.Reviews {
		return fmt.Errorf("landing requires %d accepted review(s) including a review on the exact head", p.Reviews)
	}
	return nil
}

func landFollowUps(ctx context.Context, objects, reviewed, head string, allowed []string) error {
	if len(allowed) == 0 {
		return errors.New("profile has no approved follow-up commits")
	}
	out, code, _, err := gitCtx(ctx, objects, noReplace, "merge-base", "--is-ancestor", reviewed, head)
	if err != nil || code != 0 || out != "" {
		return errors.New("reviewed commit is not an ancestor")
	}
	out, err = gitCtxOK(ctx, objects, noReplace, "rev-list", "--parents", "--reverse", reviewed+".."+head)
	if err != nil {
		return errors.New("cannot establish the follow-up chain")
	}
	parent := reviewed
	for line := range strings.SplitSeq(out, "\n") {
		commit := strings.Fields(line)
		if len(commit) != 2 || commit[1] != parent || !slices.Contains(allowed, commit[0]) {
			return errors.New("follow-up chain contains a merge or unlisted commit")
		}
		parent = commit[0]
	}
	if parent != head {
		return errors.New("follow-up chain does not reach the requested head")
	}
	return nil
}

// authorizeLand uses the same repository and approval resolution as the shell
// hook. A detached integration supplies commit objects, while the approved
// checklist and all release evidence stay keyed to their original repository.
func (m *Manager) authorizeLand(ctx context.Context, req land.Request, p land.Profile, sha, objects, judgeRetry string) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}
	g := &mergeGate{m: m, repos: map[string]*gatedRepo{}}
	call := guard.GhMerge{Repo: p.ProviderRepo, MatchHead: sha, HasMatchHead: true, API: guard.APIMergeREST}
	targets, why, err := g.targets(req.Repo, call, "")
	if err != nil {
		return "", err
	}
	_, main, err := ChecklistRepo(req.Repo)
	if err != nil {
		return "", err
	}
	local, err := g.repo(main)
	if err != nil {
		return "", err
	}
	if local.gated && !slices.Contains(targets, local) {
		targets = append(targets, local)
	}
	if why != "" && len(targets) == 0 {
		return "", errors.New("could not rule out an approval on another clone")
	}
	var warnings []string
	for _, target := range targets {
		if target.void != "" {
			return "", fmt.Errorf("checklist approval is void: %s", RedactPrintable(target.void, 200))
		}
		result, err := m.recordReleaseCheck(target.main, sha, objects)
		if err != nil {
			return "", err
		}
		if !result.Pass && result.Verdicts == 0 && result.approvalSeq == target.seq && result.approvalSeq != 0 {
			key := fmt.Sprintf("land-judge:%s:%d:%s", target.main, target.seq, sha)
			if judgeRetry != "" {
				key += ":" + judgeRetry
			}
			judge, err := m.startGate(GateRequest{Kind: KindJudge, Repo: target.main, SHA: sha, Complexity: "normal"}, objects, key)
			if err != nil {
				return "", err
			}
			switch judge.Status {
			case store.StatusQueued, store.StatusRunning:
				return "", land.EvidencePending{JudgeID: judge.ID}
			default:
				return "", land.EvidenceUnavailable{Reason: fmt.Sprintf("judge %s finished without current release evidence (%s)", judge.ID, judge.Status)}
			}
		}
		if !result.Pass {
			return "", errors.New(result.OwnerLine)
		}
		latest := &mergeGate{m: m, repos: map[string]*gatedRepo{}}
		current, err := latest.repo(target.main)
		if err != nil {
			return "", err
		}
		if current.seq != target.seq || current.void != "" || !current.gated {
			return "", errors.New("checklist approval changed during landing")
		}
		ok, err := m.passCounts(current, sha)
		if err != nil {
			return "", err
		}
		if !ok {
			return "", errors.New("release pass is stale or no longer matches the checklist approval")
		}
		refusal, warning, err := latest.check(current, call)
		if err != nil {
			return "", err
		}
		if refusal != "" {
			return "", errors.New(refusal)
		}
		if warning != "" {
			warnings = append(warnings, warning)
		}
	}
	return strings.Join(warnings, " · "), nil
}
