package jobs

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/qwwiwi/agent-jobs/internal/checklist"
	"github.com/qwwiwi/agent-jobs/internal/store"
)

const watcherChecklistQuote = "SYNTHETIC_WATCHER_CHECKLIST_QUOTE"

func watcherChecklistFixture(t *testing.T, rows string, age time.Duration) (*Manager, string) {
	t.Helper()
	m := newWatcher(t)
	m.Cfg.Watcher.QuietDays = 7
	m.Cfg.DailyHour = new(int)
	repo := briefRepo(t)
	watcherChecklistFile(t, repo, 1, rows)
	if age >= 0 {
		watcherApproveChecklist(t, m, repo, age)
	}
	return m, repo
}

func watcherChecklistFile(t *testing.T, repo string, version int, rows string) {
	t.Helper()
	text := fmt.Sprintf("# Checklist\n\n- id: demo\n- brief: brief/BRIEF.md\n- version: %d\n- approved: no\n\n%s\n|---|---|---|---|\n%s", version, checklist.TableHeader, rows)
	if err := os.WriteFile(checklist.ChecklistPath(repo), []byte(text), 0o600); err != nil {
		t.Fatal(err)
	}
}

func watcherApproveChecklist(t *testing.T, m *Manager, repo string, age time.Duration) {
	t.Helper()
	clock := m.Now
	m.Now = func() time.Time { return clock().Add(-age) }
	defer func() { m.Now = clock }()
	approveBrief(t, m, repo)
}

func watcherRows(n int) string {
	var rows strings.Builder
	for i := 1; i <= n; i++ {
		fmt.Fprintf(&rows, "| R%02d | %s %d | live | synthetic |\n", i, watcherChecklistQuote, i)
	}
	return rows.String()
}

func watcherChecklistJob(t *testing.T, m *Manager, repo, id, status, outcome string, age time.Duration, report string, covers ...string) {
	t.Helper()
	end := m.Now().Add(-age)
	j := &store.Job{ID: id, Agent: m.Agent, RepoPath: mainWorktree(repo), Kind: "fix", Status: status,
		CreatedAt: end.Add(-time.Hour), CoverContract: &store.CoverContract{ChecklistID: "demo", Version: 1},
		Covers: covers, Outcome: outcome}
	files, err := checklist.Read(j.RepoPath)
	if err != nil {
		t.Fatal(err)
	}
	contract, err := checklist.Parse(string(files.Checklist))
	if err != nil {
		t.Fatal(err)
	}
	if contract.Version == j.CoverContract.Version {
		for _, row := range contract.Rows {
			if slices.Contains(covers, row.ID) {
				j.CoverContract.Rows = append(j.CoverContract.Rows, store.CoverRow{
					ID: row.ID, Verbatim: row.Verbatim, Contract: row.Contract, PlaceholderOK: row.PlaceholderOK,
				})
			}
		}
	}
	if status == store.StatusSucceeded || status == store.StatusStopped {
		j.StartedAt, j.FinishedAt = &j.CreatedAt, &end
	}
	if err := m.Store.Insert(j); err != nil {
		t.Fatal(err)
	}
	if report != "" {
		if err := os.MkdirAll(m.JobDir(id), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(m.JobDir(id), "report.md"), []byte(report), 0o600); err != nil {
			t.Fatal(err)
		}
	}
}

func runChecklistWatcher(t *testing.T, m *Manager) {
	t.Helper()
	if err := m.runWatcherParts(context.Background(), []string{watcherChecklist}); err != nil {
		t.Fatal(err)
	}
}

func checklistWatcherFindings(t *testing.T, m *Manager, status string, want ...string) []store.Finding {
	t.Helper()
	findings, err := m.Findings(status, watcherChecklist)
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, f := range findings {
		got = append(got, fmt.Sprintf("%s %s v%d", f.Word, f.RowID, f.ChecklistVersion))
	}
	if !slices.Equal(got, want) {
		t.Fatalf("%s findings = %v, want %v", status, got, want)
	}
	return findings
}

func watcherChecklistNextDay(m *Manager) {
	next := m.Now().AddDate(0, 0, 1)
	m.Now = func() time.Time { return next }
}

