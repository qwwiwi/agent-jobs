package jobs

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/qwwiwi/agent-jobs/internal/store"
)

const (
	auditLookback = 45 * 24 * time.Hour
	auditBudget   = 200 * time.Second
)

type auditRepo struct {
	git          auditGit
	state        store.WatcherAuditRepo
	jobs         []*store.Job
	milestones   []*store.Milestone
	openBranches []string
	main         string
	mainRef      string
	cloneReady   bool
	rewritten    bool
	failed       bool
}

type auditJob struct {
	*store.Job
	head, base string
	match      auditMatch
	err        error
}

func (m *Manager) watchAudit(ctx context.Context) error {
	_, err := m.runAudit(ctx, false, false)
	return err
}

// RunWatcherAudit runs an operator-requested pass or previews its candidate findings without
// changing the store or invoking fetch, configured commands, or delivery.
func (m *Manager) RunWatcherAudit(ctx context.Context, dry bool) ([]store.Finding, error) {
	if _, inside := InsideJob(); inside {
		return nil, errors.New("watcher run-now is unavailable inside a job")
	}
	if !dry && !m.Config().Watcher.Enabled {
		return nil, errors.New("watcher is disabled")
	}
	// Dry runs share the pass lock too, so their view cannot race a daemon audit.
	unlock, err := m.watcherLock("watcher.lock")
	if err != nil {
		return nil, err
	}
	if unlock == nil {
		return nil, errors.New("watcher is running a pass")
	}
	defer unlock()
	return m.runAudit(ctx, true, dry)
}

func (m *Manager) runAudit(ctx context.Context, manual, dry bool) ([]store.Finding, error) {
	cfg := m.Config()
	now := m.Now()
	local := now.In(m.loc())
	if !manual && (!cfg.Watcher.Enabled || local.Hour() < cfg.DailyAt()) {
		return nil, nil
	}
	dayStart := time.Date(local.Year(), local.Month(), local.Day(), 0, 0, 0, 0, local.Location())
	var id int64
	baseline := false
	if !dry {
		var err error
		id, baseline, err = m.Store.StartWatcherAudit(ctx, now, dayStart, dayStart.AddDate(0, 0, 1), manual)
		if err == nil && id == 0 && manual {
			return nil, errors.New("audit has already started three times today")
		}
		if err != nil || id == 0 {
			return nil, err
		}
	}
	passCtx, cancel := context.WithTimeout(ctx, auditBudget)
	defer cancel()
	result, err := m.collectAudit(passCtx, cfg.Watcher, now, local.Format(time.DateOnly), dry, baseline)
	if err == nil {
		err = passCtx.Err()
	}
	if dry {
		if err != nil {
			return nil, err
		}
		findings := []store.Finding{}
		keys := make(map[string]bool)
		for _, change := range result.Changes {
			if !change.Resolve {
				f := change.Finding
				key, err := f.DeriveKey()
				if err != nil {
					return nil, err
				}
				if !keys[key] {
					f.Key = key
					findings = append(findings, f)
					keys[key] = true
				}
			}
		}
		return findings, nil
	}
	if err == nil {
		err = m.Store.FinishWatcherAudit(passCtx, id, m.Now(), result)
	}
	if err != nil {
		class := "store"
		if passCtx.Err() != nil {
			class = "timeout"
			if ctx.Err() != nil {
				class = "cancelled"
			}
		}
		return nil, errors.Join(fmt.Errorf("audit pass: %w", err), m.Store.FailWatcherAudit(id, m.Now(), class))
	}
	if result.Partial {
		return nil, errAuditGit
	}
	return nil, nil
}

