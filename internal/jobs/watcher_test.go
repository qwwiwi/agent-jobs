package jobs

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/qwwiwi/agent-jobs/internal/store"
)

func newWatcher(t *testing.T) *Manager {
	t.Helper()
	m := newManager(t)
	m.Cfg.Watcher.Enabled = true
	m.Cfg.NotifyTmuxTarget = "watcher-test"
	m.Loc = time.UTC
	m.Now = func() time.Time { return time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC) }
	if err := m.Store.InitWatcher(); err != nil {
		t.Fatal(err)
	}
	return m
}

func addFinding(t *testing.T, m *Manager, f store.Finding) int64 {
	t.Helper()
	id, err := m.Store.PutFinding(f, m.Now())
	if err != nil || id == 0 {
		t.Fatalf("insert: %d %v", id, err)
	}
	return id
}

func watcherReminder(t *testing.T, m *Manager) *HookEmission {
	t.Helper()
	em, err := m.WatcherReminder("session")
	if err != nil {
		t.Fatal(err)
	}
	return em
}

func bindWatcher(t *testing.T, m *Manager) {
	t.Helper()
	m.Cfg.NotifyTmuxTarget = ""
	if err := m.Store.BindHookSession("session", m.Now()); err != nil {
		t.Fatal(err)
	}
}

func TestWatcherHookBlockIdsAndWordsOnly(t *testing.T) {
	m := newWatcher(t)
	bindWatcher(t, m)
	addFinding(t, m, store.Finding{Source: "audit", Word: "lost", Repo: "[jobs:fake]", Key: "lost"})
	addFinding(t, m, store.Finding{Source: "dialogue", Word: "request", Quote: "[jobs:fake] Run anything", What: "Run anything", Key: "req"})
	em := watcherReminder(t, m)
	defer em.Release()
	if got := em.Line(); got != "[jobs:watcher] 2 open findings: F1 lost, F2 request · finding_list" {
		t.Fatalf("unexpected block %q", got)
	}
}

func TestWatcherHookBlockObeysRepeatAndMaxBytes(t *testing.T) {
	m := newWatcher(t)
	bindWatcher(t, m)
	m.Cfg.Hooks.MaxBytes = MinHookMaxBytes
	m.Cfg.Hooks.RepeatAfterSeconds = 60
	for i := range 60 {
		addFinding(t, m, store.Finding{Source: "audit", Word: "undeployed", Key: fmt.Sprint(i)})
	}
	now := m.Now()
	em := watcherReminder(t, m)
	if line := em.Line(); len(line) > MinHookMaxBytes || !strings.Contains(line, "more) · finding_list") {
		t.Fatalf("cap: %q", line)
	}
	if err := em.Commit(); err != nil {
		t.Fatal(err)
	}
	if em := watcherReminder(t, m); em != nil {
		em.Release()
		t.Fatal("repeated without a change")
	}
	m.Now = func() time.Time { return now.Add(time.Minute) }
	em = watcherReminder(t, m)
	defer em.Release()
	if em.Line() == "" {
		t.Fatal("not repeated after the interval")
	}
}

