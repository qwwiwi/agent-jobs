package land

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/qwwiwi/agent-jobs/internal/store"
	"golang.org/x/sys/unix"
)

type Request struct {
	Repo    string   `json:"repo"`
	Branch  string   `json:"branch"`
	Head    string   `json:"head"`
	Title   string   `json:"title,omitempty"`
	Key     string   `json:"-"`
	Row     int      `json:"row,omitempty"`
	Reviews []string `json:"reviews"`
	Merge   bool     `json:"merge"`
	Session string   `json:"-"`
	Cwd     string   `json:"-"`
}

// Only the fields needed to identify an in-flight PR and verify a possibly
// completed merge survive a profile edit. They never authorize a new mutation.
type binding struct {
	ProviderRepo string          `json:"provider_repo"`
	FetchURL     string          `json:"fetch_url"`
	PushURLs     []string        `json:"push_urls"`
	Public       bool            `json:"public"`
	Identity     *PublicIdentity `json:"public_identity,omitempty"`
}

type specification struct {
	Request
	Binding binding `json:"binding"`
}

type CheckRun struct {
	Worktree, Head, Repo string
	Argv                 []string
	Env                  []string
	Timeout              time.Duration
}

type Executor struct {
	Store           *store.Store
	StateDir, Agent string
	LockDir         string
	GH              string
	Now             func() time.Time
	Review          func(context.Context, Request, Profile, string) error
	Authorize       func(context.Context, Request, Profile, string, string, string) (string, error)
	Run             func(context.Context, CheckRun) int
	Redact          func(string) string
	AfterAction     func(string) error
}

var (
	ErrBusy            = errors.New("land: target executor is busy")
	ErrEvidencePending = errors.New("release evidence pending")
)

// EvidencePending lets the daemon wait for a gate job without waking the session
// or losing the check and attempt that were already approved for evaluation.
type EvidencePending struct{ JudgeID string }

type EvidenceUnavailable struct{ Reason string }

func (p EvidenceUnavailable) Error() string { return p.Reason }

func (p EvidencePending) Error() string { return "waiting for integration judge " + p.JudgeID }
func (p EvidencePending) Unwrap() error { return ErrEvidencePending }

func (e *Executor) now() time.Time {
	if e.Now != nil {
		return e.Now()
	}
	return time.Now()
}

func (e *Executor) provider(name string) github {
	bin := e.GH
	if bin == "" {
		bin = "gh"
	}
	env := append(addEnv(cleanEnv(), "HOME", "XDG_CONFIG_HOME", "GH_CONFIG_DIR", "GH_TOKEN", "GITHUB_TOKEN"),
		"GH_PROMPT_DISABLED=1", "GH_NO_UPDATE_NOTIFIER=1", "GH_NO_EXTENSION_UPDATE_NOTIFIER=1", "GH_HOST=github.com")
	return github{dir: e.StateDir, gh: bin, repo: name, env: env,
		pinnedAccount: os.Getenv("GH_TOKEN") != "" || os.Getenv("GITHUB_TOKEN") != ""}
}

