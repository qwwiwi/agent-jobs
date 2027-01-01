package jobs

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/qwwiwi/agent-jobs/internal/store"
)

const sampleAffectedProfile = `{
  "checks": {
    "neighbour": {"command":["sh","-c","echo neighbour; exit 7"],"timeout_seconds":10},
    "types": {"command":["sh","-c","echo types"],"timeout_seconds":10},
    "policy": {"command":["sh","-c","echo policy"],"timeout_seconds":10},
    "wide": {"command":["sh","-c","echo wide"],"timeout_seconds":10},
    "unavailable": {"command":["no-such-affected-check-command"],"timeout_seconds":10}
  },
  "paths": {"shared/**":["neighbour","types"],"neighbour/**":["neighbour"],"db/schema/**":["policy"],"tracked.txt":["neighbour"],"missing.txt":["unavailable"],"docs/**":[]},
  "default": ["wide"]
}`

func affectedTestRepo(t *testing.T, profile string) (string, string) {
	t.Helper()
	repo := newRepo(t)
	putAffectedFile(t, repo, affectedProfilePath, profile)
	putAffectedFile(t, repo, "shared/a type.go", "old")
	gitT(t, repo, "add", ".")
	gitT(t, repo, "commit", "-qm", "Add check profile")
	return repo, gitT(t, repo, "rev-parse", "HEAD")
}

func putAffectedFile(t *testing.T, repo, name, content string) {
	t.Helper()
	path := filepath.Join(repo, name)
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestAffectedSelection(t *testing.T) {
	repo, base := affectedTestRepo(t, sampleAffectedProfile)
	p, _, err := loadAffectedProfile(repo, base)
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		path string
		want []string
	}{
		{"shared/a type.go", []string{"neighbour", "types"}},
		{"db/schema/v2/table.sql", []string{"policy"}},
		{"unknown.txt", []string{"wide"}},
		{"docs/guide.md", nil},
	} {
		if got := p.choose([]string{tc.path}); !slices.Equal(got, tc.want) {
			t.Errorf("%s selected %v, want %v", tc.path, got, tc.want)
		}
	}
}

func TestAffectedPathsAndPinnedProfile(t *testing.T) {
	repo, base := affectedTestRepo(t, sampleAffectedProfile)
	gitT(t, repo, "mv", "shared/a type.go", "moved type.go")
	gitT(t, repo, "commit", "-qm", "Rename type")
	putAffectedFile(t, repo, "db/schema/new table.sql", "new")
	putAffectedFile(t, repo, affectedProfilePath, "{}")
	gitT(t, repo, "add", affectedProfilePath)
	gitT(t, repo, "commit", "-qm", "Replace profile")
	head := gitT(t, repo, "rev-parse", "HEAD")
	paths, err := affectedPaths(repo, base, head, true)
	if err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{"shared/a type.go", "moved type.go", "db/schema/new table.sql", affectedProfilePath} {
		if !slices.Contains(paths, path) {
			t.Errorf("%q missing from %q", path, paths)
		}
	}
	p, _, err := loadAffectedProfile(repo, base)
	if err != nil {
		t.Fatal(err)
	}
	if got := p.choose(paths); !slices.Equal(got, []string{"neighbour", "policy", "types", "wide"}) {
		t.Fatalf("selected %v", got)
	}
}

func TestAffectedMissingProfileRefused(t *testing.T) {
	m := acceptanceManager(t, "")
	_, err := m.Enqueue(StartRequest{Title: "checks", Kind: "fix", Model: "sonnet", Brief: "test",
		RepoPath: newRepo(t), Checks: "affected"})
	if err == nil || !strings.Contains(err.Error(), "no affected checks profile") {
		t.Fatalf("missing profile: %v", err)
	}
}

