package land

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/qwwiwi/agent-jobs/internal/store"
)

func (e *Executor) Advance(ctx context.Context, id string) (result error) {
	r, err := e.Store.LandGet(e.Agent, id)
	if err != nil {
		return err
	}
	unlock, err := e.lock(r)
	if err != nil {
		return err
	}
	defer unlock()
	r, err = e.Store.LandGet(e.Agent, id)
	if err != nil {
		return err
	}
	if r.CleanupPending {
		return e.cleanFinishedAttempt(&r)
	}
	if r.Stop {
		return e.finishStop(id)
	}
	defer func() {
		if ctx.Err() != nil {
			return
		}
		current, err := e.Store.LandGet(e.Agent, id)
		if err == nil && current.Stop && !finalLanding(current.State) {
			result = e.finishStop(id)
		}
	}()
	ok, err := e.Store.LandNext(r)
	if err != nil || !ok {
		return err
	}
	var spec specification
	if err := json.Unmarshal(r.Spec, &spec); err != nil {
		return err
	}
	req := spec.Request
	recovery := Profile{ProviderRepo: spec.Binding.ProviderRepo, RepoID: r.RepoID, Target: r.Target,
		FetchURL: spec.Binding.FetchURL, PushURLs: spec.Binding.PushURLs, Public: spec.Binding.Public, PublicIdentity: spec.Binding.Identity}
	gh := e.provider(recovery.ProviderRepo)
	for ctx.Err() == nil {
		current, err := e.Store.LandGet(e.Agent, id)
		if err != nil {
			return err
		}
		r.Stop = current.Stop
		if r.Stop {
			return e.finishStop(id)
		}
		switch r.State {
		case "rebuilding":
			return e.replaceAttempt(ctx, &r, recovery, gh)
		case "awaiting_evidence":
			judge, err := e.Store.GetContext(ctx, r.JudgeID)
			if err != nil && !errors.Is(err, store.ErrNotFound) {
				return err
			}
			if judge != nil && (judge.Status == store.StatusQueued || judge.Status == store.StatusRunning) {
				return nil
			}
			next := r.Resume
			if next != "accepting" && next != "preflight" {
				return errors.New("land: invalid waiting cursor")
			}
			r.JudgeID, r.Resume, r.Reason = "", "", ""
			if err := e.transition(&r, next, true); err != nil {
				return err
			}
			continue
		case "checking":
			// A verifier green could predate this execution. Only the optional
			// run-key-bound receipt can recover the result of this invocation.
			p, err := e.activeProfile(r, req)
			if err != nil || len(p.StatusArgv) == 0 {
				return e.unknown(ctx, &r, "checking", "check outcome unknown; a run-key receipt is required")
			}
			code, err := e.check(ctx, r, p, p.StatusArgv, false)
			if err != nil || code != 0 {
				return e.unknown(ctx, &r, "checking", "check completion has no successful run-key receipt")
			}
			r.Exit = &code
			if err := e.transition(&r, "checked", false); err != nil {
				return err
			}
			continue
		case "creating_pr":
			pr, err := gh.readPR(ctx, r, recovery)
			if err != nil {
				return e.unknown(ctx, &r, "creating_pr", "PR creation outcome unknown; retry reads the provider")
			}
			if pr.Number == 0 {
				if err := e.transition(&r, "pushed", true); err != nil {
					return err
				}
			} else if err := e.recordPR(ctx, &r, pr); err != nil {
				return err
			}
			continue
		case "merging", "reconciling":
			if err := e.reconcile(ctx, &r, recovery, gh, true); err != nil {
				return err
			}
			continue
		case "recording":
			if err := e.after("record"); err != nil {
				return err
			}
			return e.finish(ctx, &r, "done", "")
		case "pushing":
			if err := e.advancePush(ctx, &r, req, recovery); err != nil {
				return err
			}
			continue
		case "queued", "preparing", "prepared", "checked", "verifying", "verified", "accepting", "accepted", "pushed", "pr_open", "preflight", "merge_ready":
			// These states permit a clean stop before any new mutation.
		default:
			return nil
		}
		if r.State == "queued" && r.Resume != "" {
			next := r.Resume
			if next != "rebuilding" && next != "accepting" && next != "preflight" {
				return errors.New("land: invalid retry cursor")
			}
			r.Resume = ""
			if err := e.transition(&r, next, true); err != nil {
				return err
			}
			continue
		}
		p, err := e.activeProfile(r, req)
		if err != nil {
			return e.finish(ctx, &r, "blocked", err.Error())
		}
		switch r.State {
		case "queued":
			err = e.transition(&r, "preparing", true)
		case "preparing":
			err = e.prepare(ctx, &r, req, p)
			if err != nil {
				var overlap overlapError
				state := "blocked"
				if errors.As(err, &overlap) {
					state = "paused"
				}
				return e.finish(ctx, &r, state, err.Error())
			}
			if err = e.after("prepare"); err == nil {
				err = e.transition(&r, "prepared", false)
			}
		case "prepared":
			err = e.runCheck(ctx, &r, p)
		case "checked", "verifying":
			if r.State == "checked" {
				if err := e.transition(&r, "verifying", true); err != nil {
					return err
				}
			}
			if err := e.verifyCheck(ctx, &r, p, "verify"); err != nil {
				return err
			}
		case "verified", "accepting":
			if r.State == "verified" {
				if err := e.transition(&r, "accepting", true); err != nil {
					return err
				}
			}
			policyErr := e.authorize(ctx, &r, req, p)
			if err := e.after("authorize"); err != nil {
				return err
			}
			if policyErr != nil {
				return e.evidenceFailure(ctx, &r, policyErr)
			}
			err = e.transition(&r, "accepted", false)
		case "accepted", "pushed":
			err = e.publish(ctx, &r, req, p, gh)
		case "pr_open", "preflight", "merge_ready":
			err = e.preflight(ctx, &r, req, p, gh)
			if r.State != "rebuilding" {
				return err
			}
		}
		if err != nil {
			return err
		}
	}
	return ctx.Err()
}