func TestWatcherChecklistUncoveredAfter48h(t *testing.T) {
	for _, age := range []time.Duration{48*time.Hour - time.Second, 48 * time.Hour, 45 * 24 * time.Hour, 45*24*time.Hour + time.Second} {
		t.Run(age.String(), func(t *testing.T) {
			m, _ := watcherChecklistFixture(t, watcherRows(1), age)
			runChecklistWatcher(t, m)
			if age >= 48*time.Hour && age <= 45*24*time.Hour {
				checklistWatcherFindings(t, m, "open", "uncovered R01 v1")
			} else {
				checklistWatcherFindings(t, m, "open")
			}
		})
	}
}

func TestWatcherChecklistDiscardedJobDoesNotCover(t *testing.T) {
	m, repo := watcherChecklistFixture(t, watcherRows(3), 72*time.Hour)
	watcherChecklistJob(t, m, repo, "discarded", store.StatusSucceeded, "discarded", 30*24*time.Hour, "", "R01")
	watcherChecklistJob(t, m, repo, "unjudged", store.StatusSucceeded, "", time.Hour, "", "R02")
	if err := m.Store.Insert(&store.Job{ID: "untimed-cancel", Agent: m.Agent, RepoPath: mainWorktree(repo), Kind: "fix",
		Status: store.StatusCancelled, CreatedAt: m.Now(), Covers: []string{"R03"},
		CoverContract: &store.CoverContract{ChecklistID: "demo", Version: 1}}); err != nil {
		t.Fatal(err)
	}
	runChecklistWatcher(t, m)
	checklistWatcherFindings(t, m, "open", "uncovered R01 v1")
}

func TestWatcherChecklistQuietAfterQuietDays(t *testing.T) {
	m, repo := watcherChecklistFixture(t, watcherRows(2), 72*time.Hour)
	m.Cfg.Watcher.QuietDays = 3
	watcherChecklistJob(t, m, repo, "old", store.StatusSucceeded, "", 72*time.Hour+time.Second, "", "R01", "R02")
	watcherChecklistJob(t, m, repo, "boundary", store.StatusSucceeded, "", 72*time.Hour, "", "R02")
	runChecklistWatcher(t, m)
	checklistWatcherFindings(t, m, "open", "quiet R01 v1")

	watcherChecklistJob(t, m, repo, "fresh", store.StatusSucceeded, "", 0, "", "R01", "R02")
	watcherChecklistNextDay(m)
	runChecklistWatcher(t, m)
	checklistWatcherFindings(t, m, "open")
	checklistWatcherFindings(t, m, "resolved", "quiet R01 v1")
}

func TestWatcherChecklistRunningJobIsNotQuiet(t *testing.T) {
	m, repo := watcherChecklistFixture(t, watcherRows(4), 72*time.Hour)
	watcherChecklistJob(t, m, repo, "old", store.StatusSucceeded, "", 8*24*time.Hour, "", "R01", "R02", "R03", "R04")
	watcherChecklistJob(t, m, repo, "running", store.StatusRunning, "", 0, "", "R01")
	watcherChecklistJob(t, m, repo, "queued", store.StatusQueued, "", 0, "", "R02")
	watcherChecklistJob(t, m, repo, "stopped", store.StatusStopped, "", 0, "", "R03")
	runChecklistWatcher(t, m)
	checklistWatcherFindings(t, m, "open", "quiet R04 v1")
}