func TestAffectedWrapperOverridesClaimAndPublishes(t *testing.T) {
	m := acceptanceManager(t, "")
	repo, _ := affectedTestRepo(t, sampleAffectedProfile)
	script := filepath.Join(t.TempDir(), "claim-green")
	if err := os.WriteFile(script, []byte(`#!/bin/sh
set -eu
cat >/dev/null
printf '{}\n' > .agent-jobs-checks.json
printf 'changed\n' > tracked.txt
git add .agent-jobs-checks.json tracked.txt
git commit -qm "Change project files"
"$AFFECTED_TEST_BINARY" checks run > ../advisory.txt || test "$?" -eq 1
printf '%s\n' '{"type":"result","subtype":"success","num_turns":1,"result":"## Summary\nAll checks passed.\n\n## Not done / uncertain\nnothing"}'
`), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("AGENT_JOBS_CLAUDE_BIN", script)
	t.Setenv("AFFECTED_TEST_BINARY", selfBin)
	j := enqueue(t, m, "Make the change.", func(r *StartRequest) {
		r.Kind, r.RepoPath, r.Checks = "fix", repo, "affected"
	})
	j = runToEnd(t, m, j.ID)
	result := m.AffectedChecksOf(j)
	if j.Status != store.StatusFailed || !strings.Contains(j.Error, "affected checks failed") || j.Branch == "" {
		t.Fatalf("status=%s error=%q branch=%q result=%+v", j.Status, j.Error, j.Branch, result)
	}
	dir := m.JobDir(j.ID)
	if advisory := readFile(t, filepath.Join(dir, "advisory.txt")); !strings.Contains(advisory, "neighbour: failed (exit 7)") {
		t.Fatalf("advisory output: %q", advisory)
	}
	if report := readFile(t, filepath.Join(dir, "report.md")); !strings.Contains(report, "All checks passed.") {
		t.Fatalf("runner report: %q", report)
	}
	head := gitT(t, repo, "rev-parse", j.Branch)
	if result == nil || result.Commit != head || result.Status != "failed" || len(result.Checks) != 2 ||
		result.Checks[0].Exit == nil || *result.Checks[0].Exit != 7 || !strings.Contains(result.Checks[0].Tail, "neighbour") {
		t.Fatalf("affected checks result: %+v", result)
	}
}

func TestAffectedUnavailableAndTimeout(t *testing.T) {
	dir := t.TempDir()
	ctx := context.Background()
	unavailable := runAffectedCommand(ctx, dir, os.Environ(), affectedCheck{Command: []string{"no-such-affected-check-command"}, TimeoutSeconds: 10}, nil)
	if unavailable.Status != "not_run" || unavailable.Exit != nil || unavailable.Reason == "" {
		t.Fatalf("unavailable check: %+v", unavailable)
	}
	result := runAffectedCommand(ctx, dir, os.Environ(), affectedCheck{
		Command: []string{"sh", "-c", "(sleep 2; touch survived) & wait"}, TimeoutSeconds: 1,
	}, nil)
	if result.Status != "failed" || result.Exit == nil || *result.Exit != store.AcceptanceTimedOut {
		t.Fatalf("timeout: %+v", result)
	}
	time.Sleep(1200 * time.Millisecond)
	if _, err := os.Stat(filepath.Join(dir, "survived")); !os.IsNotExist(err) {
		t.Fatalf("timed out child survived: %v", err)
	}
}

func TestAffectedUnavailableWrapperResultAndDoneLine(t *testing.T) {
	m := acceptanceManager(t, "")
	profile := strings.Replace(sampleAffectedProfile, `"tracked.txt":["neighbour"]`, `"tracked.txt":["unavailable"]`, 1)
	repo, _ := affectedTestRepo(t, profile)
	j := enqueue(t, m, "FAKE_EDIT_TRACKED", func(r *StartRequest) {
		r.Kind, r.RepoPath, r.Checks = "general", repo, "affected"
	})
	j = runToEnd(t, m, j.ID)
	result := m.AffectedChecksOf(j)
	if j.Status != store.StatusFailed || j.AcceptanceStartedAt != nil || result == nil || result.Status != affectedNotRun ||
		len(result.Checks) != 1 || result.Checks[0].Exit != nil || result.Checks[0].Reason == "" {
		t.Fatalf("status=%s error=%q affected=%+v", j.Status, j.Error, result)
	}
	if line := m.DoneLineFor(j); !strings.HasPrefix(line, doneLinePrefix+j.ID+" · affected checks not_run ") {
		t.Fatalf("done line: %s", line)
	}
}

func TestAffectedDeadWrapperFailsWithoutRunningChecks(t *testing.T) {
	m := acceptanceManager(t, "")
	profile := strings.Replace(sampleAffectedProfile, "echo neighbour; exit 7", "touch ../check-ran", 1)
	repo, _ := affectedTestRepo(t, profile)
	j := enqueue(t, m, "The model has already finished.", func(r *StartRequest) {
		r.Kind, r.RepoPath, r.Checks = "fix", repo, "affected"
	})
	const token = "test-launch"
	if err := m.Store.Claim(j.ID, token, m.Now()); err != nil {
		t.Fatal(err)
	}
	j = get(t, m, j.ID)
	dir := m.JobDir(j.ID)
	if err := m.prepare(j, token, dir); err != nil {
		t.Fatal(err)
	}
	if err := m.Store.SetLaunchAuthorization(j.ID, token, j.Attempt, store.LaunchAuthorization{AcceptanceAllowed: true}); err != nil {
		t.Fatal(err)
	}
	work := filepath.Join(dir, "work")
	putAffectedFile(t, work, "tracked.txt", "changed")
	gitT(t, work, "commit", "-qam", "Edit tracked file")
	commit := gitT(t, work, "rev-parse", "HEAD")
	putAffectedFile(t, dir, "report.md", "## Summary\nAlready finished.\n\n## Not done / uncertain\nnothing\n")
	dead := exec.Command("true")
	if err := dead.Run(); err != nil {
		t.Fatal(err)
	}
	if err := m.Store.SetPID(j.ID, token, dead.Process.Pid, 0); err != nil {
		t.Fatal(err)
	}
	// The wrapper left an incomplete snapshot under this launch.
	checks := &AffectedChecksResult{ProfileVersion: j.AffectedProfileVersion, Commit: commit, Attempt: j.Attempt, Status: affectedNotRun}
	if err := recordResult(dir, token, StreamResult{
		Found: true, Subtype: "success", ReportPresent: true, Turns: 1, AffectedCommit: commit, AffectedChecks: checks,
	}); err != nil {
		t.Fatal(err)
	}
	restarted, err := Open(m.Agent)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = restarted.Close() })
	restarted.SelfBin, restarted.Log = m.SelfBin, m.Log
	if err := restarted.Tick(); err != nil {
		t.Fatal(err)
	}
	j = get(t, restarted, j.ID)
	result := restarted.AffectedChecksOf(j)
	if j.Status != store.StatusFailed || j.Attempt != 1 || j.Branch == "" || result == nil ||
		result.Status != affectedNotRun || !strings.Contains(j.Error, "wrapper died without trusted completion") {
		t.Fatalf("status=%s error=%q attempt=%d branch=%q affected=%+v", j.Status, j.Error, j.Attempt, j.Branch, result)
	}
	for _, name := range []string{"argv.txt", "check-ran"} {
		if _, err := os.Stat(filepath.Join(dir, name)); !os.IsNotExist(err) {
			t.Fatalf("dead wrapper retried the runner or checks (%s): %v", name, err)
		}
	}
}