func (e *Executor) Enqueue(ctx context.Context, req Request, dry bool) (store.LandRequest, error) {
	var r store.LandRequest
	if req.Repo == "" || !safeText(req.Key) || len(req.Key) > 160 || req.Row < 0 {
		return r, errors.New("land: --repo and a nonempty --key are required, and --row must be positive if given")
	}
	if !validTitle(req.Title) || (e.Redact != nil && e.Redact(req.Title) != req.Title) {
		return r, errors.New("land: --title or --job must provide a publishable English title")
	}
	repo, err := checkoutRoot(ctx, req.Repo)
	if err != nil {
		return r, err
	}
	req.Repo = repo
	req.Reviews = slices.Compact(slices.Sorted(slices.Values(req.Reviews)))
	for _, id := range req.Reviews {
		if !simple.MatchString(id) {
			return r, errors.New("land: invalid review id")
		}
	}
	p, fingerprint, err := e.profile(repo)
	if err != nil {
		return r, err
	}
	spec := specification{Request: req, Binding: binding{ProviderRepo: p.ProviderRepo, FetchURL: p.FetchURL, PushURLs: p.PushURLs, Public: p.Public, Identity: p.PublicIdentity}}
	raw, err := json.Marshal(spec)
	if err != nil {
		return r, err
	}
	if !dry {
		existing, err := e.Store.LandByKey(e.Agent, p.RepoID, p.Target, req.Key)
		if err == nil {
			return sameRequest(existing, req)
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return r, err
		}
	}
	if err := verifyBranch(ctx, req, p); err != nil {
		return r, err
	}
	if err := verifyDestinations(ctx, req, p); err != nil {
		return r, err
	}
	r = store.LandRequest{Agent: e.Agent, RepoID: p.RepoID, Target: p.Target, Key: req.Key, Spec: raw,
		Profile: fingerprint, Session: req.Session, Cwd: req.Cwd, State: "queued", LandAttempt: store.LandAttempt{Number: 1}}
	if dry {
		r.State = "dry_run"
		return r, nil
	}
	var id [16]byte
	if _, err := rand.Read(id[:]); err != nil {
		return r, err
	}
	r.ID = hex.EncodeToString(id[:])
	landed, err := e.Store.LandPut(r)
	if err != nil {
		return r, err
	}
	return sameRequest(landed, req)
}

func sameRequest(r store.LandRequest, req Request) (store.LandRequest, error) {
	var spec specification
	if err := json.Unmarshal(r.Spec, &spec); err != nil {
		return r, err
	}
	want, _ := json.Marshal(req)
	have, _ := json.Marshal(spec.Request)
	if !bytes.Equal(have, want) {
		return store.LandRequest{}, errors.New("land: key_conflict")
	}
	return r, nil
}

func (e *Executor) lock(r store.LandRequest) (func(), error) {
	dir := e.LockDir
	if dir == "" {
		dir = filepath.Join(e.StateDir, "land-locks")
	}
	if err := os.MkdirAll(dir, 0700); err != nil {
		return nil, err
	}
	key := sha256.Sum256(fmt.Appendf(nil, "%d/%s", r.RepoID, r.Target))
	f, err := os.OpenFile(filepath.Join(dir, hex.EncodeToString(key[:])+".lock"), os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		return nil, err
	}
	if err := unix.Flock(int(f.Fd()), unix.LOCK_EX|unix.LOCK_NB); err != nil {
		f.Close()
		if errors.Is(err, unix.EWOULDBLOCK) || errors.Is(err, unix.EAGAIN) {
			return nil, ErrBusy
		}
		return nil, err
	}
	return func() { _ = f.Close() }, nil
}

func (e *Executor) Stop(id string) error {
	r, err := e.Store.LandGet(e.Agent, id)
	if err != nil || finalLanding(r.State) {
		return err
	}
	if err := e.Store.LandStop(e.Agent, id); err != nil {
		latest, readErr := e.Store.LandGet(e.Agent, id)
		if readErr == nil && finalLanding(latest.State) {
			return nil
		}
		return err
	}
	unlock, err := e.lock(r)
	if errors.Is(err, ErrBusy) {
		return nil
	}
	if err != nil {
		return err
	}
	defer unlock()
	return e.finishStop(id)
}

func finalLanding(state string) bool {
	return state == "done" || state == "ready" || state == "merged_unverified" || state == "stopped"
}