func TestWatcherChecklistDoneByReportVerdictOrWaiver(t *testing.T) {
	m, repo := watcherChecklistFixture(t, watcherRows(8), 72*time.Hour)
	runChecklistWatcher(t, m)
	checklistWatcherFindings(t, m, "open", "uncovered R01 v1", "uncovered R02 v1", "uncovered R03 v1",
		"uncovered R04 v1", "uncovered R05 v1", "uncovered R06 v1", "uncovered R07 v1", "uncovered R08 v1")

	main := mainWorktree(repo)
	approval, err := m.Store.LatestApproval(main)
	if err != nil {
		t.Fatal(err)
	}
	report := "## Findings / Changes\n\n### Requirements\n\n- %s · done · Synthetic evidence\n- R08 · done · Outside covers\n"
	for i, outcome := range []string{"accepted", "extended", "reworked", "discarded", ""} {
		id := fmt.Sprintf("R%02d", i+1)
		watcherChecklistJob(t, m, repo, "report-"+id, store.StatusSucceeded, outcome, 8*24*time.Hour, fmt.Sprintf(report, id), id)
	}
	if err := m.Store.PutWaiver(store.Waiver{Repo: main, ChecklistID: approval.ChecklistID, ChecklistVersion: approval.Version,
		ChecklistSHA256: approval.ChecklistSHA256, Requirement: "R06", Quote: "Synthetic waiver", CreatedAt: m.Now()}); err != nil {
		t.Fatal(err)
	}
	const token = "synthetic-judge-claim"
	if err := m.Store.Insert(&store.Job{ID: "synthetic-judge", Agent: m.Agent, RepoPath: main, Kind: KindJudge,
		Status: store.StatusQueued, CreatedAt: m.Now()}); err != nil {
		t.Fatal(err)
	}
	if err := m.Store.Claim("synthetic-judge", token, m.Now()); err != nil {
		t.Fatal(err)
	}
	if _, err := m.Store.PutVerdict(token, store.JudgeVerdict{JobID: "synthetic-judge", Repo: main, SHA: gitT(t, main, "rev-parse", "HEAD"),
		ChecklistID: approval.ChecklistID, Version: approval.Version, ChecklistSHA256: approval.ChecklistSHA256, CreatedAt: m.Now(),
		Verdict: JudgeOutput{Requirements: []JudgeRequirement{{ID: "R07", Verdict: "met"}, {ID: "R08", Verdict: "partial"}}}}); err != nil {
		t.Fatal(err)
	}
	watcherChecklistNextDay(m)
	runChecklistWatcher(t, m)
	checklistWatcherFindings(t, m, "open", "uncovered R04 v1", "uncovered R08 v1", "quiet R05 v1")
	checklistWatcherFindings(t, m, "resolved", "uncovered R01 v1", "uncovered R02 v1", "uncovered R03 v1",
		"uncovered R05 v1", "uncovered R06 v1", "uncovered R07 v1")
}

func TestWatcherChecklistOnlyLiveRows(t *testing.T) {
	rows := watcherRows(1) + "| R02 | deferred row | deferred | synthetic |\n" +
		"| R03 | dropped row | dropped | synthetic |\n| D01 | constraint row | live | synthetic |\n" +
		"| R01i | implied row | live placeholder-ok | synthetic |\n| G01 | added row | live | synthetic |\n"
	m, _ := watcherChecklistFixture(t, rows, 72*time.Hour)
	runChecklistWatcher(t, m)
	checklistWatcherFindings(t, m, "open", "uncovered R01 v1", "uncovered R01i v1", "uncovered G01 v1")
}

func TestWatcherChecklistSkipsUnapprovedVoidedShippedRetired(t *testing.T) {
	for _, reason := range []string{"unapproved", "edited", "voided", "shipped", "retired"} {
		t.Run(reason, func(t *testing.T) {
			age := 72 * time.Hour
			if reason == "unapproved" {
				age = -1
			}
			m, repo := watcherChecklistFixture(t, watcherRows(1), age)
			main := mainWorktree(repo)
			switch reason {
			case "edited":
				watcherChecklistFile(t, repo, 2, watcherRows(1))
			case "voided":
				putSlicing(t, m, repo, "synthetic unmapped row")
			case "shipped":
				a, err := m.Store.LatestApproval(main)
				if err != nil {
					t.Fatal(err)
				}
				if err := m.Store.MarkGateShipped(main, a.Seq, gitT(t, main, "rev-parse", "HEAD"), m.Now()); err != nil {
					t.Fatal(err)
				}
			case "retired":
				if _, err := m.Store.RetireGateRepo(main); err != nil {
					t.Fatal(err)
				}
			}
			control := briefRepo(t)
			watcherChecklistFile(t, control, 2, watcherRows(1))
			watcherApproveChecklist(t, m, control, 72*time.Hour)
			runChecklistWatcher(t, m)
			checklistWatcherFindings(t, m, "open", "uncovered R01 v2")
		})
	}
}

func TestWatcherChecklistResolvedByNewApproval(t *testing.T) {
	m, repo := watcherChecklistFixture(t, watcherRows(2), 72*time.Hour)
	runChecklistWatcher(t, m)
	first := checklistWatcherFindings(t, m, "open", "uncovered R01 v1", "uncovered R02 v1")
	if _, err := m.Store.SetFinding(first[0].ID, "taken", nil, nil, m.Now()); err != nil {
		t.Fatal(err)
	}
	if _, err := m.Store.SetFinding(first[1].ID, "dismissed", new("synthetic judgement"), nil, m.Now()); err != nil {
		t.Fatal(err)
	}
	watcherChecklistNextDay(m)
	watcherChecklistFile(t, repo, 2, watcherRows(1))
	watcherApproveChecklist(t, m, repo, 0)
	runChecklistWatcher(t, m)
	checklistWatcherFindings(t, m, "open")
	checklistWatcherFindings(t, m, "resolved", "uncovered R01 v1")
	checklistWatcherFindings(t, m, "dismissed", "uncovered R02 v1")

	watcherChecklistNextDay(m)
	watcherChecklistNextDay(m)
	runChecklistWatcher(t, m)
	checklistWatcherFindings(t, m, "open", "uncovered R01 v2")
}

