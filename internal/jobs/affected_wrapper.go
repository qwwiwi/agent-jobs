package jobs

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/qwwiwi/agent-jobs/internal/store"
)

const affectedHome = "affected-home"

func affectedWorkReady(work, commit string, env []string) error {
	env = append(slices.Clip(env), "GIT_GRAFT_FILE="+os.DevNull, "GIT_OPTIONAL_LOCKS=0")
	git := func(args ...string) ([]byte, error) {
		return gitBytes(gitLongTimeout, work, env, append([]string{noReplace}, args...)...)
	}
	head, err := git("rev-parse", "--verify", "HEAD^{commit}")
	if err != nil {
		return err
	}
	if strings.TrimSpace(string(head)) != commit {
		return errors.New("worktree HEAD moved away from the result commit")
	}
	config, err := git(repoDriversArgs...)
	if err != nil {
		return err
	}
	if len(driverKeys(config)) != 0 {
		return errors.New("the repository config names filter/diff drivers")
	}
	// Git can enter a nested repository with its own config and environment overrides.
	ctx, cancel := context.WithTimeout(context.Background(), gitLongTimeout)
	defer cancel()
	if nested, err := nestedGitDir(ctx, work, nil); err != nil {
		return fmt.Errorf("worktree scan: %w", err)
	} else if nested != "" {
		return errors.New("the worktree holds a nested git repository")
	}
	state, err := git("status", "--porcelain=v1", "-z", "--untracked-files=normal", "--ignore-submodules=none")
	if err == nil && len(state) != 0 {
		return errors.New("result worktree contains uncommitted changes")
	}
	return err
}

func (a *wrapperAcceptance) newChecks() *AffectedChecksResult {
	r := &AffectedChecksResult{ProfileVersion: a.job.AffectedProfileVersion, Commit: a.result.AffectedCommit, Attempt: a.job.Attempt}
	a.result.AffectedChecks = r
	return r
}

func (a *wrapperAcceptance) runChecks(ctx context.Context) int {
	r := a.newChecks()
	j := a.job
	manager := &Manager{StateDir: filepath.Dir(filepath.Dir(a.dir))}
	switch {
	case r.Commit == "":
		r.setUnavailable("cannot resolve the result commit")
	case a.result.CommitSkipped != "":
		r.setUnavailable("the wrapper could not commit the result")
	default:
		if err := manager.verifyWorktree(j, a.work); err != nil {
			r.setUnavailable("cannot verify the job worktree: " + err.Error())
		}
	}
	if r.Status == affectedNotRun {
		return 0
	}
	p, version, err := loadAffectedProfile(j.RepoPath, j.BaseCommit)
	if err != nil || version != r.ProfileVersion {
		r.setUnavailable("cannot read the pinned affected checks profile")
		return 0
	}
	files, err := affectedPaths(a.work, j.BaseCommit, r.Commit, false)
	if err != nil {
		r.setUnavailable("cannot select paths for the result commit: " + err.Error())
		return 0
	}
	names := p.choose(files)
	cfg, err := a.permission()
	var blocked string
	if err != nil {
		blocked = RedactPrintable(err.Error(), 240)
	}
	var env, checkEnv []string
	ready := func() error {
		if env == nil {
			parentEnv := os.Environ()
			var err error
			env, err = acceptanceEnvAt(a.dir, filepath.Join(a.dir, affectedHome), parentEnv)
			if err != nil {
				return fmt.Errorf("affected checks environment: %w", err)
			}
			checkEnv = slices.Clone(env)
			for _, name := range p.InheritEnv {
				if value := envValue(parentEnv, name); filepath.IsAbs(value) {
					checkEnv = append(checkEnv, name+"="+value)
				}
			}
		}
		return affectedWorkReady(a.work, r.Commit, env)
	}
	if len(names) == 0 {
		// Uncommitted work can hide a change that would have selected checks.
		if blocked != "" {
			r.setUnavailable(blocked)
		} else if err := ready(); err != nil {
			r.setUnavailable(err.Error())
		} else {
			r.Status, r.Reason = affectedEmpty, "nothing selected"
		}
		return 0
	}

	var rc int
	r.run(ctx, p, names, func(name string, check affectedCheck) AffectedCheckResult {
		if blocked != "" {
			return AffectedCheckResult{Status: affectedNotRun, Reason: blocked}
		}
		var out AffectedCheckResult
		var attempted bool
		reason, exit := a.run(ctx, cfg, name, time.Duration(check.TimeoutSeconds)*time.Second, check.Heavy,
			func(_ time.Time, onStart func(int)) {
				if err := ready(); err != nil {
					blocked = RedactPrintable(err.Error(), 240)
					return
				}
				attempted = true
				out = runAffectedCommand(ctx, a.work, checkEnv, check, onStart)
			})
		if exit != 0 {
			rc = exit
			blocked = "wrapper did not finish affected checks"
		} else if a.result.SweepFailure != "" {
			blocked = a.result.SweepFailure
			out.Status, out.Reason = affectedFailed, blocked
		} else if reason != "" {
			blocked = reason
		} else if attempted {
			if err := affectedWorkReady(a.work, r.Commit, env); err != nil {
				blocked = RedactPrintable(err.Error(), 240)
				out.Status, out.Reason = affectedFailed, blocked
			}
		}
		if !attempted {
			out.Status, out.Reason = affectedNotRun, blocked
		}
		fmt.Fprintf(a.log, "run-wrapper: affected check %s %s after %dms\n", name, out.Status, out.DurationMS)
		return out
	})
	return rc
}

func affectedFailure(j *store.Job, res StreamResult) string {
	r := res.AffectedChecks
	const failure = "affected checks failed"
	if !r.matches(j.AffectedProfileVersion, res.AffectedCommit, j.Attempt) {
		return failure + " (no finished result)"
	}
	if r.Status == affectedEmpty && len(r.Checks) == 0 {
		return ""
	}
	if r.Reason != "" {
		return failure + " (" + r.Reason + ")"
	}
	for _, check := range r.Checks {
		if check.Status == affectedPassed && check.Exit != nil && *check.Exit == 0 {
			continue
		}
		reason := check.Reason
		if reason == "" && check.Exit != nil {
			reason = fmt.Sprintf("exit %d", *check.Exit)
		}
		if reason == "" {
			reason = "did not finish"
		}
		return fmt.Sprintf("%s (%s: %s)", failure, check.Name, reason)
	}
	if r.Status == affectedPassed && len(r.Checks) > 0 {
		return ""
	}
	return failure + " (no finished result)"
}

func (m *Manager) affectedDoneNote(j *store.Job) string {
	if !finished(j.Status) {
		return ""
	}
	r := m.AffectedChecksOf(j)
	if r == nil {
		return ""
	}
	switch r.Status {
	case affectedPassed:
		var names []string
		for _, check := range r.Checks {
			names = append(names, check.Name)
		}
		return Printable(fmt.Sprintf("checks: %d passed (%s)", len(names), strings.Join(names, ", ")), 140)
	case affectedEmpty:
		return "affected checks nothing selected"
	case affectedNotRun:
		reason := r.Reason
		for _, check := range r.Checks {
			if reason == "" && check.Status == affectedNotRun {
				reason = check.Name + ": " + check.Reason
			}
		}
		return strings.TrimSpace("affected checks not_run " + RedactPrintable(reason, 120))
	case affectedFailed:
		return "affected checks failed"
	}
	return ""
}