func (e *Executor) finishStop(id string) error {
	r, err := e.Store.LandGet(e.Agent, id)
	if err != nil || !r.Stop || finalLanding(r.State) {
		return err
	}
	reason := "stop requested"
	if r.Ref != "" {
		reason += "; remote branch " + r.Ref + " and a PR may remain"
	}
	switch r.State {
	case "pushing", "creating_pr", "merging", "reconciling":
		r.Resume = r.State
	case "recording":
		return e.finish(context.Background(), &r, "done", "")
	}
	if r.Resume == "merging" || r.Resume == "reconciling" {
		r.MergePending = true
	}
	if r.MergePending {
		reason += "; a submitted merge may have reached the target"
	}
	if r.State == "checking" || r.Resume == "checking" {
		reason += "; the check outcome may be unknown"
	}
	return e.finish(context.Background(), &r, "stopped", reason)
}

func (e *Executor) Retry(id string) (store.LandRequest, error) {
	r, err := e.Store.LandGet(e.Agent, id)
	if err != nil || r.State == "merged_unverified" || r.State == "done" || r.State == "ready" {
		return r, err
	}
	unlock, err := e.lock(r)
	if err != nil {
		return r, err
	}
	defer unlock()
	r, err = e.Store.LandGet(e.Agent, id)
	if err != nil {
		return r, err
	}
	if r.CleanupPending {
		if err := e.cleanFinishedAttempt(&r); err != nil {
			return r, err
		}
	}
	next := "queued"
	switch r.State {
	case "done", "ready", "merged_unverified":
		return r, nil
	case "paused_unknown":
		next = r.Resume
		if next != "checking" && next != "creating_pr" && next != "reconciling" && next != "pushing" {
			return r, errors.New("land: invalid recovery cursor")
		}
		r.Resume = ""
	case "stopped", "red", "blocked", "blocked_base_race", "blocked_identity", "paused":
		if (r.State == "paused" || r.State == "blocked") && (r.Resume == "accepting" || r.Resume == "preflight") {
			if r.State == "blocked" {
				r.JudgeRetry = r.ID + "-" + strconv.Itoa(r.Revision+1)
			}
		} else {
			r.Resume = "rebuilding"
			r.BaseMoved = 0
		}
	default:
		return r, errors.New("land: request is not retryable")
	}
	r.Reason = ""
	err = e.Store.LandSave(context.Background(), &r, next, "", false, true, e.now())
	return r, err
}

func (e *Executor) transition(r *store.LandRequest, next string, requireRunning bool) error {
	return e.Store.LandSave(context.Background(), r, next, "", requireRunning, false, e.now())
}

func (e *Executor) finish(ctx context.Context, r *store.LandRequest, state, reason string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if e.Redact != nil {
		reason = e.Redact(reason)
	}
	r.Reason = reason
	line := fmt.Sprintf("[jobs:land] %s %s", r.ID, state)
	var spec specification
	if err := json.Unmarshal(r.Spec, &spec); err == nil && spec.Row > 0 {
		line += fmt.Sprintf(" · row %d", spec.Row)
	}
	if reason != "" {
		line += " · " + reason
	}
	if r.Warning != "" {
		line += " · " + r.Warning
	}
	if r.URL != "" {
		line += " · " + r.URL
	}
	if r.Merged != "" {
		line += " · " + r.Merged
	}
	resumable := state == "paused_unknown" ||
		((state == "paused" || state == "blocked") && (r.Resume == "accepting" || r.Resume == "preflight"))
	r.CleanupPending = !resumable
	if err := e.Store.LandSave(ctx, r, state, line, !finalLanding(state), false, e.now()); err != nil {
		return err
	}
	if r.CleanupPending {
		if err := e.after("finish_saved"); err != nil {
			return err
		}
		return e.cleanFinishedAttempt(r)
	}
	return nil
}

func (e *Executor) cleanFinishedAttempt(r *store.LandRequest) error {
	if err := e.removeAttempt(*r); err != nil {
		return err
	}
	return e.Store.LandCleanupDone(r)
}

func (e *Executor) unknown(ctx context.Context, r *store.LandRequest, resume, reason string) error {
	r.Resume = resume
	return e.finish(ctx, r, "paused_unknown", reason)
}

func (e *Executor) after(stage string) error {
	if e.AfterAction != nil {
		return e.AfterAction(stage)
	}
	return nil
}