func (e *Executor) runCheck(ctx context.Context, r *store.LandRequest, p Profile) error {
	if err := e.transition(r, "checking", true); err != nil {
		return err
	}
	action, done, err := e.actionContext(ctx, *r)
	if err != nil {
		if ctx.Err() != nil {
			return e.transition(r, "prepared", false)
		}
		return err
	}
	code, checkErr := e.check(action, *r, p, p.RunArgv, true)
	cancelled := action.Err() != nil
	done()
	if ctx.Err() != nil {
		// The graceful stop waited for the local runner to return. Restart the
		// same check with the same attempt and run key.
		return e.transition(r, "prepared", false)
	}
	if err := e.after("run"); err != nil {
		return err
	}
	r.Exit = &code
	switch {
	case cancelled || code == 124 || code >= 128 || code < 0:
		return e.unknown(ctx, r, "checking", "check interrupted; completion is unconfirmed")
	case checkErr != nil:
		return e.finish(ctx, r, "paused", checkErr.Error())
	case code == 0:
		return e.transition(r, "checked", false)
	case slices.Contains(p.RedExits, code):
		return e.finish(ctx, r, "red", fmt.Sprintf("full check failed (exit=%d)", code))
	default:
		return e.finish(ctx, r, "paused", fmt.Sprintf("full check did not complete successfully (exit=%d)", code))
	}
}

func (e *Executor) verifyCheck(ctx context.Context, r *store.LandRequest, p Profile, stage string) error {
	action, done, err := e.actionContext(ctx, *r)
	if err != nil {
		return err
	}
	code, err := e.check(action, *r, p, p.VerifyArgv, false)
	done()
	if crash := e.after(stage); crash != nil {
		return crash
	}
	r.Verify = &code
	if err != nil || code != 0 {
		return e.finish(ctx, r, "paused", fmt.Sprintf("check receipt did not verify (exit=%d)", code))
	}
	if stage == "verify" {
		return e.transition(r, "verified", false)
	}
	return nil
}

