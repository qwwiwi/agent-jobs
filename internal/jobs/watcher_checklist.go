package jobs

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"time"

	"github.com/qwwiwi/agent-jobs/internal/checklist"
	"github.com/qwwiwi/agent-jobs/internal/store"
)

const (
	watcherChecklistApprovalAge = 45 * 24 * time.Hour
	watcherChecklistCoverGrace  = 48 * time.Hour
)

// watchChecklist runs the daily checklist pass under the watcher runner's lock.
func (m *Manager) watchChecklist(ctx context.Context) error {
	now := m.Now()
	cfg := m.Config()
	if now.In(m.loc()).Hour() < cfg.DailyAt() {
		return nil
	}
	_, err := m.runChecklistPass(ctx, now, cfg.Watcher, false)
	return err
}

// WatcherChecklistResult summarizes a manual checklist pass or its read-only preview.
type WatcherChecklistResult struct {
	Rows     int
	Opened   []store.Finding
	Resolved int
}

func (m *Manager) runWatcherChecklistNow(ctx context.Context, dryRun bool) (WatcherChecklistResult, error) {
	now, cfg := m.Now(), m.Config().Watcher
	if dryRun {
		pass, err := m.scanWatcherChecklists(ctx, now, time.Duration(cfg.QuietDays)*24*time.Hour)
		return pass.result(), err
	}
	return m.runChecklistPass(ctx, now, cfg, true)
}

func (m *Manager) runChecklistPass(ctx context.Context, now time.Time, cfg WatcherConfig, manual bool) (WatcherChecklistResult, error) {
	local := now.In(m.loc())
	day := time.Date(local.Year(), local.Month(), local.Day(), 0, 0, 0, 0, local.Location())
	id, err := m.Store.StartChecklistPass(ctx, now, day, day.AddDate(0, 0, 1), manual)
	if err != nil || id == 0 {
		return WatcherChecklistResult{}, err
	}

	pass, err := m.scanWatcherChecklists(ctx, now, time.Duration(cfg.QuietDays)*24*time.Hour)
	if err == nil {
		err = m.Store.CompleteChecklistPass(ctx, id, pass.entries, pass.candidates, pass.resolved, m.Now())
	}
	if err != nil {
		return WatcherChecklistResult{}, errors.Join(err, m.Store.FailChecklistPass(id, m.Now()))
	}
	return pass.result(), nil
}

type watcherChecklistScan struct {
	entries    int
	candidates []store.Finding
	resolved   []string
}

func (p watcherChecklistScan) result() WatcherChecklistResult {
	return WatcherChecklistResult{Rows: p.entries, Opened: p.candidates[:min(len(p.candidates), store.ChecklistFindingLimit)],
		Resolved: len(p.resolved)}
}

func (m *Manager) scanWatcherChecklists(ctx context.Context, now time.Time, quietFor time.Duration) (pass watcherChecklistScan, err error) {
	repos, err := m.Store.ApprovalRepos()
	if err != nil {
		return pass, err
	}
	findings, err := m.Findings("all", watcherChecklist)
	if err != nil {
		return pass, err
	}
	byFolder := make(map[string][]store.Finding)
	status := make(map[string]string)
	folderCount := make(map[string]int)
	for _, f := range findings {
		byFolder[f.Repo] = append(byFolder[f.Repo], f)
		status[f.Key] = f.Status
	}
	for _, repo := range repos {
		folderCount[filepath.Base(repo)]++
	}
	for _, repo := range repos {
		if err := ctx.Err(); err != nil {
			return pass, err
		}
		last, err := m.Store.LatestApproval(repo)
		if err != nil {
			return pass, err
		}
		if last == nil {
			continue
		}
		rows, err := m.watcherChecklistRows(ctx, repo, last, now, quietFor)
		if err != nil {
			return pass, err
		}
		folder := filepath.Base(repo)
		repoID := checklist.SHA256Hex([]byte(repo))
		legacy := pass.reconcile(repoID, last, rows, byFolder[folder], folderCount[folder] == 1)
		for _, row := range rows {
			if row.word == "" {
				continue
			}
			f := store.Finding{Source: watcherChecklist, Word: row.word, Repo: folder,
				ChecklistID: last.ChecklistID, ChecklistVersion: last.Version, RowID: row.id}
			f.Key = watcherChecklistKey(repoID, f)
			if key, ok := legacy[f.Key]; ok {
				f.Key = key
			}
			if seen := status[f.Key]; seen == "" || seen == "resolved" {
				pass.candidates = append(pass.candidates, f)
			}
		}
		pass.entries += len(rows)
	}
	return pass, nil
}

// watcherChecklistKey distinguishes repositories with the same folder name without retaining
// the full path in a finding. The caller supplies its digest as the key's repository identity.
func watcherChecklistKey(repoID string, f store.Finding) string {
	f.Repo = repoID
	key, _ := f.DeriveKey()
	return key
}

type watcherChecklistRow struct {
	id   string
	word string
}

// reconcile closes superseded findings and those whose word no longer applies to a checked row.
// A nil row list represents an approval that could not be checked. For imported keys, only a
// unique repository folder gives enough information to identify their repository.
func (p *watcherChecklistScan) reconcile(repoID string, a *store.ChecklistApproval, rows []watcherChecklistRow,
	findings []store.Finding, uniqueFolder bool) map[string]string {
	words := make(map[string]string, len(rows))
	for _, row := range rows {
		words[row.id] = row.word
	}
	legacy, native := map[string]string{}, map[string]bool{}
	for _, f := range findings {
		key := watcherChecklistKey(repoID, f)
		if f.Key == key {
			native[key] = true
		} else {
			importKey, err := f.DeriveKey()
			if !uniqueFolder || err != nil || f.Key != importKey {
				continue
			}
			legacy[key] = importKey
		}
		if f.Status != "open" && f.Status != "taken" {
			continue
		}
		if f.ChecklistID != a.ChecklistID || f.ChecklistVersion != a.Version ||
			(rows != nil && words[f.RowID] != f.Word) {
			p.resolved = append(p.resolved, f.Key)
		}
	}
	for key := range native {
		delete(legacy, key)
	}
	return legacy
}

