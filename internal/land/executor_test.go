package land

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/qwwiwi/agent-jobs/internal/store"
)

var errCrash = errors.New("injected crash")

type fixture struct {
	t                                             *testing.T
	root, repo, remote, mirror, stray, head, base string
	store                                         *store.Store
	e                                             *Executor
	req                                           Request
	profile                                       Profile
}

func newFixture(t *testing.T) *fixture {
	t.Helper()
	root := t.TempDir()
	f := &fixture{t: t, root: root, repo: filepath.Join(root, "work"), remote: filepath.Join(root, "origin.git"),
		mirror: filepath.Join(root, "mirror.git"), stray: filepath.Join(root, "stray.git")}
	f.git(root, "init", "-b", "main", f.repo)
	f.git(f.repo, "config", "user.name", "Release Bot")
	f.git(f.repo, "config", "user.email", "release@example.invalid")
	f.write(filepath.Join(f.repo, "base.txt"), "base\n", 0600)
	f.git(f.repo, "add", ".")
	f.git(f.repo, "commit", "-m", "Set up base")
	f.base = f.git(f.repo, "rev-parse", "HEAD")
	for _, remote := range []string{f.remote, f.mirror, f.stray} {
		f.git(root, "clone", "--bare", f.repo, remote)
	}
	f.git(f.repo, "remote", "add", "origin", f.remote)
	f.git(f.repo, "switch", "-c", "feature")
	f.write(filepath.Join(f.repo, "feature.txt"), "feature\n", 0600)
	f.git(f.repo, "add", ".")
	f.git(f.repo, "commit", "-m", "Add feature")
	f.head = f.git(f.repo, "rev-parse", "HEAD")
	gh, err := os.ReadFile("testdata/gh.py")
	if err != nil {
		t.Fatal(err)
	}
	f.write(filepath.Join(root, "gh"), string(gh), 0700)
	f.write(filepath.Join(root, "check"), "#!/bin/sh\nset -eu\nprintf '%s %s\\n' \"$1\" \"$2\" >> \"$3/checks\"\nif [ -f \"$3/$1-hook\" ]; then \"$3/$1-hook\"; fi\n", 0700)
	f.store, err = store.Open(filepath.Join(root, "jobs.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { f.store.Close() })
	f.req = Request{Repo: f.repo, Branch: "feature", Head: f.head, Title: "Ship the reviewed feature", Key: "row-1", Row: 1, Reviews: []string{"review-1"}, Merge: true, Session: "session"}
	f.profile = Profile{Repo: f.repo, ProviderRepo: "example/project", RepoID: 17, Target: "main", Remote: "origin",
		FetchURL: f.remote, PushURLs: []string{f.remote}, SingleWriter: true, Reviews: 1,
		Check: "full", TimeoutSeconds: 30, RedExits: []int{1}, Author: Identity{Name: "Release Bot", Email: "release@example.invalid"},
		RunArgv:    []string{filepath.Join(root, "check"), "run", "{sha}", root},
		VerifyArgv: []string{filepath.Join(root, "check"), "verify", "{sha}", root}}
	f.saveProfile()
	f.write(filepath.Join(root, "provider.json"), `{"remote":"`+f.remote+`","create":0,"merge":0}`, 0600)
	f.e = &Executor{Store: f.store, StateDir: root, Agent: "test", GH: filepath.Join(root, "gh"),
		Review:    func(_ context.Context, _ Request, _ Profile, _ string) error { return nil },
		Authorize: func(_ context.Context, _ Request, _ Profile, _, _, _ string) (string, error) { return "", nil }}
	return f
}

func (f *fixture) write(path, content string, mode os.FileMode) {
	f.t.Helper()
	if err := os.WriteFile(path, []byte(content), mode); err != nil {
		f.t.Fatal(err)
	}
}

func (f *fixture) saveProfile() {
	f.t.Helper()
	dir := filepath.Join(f.root, "land-profiles")
	if err := os.MkdirAll(dir, 0700); err != nil {
		f.t.Fatal(err)
	}
	raw, err := json.Marshal(f.profile)
	if err != nil {
		f.t.Fatal(err)
	}
	f.write(filepath.Join(dir, "project.json"), string(raw), 0600)
}

func (f *fixture) git(dir string, args ...string) string {
	f.t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	cmd.Env = append(cleanEnv(), "GIT_CONFIG_GLOBAL="+os.DevNull, "GIT_CONFIG_NOSYSTEM=1", "GIT_ALLOW_PROTOCOL=file")
	out, err := cmd.CombinedOutput()
	if err != nil {
		f.t.Fatalf("git %v: %v: %s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

func (f *fixture) enqueue() store.LandRequest {
	f.t.Helper()
	r, err := f.e.Enqueue(context.Background(), f.req, false)
	if err != nil {
		f.t.Fatal(err)
	}
	return r
}

func (f *fixture) advance(id string) store.LandRequest {
	f.t.Helper()
	if err := f.e.Advance(context.Background(), id); err != nil {
		f.t.Fatal(err)
	}
	r, err := f.store.LandGet("test", id)
	if err != nil {
		f.t.Fatal(err)
	}
	return r
}

func (f *fixture) actions() (int, int) {
	f.t.Helper()
	raw, err := os.ReadFile(filepath.Join(f.root, "provider.json"))
	if err != nil {
		f.t.Fatal(err)
	}
	var state struct{ Create, Merge int }
	if err := json.Unmarshal(raw, &state); err != nil {
		f.t.Fatal(err)
	}
	return state.Create, state.Merge
}

func (f *fixture) moveBase(path string) string {
	f.t.Helper()
	f.git(f.repo, "switch", "main")
	f.write(filepath.Join(f.repo, path), "new base\n", 0600)
	f.git(f.repo, "add", ".")
	f.git(f.repo, "commit", "-m", "Update base")
	sha := f.git(f.repo, "rev-parse", "HEAD")
	f.git(f.repo, "push", f.remote, "main")
	f.git(f.repo, "switch", "feature")
	return sha
}

func TestLandSquashAndIdempotency(t *testing.T) {
	f := newFixture(t)
	r := f.enqueue()
	got := f.advance(r.ID)
	if got.State != "done" || got.Merged == "" || f.git(f.remote, "rev-parse", "main") != got.Merged {
		t.Fatalf("landing = %+v", got)
	}
	if got.Title != f.req.Title || f.git(f.remote, "show", "-s", "--format=%s", got.Merged) != f.req.Title {
		t.Fatalf("PR or squash used a different title: %s", got.Title)
	}
	lines, err := f.store.ClaimSessionLines("session", "", "test", "row", time.Now(), time.Minute)
	if err != nil || len(lines) != 1 || !strings.Contains(lines[0].Line, "row 1") {
		t.Fatalf("landing line missing register row: %v %v", lines, err)
	}

	if same := f.enqueue(); same.ID != r.ID {
		t.Fatalf("idempotency returned %q", same.ID)
	}
	f.req.Merge = false
	if _, err := f.e.Enqueue(context.Background(), f.req, false); err == nil || !strings.Contains(err.Error(), "key_conflict") {
		t.Fatalf("conflicting key: %v", err)
	}
	if c, m := f.actions(); c != 1 || m != 1 {
		t.Fatalf("created %d and merged %d", c, m)
	}
	raw, err := os.ReadFile(filepath.Join(f.root, "checks"))
	if err != nil || strings.Count(string(raw), "run ") != 1 {
		t.Fatalf("checks: %s %v", raw, err)
	}
}

func TestLandDryRunAndReady(t *testing.T) {
	f := newFixture(t)
	f.req.Merge = false
	p, err := f.e.Enqueue(context.Background(), f.req, true)
	if err != nil || p.State != "dry_run" {
		t.Fatalf("dry run: %+v %v", p, err)
	}
	if pending, err := f.store.LandPending("test"); err != nil || len(pending) != 0 {
		t.Fatalf("dry run persisted: %v %v", pending, err)
	}
	if _, err := os.Stat(filepath.Join(f.root, "checks")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("dry run ran checks: %v", err)
	}
	if got := f.advance(f.enqueue().ID); got.State != "ready" {
		t.Fatalf("ready = %+v", got)
	}
	if c, m := f.actions(); c != 1 || m != 0 {
		t.Fatalf("created %d and merged %d", c, m)
	}
}

func TestLandBaseAndPolicy(t *testing.T) {
	for _, tc := range []struct {
		name, want string
		change     func(*fixture)
	}{
		{"disjoint", "done", func(f *fixture) { f.moveBase("other.txt") }},
		{"overlap", "paused", func(f *fixture) { f.moveBase("feature.txt") }},
		{"no fresh base guarantee", "blocked_base_race", func(f *fixture) { f.profile.SingleWriter = false; f.saveProfile() }},
		{"unproved public identity", "blocked_identity", func(f *fixture) {
			f.profile.Public = true
			f.profile.AllowedEmails = []string{"release@example.invalid"}
			f.saveProfile()
		}},
		{"wrong review", "blocked", func(f *fixture) {
			f.e.Review = func(context.Context, Request, Profile, string) error { return errors.New("review rejected") }
		}},
		{"checklist refusal", "blocked", func(f *fixture) {
			f.e.Authorize = func(context.Context, Request, Profile, string, string, string) (string, error) {
				return "", errors.New("checklist refused")
			}
		}},
		{"red", "red", func(f *fixture) { f.write(filepath.Join(f.root, "run-hook"), "#!/bin/sh\nexit 1\n", 0700) }},
		{"interrupted", "paused", func(f *fixture) { f.write(filepath.Join(f.root, "run-hook"), "#!/bin/sh\nexit 75\n", 0700) }},
		{"foreign green", "paused", func(f *fixture) { f.write(filepath.Join(f.root, "verify-hook"), "#!/bin/sh\nexit 1\n", 0700) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFixture(t)
			tc.change(f)
			r := f.enqueue()
			if got := f.advance(r.ID); got.State != tc.want {
				t.Fatalf("want %s, got %+v", tc.want, got)
			}
			if tc.want != "done" {
				if _, m := f.actions(); m != 0 {
					t.Fatal("merged despite refusal")
				}
			}
		})
	}
}

func TestLandHeadReviewProfileAndStop(t *testing.T) {
	f := newFixture(t)
	f.req.Head = f.base
	if _, err := f.e.Enqueue(context.Background(), f.req, false); err == nil {
		t.Fatal("accepted wrong head")
	}
	f.req.Head = f.head
	r := f.enqueue()
	f.profile.TimeoutSeconds++
	f.saveProfile()
	if got := f.advance(r.ID); got.State != "blocked" {
		t.Fatalf("changed profile = %+v", got)
	}
	f.req.Key = "stop"
	r = f.enqueue()
	if err := f.e.Stop(r.ID); err != nil {
		t.Fatal(err)
	}
	if got := f.advance(r.ID); got.State != "stopped" {
		t.Fatalf("stop = %+v", got)
	}
	if c, m := f.actions(); c != 0 || m != 0 {
		t.Fatalf("created %d and merged %d", c, m)
	}
}

func TestLandFreezesPushAndFetch(t *testing.T) {
	t.Run("two push destinations and pre-push rewrite", func(t *testing.T) {
		f := newFixture(t)
		for _, remote := range []string{f.remote, f.mirror} {
			f.git(f.repo, "remote", "set-url", "--add", "--push", "origin", remote)
		}
		f.profile.PushURLs = []string{f.remote, f.mirror}
		f.saveProfile()
		f.write(filepath.Join(f.repo, ".git", "hooks", "pre-push"),
			"#!/bin/sh\ngit config --add 'url."+f.stray+".pushInsteadOf' '"+f.mirror+"'\n", 0700)
		if got := f.advance(f.enqueue().ID); got.State != "done" {
			t.Fatalf("landing: %+v", got)
		}
		if got := f.git(f.stray, "for-each-ref", "refs/heads/land/"); got != "" {
			t.Fatalf("unexpected push: %s", got)
		}
		if got := f.git(f.mirror, "for-each-ref", "refs/heads/land/"); got == "" {
			t.Fatal("missing mirror publication")
		}
	})
	t.Run("stale fetch redirect", func(t *testing.T) {
		f := newFixture(t)
		r := f.enqueue()
		f.e.AfterAction = func(stage string) error {
			if stage == "run" {
				f.moveBase("other.txt")
				f.git(f.repo, "remote", "set-url", "origin", f.stray)
			}
			return nil
		}
		if got := f.advance(r.ID); got.State != "blocked" {
			t.Fatalf("redirect: %+v", got)
		}
		if c, m := f.actions(); c != 0 || m != 0 {
			t.Fatalf("created %d and merged %d", c, m)
		}
	})
}

func TestLandRecovery(t *testing.T) {
	for _, stage := range []string{"prepare", "run", "verify", "authorize", "push", "create_pr", "premerge_verify", "preflight_authorize", "preflight", "merge", "reconcile", "record", "finish_saved"} {
		t.Run(stage, func(t *testing.T) {
			f := newFixture(t)
			r := f.enqueue()
			f.e.AfterAction = func(s string) error {
				if s == stage {
					return errCrash
				}
				return nil
			}
			if err := f.e.Advance(context.Background(), r.ID); !errors.Is(err, errCrash) {
				t.Fatalf("crash at %s: %v", stage, err)
			}
			if stage == "finish_saved" {
				pending, err := f.store.LandPending("test")
				if err != nil || len(pending) != 1 || pending[0].State != "done" || !pending[0].CleanupPending {
					t.Fatalf("finished attempt missing restart cleanup: %v, %v", pending, err)
				}
			}
			f.e.AfterAction = nil
			got := f.advance(r.ID)
			want := "done"
			if stage == "run" {
				want = "paused_unknown"
			}
			if got.State != want {
				t.Fatalf("want %s, got %+v", want, got)
			}
			if want == "done" {
				if _, err := os.Stat(f.e.cacheParent(got)); !errors.Is(err, os.ErrNotExist) || got.CleanupPending {
					t.Fatalf("completed attempt still needs cleanup: %v", err)
				}
			}
			raw, err := os.ReadFile(filepath.Join(f.root, "checks"))
			if err != nil || strings.Count(string(raw), "run ") != 1 {
				t.Fatalf("run repeated or lost: %s %v", raw, err)
			}
			c, m := f.actions()
			if (want == "done" && (c != 1 || m != 1)) || (want != "done" && (c != 0 || m != 0)) {
				t.Fatalf("created %d and merged %d", c, m)
			}
		})
	}
}

func (f *fixture) providerState(changes map[string]any) map[string]any {
	f.t.Helper()
	path := filepath.Join(f.root, "provider.json")
	raw, err := os.ReadFile(path)
	if err != nil {
		f.t.Fatal(err)
	}
	var state map[string]any
	if err := json.Unmarshal(raw, &state); err != nil {
		f.t.Fatal(err)
	}
	for key, value := range changes {
		state[key] = value
	}
	if len(changes) != 0 {
		raw, err = json.Marshal(state)
		if err != nil {
			f.t.Fatal(err)
		}
		f.write(path, string(raw), 0600)
	}
	return state
}

func TestLandRetryAfterDefinitiveNoMutation(t *testing.T) {
	for _, step := range []string{"create", "merge"} {
		t.Run(step, func(t *testing.T) {
			f := newFixture(t)
			f.providerState(map[string]any{"unknown_" + step: true})
			r := f.enqueue()
			if got := f.advance(r.ID); got.State != "paused_unknown" {
				t.Fatalf("unknown result = %+v", got)
			}
			f.providerState(map[string]any{"unreadable_pr": true})
			if _, err := f.e.Retry(r.ID); err != nil {
				t.Fatal(err)
			}
			if got := f.advance(r.ID); got.State != "paused_unknown" {
				t.Fatalf("unreadable PR must remain unresolved, got %s", got.State)
			}
			f.providerState(map[string]any{"unknown_" + step: false, "unreadable_pr": false})
			if _, err := f.e.Retry(r.ID); err != nil {
				t.Fatal(err)
			}
			if got := f.advance(r.ID); got.State != "done" || got.Number != 1 {
				t.Fatalf("retry should land the same attempt, got %+v", got)
			}
			wantCreate, wantMerge := 2, 1
			if step == "merge" {
				wantCreate, wantMerge = 1, 2
			}
			if c, m := f.actions(); c != wantCreate || m != wantMerge {
				t.Fatalf("created %d and merged %d", c, m)
			}
		})
	}
}

func TestLandStopReleasesUnknownOutcome(t *testing.T) {
	f := newFixture(t)
	f.providerState(map[string]any{"unknown_create": true})
	r := f.enqueue()
	if got := f.advance(r.ID); got.State != "paused_unknown" {
		t.Fatalf("unknown result = %+v", got)
	}
	f.req.Key = "next"
	next := f.enqueue()
	if got := f.advance(next.ID); got.State != "queued" {
		t.Fatalf("next request bypassed unresolved action: %s", got.State)
	}
	if err := f.e.Stop(r.ID); err != nil {
		t.Fatal(err)
	}
	if got := f.advance(r.ID); got.State != "stopped" || !strings.Contains(got.Reason, "PR") || !strings.Contains(got.Reason, got.Ref) {
		t.Fatalf("stop must report possible remote leftovers, got %+v", got)
	}
	f.providerState(map[string]any{"unknown_create": false})
	if got := f.advance(next.ID); got.State != "done" {
		t.Fatalf("next request stayed blocked: %s", got.State)
	}
}

func TestLandExternalMergeReleasesTarget(t *testing.T) {
	f := newFixture(t)
	r := f.enqueue()
	f.e.AfterAction = func(stage string) error {
		if stage == "create_pr" {
			prs := f.providerState(nil)["prs"].([]any)
			pr := prs[0].(map[string]any)
			pr["state"], pr["merged"], pr["merge_commit_sha"] = "closed", true, f.head
			f.providerState(map[string]any{"prs": prs})
		}
		return nil
	}
	got := f.advance(r.ID)
	if got.State != "merged_unverified" {
		t.Fatalf("externally merged PR = %+v", got)
	}
	f.e.AfterAction = nil
	if err := f.e.Stop(r.ID); err != nil {
		t.Errorf("stop after external merge: %v", err)
	}
	if retried, err := f.e.Retry(r.ID); err != nil || retried.State != "merged_unverified" {
		t.Errorf("retry after external merge: %s, %v", retried.State, err)
	}
	f.req.Key = "next"
	if next := f.advance(f.enqueue().ID); next.State != "done" {
		t.Errorf("next request stayed blocked: %s", next.State)
	}
	if !strings.Contains(got.Reason, "landed elsewhere") || !strings.Contains(got.Reason, "not verified here") {
		t.Errorf("external merge message: %q", got.Reason)
	}
}

func TestLandStopsUnknownMergeWithoutOverlappingSubmissions(t *testing.T) {
	f := newFixture(t)
	f.providerState(map[string]any{"unknown_merge": true})
	first := f.enqueue()
	unknown := f.advance(first.ID)
	if unknown.State != "paused_unknown" || !unknown.MergePending {
		t.Fatalf("first merge was not left unresolved: %+v", unknown)
	}
	if err := f.e.Stop(first.ID); err != nil {
		t.Fatal(err)
	}
	f.providerState(map[string]any{"unknown_merge": false, "unreadable_pr_number": unknown.PR})
	f.req.Key = "next"
	next := f.enqueue()
	got := f.advance(next.ID)
	if got.State != "paused" || !strings.Contains(got.Reason, "prior merge") {
		t.Fatalf("released target did not reach merge preflight safely: %s, %s", got.State, got.Reason)
	}
	if c, m := f.actions(); c != 2 || m != 1 {
		t.Fatalf("expected the next PR and no overlapping merge: %d PRs, %d merges", c, m)
	}
	f.providerState(map[string]any{"unreadable_pr_number": 0})
	if _, err := f.e.Retry(next.ID); err != nil {
		t.Fatal(err)
	}
	if got := f.advance(next.ID); got.State != "done" {
		t.Fatalf("resolved prior submission did not release preflight: %s, %s", got.State, got.Reason)
	}
}

func TestLandRecordsStoppedMergeDuringNextLanding(t *testing.T) {
	for _, tc := range []struct {
		name       string
		missingSHA bool
	}{
		{name: "with merge SHA"},
		{name: "without merge SHA", missingSHA: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFixture(t)
			first := f.enqueue()
			f.e.AfterAction = func(stage string) error {
				if stage == "merge" {
					f.providerState(map[string]any{"unreadable_pr": true})
				}
				return nil
			}
			if got := f.advance(first.ID); got.State != "paused_unknown" || !got.MergePending {
				t.Fatalf("first merge was not left unresolved: %s, pending=%t", got.State, got.MergePending)
			}
			merged := f.git(f.remote, "rev-parse", "main")
			if merged == f.base {
				t.Fatal("first merge did not reach the target")
			}
			if err := f.e.Stop(first.ID); err != nil {
				t.Fatal(err)
			}
			stopped, err := f.store.LandGet("test", first.ID)
			if err != nil || stopped.State != "stopped" || !stopped.MergePending || stopped.Resume != "reconciling" {
				t.Fatalf("stop lost the unresolved merge: %s, pending=%t, resume=%q, err=%v", stopped.State, stopped.MergePending, stopped.Resume, err)
			}
			f.e.AfterAction = nil
			prs := f.providerState(nil)["prs"].([]any)
			if tc.missingSHA {
				delete(prs[0].(map[string]any), "merge_commit_sha")
			}
			f.providerState(map[string]any{"unreadable_pr": false, "prs": prs})

			f.git(f.repo, "switch", "-c", "next", f.base)
			f.write(filepath.Join(f.repo, "next.txt"), "next feature\n", 0600)
			f.git(f.repo, "add", "next.txt")
			f.git(f.repo, "commit", "-m", "Add next feature")
			f.req.Branch, f.req.Key, f.req.Row = "next", "row-2", 2
			f.req.Head = f.git(f.repo, "rev-parse", "HEAD")
			next := f.enqueue()
			if got := f.advance(next.ID); got.State != "done" {
				t.Fatalf("next landing = %s, %s", got.State, got.Reason)
			}
			got, err := f.store.LandGet("test", first.ID)
			if err != nil {
				t.Fatal(err)
			}
			wantNotices := 1
			if tc.missingSHA {
				wantNotices = 0
				if got.Revision != stopped.Revision || !got.MergePending || got.Resume != stopped.Resume || got.Merged != "" {
					t.Errorf("unreadable SHA changed stopped request: revision=%d (was %d), pending=%t, resume=%q, SHA=%q", got.Revision, stopped.Revision, got.MergePending, got.Resume, got.Merged)
				}
			} else if got.State != "merged_unverified" || got.Merged != merged || got.MergePending || got.Resume != "" {
				t.Errorf("first landing = %s, SHA=%q (want %q), pending=%t, resume=%q", got.State, got.Merged, merged, got.MergePending, got.Resume)
			}
			if err := f.e.resolveOtherMerges(context.Background(), next); err != nil {
				t.Fatal(err)
			}
			lines, err := f.store.ClaimSessionLines("session", "", "test", "claim", time.Now(), time.Minute)
			if err != nil {
				t.Fatal(err)
			}
			notices := 0
			for _, line := range lines {
				if strings.HasPrefix(line.Line, "[jobs:land] "+first.ID+" merged_unverified") {
					notices++
					if !strings.Contains(line.Line, "row 1") || !strings.Contains(line.Line, merged) {
						t.Errorf("first merge notice is missing the row or SHA: %q", line.Line)
					}
				}
			}
			if notices != wantNotices {
				t.Errorf("first merge notices = %d, want %d", notices, wantNotices)
			}
		})
	}
}

func TestLandRebuildsAfterCheckAndAfterPR(t *testing.T) {
	for _, stage := range []string{"run", "create_pr"} {
		t.Run(stage, func(t *testing.T) {
			f := newFixture(t)
			if stage == "create_pr" {
				for _, remote := range []string{f.remote, f.mirror} {
					f.git(f.repo, "remote", "set-url", "--add", "--push", "origin", remote)
				}
				f.profile.PushURLs = []string{f.remote, f.mirror}
				f.saveProfile()
			}
			var oldRef string
			var base string
			f.e.AfterAction = func(at string) error {
				if at == stage && base == "" {
					base = f.moveBase("unrelated.txt")
					if stage == "create_pr" {
						pr := f.providerState(nil)["prs"].([]any)[0].(map[string]any)
						head := pr["head"].(map[string]any)
						oldRef = "refs/heads/" + head["ref"].(string)
						f.git(f.mirror, "update-ref", oldRef, f.base, f.head)
					}
				}
				return nil
			}
			id := f.enqueue().ID
			r := f.advance(id)
			if r.State == "queued" {
				r = f.advance(id)
			}
			if r.State != "done" || r.Base != base || r.Head == f.head || r.Number != 2 {
				t.Fatalf("rebuilt landing = %+v", r)
			}
			raw, err := os.ReadFile(filepath.Join(f.root, "checks"))
			if err != nil || strings.Count(string(raw), "run ") != 2 || !strings.Contains(string(raw), "run "+r.Head) {
				t.Fatalf("checks: %s %v", raw, err)
			}
			if m := f.git(f.remote, "show", "-s", "--format=%P", r.Merged); m != base {
				t.Fatalf("merge parent = %s want %s", m, base)
			}
			if _, err := os.Stat(filepath.Join(f.root, "land-work", id)); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("attempt cache remains: %v", err)
			}
			if stage == "create_pr" {
				pr := f.providerState(nil)["prs"].([]any)[0].(map[string]any)
				if pr["state"] != "closed" {
					t.Fatalf("previous PR is %v", pr["state"])
				}
				if got := f.git(f.remote, "for-each-ref", "--format=%(refname)", oldRef); got != "" {
					t.Fatalf("previous branch remains: %s", got)
				}
				if got := f.git(f.mirror, "rev-parse", oldRef); got != f.base {
					t.Fatalf("changed mirror branch was disturbed: %s", got)
				}
			}
		})
	}
}

func TestLandRefChangeUsesAdvertisedSHA(t *testing.T) {
	f := newFixture(t)
	g, clean, err := openBare(context.Background(), f.root)
	if err != nil {
		t.Fatal(err)
	}
	defer clean()
	ctx := context.Background()
	ref := "refs/heads/land/" + strings.Repeat("a", 32) + "-1"
	f.git(f.repo, "push", f.remote, f.head+":"+ref)
	if err := g.changeLandingRef(ctx, f.remote, ref, f.base, ""); err == nil {
		t.Fatal("deleted a branch with a different old SHA")
	}
	if got := f.git(f.remote, "rev-parse", ref); got != f.head {
		t.Fatalf("guarded deletion changed the branch: %s", got)
	}
	if err := g.changeLandingRef(ctx, f.remote, ref, f.head, ""); err != nil {
		t.Fatalf("guarded deletion of the expected SHA: %v", err)
	}
}

func TestLandDetectsGoPackageOverlap(t *testing.T) {
	f := newFixture(t)
	pkg := filepath.Join(f.repo, "pkg")
	if err := os.Mkdir(pkg, 0700); err != nil {
		t.Fatal(err)
	}
	f.git(f.repo, "switch", "main")
	f.write(filepath.Join(pkg, "package.go"), "package pkg\n", 0600)
	f.git(f.repo, "add", "pkg")
	f.git(f.repo, "commit", "-m", "Establish package")
	f.git(f.repo, "push", f.remote, "main")
	f.git(f.repo, "switch", "feature")
	f.git(f.repo, "merge", "--no-edit", "main")
	f.write(filepath.Join(pkg, "feature.h"), "/* feature */\n", 0600)
	f.git(f.repo, "add", "pkg")
	f.git(f.repo, "commit", "-m", "Update the feature header")
	f.req.Head = f.git(f.repo, "rev-parse", "HEAD")
	f.moveBase("pkg/base.h")

	if got := f.advance(f.enqueue().ID); got.State != "paused" || !strings.Contains(got.Reason, "review the integration") {
		t.Fatalf("same Go package: %s, %s", got.State, got.Reason)
	}
	if c, m := f.actions(); c != 0 || m != 0 {
		t.Fatalf("published overlapping integration: %d PRs, %d merges", c, m)
	}
}

func TestLandFingerprintsAllCheckerFileArguments(t *testing.T) {
	for _, tc := range []struct {
		name, file, arg string
		command         int
	}{
		{"run relative", "work/check-data.txt", "check-data.txt", 0},
		{"verify absolute inside", "work/check-data.txt", "absolute", 1},
		{"status option outside", "check-data.txt", "--file=", 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFixture(t)
			file := filepath.Join(f.root, tc.file)
			f.write(file, "first", 0600)
			arg := tc.arg
			switch arg {
			case "absolute":
				arg = file
			case "--file=":
				arg += file
			}
			switch tc.command {
			case 0:
				f.profile.RunArgv = append(f.profile.RunArgv, arg)
			case 1:
				f.profile.VerifyArgv = append(f.profile.VerifyArgv, arg)
			case 2:
				f.profile.StatusArgv = []string{f.profile.RunArgv[0], "{run_key}", arg}
			}
			f.saveProfile()
			r := f.enqueue()
			f.write(file, "second", 0600)
			if got := f.advance(r.ID); got.State != "blocked" || !strings.Contains(got.Reason, "profile changed") {
				t.Fatalf("changed checker input accepted: %s, %s", got.State, got.Reason)
			}
		})
	}
}

func TestLandGracefulStopResumesCurrentStep(t *testing.T) {
	for _, stage := range []string{"run", "create_pr", "preflight", "merge"} {
		t.Run(stage, func(t *testing.T) {
			f := newFixture(t)
			r := f.enqueue()
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			if stage == "run" {
				f.e.Run = func(ctx context.Context, _ CheckRun) int {
					cancel()
					<-ctx.Done()
					return 143
				}
			} else {
				f.e.AfterAction = func(at string) error {
					if at == stage {
						cancel()
					}
					return nil
				}
			}
			if err := f.e.Advance(ctx, r.ID); !errors.Is(err, context.Canceled) {
				t.Fatalf("graceful stop: %v", err)
			}
			want := map[string]string{"run": "prepared", "create_pr": "pr_open", "preflight": "preflight", "merge": "reconciling"}
			stopped, err := f.store.LandGet("test", r.ID)
			if err != nil || stopped.State != want[stage] {
				t.Fatalf("graceful stop saved %s, want %s: %v", stopped.State, want[stage], err)
			}
			lines, err := f.store.ClaimSessionLines("session", "", "test", "stop", time.Now(), time.Minute)
			if err != nil || len(lines) != 0 {
				t.Fatalf("shutdown emitted terminal notice: %v %v", lines, err)
			}
			f.e.Run, f.e.AfterAction = nil, nil
			if got := f.advance(r.ID); got.State != "done" || got.Number != 1 || got.Head != stopped.Head {
				t.Fatalf("startup did not resume the same attempt: %+v", got)
			}
			if c, m := f.actions(); c != 1 || m != 1 {
				t.Fatalf("startup repeated publication: %d PRs, %d merges", c, m)
			}
		})
	}
}

func TestLandServerRuleAndPublicIdentity(t *testing.T) {
	for _, mode := range []string{"strict server", "public proof", "wrong public actor", "unreadable privacy", "wrong stamped email", "another merge actor"} {
		t.Run(mode, func(t *testing.T) {
			f := newFixture(t)
			switch mode {
			case "strict server":
				f.profile.SingleWriter = false
				f.providerState(map[string]any{"strict": true})
			case "another merge actor":
				f.providerState(map[string]any{"merge_actor": 20})
			default:
				t.Setenv("GH_TOKEN", "offline-fixture")
				addr := "19+release-bot@users.noreply.github.com"
				f.profile.Public = true
				f.profile.AllowedEmails = []string{f.profile.Author.Email}
				f.profile.Author.Email = addr
				f.profile.PublicIdentity = &PublicIdentity{
					AccountID: 19, Author: f.profile.Author, Committer: Identity{Name: "GitHub", Email: "noreply@github.com"},
					ControlRepo: "example/control", ControlPR: 3, ControlSHA: strings.Repeat("a", 40),
				}
				f.providerState(map[string]any{"private": false, "email": addr})
				if mode == "wrong public actor" {
					f.profile.PublicIdentity.AccountID++
				}
				if mode == "unreadable privacy" {
					f.providerState(map[string]any{"unreadable_privacy": true})
				}
				if mode == "wrong stamped email" {
					f.e.AfterAction = func(stage string) error {
						if stage == "preflight" {
							f.providerState(map[string]any{"email": "wrong@example.invalid"})
						}
						return nil
					}
				}
			}
			f.saveProfile()
			r := f.advance(f.enqueue().ID)
			want := "done"
			if mode == "wrong public actor" || mode == "unreadable privacy" {
				want = "blocked_identity"
			}
			if mode == "wrong stamped email" || mode == "another merge actor" {
				want = "merged_unverified"
			}
			if r.State != want {
				t.Fatalf("want %s, got %+v", want, r)
			}
			if mode == "another merge actor" && !strings.Contains(r.Reason, "landed elsewhere") {
				t.Fatalf("external merge did not report attribution: %s", r.Reason)
			}
			if mode == "unreadable privacy" && !strings.Contains(r.Reason, "Keep my email addresses private") {
				t.Fatalf("refusal does not name the GitHub setting: %s", r.Reason)
			}
		})
	}
}

func TestLandStopDuringCheckAndSessionNotice(t *testing.T) {
	f := newFixture(t)
	r := f.enqueue()
	f.e.Run = func(ctx context.Context, _ CheckRun) int {
		if err := f.e.Stop(r.ID); err != nil {
			t.Fatal(err)
		}
		select {
		case <-ctx.Done():
			return 143
		case <-time.After(5 * time.Second):
			t.Error("active check was not cancelled")
			return 1
		}
	}
	got := f.advance(r.ID)
	if got.State != "stopped" || !got.Stop {
		t.Fatalf("interrupted stop = %+v", got)
	}
	if err := f.e.Advance(context.Background(), r.ID); err != nil {
		t.Fatal(err)
	}
	lines, err := f.store.ClaimSessionLines("session", "", "test", "claim", time.Now(), time.Minute)
	if err != nil || len(lines) != 1 || !strings.Contains(lines[0].Line, r.ID) {
		t.Fatalf("session lines = %+v, %v", lines, err)
	}
	if c, m := f.actions(); c != 0 || m != 0 {
		t.Fatalf("created %d and merged %d", c, m)
	}
}

func TestLandDurableAgentStop(t *testing.T) {
	f := newFixture(t)
	r := f.enqueue()
	if err := f.store.LandStopAll("test"); err != nil {
		t.Fatal(err)
	}
	if got := f.advance(r.ID); got.State != "stopped" {
		t.Fatalf("stop all = %+v", got)
	}
	f.req.Key = "next"
	if _, err := f.e.Enqueue(context.Background(), f.req, false); !errors.Is(err, store.ErrLandHalted) {
		t.Fatalf("stopped admission = %v", err)
	}
	if _, err := f.e.Retry(r.ID); err == nil {
		t.Fatal("individual retry cleared the agent-wide stop")
	}
	if err := f.store.LandResumeAll("test"); err != nil {
		t.Fatal(err)
	}
	if stopped, err := f.store.LandGet("test", r.ID); err != nil || stopped.State != "stopped" {
		t.Fatalf("admission resumed a stopped request: %+v %v", stopped, err)
	}
	if got := f.advance(f.enqueue().ID); got.State != "done" {
		t.Fatalf("resumed admission = %+v", got)
	}
}

func TestLandRecoversRunKeyReceipt(t *testing.T) {
	f := newFixture(t)
	f.write(filepath.Join(f.root, "run-hook"), "#!/bin/sh\nset -eu\ntouch '"+f.root+"/'$LAND_RUN_KEY.receipt\n", 0700)
	status := filepath.Join(f.root, "status")
	f.write(status, "#!/bin/sh\nset -eu\ntest -f '"+f.root+"/'$1.receipt\n", 0700)
	f.profile.StatusArgv = []string{status, "{run_key}"}
	f.saveProfile()
	r := f.enqueue()
	f.e.AfterAction = func(stage string) error {
		if stage == "run" {
			return errCrash
		}
		return nil
	}
	if err := f.e.Advance(context.Background(), r.ID); !errors.Is(err, errCrash) {
		t.Fatalf("lost check result: %v", err)
	}
	f.e.AfterAction = nil
	if got := f.advance(r.ID); got.State != "done" {
		t.Fatalf("receipt recovery = %+v", got)
	}
	raw, err := os.ReadFile(filepath.Join(f.root, "checks"))
	if err != nil || strings.Count(string(raw), "run ") != 1 {
		t.Fatalf("receipt recovery repeated the check: %s %v", raw, err)
	}
}

func TestLandWaitsForJudgeThenResumes(t *testing.T) {
	f := newFixture(t)
	judge := &store.Job{ID: "judge-1", Agent: "test", Kind: "judge", Title: "Landing judge",
		Status: store.StatusQueued, Model: "offline", TimeoutMinutes: 1, CreatedAt: time.Now()}
	if err := f.store.Insert(judge); err != nil {
		t.Fatal(err)
	}
	f.e.Authorize = func(ctx context.Context, _ Request, _ Profile, _, _, _ string) (string, error) {
		j, err := f.store.GetContext(ctx, judge.ID)
		if err != nil {
			return "", err
		}
		if j.Status != store.StatusSucceeded {
			return "", EvidencePending{JudgeID: j.ID}
		}
		return "", nil
	}
	r := f.enqueue()
	if got := f.advance(r.ID); got.State != "awaiting_evidence" || got.JudgeID != judge.ID {
		t.Fatalf("waiting landing = %+v", got)
	}
	if pending, err := f.store.LandPending("test"); err != nil || len(pending) != 0 {
		t.Fatalf("waiting request is runnable: %v %v", pending, err)
	}
	if notices, err := f.store.ClaimSessionLines("session", "", "test", "before", time.Now(), time.Minute); err != nil || len(notices) != 0 {
		t.Fatalf("waiting request sent a notice: %v %v", notices, err)
	}
	if err := f.store.Claim(judge.ID, "fixture-claim", time.Now()); err != nil {
		t.Fatal(err)
	}
	if err := f.store.Finish(judge.ID, "fixture-claim", store.StatusSucceeded, 1, 0, 1, "", time.Now()); err != nil {
		t.Fatal(err)
	}
	if pending, err := f.store.LandPending("test"); err != nil || len(pending) != 1 || pending[0].ID != r.ID {
		t.Fatalf("land did not become runnable: %v %v", pending, err)
	}
	if got := f.advance(r.ID); got.State != "done" {
		t.Fatalf("resumed landing = %+v", got)
	}
	if notices, err := f.store.ClaimSessionLines("session", "", "test", "after", time.Now(), time.Minute); err != nil || len(notices) != 1 {
		t.Fatalf("landing notices: %v %v", notices, err)
	}
}