// actionContext cancels an active command after a durable stop. Its caller has
// already saved the intention and still reconciles an interrupted mutation.
func (e *Executor) actionContext(ctx context.Context, r store.LandRequest) (context.Context, func(), error) {
	if err := ctx.Err(); err != nil {
		return ctx, func() {}, err
	}
	current, err := e.Store.LandGet(e.Agent, r.ID)
	if err != nil {
		return ctx, func() {}, err
	}
	if current.Stop {
		return ctx, func() {}, errors.New("stop requested")
	}
	ctx, cancel := context.WithCancel(ctx)
	done := make(chan struct{})
	go func() {
		defer close(done)
		ticker := time.NewTicker(100 * time.Millisecond)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				current, err := e.Store.LandGet(e.Agent, r.ID)
				if err != nil || current.Stop {
					cancel()
					return
				}
			}
		}
	}()
	return ctx, func() { cancel(); <-done }, nil
}

func (e *Executor) activeProfile(r store.LandRequest, req Request) (Profile, error) {
	p, hash, err := e.profile(req.Repo)
	if err != nil {
		return p, err
	}
	if hash != r.Profile || p.RepoID != r.RepoID || p.Target != r.Target {
		return p, errors.New("landing profile changed after enqueue; use a new key after reviewing the new profile")
	}
	return p, nil
}

func (e *Executor) source(ctx context.Context, req Request, p Profile) error {
	if err := verifyBranch(ctx, req, p); err != nil {
		return err
	}
	return verifyDestinations(ctx, req, p)
}

func (e *Executor) cacheParent(r store.LandRequest) string {
	return filepath.Join(e.StateDir, "land-work", r.ID, strconv.Itoa(r.Number))
}

func (e *Executor) removeAttempt(r store.LandRequest) error {
	err := os.RemoveAll(e.cacheParent(r))
	// The request directory is empty after its final attempt.
	_ = os.Remove(filepath.Dir(e.cacheParent(r)))
	return err
}

func (e *Executor) objects(r store.LandRequest) git {
	return git{dir: filepath.Join(e.cacheParent(r), r.Objects), frozen: true}
}

func (e *Executor) prepare(ctx context.Context, r *store.LandRequest, req Request, p Profile) error {
	if err := e.source(ctx, req, p); err != nil {
		return err
	}
	parent := e.cacheParent(*r)
	if err := os.MkdirAll(parent, 0700); err != nil {
		return err
	}
	g, remove, err := openBare(ctx, parent)
	if err != nil {
		return err
	}
	keep := false
	defer func() {
		if !keep {
			remove()
		}
	}()
	if err := g.fetch(ctx, p.FetchURL, "refs/heads/"+p.Target, "refs/heads/base"); err != nil {
		return err
	}
	if err := g.fetch(ctx, req.Repo, "refs/heads/"+req.Branch, "refs/heads/reviewed"); err != nil {
		return err
	}
	h, err := g.read(ctx, "rev-parse", "refs/heads/reviewed")
	if err != nil || h != req.Head {
		return errors.New("source branch changed during integration")
	}
	if e.Review == nil {
		return errors.New("review policy unavailable")
	}
	if err := e.Review(ctx, req, p, g.dir); err != nil {
		return err
	}
	base, err := g.read(ctx, "rev-parse", "refs/heads/base")
	if err != nil {
		return err
	}
	head, tree, err := g.integration(ctx, base, req.Head, p.Author)
	if err != nil {
		return err
	}
	if !validTitle(req.Title) || (e.Redact != nil && e.Redact(req.Title) != req.Title) {
		return errors.New("request has no publishable English title; enqueue with --title or --job and a new key")
	}
	if p.Public {
		if err := g.checkPublicCommits(ctx, base, head, p); err != nil {
			return err
		}
	}
	if _, err := g.read(ctx, "update-ref", "refs/heads/integration", head); err != nil {
		return err
	}
	r.Base, r.Head, r.Tree, r.Title, r.Objects = base, head, tree, req.Title, filepath.Base(g.dir)
	r.Ref = "land/" + r.ID + "-" + strconv.Itoa(r.Number)
	keep = true
	return nil
}