func (m *Manager) watcherChecklistRows(ctx context.Context, repo string, a *store.ChecklistApproval, now time.Time,
	quietFor time.Duration) ([]watcherChecklistRow, error) {
	age := now.Sub(a.ApprovedAt)
	if age < 0 {
		return nil, nil
	}
	if age > watcherChecklistApprovalAge {
		return []watcherChecklistRow{}, nil
	}
	gate, err := m.Store.GateRepoOf(repo)
	if err != nil {
		return nil, err
	}
	if a.Seq <= gate.RetiredSeq || a.Seq == gate.ShippedSeq {
		return []watcherChecklistRow{}, nil
	}

	// As in the merge gate, a missing, unreadable or edited file supplies no valid approval.
	// ChecklistStatus checks the hash of the pair against the stored approval.
	files, err := checklist.Read(repo)
	if err != nil || files.Checklist == nil || files.Brief == nil {
		return nil, nil
	}
	text, _ := Redact(string(files.Checklist))
	c, err := checklist.Parse(text)
	if err != nil {
		return nil, nil
	}
	valid, _, _, latest, err := m.ChecklistStatus(repo, c, files.Brief)
	if err != nil || !valid || latest.Seq != a.Seq {
		return nil, err
	}
	coverage, err := m.watcherChecklistCoverage(ctx, a, c)
	if err != nil {
		return nil, err
	}
	rows := make([]watcherChecklistRow, 0, len(c.Rows))
	for _, row := range c.Rows {
		if !row.Live() {
			continue
		}
		state := coverage[row.ID]
		word := ""
		switch {
		case state.done || state.active:
		case !state.covered && age >= watcherChecklistCoverGrace:
			word = "uncovered"
		case !state.unknownFinish && !state.finished.IsZero() && now.Sub(state.finished) > quietFor:
			word = "quiet"
		}
		rows = append(rows, watcherChecklistRow{id: row.ID, word: word})
	}
	return rows, nil
}

type watcherRowCoverage struct {
	covered       bool
	active        bool
	done          bool
	unknownFinish bool
	finished      time.Time
}

func (m *Manager) watcherChecklistCoverage(ctx context.Context, a *store.ChecklistApproval, current *checklist.Checklist) (map[string]watcherRowCoverage, error) {
	jobs, err := m.Store.CoverJobs(a.Repo, a.ChecklistID)
	if err != nil {
		return nil, err
	}
	coverage := make(map[string]watcherRowCoverage)
	for _, job := range jobs {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		active := job.Status == store.StatusQueued || job.Status == store.StatusRunning || job.Status == store.StatusStopped
		if !active && job.Outcome == "discarded" {
			continue
		}
		for _, id := range job.Covers {
			row := coverage[id]
			row.active = row.active || active
			row.covered = true
			if !active {
				if job.FinishedAt == nil {
					row.unknownFinish = true
				} else if job.FinishedAt.After(row.finished) {
					row.finished = *job.FinishedAt
				}
			}
			coverage[id] = row
		}
		switch job.Outcome {
		case "accepted", "extended", "reworked":
			if active {
				continue
			}
			report, err := m.readPriorReport(job.ID)
			if errors.Is(err, os.ErrNotExist) || errors.Is(err, ErrNotRegular) {
				continue
			}
			if err != nil {
				return nil, err
			}
			for _, line := range ParseRequirements(report, job.Covers).Lines {
				if line.Status == "done" && slices.Contains(job.Covers, line.ID) &&
					watcherReportCoversCurrentRow(job.Contract, current, line.ID) {
					markWatcherChecklistDone(coverage, line.ID)
				}
			}
		}
	}

	v, err := m.Store.LatestVerdict(a.Repo, a.ChecklistID, "")
	if err != nil {
		return nil, err
	}
	if v != nil && v.Version == a.Version && v.ChecklistSHA256 == a.ChecklistSHA256 {
		output, err := verdictOutput(v)
		if err != nil {
			return nil, errors.New("invalid stored checklist verdict")
		}
		for _, requirement := range output.Requirements {
			if requirement.Verdict == "met" {
				markWatcherChecklistDone(coverage, requirement.ID)
			}
		}
	}
	waivers, err := m.Store.Waivers(a.Repo, a.ChecklistID, a.ChecklistSHA256, a.Version)
	if err != nil {
		return nil, err
	}
	for _, w := range waivers {
		markWatcherChecklistDone(coverage, w.Requirement)
	}
	return coverage, nil
}

func watcherReportCoversCurrentRow(contract store.CoverContract, current *checklist.Checklist, id string) bool {
	row, ok := current.Row(id)
	if !ok {
		return false
	}
	for _, covered := range contract.Rows {
		if covered.ID == id {
			return covered.Verbatim == row.Verbatim && covered.Contract == row.Contract &&
				covered.PlaceholderOK == row.PlaceholderOK
		}
	}
	// Older job records may lack row snapshots. Only the matching version can prove coverage.
	return len(contract.Rows) == 0 && contract.Version == current.Version
}

func markWatcherChecklistDone(coverage map[string]watcherRowCoverage, id string) {
	row := coverage[id]
	row.done = true
	coverage[id] = row
}