func TestAffectedHeavyCheckWaitsForGate(t *testing.T) {
	m := acceptanceManager(t, "")
	profile := strings.Replace(sampleAffectedProfile, `"neighbour": {"command"`, `"neighbour": {"heavy":true,"command"`, 1)
	repo, _ := affectedTestRepo(t, profile)
	holder := holdGateT(t, GateLockPath())
	j := enqueue(t, m, "FAKE_EDIT_TRACKED", func(r *StartRequest) {
		r.Kind, r.RepoPath, r.Checks = "fix", repo, "affected"
	})
	if err := m.Tick(); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "affected check waiting for the gate", 10*time.Second, func() bool {
		state, err := ReadGateWait(m.StateDir, j.ID)
		return err == nil && len(state.Waits) == 1
	})
	holder.release()
	j = runToEnd(t, m, j.ID)
	r := m.AffectedChecksOf(j)
	if j.Status != store.StatusFailed || r == nil || len(r.Checks) != 1 || r.Checks[0].Exit == nil || *r.Checks[0].Exit != 7 {
		t.Fatalf("check after gate wait: status=%s error=%q affected=%+v", j.Status, j.Error, r)
	}
}

func TestAffectedWorkReadyRefusesConfiguredDriversAndNestedRepos(t *testing.T) {
	t.Run("filter driver", func(t *testing.T) {
		repo := newRepo(t)
		putAffectedFile(t, repo, ".gitattributes", "tracked.txt filter=fixture\n")
		gitT(t, repo, "add", ".gitattributes")
		gitT(t, repo, "commit", "-qm", "Declare fixture filter")
		gitT(t, repo, "config", "filter.fixture.clean", "cat")
		head := gitT(t, repo, "rev-parse", "HEAD")
		if err := affectedWorkReady(repo, head, nil); err == nil || !strings.Contains(err.Error(), "filter/diff drivers") {
			t.Fatalf("expected driver refusal, got %v", err)
		}
	})
	t.Run("nested repository", func(t *testing.T) {
		repo := newRepo(t)
		putAffectedFile(t, repo, ".gitignore", "nested/\n")
		gitT(t, repo, "add", ".gitignore")
		gitT(t, repo, "commit", "-qm", "Ignore a local directory")
		gitT(t, repo, "init", "-q", "nested")
		head := gitT(t, repo, "rev-parse", "HEAD")
		if err := affectedWorkReady(repo, head, nil); err == nil || !strings.Contains(err.Error(), "nested git repository") {
			t.Fatalf("expected nested repository refusal, got %v", err)
		}
	})
}

