package jobs

import (
	"database/sql"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/qwwiwi/agent-jobs/internal/store"
)

func TestWatcherDatabaseSurvivesProcessExit(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("reproduces Linux SQLite POSIX lock loss")
	}
	for _, mode := range []string{"clean", "killed"} {
		t.Run(mode, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "jobs.db")
			cmd := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^TestWatcherDatabaseProcess$")
			cmd.Env = append(os.Environ(), "WATCHER_TEST_DB="+path, "WATCHER_TEST_ROLE="+mode, "TMPDIR="+filepath.Dir(path))
			output, err := cmd.CombinedOutput()
			if mode == "killed" {
				exit, ok := err.(*exec.ExitError)
				if !ok || exit.Sys().(syscall.WaitStatus).Signal() != syscall.SIGKILL ||
					!strings.Contains(string(output), "all writes completed") {
					t.Fatalf("daemon did not finish writing before SIGKILL: %v\n%s", err, output)
				}
			} else if err != nil {
				t.Fatalf("daemon failed: %v\n%s", err, output)
			}
			db, err := store.Open(path)
			if err != nil {
				t.Fatal(err)
			}
			defer db.Close()
			for round := range 4 {
				for _, role := range []string{"daemon", "cli"} {
					for i := range 10 {
						id := fmt.Sprintf("%s-%d-%d", role, round, i)
						if job, err := db.Get(id); err != nil || job == nil {
							t.Errorf("missing %s after %s exit: %v", id, mode, err)
						}
					}
				}
			}
		})
	}
}