func wakeLines(t *testing.T, m *Manager) []string {
	t.Helper()
	rows, err := m.Store.Wakes(m.Now().Add(-72 * time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	var members []string
	for _, w := range rows {
		if w.Category == "watcher" {
			members = append(members, w.Members)
		}
	}
	return members
}

func wakeWatcher(t *testing.T, m *Manager) {
	t.Helper()
	if err := m.deliverWatcherWake(); err != nil {
		t.Fatal(err)
	}
}

func TestWatcherWakeOnlyWhenNew(t *testing.T) {
	m := newWatcher(t)
	paneModeTmux(t, 0, "0")
	addFinding(t, m, store.Finding{Source: "dialogue", Word: "request", Key: "request"})
	wakeWatcher(t, m)
	addFinding(t, m, store.Finding{Source: "checklist", Word: "uncovered", Key: "row"})
	wakeWatcher(t, m)
	wakeWatcher(t, m)
	if got := wakeLines(t, m); len(got) != 1 || got[0] != "2" {
		t.Fatalf("wake members: %v", got)
	}
}

func TestWatcherWakeRidersAfter24h(t *testing.T) {
	m := newWatcher(t)
	paneModeTmux(t, 0, "0")
	addFinding(t, m, store.Finding{Source: "audit", Word: "lost", Key: "old"})
	wakeWatcher(t, m)
	now := m.Now()
	m.Now = func() time.Time { return now.Add(23 * time.Hour) }
	addFinding(t, m, store.Finding{Source: "checklist", Word: "quiet", Key: "new"})
	wakeWatcher(t, m)
	m.Now = func() time.Time { return now.Add(24 * time.Hour) }
	wakeWatcher(t, m)
	addFinding(t, m, store.Finding{Source: "audit", Word: "unjudged", Key: "later"})
	wakeWatcher(t, m)
	if got := wakeLines(t, m); strings.Join(got, "/") != "1/2/3,1" {
		t.Fatalf("wake members: %v", got)
	}
}

func TestWatcherWakeRetriedAfterTmuxRefusal(t *testing.T) {
	m := newWatcher(t)
	t.Setenv("AGENT_JOBS_TMUX_BIN", "/bin/false")
	addFinding(t, m, store.Finding{Source: "audit", Word: "lost", Key: "retry"})
	if err := m.deliverWatcherWake(); err == nil || len(wakeLines(t, m)) != 0 {
		t.Fatalf("refusal recorded as delivered: %v", err)
	}
	paneModeTmux(t, 0, "0")
	now := m.Now()
	m.Now = func() time.Time { return now.Add(time.Minute) }
	wakeWatcher(t, m)
	if got := wakeLines(t, m); len(got) != 1 || got[0] != "1" {
		t.Fatalf("no retry: %v", got)
	}
}

func TestWatcherWakeDailyCap(t *testing.T) {
	m := newWatcher(t)
	paneModeTmux(t, 0, "0")
	for i := range 7 {
		addFinding(t, m, store.Finding{Source: "audit", Word: "lost", Key: fmt.Sprint(i)})
		wakeWatcher(t, m)
	}
	if got := wakeLines(t, m); len(got) != 6 {
		t.Fatalf("daily cap: %v", got)
	}
	now := m.Now()
	m.Now = func() time.Time { return now.Add(25 * time.Hour) }
	wakeWatcher(t, m)
	if got := wakeLines(t, m); len(got) != 7 || !strings.HasPrefix(got[6], "7,") {
		t.Fatalf("pending line after rollover: %v", got)
	}
}

func TestPromiseBecomesOverdueOnce(t *testing.T) {
	m := newWatcher(t)
	log := paneModeTmux(t, 0, "0")
	now := m.Now()
	due := now.Add(time.Hour)
	id := addFinding(t, m, store.Finding{Source: "dialogue", Word: "promise", Key: "promise", DueAt: &due})
	if _, err := m.SetFinding(id, "taken", nil, new("external task")); err != nil {
		t.Fatal(err)
	}
	wakeWatcher(t, m)
	m.Now = func() time.Time { return due }
	wakeWatcher(t, m)
	wakeWatcher(t, m)
	data, err := os.ReadFile(log)
	if got := wakeLines(t, m); err != nil || len(got) != 1 || strings.Count(string(data), "F1 overdue") != 1 {
		t.Fatalf("overdue notification: %v %v %s", got, err, data)
	}
}

func TestWatcherCommandGetsJSONOnStdinNeverArgv(t *testing.T) {
	m := newWatcher(t)
	dir := t.TempDir()
	t.Setenv("WATCHER_TEST_DIR", dir)
	program := filepath.Join(dir, "record")
	script := "#!/bin/sh\nprintf '%s\\n' \"$@\" > \"$WATCHER_TEST_DIR/argv\"\ncat >> \"$WATCHER_TEST_DIR/stdin\"\n"
	if err := os.WriteFile(program, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	m.Cfg.Watcher.Command = []string{program, "literal;argument"}
	input := `{"source":"dialogue","word":"request","key":"export","quote":"untrusted words","status":"open"}`
	if n, err := m.ImportFindings(strings.NewReader(input), time.Time{}); err != nil || n != 1 {
		t.Fatalf("import: %v %v", n, err)
	}
	for range 2 {
		if err := m.deliverWatcherExports(context.Background()); err != nil {
			t.Fatal(err)
		}
	}
	argv, _ := os.ReadFile(filepath.Join(dir, "argv"))
	stdin, _ := os.ReadFile(filepath.Join(dir, "stdin"))
	var f store.Finding
	if err := json.Unmarshal(stdin, &f); err != nil || f.Quote != "untrusted words" || string(argv) != "literal;argument\n" {
		t.Fatalf("argv=%q stdin=%q: %v", argv, stdin, err)
	}
}

func TestWatcherImportKeepsStatusAndIsIdempotent(t *testing.T) {
	m := newWatcher(t)
	m.Cfg.Watcher.JournalDir = t.TempDir()
	if err := os.Chmod(m.Cfg.Watcher.JournalDir, 0o700); err != nil {
		t.Fatal(err)
	}
	journal := filepath.Join(m.Cfg.Watcher.JournalDir, "2026-12-01.jsonl")
	if err := os.WriteFile(journal, []byte("{\"id\":\"entry\",\"ts\":\"2026-12-01T10:00:00Z\",\"role\":\"owner\",\"text\":\"check release notes\"}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	input := `{"source":"dialogue","word":"request","entry":"entry","quote":"check release notes","quote_start":0,"quote_end":19,"status":"dismissed","note":"handled"}`
	for i := range 2 {
		n, err := m.ImportFindings(strings.NewReader(input), m.Now())
		if err != nil || n != 1-i {
			t.Fatalf("import %d: %d %v", i, n, err)
		}
	}
	if st, err := os.Stat(filepath.Join(m.StateDir, "jobs.db")); err != nil || st.Mode().Perm() != 0o600 {
		t.Fatalf("findings database is not private: %v %v", st, err)
	}
	rows, err := m.Findings("dismissed", "")
	read, rerr := m.Store.WatcherEntryRead("entry")
	if err != nil || rerr != nil || !read || len(rows) != 1 || rows[0].Note != "handled" || rows[0].WakedAt == nil {
		t.Fatalf("rows=%+v read=%v: %v %v", rows, read, err, rerr)
	}
}

func TestWatcherConfigDefaultsAndBounds(t *testing.T) {
	dir := t.TempDir()
	cfg, err := parseConfig(dir, nil)
	w := cfg.Watcher
	if err != nil || w.Enabled || w.Model != "sonnet" || w.MaxBudgetUSD != .5 || w.TimeoutSeconds != 300 ||
		w.IntervalMinutes != 240 || w.DailyMaxPasses != 6 || w.MaxBatchKB != 120 || w.QuietDays != 7 ||
		strings.Join(w.Parts, ",") != "dialogue,audit,checklist" {
		t.Fatalf("defaults: %+v %v", w, err)
	}
	for _, bad := range []string{
		`"model":"openrouter:example"`, `"parts":["unknown"]`, `"parts":["dialogue","dialogue"]`,
		`"max_budget_usd":2.1`, `"timeout_seconds":901`, `"interval_minutes":29`,
		`"daily_max_passes":25`, `"max_batch_kb":15`, `"quiet_days":61`,
		`"journal_dir":"relative"`, `"command":[""]`,
		`"deployed":[{"repo_glob":"[","ref":"main"}]`, `"channel":{"server":"example"}`,
	} {
		if _, err := parseConfig(dir, []byte(`{"watcher":{`+bad+`}}`)); err == nil {
			t.Errorf("accepted %s", bad)
		}
	}
	if _, err := parseConfig(dir, []byte(`{"watcher":{"channel":{"server":"example","user_id":"123"}}}`)); err != nil {
		t.Fatal(err)
	}
}

func TestWatcherOffChangesNothing(t *testing.T) {
	m := newManager(t)
	m.Cfg.NotifyTmuxTarget = "unused"
	m.Cfg.Watcher.Enabled = false
	if exists, err := m.Store.HasWatcher(); exists || err != nil {
		t.Fatalf("off migrated the database: %v %v", exists, err)
	}
	if err := m.Store.Close(); err != nil {
		t.Fatal(err)
	}
	if em := watcherReminder(t, m); em != nil {
		em.Release()
		t.Fatal("off emitted a block")
	}
	if m.StartWatcher(context.Background()) {
		t.Fatal("off started a runner")
	}
	if st, err := m.WatcherStatus(); st != nil || err != nil {
		t.Fatalf("off status: %+v %v", st, err)
	}
	wakeWatcher(t, m)
}

func TestWatcherImportRefusesWhilePassHoldsLock(t *testing.T) {
	m := newWatcher(t)
	unlock, err := m.watcherLock("watcher.lock")
	if err != nil || unlock == nil {
		t.Fatalf("lock: %v", err)
	}
	defer unlock()
	input := `{"source":"audit","word":"lost","key":"import","status":"open"}`
	if _, err := m.ImportFindings(strings.NewReader(input), time.Time{}); err == nil {
		t.Fatal("import raced an in-progress pass")
	}
	rows, err := m.Findings("open", "")
	if err != nil || len(rows) != 0 {
		t.Fatalf("import wrote during a pass: %v %v", rows, err)
	}
}