func (e *Executor) check(ctx context.Context, r store.LandRequest, p Profile, argv []string, run bool) (int, error) {
	work, err := os.MkdirTemp(e.StateDir, "land-check-")
	if err != nil {
		return 125, err
	}
	defer os.RemoveAll(work)
	emptyHome := filepath.Join(work, "home")
	if err := os.Mkdir(emptyHome, 0700); err != nil {
		return 125, err
	}
	checkout := filepath.Join(work, "checkout")
	clean := git{dir: work, frozen: true}
	if _, err := clean.read(ctx, "clone", "--no-local", "--no-checkout", "--template=", "--", e.objects(r).dir, checkout); err != nil {
		return 125, err
	}
	clean.dir = checkout
	if _, err := clean.read(ctx, "checkout", "--detach", r.Head); err != nil {
		return 125, err
	}
	runKey := r.ID + "-" + strconv.Itoa(r.Number)
	bind := map[string]string{"{repo}": checkout, "{sha}": r.Head, "{check}": p.Check, "{run_key}": runKey}
	args := slices.Clone(argv)
	for i := 1; i < len(args); i++ {
		if v, ok := bind[args[i]]; ok {
			args[i] = v
		}
	}
	env := append(cleanEnv(), "HOME="+emptyHome, "XDG_CONFIG_HOME="+emptyHome,
		"GIT_CONFIG_GLOBAL="+os.DevNull, "GIT_CONFIG_NOSYSTEM=1", "GIT_NO_REPLACE_OBJECTS=1", "LAND_RUN_KEY="+runKey)
	timeout := time.Duration(p.TimeoutSeconds) * time.Second
	var code int
	if run && e.Run != nil {
		code = e.Run(ctx, CheckRun{Worktree: checkout, Head: r.Head, Repo: p.Repo, Argv: args, Env: env, Timeout: timeout})
	} else {
		ctx, cancel := context.WithTimeout(ctx, timeout)
		defer cancel()
		cmd := exec.CommandContext(ctx, args[0], args[1:]...)
		cmd.Dir, cmd.Env = checkout, env
		cmd.Stdout, cmd.Stderr, cmd.WaitDelay = io.Discard, io.Discard, 2*time.Second
		code = commandExit(ctx, cmd.Run())
	}
	if code == 0 {
		h, err := clean.read(ctx, "rev-parse", "HEAD")
		if err != nil || h != r.Head {
			return 125, errors.New("checker changed the asserted integration head")
		}
	}
	return code, nil
}

func (e *Executor) currentBase(ctx context.Context, p Profile) (string, error) {
	g, clean, err := openBare(ctx, e.StateDir)
	if err != nil {
		return "", err
	}
	defer clean()
	return g.remoteRef(ctx, p.FetchURL, "refs/heads/"+p.Target)
}

func (e *Executor) currentIntegration(ctx context.Context, r store.LandRequest, p Profile) (bool, error) {
	g, clean, err := openBare(ctx, e.StateDir)
	if err != nil {
		return false, err
	}
	defer clean()
	for _, dest := range p.PushURLs {
		sha, err := g.remoteRef(ctx, dest, "refs/heads/"+r.Ref)
		if err != nil {
			return false, err
		}
		if sha != r.Head {
			return false, nil
		}
	}
	return true, nil
}