func (e *Executor) evidenceFailure(ctx context.Context, r *store.LandRequest, err error) error {
	var pending EvidencePending
	if errors.As(err, &pending) {
		r.JudgeID, r.Reason, r.Resume = pending.JudgeID, pending.Error(), "accepting"
		if r.PR != 0 {
			r.Resume = "preflight"
		}
		return e.transition(r, "awaiting_evidence", false)
	}
	var unavailable EvidenceUnavailable
	if errors.As(err, &unavailable) {
		r.Resume = r.State
	}
	return e.finish(ctx, r, "blocked", err.Error())
}

func (e *Executor) authorize(ctx context.Context, r *store.LandRequest, req Request, p Profile) error {
	if e.Authorize == nil {
		return errors.New("release policy unavailable")
	}
	warning, err := e.Authorize(ctx, req, p, r.Head, e.objects(*r).dir, r.JudgeRetry)
	r.Warning = warning
	return err
}

func (e *Executor) checkBase(ctx context.Context, r *store.LandRequest, p Profile) (bool, error) {
	base, err := e.currentBase(ctx, p)
	if err != nil || base == "" {
		return false, e.finish(ctx, r, "paused", "cannot read target from pinned fetch URL")
	}
	if base != r.Base {
		return false, e.rebuild(ctx, r)
	}
	return true, nil
}

func (e *Executor) publish(ctx context.Context, r *store.LandRequest, req Request, p Profile, gh github) error {
	if err := e.source(ctx, req, p); err != nil {
		return e.finish(ctx, r, "blocked", err.Error())
	}
	if ok, err := e.checkBase(ctx, r, p); !ok {
		return err
	}
	if e.Review == nil {
		return e.finish(ctx, r, "blocked", "review policy unavailable")
	}
	if err := e.Review(ctx, req, p, e.objects(*r).dir); err != nil {
		return e.finish(ctx, r, "blocked", err.Error())
	}
	if req.Merge {
		if err := gh.identity(ctx, p); err != nil {
			return e.finish(ctx, r, "blocked_identity", err.Error())
		}
		if !gh.freshBaseRequired(ctx, p) {
			return e.finish(ctx, r, "blocked_base_race", "server freshness rule or single_writer is required")
		}
	}
	if err := gh.verifyRepo(ctx, p); err != nil {
		return e.finish(ctx, r, "blocked", err.Error())
	}
	if r.State == "accepted" && r.PushIndex < len(p.PushURLs) {
		return e.transition(r, "pushing", true)
	}
	pr, err := gh.readPR(ctx, *r, p)
	if err != nil {
		return e.finish(ctx, r, "blocked", err.Error())
	}
	if pr.Number != 0 {
		return e.recordPR(ctx, r, pr)
	}
	if err := e.transition(r, "creating_pr", true); err != nil {
		return err
	}
	action, done, err := e.actionContext(ctx, *r)
	if err != nil {
		return err
	}
	pr, err = gh.createPR(action, *r, p)
	done()
	if crash := e.after("create_pr"); crash != nil {
		return crash
	}
	if err != nil {
		pr, err = gh.readPR(ctx, *r, p)
		if err != nil || pr.Number == 0 {
			return e.unknown(ctx, r, "creating_pr", "PR creation outcome unknown; retry reads the provider")
		}
	}
	return e.recordPR(ctx, r, pr)
}