func (m *Manager) collectAudit(ctx context.Context, cfg WatcherConfig, now time.Time, day string, dry, baseline bool) (store.WatcherAuditResult, error) {
	var result store.WatcherAuditResult
	since := now.Add(-auditLookback)
	jobs, err := m.Store.WatcherAuditJobs(ctx, m.Agent, since, now)
	if err != nil {
		return result, err
	}
	milestones, err := m.Store.ListMilestones(ctx, store.MilestoneFilter{})
	if err != nil {
		return result, err
	}
	repos := auditSubjectRepos(ctx, jobs, milestones, since, now)
	priorRepos, err := m.Store.WatcherAuditRepos(ctx, false)
	if err != nil {
		return result, err
	}
	var previous map[[2]string]store.WatcherAuditVerdict
	if ready, err := m.Store.HasWatcher(); err != nil {
		return result, err
	} else if ready {
		if previous, err = m.Store.WatcherAuditVerdicts(ctx, since); err != nil {
			return result, err
		}
	}

	for _, repo := range repos {
		if err := ctx.Err(); err != nil {
			return result, err
		}
		repo.state = priorRepos[repo.git.repo]
		repo.state.Repo = repo.git.repo
		repo.state.Name = RedactPrintable(filepath.Base(repo.git.repo), 0)
		if err := m.auditReadMain(repo, cfg.Fetch && !dry, day, now); err != nil {
			repo.failed = true
		}
		// Commit SHAs are immutable. If main moves while a repo is being read, discard
		// its observations and let a later tick read a consistent snapshot.
		start := len(result.Changes)
		startVerdicts := len(result.Verdicts)
		repo.auditRecords(&result, previous, cfg, now, dry)
		if repo.main != "" {
			final, err := repo.git.commit(repo.mainRef)
			if err != nil || final != repo.main {
				repo.failed = true
				repo.state.Fresh = false
				result.Changes = result.Changes[:start]
				result.Verdicts = result.Verdicts[:startVerdicts]
			} else {
				repo.state.MainSHA = repo.main
			}
		}
		if repo.failed {
			// A later Git failure in this clone cannot leave behind a new absence alarm.
			changes := slices.DeleteFunc(result.Changes[start:], func(c store.WatcherAuditChange) bool {
				return !c.Resolve && c.Finding.Word == "lost"
			})
			result.Changes = result.Changes[:start+len(changes)]
			for i := startVerdicts; i < len(result.Verdicts); i++ {
				if result.Verdicts[i].Verdict == "lost" {
					result.Verdicts[i].Verdict = "unknown"
				}
			}
		}
		result.Partial = result.Partial || repo.failed
		result.Repos = append(result.Repos, repo.state)
	}
	if baseline {
		for i := range result.Changes {
			result.Changes[i].Finding.Status = "baseline"
		}
	}
	return result, nil
}

func auditSubjectRepos(ctx context.Context, jobs []*store.Job, milestones []*store.Milestone, since, now time.Time) []*auditRepo {
	repos := make(map[string]*auditRepo)
	paths := make(map[string]string)
	repoFor := func(path string) *auditRepo {
		canonical, seen := paths[path]
		if !seen {
			canonical = filepath.Clean(path)
			if resolved, err := filepath.EvalSymlinks(canonical); err == nil {
				canonical = resolved
			}
			paths[path] = canonical
		}
		r := repos[canonical]
		if r == nil {
			r = &auditRepo{git: auditGit{ctx, canonical}}
			repos[canonical] = r
		}
		return r
	}
	for _, j := range jobs {
		if filepath.IsAbs(j.RepoPath) {
			r := repoFor(j.RepoPath)
			r.jobs = append(r.jobs, j)
		}
	}
	for _, ms := range milestones {
		if !filepath.IsAbs(ms.Repo) || ms.Branch == "" {
			continue
		}
		if ms.Status == store.MilestoneOpen ||
			(ms.Status == store.MilestoneDone && ms.ClosedAt != nil && !ms.ClosedAt.Before(since) && !ms.ClosedAt.After(now)) {
			r := repoFor(ms.Repo)
			r.milestones = append(r.milestones, ms)
		}
	}
	out := make([]*auditRepo, 0, len(repos))
	for _, r := range repos {
		out = append(out, r)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].git.repo < out[j].git.repo })
	return out
}