func TestAffectedRevocationWhileWaitingForGate(t *testing.T) {
	m := acceptanceManager(t, "")
	profile := strings.Replace(sampleAffectedProfile, `"neighbour": {"command"`, `"neighbour": {"heavy":true,"command"`, 1)
	repo, _ := affectedTestRepo(t, profile)
	holder := holdGateT(t, GateLockPath())
	j := enqueue(t, m, "FAKE_EDIT_TRACKED", func(r *StartRequest) {
		r.Kind, r.RepoPath, r.Checks = "fix", repo, "affected"
	})
	if err := m.Tick(); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "affected check waiting for the gate", 10*time.Second, func() bool {
		state, err := ReadGateWait(m.StateDir, j.ID)
		return err == nil && len(state.Waits) == 1
	})
	putAffectedFile(t, filepath.Join(m.JobDir(j.ID), "work"), "untracked.txt", "dirty")
	putAffectedFile(t, m.StateDir, "config.json", `{"acceptance_allowed":false}`)
	holder.release()
	j = runToEnd(t, m, j.ID)
	r := m.AffectedChecksOf(j)
	if j.Status != store.StatusFailed || r == nil || r.Status != affectedNotRun || len(r.Checks) != 1 ||
		r.Checks[0].Exit != nil || !strings.Contains(r.Checks[0].Reason, "acceptance_allowed") {
		t.Fatalf("check launched after revocation: status=%s error=%q affected=%+v", j.Status, j.Error, r)
	}
}