func (e *Executor) push(ctx context.Context, r store.LandRequest, p Profile) (bool, error) {
	g, clean, err := openBare(ctx, e.StateDir)
	if err != nil {
		return false, err
	}
	defer clean()
	ref := "refs/heads/" + r.Ref
	dst := p.PushURLs[r.PushIndex]
	h, err := g.remoteRef(ctx, dst, ref)
	if err != nil {
		return false, err
	}
	if h != "" {
		return false, nil
	}
	if err := g.fetch(ctx, e.objects(r).dir, "refs/heads/integration", "refs/heads/integration"); err != nil {
		return false, err
	}
	if h, err = g.read(ctx, "rev-parse", "refs/heads/integration"); err != nil || h != r.Head {
		return false, errors.New("prepared objects no longer contain the pinned integration")
	}
	if err := g.changeLandingRef(ctx, dst, ref, "", r.Head); err != nil {
		return false, err
	}
	return true, nil
}

func (e *Executor) rebuild(ctx context.Context, r *store.LandRequest) error {
	if r.BaseMoved >= 3 {
		return e.finish(ctx, r, "paused", "target moved repeatedly during landing")
	}
	r.BaseMoved++
	return e.transition(r, "rebuilding", true)
}

func (e *Executor) replaceAttempt(ctx context.Context, r *store.LandRequest, p Profile, gh github) error {
	if err := e.retireRemote(ctx, r, p, gh); err != nil || r.State != "rebuilding" {
		return err
	}
	if err := e.removeAttempt(*r); err != nil {
		return err
	}
	r.LandAttempt = store.LandAttempt{Number: r.Number + 1, BaseMoved: r.BaseMoved}
	return e.transition(r, "queued", true)
}

func (e *Executor) retireRemote(ctx context.Context, r *store.LandRequest, p Profile, gh github) error {
	if r.Ref == "" {
		return nil
	}
	if r.Ref != "land/"+r.ID+"-"+strconv.Itoa(r.Number) || !fullSHA.MatchString(r.Head) {
		return errors.New("land: invalid attempt ref or SHA for cleanup")
	}
	action, done, err := e.actionContext(ctx, *r)
	if err != nil {
		return err
	}
	defer done()
	if r.PushIndex >= len(p.PushURLs) || r.PR != 0 {
		pr, err := gh.readPR(action, *r, p)
		if err != nil {
			return e.finish(ctx, r, "paused", "cannot establish previous PR state: "+err.Error())
		}
		if pr.Merged || pr.MergedAt != nil {
			r.PR, r.PRID, r.URL = pr.Number, pr.ID, pr.URL
			if r.MergeActor == 0 {
				return e.landedElsewhere(ctx, r, pr)
			}
			return e.observeMerge(ctx, r, p, pr)
		}
		if pr.Number != 0 && pr.State != "open" && pr.State != "closed" {
			return e.finish(ctx, r, "paused", "cannot establish previous PR state")
		}
		if pr.Number != 0 && r.PRID == 0 {
			r.PR, r.PRID, r.URL = pr.Number, pr.ID, pr.URL
			if err := e.transition(r, "rebuilding", true); err != nil {
				return err
			}
		}
		if pr.State == "open" {
			closed, err := gh.closePR(action, *r, p)
			if err != nil {
				return e.finish(ctx, r, "paused", "cannot confirm previous PR closed: "+err.Error())
			}
			if closed.Merged || closed.MergedAt != nil {
				if r.MergeActor == 0 {
					return e.landedElsewhere(ctx, r, closed)
				}
				return e.observeMerge(ctx, r, p, closed)
			}
			if closed.State != "closed" {
				return e.finish(ctx, r, "paused", "previous PR is still open")
			}
		}
	}
	if len(r.OwnedPushes) == 0 {
		return nil
	}
	g, clean, err := openBare(action, e.StateDir)
	if err != nil {
		return err
	}
	defer clean()
	ref := "refs/heads/" + r.Ref
	for _, index := range r.OwnedPushes {
		if index < 0 || index >= len(p.PushURLs) {
			return errors.New("land: invalid owned push cursor")
		}
		dst := p.PushURLs[index]
		sha, err := g.remoteRef(action, dst, ref)
		if err != nil {
			return e.finish(ctx, r, "paused", "cannot read previous landing branch")
		}
		if sha == r.Head {
			if err := g.changeLandingRef(action, dst, ref, r.Head, ""); err != nil {
				return e.finish(ctx, r, "paused", "previous landing branch could not be deleted at its recorded SHA")
			}
		}
	}
	return nil
}

