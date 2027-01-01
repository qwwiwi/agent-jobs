package jobs

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/qwwiwi/agent-jobs/internal/store"
)

func TestAffectedDirtyResultFailsJob(t *testing.T) {
	m := acceptanceManager(t, "")
	j := runAffectedVerdictFixture(t, m, "echo dirty > untracked.txt", affectedVerdictProfile("echo check-ran"))
	r := m.AffectedChecksOf(j)
	if j.Status != store.StatusFailed || !strings.Contains(j.Error, "uncommitted changes") ||
		r == nil || len(r.Checks) != 1 || r.Checks[0].Exit != nil {
		t.Fatalf("status=%s error=%q affected=%+v", j.Status, j.Error, r)
	}
}

func TestAffectedReservedExitsFailJob(t *testing.T) {
	for _, code := range []int{125, 126, 127} {
		t.Run(fmt.Sprint(code), func(t *testing.T) {
			m := acceptanceManager(t, "")
			j := runAffectedVerdictFixture(t, m, "", affectedVerdictProfile(fmt.Sprintf("echo check-ran; exit %d", code)))
			r := m.AffectedChecksOf(j)
			if j.Status != store.StatusFailed || !strings.Contains(j.Error, fmt.Sprintf("exit %d", code)) ||
				r == nil || r.Status != affectedFailed || len(r.Checks) != 1 || r.Checks[0].Exit == nil || *r.Checks[0].Exit != code {
				t.Fatalf("status=%s error=%q affected=%+v", j.Status, j.Error, r)
			}
		})
	}
}

func TestAffectedResetsReadOnlyHome(t *testing.T) {
	m := acceptanceManager(t, "")
	j := runAffectedVerdictFixture(t, m, `
for home in ../affected-home ../acceptance-home; do
	mkdir -p "$home/cache"
	touch "$home/cache/old"
	chmod 0555 "$home/cache"
done`, affectedVerdictProfile(`test ! -e "$HOME/cache/old" && echo check-ran`))
	r := m.AffectedChecksOf(j)
	if j.Status != store.StatusSucceeded || r == nil || r.Status != affectedPassed ||
		len(r.Checks) != 1 || strings.TrimSpace(r.Checks[0].Tail) != "check-ran" {
		t.Fatalf("status=%s error=%q affected=%+v", j.Status, j.Error, r)
	}
}

func affectedVerdictProfile(command string) string {
	return strings.Replace(sampleAffectedProfile, `"echo neighbour; exit 7"`, fmt.Sprintf("%q", command), 1)
}

func runAffectedVerdictFixture(t *testing.T, m *Manager, setup, profile string, opts ...func(*StartRequest)) *store.Job {
	t.Helper()
	repo, _ := affectedTestRepo(t, profile)
	script := filepath.Join(t.TempDir(), "runner")
	body := `#!/bin/sh
set -eu
cat >/dev/null
echo changed > tracked.txt
git diff --quiet || git commit -qam 'Edit tracked file'
` + setup + `
printf '%s\n' '{"type":"result","subtype":"success","num_turns":1,"result":"## Summary\nEdited tracked file.\n\n## Not done / uncertain\nnothing"}'
`
	if err := os.WriteFile(script, []byte(body), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("AGENT_JOBS_CLAUDE_BIN", script)
	j := enqueue(t, m, "Edit tracked file.", func(r *StartRequest) {
		r.Kind, r.RepoPath, r.Checks = "fix", repo, "affected"
		for _, opt := range opts {
			opt(r)
		}
	})
	j = runToEnd(t, m, j.ID)
	if j.Branch == "" || gitT(t, repo, "show", j.Branch+":tracked.txt") != "changed" {
		t.Fatalf("result commit is not reachable: status=%s error=%q branch=%q", j.Status, j.Error, j.Branch)
	}
	return j
}

func TestAffectedFailsWhenHomeCannotBePrepared(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root can read the deliberately inaccessible home")
	}
	m := acceptanceManager(t, "")
	j := runAffectedVerdictFixture(t, m, `
mkdir -p ../affected-home/cache
touch ../affected-home/cache/old
chmod 000 ../affected-home/cache`, affectedVerdictProfile("echo check-ran"))
	r := m.AffectedChecksOf(j)
	if j.Status != store.StatusFailed || !strings.Contains(j.Error, "reset affected-home") ||
		r == nil || len(r.Checks) != 1 || r.Checks[0].Exit != nil {
		t.Fatalf("status=%s error=%q affected=%+v", j.Status, j.Error, r)
	}
}