func TestWatcherDatabaseProcess(t *testing.T) {
	path := os.Getenv("WATCHER_TEST_DB")
	if path == "" {
		t.Skip("subprocess fixture")
	}
	db, err := store.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	write := func(role, round string) {
		t.Helper()
		for i := range 10 {
			id := fmt.Sprintf("%s-%s-%d", role, round, i)
			now := time.Now()
			if err := db.Insert(&store.Job{ID: id, Agent: "test", Title: id, Kind: "fix", Model: "sonnet",
				Status: store.StatusSucceeded, CreatedAt: now, FinishedAt: &now}); err != nil {
				t.Fatal(err)
			}
		}
	}

	role := os.Getenv("WATCHER_TEST_ROLE")
	if role == "cli" {
		write("cli", os.Getenv("WATCHER_TEST_ROUND"))
	} else {
		m := &Manager{Store: db, StateDir: filepath.Dir(path)}
		if err := m.initWatcher(); err != nil {
			t.Fatal(err)
		}
		for i := range 4 {
			round := fmt.Sprint(i)
			cmd := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^TestWatcherDatabaseProcess$")
			cmd.Env = append(os.Environ(), "WATCHER_TEST_ROLE=cli", "WATCHER_TEST_ROUND="+round)
			if output, err := cmd.CombinedOutput(); err != nil {
				t.Fatalf("CLI failed: %v\n%s", err, output)
			}
			write("daemon", round)
		}
		fmt.Println("all writes completed")
		if role == "killed" {
			p, err := os.FindProcess(os.Getpid())
			if err != nil {
				t.Fatal(err)
			}
			if err := p.Kill(); err != nil {
				t.Fatal(err)
			}
			select {}
		}
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
}

func TestWatcherWakeFailuresBoundTyping(t *testing.T) {
	for _, failure := range []string{"enter", "receipt"} {
		t.Run(failure, func(t *testing.T) {
			m := newWatcher(t)
			start := m.Now()
			now := start
			m.Now = func() time.Time { return now }
			addFinding(t, m, store.Finding{Source: "audit", Word: "lost", Key: "retry"})
			dir := t.TempDir()
			logPath := filepath.Join(dir, "typed")
			failEnter := filepath.Join(dir, "fail-enter")
			t.Setenv("WATCHER_TEST_TYPED", logPath)
			t.Setenv("WATCHER_TEST_FAIL_ENTER", failEnter)
			bin := filepath.Join(dir, "tmux")
			const script = `#!/bin/sh
case "$1" in
display-message) echo 0 ;;
send-keys)
    for arg; do
        case "$arg" in
        *'[jobs:watcher]'*) printf '%s\n' "$arg" >> "$WATCHER_TEST_TYPED" ;;
        Enter) if test -f "$WATCHER_TEST_FAIL_ENTER"; then exit 1; fi ;;
        esac
    done ;;
esac
`
			if err := os.WriteFile(bin, []byte(script), 0o700); err != nil {
				t.Fatal(err)
			}
			t.Setenv("AGENT_JOBS_TMUX_BIN", bin)
			db, err := sql.Open("sqlite", filepath.Join(m.StateDir, "jobs.db"))
			if err != nil {
				t.Fatal(err)
			}
			defer db.Close()
			if failure == "enter" {
				if err := os.WriteFile(failEnter, nil, 0o600); err != nil {
					t.Fatal(err)
				}
			} else if _, err := db.Exec(`CREATE TRIGGER reject_receipt BEFORE INSERT ON orchestrator_wakes
				BEGIN SELECT RAISE(FAIL,'disk full'); END`); err != nil {
				t.Fatal(err)
			}
			countTyped := func() int {
				t.Helper()
				b, err := os.ReadFile(logPath)
				if err != nil {
					t.Fatal(err)
				}
				return strings.Count(string(b), watcherTag)
			}
			if err := m.deliverWatcherWake(); err == nil {
				t.Fatal("expected first attempt to fail")
			}
			_ = m.deliverWatcherWake()
			if got := countTyped(); got != 1 {
				t.Errorf("same-tick typing = %d, want 1", got)
			}
			for tick := 2; tick < 20; tick++ {
				now = start.Add(time.Duration(tick) * 15 * time.Minute)
				_ = m.deliverWatcherWake()
			}
			if got := countTyped(); got != watcherWakeDailyMax {
				t.Errorf("typed %d lines over 20 ticks, want %d", got, watcherWakeDailyMax)
			}
			// A new manager has no in-memory state, but inherits the exhausted daily budget.
			restarted := &Manager{Cfg: m.Cfg, StateDir: m.StateDir, Store: m.Store, Loc: m.Loc, Now: m.Now}
			wakeWatcher(t, restarted)
			if got := countTyped(); got != watcherWakeDailyMax {
				t.Errorf("daily cap did not survive restart: typed %d lines", got)
			}
			if got := wakeLines(t, m); len(got) != 0 {
				t.Fatalf("failed delivery recorded as a receipt: %v", got)
			}
			if failure == "enter" {
				err = os.Remove(failEnter)
			} else {
				_, err = db.Exec("DROP TRIGGER reject_receipt")
			}
			if err != nil {
				t.Fatal(err)
			}
			now = start.AddDate(0, 0, 1)
			wakeWatcher(t, m)
			if got := wakeLines(t, m); len(got) != 1 || got[0] != "1" {
				t.Fatalf("finding did not recover after the cap reset: %v", got)
			}
		})
	}
}

func TestWatcherHookWith2000Findings(t *testing.T) {
	m := newWatcher(t)
	bindWatcher(t, m)
	quote := strings.Repeat("private text ", 32)
	for i := range 2000 {
		addFinding(t, m, store.Finding{Source: "dialogue", Word: "request", Key: fmt.Sprint(i), Quote: quote})
	}
	started := time.Now()
	em := watcherReminder(t, m)
	elapsed := time.Since(started)
	if em == nil {
		t.Fatal("missing reminder")
	}
	defer em.Release()
	if line := em.Line(); !strings.Contains(line, "2000 open findings: F1 request") ||
		strings.Contains(line, quote) || len(line) > m.Config().Hooks.Max() {
		t.Fatalf("unexpected reminder: %q", line)
	}
	if elapsed >= 2*time.Second {
		t.Errorf("hook decision exceeded two seconds: %s", elapsed)
	}
	t.Logf("hook decision: %s", elapsed)
	rows, err := m.Store.WatcherHookFindings(m.Now())
	if err != nil || len(rows) != 2000 {
		t.Fatalf("hook rows: %d, %v", len(rows), err)
	}
	if rows[0].Quote != "" || rows[0].Key != "" {
		t.Fatal("hook query loaded fields unused by the reminder")
	}
}

func TestWatcherWakeClaimWriteFailureStaysPending(t *testing.T) {
	m := newWatcher(t)
	logPath := paneModeTmux(t, 0, "0")
	addFinding(t, m, store.Finding{Source: "audit", Word: "lost", Key: "retry"})
	readOnly, err := store.OpenReadOnly(filepath.Join(m.StateDir, "jobs.db"))
	if err != nil {
		t.Fatal(err)
	}
	writable := m.Store
	defer func() {
		m.Store = writable
		_ = readOnly.Close()
	}()
	m.Store = readOnly
	if err := m.deliverWatcherWake(); err == nil {
		t.Fatal("expected claim write to fail")
	}
	for range 19 {
		if err := m.deliverWatcherWake(); err != nil {
			t.Errorf("in-memory back-off did not suppress the failed claim: %v", err)
			break
		}
	}
	if _, err := os.Stat(logPath); !os.IsNotExist(err) {
		t.Fatalf("tmux was called without a successful claim: %v", err)
	}
	m.Store = writable
	start := m.Now()
	m.Now = func() time.Time { return start.Add(time.Minute) }
	wakeWatcher(t, m)
	if got := wakeLines(t, m); len(got) != 1 || got[0] != "1" {
		t.Fatalf("finding did not recover after the write failure: %v", got)
	}
}

func TestWatcherCommandBacksOffFailedExport(t *testing.T) {
	m := newWatcher(t)
	start := m.Now()
	now := start
	m.Now = func() time.Time { return now }
	addFinding(t, m, store.Finding{Source: "audit", Word: "lost", Key: "export"})
	m.Cfg.Watcher.Command = []string{"/bin/false"}
	for range 8 {
		_ = m.deliverWatcherExports(t.Context())
	}
	exportState := func(wantTries int, exported bool) {
		t.Helper()
		rows, err := m.Findings("open", "")
		if err != nil || len(rows) != 1 || rows[0].ExportTries != wantTries || (rows[0].ExportedAt != nil) != exported {
			t.Errorf("export state after %s: %+v, %v", now.Sub(start), rows, err)
		}
	}
	exportState(1, false)
	now = start.Add(time.Minute)
	_ = m.deliverWatcherExports(t.Context())
	exportState(2, false)
	now = start.Add(2 * time.Minute)
	m.Cfg.Watcher.Command = []string{"/bin/true"}
	if err := m.deliverWatcherExports(t.Context()); err != nil {
		t.Fatal(err)
	}
	exportState(2, false)
	now = start.Add(3 * time.Minute)
	if err := m.deliverWatcherExports(t.Context()); err != nil {
		t.Fatal(err)
	}
	exportState(3, true)
}

func TestWatcherDaemonTickRunsAllParts(t *testing.T) {
	m := newManager(t)
	now := time.Date(2026, 12, 1, 23, 0, 0, 0, time.UTC)
	m.Now = func() time.Time { return now }
	m.Loc = time.UTC
	m.Cfg.Watcher.Enabled = true
	m.Cfg.Watcher.JournalDir = privateDialogueJournal(t)
	writeDialogueFixture(t, filepath.Join(m.Cfg.Watcher.JournalDir, now.Format(time.DateOnly)+".jsonl"),
		fmt.Sprintf(`{"id":"sample-entry","ts":%q,"role":"owner","text":%q}`+"\n", now.Add(-time.Hour).Format(time.RFC3339), dialogueTestText))
	model := filepath.Join(t.TempDir(), "model")
	const script = `#!/bin/sh
cat >/dev/null
printf '%s\n' '{"type":"result","subtype":"success","result":"{\"findings\":[],\"notes\":[]}","total_cost_usd":0.01}'
`
	if err := os.WriteFile(model, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("AGENT_JOBS_CLAUDE_BIN", model)
	if err := m.initWatcher(); err != nil {
		t.Fatal(err)
	}
	unlock, err := m.watcherLock("watcher.lock")
	if err != nil || unlock == nil {
		t.Fatalf("watcher lock: %v", err)
	}
	started := m.StartWatcher(t.Context())
	m.WaitWatcher()
	unlock()
	if !started {
		t.Fatal("contended tick did not start")
	}
	for _, part := range []string{"dialogue", "audit", "checklist"} {
		if pass, err := m.Store.LastWatcherPass(part); err != nil || pass != nil {
			t.Fatalf("%s ran without the shared lock: %+v, %v", part, pass, err)
		}
	}
	if !m.StartWatcher(t.Context()) {
		t.Fatal("tick did not start")
	}
	m.WaitWatcher()
	status, err := m.WatcherStatus()
	if err != nil || status == nil {
		t.Fatalf("status: %+v %v", status, err)
	}
	for _, part := range []string{"dialogue", "audit", "checklist"} {
		if p := status.LastPass[part]; p == nil || p.FinishedAt == nil || p.ErrorClass != "" {
			t.Errorf("%s did not finish in one daemon tick: %+v", part, p)
		}
	}
}