func (m *Manager) auditReadMain(r *auditRepo, fetch bool, day string, now time.Time) error {
	r.state.Fresh, r.state.FreshUntil = false, nil
	common, err := r.git.clone()
	if err != nil || common == "" {
		return err
	}
	r.cloneReady = true
	remotes, err := r.git.output("remote")
	if err != nil {
		return err
	}
	hasRemote := strings.TrimSpace(remotes) != ""
	hasOrigin := false
	for remote := range strings.SplitSeq(remotes, "\n") {
		hasOrigin = hasOrigin || remote == "origin"
	}
	if hasRemote && !hasOrigin {
		return nil
	}
	ref, err := r.git.mainRef(hasRemote)
	if err != nil || ref == "" {
		return err
	}
	if fetch && hasOrigin && common == filepath.Join(r.git.repo, ".git") && r.git.canFetch(common) {
		if r.state.FetchDay != day {
			if err := m.Store.ReserveWatcherAuditFetch(r.git.ctx, r.git.repo, day); err != nil {
				return err
			}
			if err := r.git.fetch(ref); err != nil {
				return err
			}
			if err := m.Store.MarkWatcherAuditFetched(r.git.ctx, r.git.repo, day, now); err != nil {
				return err
			}
			r.state.FetchDay, r.state.FetchedAt = day, &now
		}
		if r.state.FetchedAt == nil {
			return errAuditGit
		}
	}
	if hasRemote {
		var when time.Time
		if info, err := os.Lstat(filepath.Join(common, "FETCH_HEAD")); err == nil && info.Mode().IsRegular() {
			when = info.ModTime()
		}
		if r.state.FetchedAt != nil && r.state.FetchedAt.After(when) {
			when = *r.state.FetchedAt
		}
		until := when.Add(24 * time.Hour)
		if when.After(now) || !now.Before(until) {
			return nil
		}
		r.state.FreshUntil = &until
	}
	main, err := r.git.commit(ref)
	if err != nil || main == "" {
		return err
	}
	if r.state.MainSHA != "" && r.state.MainSHA != main {
		prior, err := r.git.commit(r.state.MainSHA)
		if err != nil {
			return err
		}
		forward := false
		if prior != "" {
			forward, err = r.git.ancestor(prior, main)
			if err != nil {
				return err
			}
		}
		if !forward {
			r.state.RewriteDay = day
		}
	}
	r.rewritten = r.state.RewriteDay == day
	r.mainRef, r.main, r.state.Fresh = ref, main, true
	return nil
}

func auditBranch(branch string) string {
	if strings.HasPrefix(branch, "refs/") {
		return branch
	}
	return "refs/heads/" + branch
}

func (r *auditRepo) auditRecords(result *store.WatcherAuditResult, previous map[[2]string]store.WatcherAuditVerdict, cfg WatcherConfig, now time.Time, dry bool) {
	for _, ms := range r.milestones {
		if ms.Status != store.MilestoneOpen || r.main == "" {
			continue
		}
		sha, err := r.git.commit(auditBranch(ms.Branch))
		r.failed = r.failed || err != nil
		if sha != "" {
			r.openBranches = append(r.openBranches, sha)
		}
	}

	jobs := make([]auditJob, 0, len(r.jobs))
	deployed := ""
	readDeployed := false
	for _, j := range r.jobs {
		old := previous[[2]string{r.git.repo, j.ID}]
		if j.FinishedAt.After(old.CheckedAt) {
			old.MergedSeenAt = nil
		}
		job := r.auditJobMatch(j)
		// Jobs arrive newest first. Keep newer attempts with unknown results as well,
		// so a Git error while reading a replacement cannot label its predecessor lost.
		superseded := job.match != auditPresent && auditEarlier(job.Job, jobs)
		jobs = append(jobs, job)
		verdict := "unknown"
		if job.head != "" && job.base != "" && job.err == nil {
			if job.match == auditPresent {
				verdict = "merged"
				if old.MergedSeenAt == nil {
					old.MergedSeenAt = &now
				}
				if !readDeployed {
					deployed = r.auditDeployment(cfg, now, dry)
					readDeployed = true
				}
			} else if !superseded && r.main != "" {
				verdict = r.auditUnmerged(job, old.MergedSeenAt != nil, now)
			}
			r.auditJobFindings(result, job, verdict, deployed, old.MergedSeenAt, now)
		}
		result.Verdicts = append(result.Verdicts, store.WatcherAuditVerdict{
			Repo: r.git.repo, JobID: j.ID, Verdict: verdict, MainSHA: r.main,
			MergedSeenAt: old.MergedSeenAt, CheckedAt: now,
		})
	}
	for _, ms := range r.milestones {
		r.auditMilestone(result, ms, previous, now)
	}
}