func TestAffectedStackPinsResolvedParentProfile(t *testing.T) {
	for _, scenario := range []string{"queued parent", "completed parent", "parent adds profile", "parent removes profile", "legacy resolved base"} {
		t.Run(scenario, func(t *testing.T) {
			m := acceptanceManager(t, "")
			repo, _ := affectedTestRepo(t, sampleAffectedProfile)
			if scenario == "parent adds profile" {
				repo = newRepo(t)
			}
			parent, err := m.Enqueue(overlapRequest(repo, nil, ""))
			if err != nil {
				t.Fatal(err)
			}
			req := overlapRequest(repo, nil, "")
			req.Parent, req.Checks, req.AcceptanceCmd = parent.ID, "affected", "true"
			var child *store.Job
			if scenario != "completed parent" && scenario != "legacy resolved base" {
				child, err = m.Enqueue(req)
				if err != nil {
					t.Fatal(err)
				}
			}
			if err := m.Store.Claim(parent.ID, "parent", m.Now()); err != nil {
				t.Fatal(err)
			}
			if scenario == "parent removes profile" {
				gitT(t, repo, "rm", affectedProfilePath)
			} else {
				putAffectedFile(t, repo, affectedProfilePath, sampleAffectedProfile+"\n")
				gitT(t, repo, "add", affectedProfilePath)
			}
			gitT(t, repo, "commit", "-qm", "Update parent profile")
			head := gitT(t, repo, "rev-parse", "HEAD")
			gitT(t, repo, "update-ref", "refs/agent-jobs/jobs/"+parent.ID, head)
			if err := m.Store.Finish(parent.ID, "parent", store.StatusSucceeded, 0, 0, 0, "", m.Now()); err != nil {
				t.Fatal(err)
			}
			if scenario == "legacy resolved base" {
				child, err = m.newJob(req)
				if err != nil {
					t.Fatal(err)
				}
				_, stale, err := loadAffectedProfile(repo, parent.BaseCommit)
				if err != nil {
					t.Fatal(err)
				}
				child.BaseCommit, child.ParentBase, child.AffectedProfileVersion = head, head, stale
				if err := m.Store.Insert(child); err != nil {
					t.Fatal(err)
				}
			} else if child == nil {
				// Pass the original checkout at a ref whose profile differs from the saved result.
				gitT(t, repo, "checkout", "-q", "--detach", parent.BaseCommit)
				child, err = m.Enqueue(req)
				if err != nil {
					t.Fatal(err)
				}
			}
			wait, cancel, err := m.jobDependencies(child, true)
			if scenario == "parent removes profile" {
				if err != nil || !strings.Contains(cancel, "no affected checks profile") {
					t.Fatalf("invalid parent profile did not block launch: %q, %q, %v", wait, cancel, err)
				}
				return
			}
			if err != nil || wait != "" || cancel != "" {
				t.Fatalf("parent resolution = %q, %q, %v", wait, cancel, err)
			}
			_, version, err := loadAffectedProfile(repo, head)
			if err != nil {
				t.Fatal(err)
			}
			child = get(t, m, child.ID)
			if child.BaseCommit != head || child.ParentBase != head || child.AffectedProfileVersion != version || child.AcceptanceCmd != "true" {
				t.Fatalf("child did not pin the resolved profile: base=%s parent_base=%s version=%s, want version=%s",
					child.BaseCommit, child.ParentBase, child.AffectedProfileVersion, version)
			}
		})
	}
}

func TestAffectedNothingSelected(t *testing.T) {
	m := acceptanceManager(t, "")
	repo, _ := affectedTestRepo(t, sampleAffectedProfile)
	j := enqueue(t, m, "No changes", func(r *StartRequest) { r.RepoPath, r.Checks = repo, "affected" })
	j = runToEnd(t, m, j.ID)
	r := m.AffectedChecksOf(j)
	if j.Status != store.StatusSucceeded || r == nil || r.Status != "nothing_selected" || len(r.Checks) != 0 ||
		!strings.Contains(m.DoneLineFor(j), "affected checks nothing selected") {
		t.Fatalf("empty selection: status=%s error=%q affected=%+v line=%s", j.Status, j.Error, r, m.DoneLineFor(j))
	}
	dir := m.JobDir(j.ID)
	cmd := exec.Command(selfBin, "checks", "run")
	cmd.Dir = filepath.Join(dir, "work")
	cmd.Env = append(os.Environ(), JobDirEnvVar+"="+dir, JobEnvVar+"="+j.ID)
	out, err := cmd.CombinedOutput()
	if err != nil || strings.TrimSpace(string(out)) != "Affected checks: nothing selected" {
		t.Fatalf("advisory empty selection: %q, %v", out, err)
	}
}