func TestWatcherChecklistFindingHoldsNoQuote(t *testing.T) {
	m, repo := watcherChecklistFixture(t, watcherRows(1), 72*time.Hour)
	runChecklistWatcher(t, m)
	f := checklistWatcherFindings(t, m, "open", "uncovered R01 v1")[0]
	data, err := json.Marshal(f)
	if err != nil {
		t.Fatal(err)
	}
	if f.Repo != filepath.Base(mainWorktree(repo)) || f.ChecklistID != "demo" ||
		strings.Contains(string(data), watcherChecklistQuote) || strings.Contains(string(data), repo) ||
		f.Quote != "" || f.What != "" || f.Note != "" {
		t.Fatalf("finding contains unexpected data: %s", data)
	}
}

func TestWatcherChecklistCapPerRun(t *testing.T) {
	m, repo := watcherChecklistFixture(t, watcherRows(13), 72*time.Hour)
	other := briefRepo(t)
	watcherChecklistFile(t, other, 1, watcherRows(12))
	watcherApproveChecklist(t, m, other, 72*time.Hour)

	assertCount := func(want int) {
		t.Helper()
		f, err := m.Findings("open", watcherChecklist)
		if err != nil || len(f) != want {
			t.Fatalf("open finding count = %d, want %d (error %v)", len(f), want, err)
		}
	}
	runChecklistWatcher(t, m)
	assertCount(20)
	runChecklistWatcher(t, m)
	assertCount(20)
	watcherChecklistJob(t, m, repo, "fresh-cover", store.StatusQueued, "", 0, "", "R01")
	watcherChecklistNextDay(m)
	runChecklistWatcher(t, m)
	assertCount(24)
	checklistWatcherFindings(t, m, "resolved", "uncovered R01 v1")
}

func TestWatcherChecklistResolvesInactiveApproval(t *testing.T) {
	for _, reason := range []string{"shipped", "retired", "expired"} {
		t.Run(reason, func(t *testing.T) {
			m, repo := watcherChecklistFixture(t, watcherRows(2), 44*24*time.Hour)
			runChecklistWatcher(t, m)
			opened := checklistWatcherFindings(t, m, "open", "uncovered R01 v1", "uncovered R02 v1")
			if _, err := m.Store.SetFinding(opened[1].ID, "taken", nil, nil, m.Now()); err != nil {
				t.Fatal(err)
			}
			main := mainWorktree(repo)
			a, err := m.Store.LatestApproval(main)
			if err != nil {
				t.Fatal(err)
			}
			switch reason {
			case "shipped":
				err = m.Store.MarkGateShipped(main, a.Seq, gitT(t, main, "rev-parse", "HEAD"), m.Now())
			case "retired":
				_, err = m.Store.RetireGateRepo(main)
			case "expired":
				watcherChecklistNextDay(m)
			}
			if err != nil {
				t.Fatal(err)
			}
			watcherChecklistNextDay(m)
			runChecklistWatcher(t, m)
			checklistWatcherFindings(t, m, "resolved", "uncovered R01 v1", "uncovered R02 v1")
		})
	}
}

func TestWatcherChecklistOlderReportCannotCompleteChangedRow(t *testing.T) {
	m, repo := watcherChecklistFixture(t, watcherRows(2), 72*time.Hour)
	report := "## Findings / Changes\n\n### Requirements\n\n- R01 · done · Synthetic evidence\n- R02 · done · Synthetic evidence\n"
	watcherChecklistJob(t, m, repo, "older-report", store.StatusSucceeded, "accepted", 8*24*time.Hour, report, "R01", "R02")
	watcherChecklistFile(t, repo, 2, "| R01 | Changed synthetic requirement | live | synthetic |\n"+strings.SplitAfter(watcherRows(2), "\n")[1])
	watcherApproveChecklist(t, m, repo, 72*time.Hour)
	runChecklistWatcher(t, m)
	checklistWatcherFindings(t, m, "open", "quiet R01 v2")
}