func (r *auditRepo) auditJobMatch(j *store.Job) auditJob {
	result := auditJob{Job: j}
	if !r.cloneReady || !commitSHARe.MatchString(j.BaseCommit) {
		return result
	}
	// Only the saved result ref represents the completed job. Its worktree can
	// still exist and can change independently of the result the owner judged.
	head, err := r.git.commit("refs/agent-jobs/jobs/" + j.ID)
	r.failed = r.failed || err != nil
	if head == "" || head == j.BaseCommit {
		return result
	}
	base, err := r.git.commit(j.BaseCommit)
	r.failed = r.failed || err != nil
	if base == "" {
		return result
	}
	result.head, result.base = head, base
	if r.main != "" {
		result.match, result.err = r.git.contains(base, head, r.main)
		r.failed = r.failed || result.err != nil
	}
	return result
}

func auditAccepted(j *store.Job) bool {
	return j.Outcome == "accepted" || j.Outcome == "extended"
}

func auditEarlier(j *store.Job, newer []auditJob) bool {
	// Walk newest-first: a later attempt can reach this job through intermediary
	// resumes even if the intermediary itself has no accepted outcome.
	related := make(map[string]bool)
	for _, later := range newer {
		acceptedReplacement := auditAccepted(later.Job) && later.match != auditAbsent
		if acceptedReplacement && j.MilestoneID != 0 && j.TaskKey != "" &&
			later.MilestoneID == j.MilestoneID && later.TaskKey == j.TaskKey {
			return true
		}
		if acceptedReplacement || related[later.ID] {
			if later.Parent == j.ID || later.ResumedFrom == j.ID {
				return true
			}
			related[later.Parent], related[later.ResumedFrom] = true, true
		}
	}
	return false
}

func (r *auditRepo) auditUnmerged(j auditJob, previouslyMerged bool, now time.Time) string {
	if now.Sub(*j.FinishedAt) <= 48*time.Hour {
		return "wip"
	}
	onRemote, err := r.git.remoteContains(j.head, r.mainRef)
	if err != nil {
		r.failed = true
		return "unknown"
	}
	if onRemote {
		return "wip"
	}
	for _, branch := range r.openBranches {
		reaches, err := r.git.ancestor(j.head, branch)
		if err != nil {
			r.failed = true
			return "unknown"
		}
		if reaches {
			return "wip"
		}
	}
	if j.match == auditUnknown || r.rewritten || previouslyMerged || r.failed {
		return "unknown"
	}
	if auditAccepted(j.Job) {
		return "lost"
	}
	return "unmerged"
}

func (r *auditRepo) auditJobFindings(result *store.WatcherAuditResult, j auditJob, verdict, deployed string, seen *time.Time, now time.Time) {
	f := store.Finding{Source: "audit", Repo: r.state.Name, JobID: j.ID, CommitSHA: j.head}
	emit := func(word string, resolve bool) {
		f.Word = word
		result.Changes = append(result.Changes, store.WatcherAuditChange{Finding: f, Resolve: resolve, Job: j.Job})
	}
	switch verdict {
	case "lost":
		emit("lost", false)
	case "wip", "merged":
		emit("lost", true)
	}
	// An outcome is a database fact. It does not depend on comparing the code with main.
	if j.Outcome != "" {
		emit("unjudged", true)
	} else if j.Status == store.StatusSucceeded && now.Sub(*j.FinishedAt) > 7*24*time.Hour {
		emit("unjudged", false)
	}
	if verdict == "wip" {
		emit("undeployed", true)
	}
	if verdict != "merged" || deployed == "" {
		return
	}
	match, err := r.git.contains(j.base, j.head, deployed)
	if err == nil && match == auditUnknown && deployed == j.base {
		// The exact starting commit cannot contain a nonempty change from itself.
		_, code, gitErr := r.git.run("diff", "--quiet", "--no-ext-diff", "--no-textconv", j.base, j.head, "--")
		if gitErr != nil || (code != 0 && code != 1) {
			err = errAuditGit
		} else if code == 1 {
			match = auditAbsent
		}
	}
	r.failed = r.failed || err != nil
	if match == auditPresent {
		emit("undeployed", true)
	} else if match == auditAbsent && seen != nil && now.Sub(*seen) > 24*time.Hour {
		emit("undeployed", false)
	}
}