func (e *Executor) advancePush(ctx context.Context, r *store.LandRequest, req Request, recovery Profile) error {
	if r.PushIndex < 0 || r.PushIndex >= len(recovery.PushURLs) {
		return errors.New("land: invalid push cursor")
	}
	g, clean, err := openBare(ctx, e.StateDir)
	if err != nil {
		return err
	}
	remote, err := g.remoteRef(ctx, recovery.PushURLs[r.PushIndex], "refs/heads/"+r.Ref)
	clean()
	if err != nil {
		return e.unknown(ctx, r, "pushing", err.Error())
	}
	switch {
	case remote == r.Head:
		// The attempted push is confirmed by its exact remote ref.
	case remote != "":
		return e.finish(ctx, r, "blocked", "landing ref contains an unexpected commit")
	case r.Stop:
		return e.finish(ctx, r, "stopped", "stopped before the landing ref was published")
	default:
		p, err := e.activeProfile(*r, req)
		if err != nil {
			return e.unknown(ctx, r, "pushing", "profile changed while a push was outstanding")
		}
		if err := e.source(ctx, req, p); err != nil {
			return e.finish(ctx, r, "blocked", err.Error())
		}
		if ok, err := e.checkBase(ctx, r, p); !ok {
			return err
		}
		action, done, err := e.actionContext(ctx, *r)
		if err != nil {
			return err
		}
		ok, err := e.push(action, *r, p)
		done()
		if crash := e.after("push"); crash != nil {
			return crash
		}
		if err != nil {
			return e.unknown(ctx, r, "pushing", err.Error())
		}
		if !ok {
			return e.finish(ctx, r, "blocked", "landing ref changed before publication")
		}
		r.OwnedPushes = append(r.OwnedPushes, r.PushIndex)
	}
	r.PushIndex++
	next := "accepted"
	if r.PushIndex == len(recovery.PushURLs) {
		next = "pushed"
	}
	return e.transition(r, next, false)
}