func TestAffectedRetainsResultWhenCheckMovesHEAD(t *testing.T) {
	m := acceptanceManager(t, "")
	j := runAffectedVerdictFixture(t, m, "", affectedVerdictProfile("git commit --allow-empty -qm 'Move HEAD'"))
	r := m.AffectedChecksOf(j)
	work := filepath.Join(m.JobDir(j.ID), "work")
	head := gitT(t, work, "rev-parse", "HEAD")
	if j.Status != store.StatusFailed || !strings.Contains(j.Error, "HEAD moved") ||
		r == nil || gitT(t, j.RepoPath, "rev-parse", j.Branch) != r.Commit || head == r.Commit {
		t.Fatalf("status=%s error=%q head=%s affected=%+v", j.Status, j.Error, head, r)
	}
}

func TestAffectedSkipsChecksAfterFailedAcceptance(t *testing.T) {
	m := acceptanceManager(t, "")
	j := runAffectedVerdictFixture(t, m, "", affectedVerdictProfile("touch ../check-ran"), withAcceptance("exit 9"))
	r := m.AffectedChecksOf(j)
	if j.Status != store.StatusFailed || j.Error != "acceptance failed (exit 9)" || r == nil ||
		r.Status != affectedNotRun || r.Reason != "acceptance command did not pass" {
		t.Fatalf("status=%s error=%q affected=%+v", j.Status, j.Error, r)
	}
	if _, err := os.Stat(filepath.Join(m.JobDir(j.ID), "check-ran")); !os.IsNotExist(err) {
		t.Fatalf("affected check ran after failed acceptance: %v", err)
	}
}

func TestAffectedRerunsChecksOnResume(t *testing.T) {
	m := acceptanceManager(t, "")
	sessionsHome(t, true)
	j := runAffectedVerdictFixture(t, m, "", affectedVerdictProfile("test -d ../attempts"), withAcceptance("true"))
	first := m.AffectedChecksOf(j)
	if j.Status != store.StatusFailed || first == nil || first.Status != affectedFailed {
		t.Fatalf("attempt %d: status=%s error=%q affected=%+v", j.Attempt, j.Status, j.Error, first)
	}
	if _, err := m.Resume(j.ID, "Run the checks again.", Limits{}); err != nil {
		t.Fatal(err)
	}
	j = runToEnd(t, m, j.ID)
	result := m.AffectedChecksOf(j)
	if j.Status != store.StatusSucceeded || j.AcceptanceExit == nil || *j.AcceptanceExit != 0 ||
		result == nil || result.Status != affectedPassed || result.Attempt != 2 || result.Commit != first.Commit {
		t.Fatalf("attempt %d: status=%s error=%q affected=%+v", j.Attempt, j.Status, j.Error, result)
	}
}

func TestAffectedCacheAllowListAndTrustedArtifact(t *testing.T) {
	m := acceptanceManager(t, "")
	cache := t.TempDir()
	t.Setenv("GOCACHE", cache)
	t.Setenv("GOMODCACHE", cache)
	t.Setenv("AFFECTED_TEST_UNLISTED", "fixture")
	profile := affectedVerdictProfile(fmt.Sprintf(`test "$GOCACHE" = %q && test -z "$GOMODCACHE" && test -z "$AFFECTED_TEST_UNLISTED"`, cache))
	profile = strings.Replace(profile, `"default":`, `"inherit_env":["GOCACHE"], "default":`, 1)
	j := runAffectedVerdictFixture(t, m, "", profile)
	line := m.DoneLineFor(j)
	if j.Status != store.StatusSucceeded || !strings.Contains(line, "checks: 1 passed (neighbour)") {
		t.Fatalf("status=%s error=%q line=%q affected=%+v", j.Status, j.Error, line, m.AffectedChecksOf(j))
	}
	if !m.hasGateRecords(j) {
		t.Fatal("checks-only job has no reviewer artifact")
	}
	raw, err := m.gateArtifact(j)
	if err != nil {
		t.Fatal(err)
	}
	var artifact struct {
		Trusted struct {
			AffectedChecks *AffectedChecksResult `json:"affected_checks"`
		} `json:"trusted"`
	}
	if err := json.Unmarshal(raw, &artifact); err != nil {
		t.Fatal(err)
	}
	r := artifact.Trusted.AffectedChecks
	if r == nil || r.Status != affectedPassed || r.Commit != gitT(t, j.RepoPath, "rev-parse", j.Branch) {
		t.Fatalf("trusted affected checks: %+v", r)
	}
}