func (r *auditRepo) auditMilestone(result *store.WatcherAuditResult, ms *store.Milestone, previous map[[2]string]store.WatcherAuditVerdict, now time.Time) {
	if r.main == "" {
		return
	}
	head, err := r.git.commit(auditBranch(ms.Branch))
	r.failed = r.failed || err != nil
	if head == "" {
		return
	}
	id := strconv.FormatInt(ms.ID, 10)
	key := "milestone:" + id
	seen := previous[[2]string{r.git.repo, key}].MergedSeenAt
	verdict := "unknown"
	if ms.Status == store.MilestoneOpen || now.Sub(*ms.ClosedAt) <= 48*time.Hour {
		verdict = "wip"
	} else {
		base, err := r.git.mergeBase(r.main, head)
		r.failed = r.failed || err != nil
		if base != "" {
			match, err := r.git.contains(base, head, r.main)
			r.failed = r.failed || err != nil
			switch {
			case match == auditPresent:
				verdict = "merged"
				seen = &now
			case match == auditAbsent && !r.rewritten && !r.failed && seen == nil:
				verdict = "lost"
			}
		}
	}
	result.Verdicts = append(result.Verdicts, store.WatcherAuditVerdict{
		Repo: r.git.repo, JobID: key, Verdict: verdict, MainSHA: r.main,
		MergedSeenAt: seen, CheckedAt: now,
	})
	if verdict == "lost" || verdict == "merged" || verdict == "wip" {
		result.Changes = append(result.Changes, store.WatcherAuditChange{
			Finding: store.Finding{Source: "audit", Word: "lost", Repo: r.state.Name, CommitSHA: head, MilestoneID: id},
			Resolve: verdict != "lost", Milestone: ms,
		})
	}
}

func (r *auditRepo) auditDeployment(cfg WatcherConfig, now time.Time, dry bool) string {
	for _, d := range cfg.Deployed {
		if !(PrepareStep{RepoGlob: d.RepoGlob}).Matches(r.git.repo) {
			continue
		}
		if d.Ref != "" {
			sha, err := r.git.commit(d.Ref)
			r.failed = r.failed || err != nil
			return sha
		}
		args, _ := json.Marshal(d.Command)
		key := fmt.Sprintf("%x", sha256.Sum256(args))
		if !dry {
			if sha := r.git.deployedCommand(d.Command); sha != "" {
				r.state.DeployKey, r.state.DeploySHA, r.state.DeployAt = key, sha, &now
				return sha
			}
		}
		if r.state.DeployKey == key && r.state.DeployAt != nil {
			age := now.Sub(*r.state.DeployAt)
			if age >= 0 && age < 36*time.Hour {
				sha, err := r.git.commit(r.state.DeploySHA)
				r.failed = r.failed || err != nil
				return sha
			}
		}
		return ""
	}
	return ""
}

func (m *Manager) watcherAuditStatus(st *WatcherStatus) error {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	repos, err := m.Store.WatcherAuditRepos(ctx, true)
	if err != nil {
		return err
	}
	now := m.Now()
	for _, repo := range repos {
		if !repo.Fresh || (repo.FreshUntil != nil && !now.Before(*repo.FreshUntil)) {
			st.RepositoriesNotFresh = append(st.RepositoriesNotFresh, repo.Name)
		}
	}
	sort.Strings(st.RepositoriesNotFresh)
	return nil
}