func (e *Executor) preflight(ctx context.Context, r *store.LandRequest, req Request, p Profile, gh github) error {
	if r.State != "preflight" {
		if err := e.transition(r, "preflight", true); err != nil {
			return err
		}
	}
	pr, err := e.preflightPR(ctx, r, p, gh)
	if err != nil || r.State != "preflight" {
		return err
	}
	if err := e.source(ctx, req, p); err != nil {
		return e.finish(ctx, r, "blocked", err.Error())
	}
	if ok, err := e.checkBase(ctx, r, p); !ok {
		return err
	}
	if pr.Base.SHA != r.Base {
		return e.finish(ctx, r, "paused", "PR base differs from the pinned target")
	}
	if ok, err := e.currentIntegration(ctx, *r, p); err != nil || !ok {
		return e.finish(ctx, r, "blocked", "published integration ref no longer matches the checked head")
	}
	if err := gh.verifyRepo(ctx, p); err != nil {
		return e.finish(ctx, r, "blocked", err.Error())
	}

	if err := e.verifyCheck(ctx, r, p, "premerge_verify"); err != nil || r.State != "preflight" {
		return err
	}

	if _, err := e.activeProfile(*r, req); err != nil {
		return e.finish(ctx, r, "blocked", err.Error())
	}
	if err := e.source(ctx, req, p); err != nil {
		return e.finish(ctx, r, "blocked", err.Error())
	}
	pr, err = e.preflightPR(ctx, r, p, gh)
	if err != nil || r.State != "preflight" {
		return err
	}
	if req.Merge {
		if !gh.freshBaseRequired(ctx, p) {
			return e.finish(ctx, r, "blocked_base_race", "server freshness rule or single_writer is required")
		}
		if err := gh.identity(ctx, p); err != nil {
			return e.finish(ctx, r, "blocked_identity", err.Error())
		}
		actor, err := gh.account(ctx)
		if err != nil {
			return e.finish(ctx, r, "paused", "cannot establish authenticated merge actor: "+err.Error())
		}
		if p.Public && actor.ID != p.PublicIdentity.AccountID {
			return e.finish(ctx, r, "blocked_identity", "authenticated account differs from public_identity.account_id")
		}
		r.MergeActor, r.MergeExit = actor.ID, nil
	}

	if ok, err := e.checkBase(ctx, r, p); !ok {
		return err
	}
	if pr.Base.SHA != r.Base {
		return e.finish(ctx, r, "paused", "PR base differs from the pinned target")
	}

	if e.Review == nil {
		return e.finish(ctx, r, "blocked", "review policy unavailable")
	}
	if err := e.Review(ctx, req, p, e.objects(*r).dir); err != nil {
		return e.finish(ctx, r, "blocked", err.Error())
	}
	policyErr := e.authorize(ctx, r, req, p)
	if err := e.after("preflight_authorize"); err != nil {
		return err
	}
	if policyErr != nil {
		return e.evidenceFailure(ctx, r, policyErr)
	}
	if err := e.after("preflight"); err != nil {
		return err
	}
	if !req.Merge {
		return e.finish(ctx, r, "ready", "")
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if p.SingleWriter {
		if err := e.resolveOtherMerges(ctx, *r); err != nil {
			r.Resume = "preflight"
			return e.finish(ctx, r, "paused", err.Error())
		}
		if ok, err := e.checkBase(ctx, r, p); !ok {
			return err
		}
	}
	if err := e.transition(r, "merge_ready", true); err != nil {
		return err
	}

	r.MergePending = true
	if err := e.transition(r, "merging", true); err != nil {
		return err
	}
	action, done, err := e.actionContext(ctx, *r)
	if err != nil {
		return err
	}
	code := gh.merge(action, *r)
	done()
	if err := e.after("merge"); err != nil {
		return err
	}
	r.MergeExit = &code
	if err := e.transition(r, "reconciling", false); err != nil {
		return err
	}
	return e.reconcile(ctx, r, p, gh, false)
}

// A stopped submission releases the queue. Before relying on single-writer
// mode again, establish its provider outcome and then re-read the target.
func (e *Executor) resolveOtherMerges(ctx context.Context, r store.LandRequest) error {
	prior, err := e.Store.LandUnresolvedMerges(r)
	if err != nil {
		return err
	}
	for _, old := range prior {
		var spec specification
		if err := json.Unmarshal(old.Spec, &spec); err != nil {
			return err
		}
		p := Profile{ProviderRepo: spec.Binding.ProviderRepo, RepoID: old.RepoID, Target: old.Target}
		pr, err := e.provider(p.ProviderRepo).readPR(ctx, old, p)
		if err != nil || pr.Number == 0 || (pr.State != "open" && pr.State != "closed") {
			return fmt.Errorf("cannot establish the outcome of prior merge %s; review the recorded PR before retrying", old.ID)
		}
		if pr.Merged || pr.MergedAt != nil {
			sha := confirmedMergeSHA(pr)
			if sha == "" {
				continue
			}
			old.Merged, old.Resume, old.MergePending = sha, "", false
			if err := e.finish(ctx, &old, "merged_unverified", "merge observed during a later landing; not verified here"); err != nil {
				return err
			}
			continue
		}
		old.MergePending = false
		if old.State == "stopped" {
			old.Resume = ""
		}
		if err := e.Store.LandSave(ctx, &old, old.State, "", false, false, e.now()); err != nil {
			return err
		}
	}
	return nil
}

func (e *Executor) preflightPR(ctx context.Context, r *store.LandRequest, p Profile, gh github) (pullRequest, error) {
	pr, err := gh.readPR(ctx, *r, p)
	if err != nil {
		r.Resume = "preflight"
		return pr, e.finish(ctx, r, "paused", err.Error())
	}
	if pr.Merged || pr.MergedAt != nil {
		return pr, e.landedElsewhere(ctx, r, pr)
	}
	if pr.State != "open" || !validTitle(pr.Title) || pr.Title != r.Title {
		return pr, e.finish(ctx, r, "blocked", "PR is closed or its reviewed title changed")
	}
	return pr, nil
}

func (e *Executor) reconcile(ctx context.Context, r *store.LandRequest, p Profile, gh github, resume bool) error {
	var open bool
	for n := 0; n < 3 && ctx.Err() == nil; n++ {
		pr, err := gh.readPR(ctx, *r, p)
		open = err == nil && pr.State == "open" && !pr.Merged && pr.MergedAt == nil
		if err == nil && (pr.Merged || pr.MergedAt != nil) {
			return e.observeMerge(ctx, r, p, pr)
		}
		if err == nil && pr.State == "closed" {
			r.MergePending = false
			return e.finish(ctx, r, "blocked", "landing PR was closed without merging")
		}
		if n < 2 {
			timer := time.NewTimer(time.Duration(n+1) * 200 * time.Millisecond)
			select {
			case <-ctx.Done():
				timer.Stop()
			case <-timer.C:
			}
		}
	}
	if resume && open && ctx.Err() == nil {
		r.MergePending = false
		return e.transition(r, "pr_open", true)
	}
	return e.unknown(ctx, r, "reconciling", "merge outcome unknown; retry reconciles the recorded PR")
}