func (e *Executor) observeMerge(ctx context.Context, r *store.LandRequest, p Profile, pr pullRequest) error {
	if r.MergeActor != 0 && pr.MergedBy.ID != 0 && pr.MergedBy.ID != r.MergeActor {
		return e.landedElsewhere(ctx, r, pr)
	}
	r.Merged, r.Resume, r.MergePending = confirmedMergeSHA(pr), "", false
	if r.MergeActor == 0 || pr.MergedBy.ID == 0 {
		return e.finish(ctx, r, "merged_unverified", "merge attribution unavailable; not verified here")
	}
	if err := e.verifyMerge(ctx, *r, p, pr); err != nil {
		return e.finish(ctx, r, "merged_unverified", err.Error())
	}
	if err := e.after("reconcile"); err != nil {
		return err
	}
	if err := e.transition(r, "recording", false); err != nil {
		return err
	}
	if err := e.after("record"); err != nil {
		return err
	}
	return e.finish(ctx, r, "done", "")
}

func (e *Executor) landedElsewhere(ctx context.Context, r *store.LandRequest, pr pullRequest) error {
	r.PR, r.PRID, r.URL = pr.Number, pr.ID, pr.URL
	r.Merged, r.Resume, r.MergePending = confirmedMergeSHA(pr), "", false
	return e.finish(ctx, r, "merged_unverified", "landed elsewhere; not verified here")
}

func (e *Executor) recordPR(ctx context.Context, r *store.LandRequest, pr pullRequest) error {
	r.PR, r.PRID, r.URL = pr.Number, pr.ID, pr.URL
	if pr.Merged || pr.MergedAt != nil {
		return e.landedElsewhere(ctx, r, pr)
	}
	if pr.State != "open" {
		return e.finish(ctx, r, "blocked", "landing PR was closed")
	}
	return e.transition(r, "pr_open", false)
}

func confirmedMergeSHA(pr pullRequest) string {
	if fullSHA.MatchString(pr.MergedSHA) {
		return pr.MergedSHA
	}
	return ""
}

func (e *Executor) verifyMerge(ctx context.Context, r store.LandRequest, p Profile, pr pullRequest) error {
	if !pr.Merged || pr.MergedAt == nil || pr.State != "closed" || !fullSHA.MatchString(pr.MergedSHA) {
		return errors.New("provider has not confirmed the squash")
	}
	g, clean, err := openBare(ctx, e.StateDir)
	if err != nil {
		return err
	}
	defer clean()
	if err := g.fetch(ctx, p.FetchURL, "refs/heads/"+p.Target, "refs/heads/target"); err != nil {
		return err
	}
	inTarget, err := g.ancestor(ctx, pr.MergedSHA, "refs/heads/target")
	if err != nil || !inTarget {
		return errors.New("reported merge SHA is absent from the pinned target history")
	}
	out, err := g.read(ctx, "show", "-s", "--format=%P%x00%T%x00%s%x00%an%x00%ae%x00%cn%x00%ce", pr.MergedSHA)
	if err != nil {
		return err
	}
	fields := strings.Split(out, "\x00")
	if len(fields) != 7 || fields[0] != r.Base || fields[1] != r.Tree || fields[2] != r.Title {
		return errors.New("squash parent, tree or subject differs from the checked integration")
	}
	if p.Public {
		if p.PublicIdentity == nil || (Identity{fields[3], fields[4]}) != p.PublicIdentity.Author ||
			(Identity{fields[5], fields[6]}) != p.PublicIdentity.Committer {
			return errors.New("actual squash identity differs from the attested identity")
		}
	}
	return nil
}
