package jobs

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"github.com/qwwiwi/agent-jobs/internal/store"
	"golang.org/x/sys/unix"
)

// Protect the findings and any existing SQLite sidecars before writing private text. This runs
// only when the watcher is enabled or an operator explicitly imports findings.
func (m *Manager) initWatcher() error {
	for _, name := range []string{"jobs.db", "jobs.db-wal", "jobs.db-shm"} {
		path := filepath.Join(m.StateDir, name)
		var st unix.Stat_t
		// Closing even an unrelated descriptor for a SQLite file can drop this process's POSIX locks.
		err := unix.Lstat(path, &st)
		if errors.Is(err, os.ErrNotExist) && name != "jobs.db" {
			continue
		}
		if err != nil {
			return fmt.Errorf("watcher: stat %s: %w", name, err)
		}
		if st.Mode&unix.S_IFMT != unix.S_IFREG || !watcherFileOwned(st.Uid) {
			return fmt.Errorf("watcher: %s must be a regular file owned by the daemon user", name)
		}
		if st.Mode&0o777 != 0o600 {
			err := os.Chmod(path, 0o600)
			if err != nil && !(name != "jobs.db" && errors.Is(err, os.ErrNotExist)) {
				return fmt.Errorf("watcher: protect %s: %w", name, err)
			}
		}
	}
	return m.Store.InitWatcher()
}

func openWatcherFile(dirfd int, name string) (*os.File, unix.Stat_t, error) {
	var st unix.Stat_t
	fd, err := unix.Openat(dirfd, name, unix.O_RDONLY|unix.O_NOFOLLOW|unix.O_NONBLOCK|unix.O_CLOEXEC, 0)
	if err != nil {
		return nil, st, err
	}
	if err = unix.Fstat(fd, &st); err == nil && (st.Mode&unix.S_IFMT != unix.S_IFREG || !watcherFileOwned(st.Uid)) {
		err = errors.New("expected a regular file owned by the daemon user")
	}
	if err != nil {
		_ = unix.Close(fd)
		return nil, st, err
	}
	return os.NewFile(uintptr(fd), name), st, nil
}

func watcherFileOwned(uid uint32) bool { return int(uid) == os.Geteuid() }

func (m *Manager) Findings(status, source string) ([]store.Finding, error) {
	if status == "" {
		status = "open"
	}
	if status != "all" && (!store.FindingStatusValid(status) || status == "baseline") {
		return nil, errors.New("finding status filter must be open, taken, kept, dismissed, resolved or all")
	}
	if status == "all" {
		status = ""
	}
	if source != "" && !store.FindingSourceValid(source) {
		return nil, errors.New("finding source filter must be dialogue, audit or checklist")
	}
	has, err := m.Store.HasWatcher()
	if err != nil || !has {
		return []store.Finding{}, err
	}
	return m.Store.Findings(status, source)
}

func (m *Manager) SetFinding(id int64, status string, note, ref *string) (store.Finding, error) {
	if _, inJob := InsideJob(); inJob {
		return store.Finding{}, errors.New("finding set is unavailable inside a job")
	}
	if id <= 0 {
		return store.Finding{}, errors.New("finding id must be positive")
	}
	has, err := m.Store.HasWatcher()
	if err != nil {
		return store.Finding{}, err
	}
	if !has {
		return store.Finding{}, fmt.Errorf("finding F%d is missing", id)
	}
	if note != nil {
		note = new(RedactPrintable(*note, 0))
	}
	if ref != nil {
		ref = new(RedactPrintable(*ref, 0))
	}
	return m.Store.SetFinding(id, status, note, ref, m.Now())
}

type watcherPart struct {
	name string
	run  func(*Manager, context.Context) error
}

var watcherParts = [...]watcherPart{
	{watcherDialogue, (*Manager).watchDialogue},
	{watcherAudit, (*Manager).watchAudit},
	{watcherChecklist, (*Manager).watchChecklist},
}

// WatcherRun contains the output of one successful manual pass.
type WatcherRun struct {
	Part      string
	Dialogue  *WatcherDialogueRun
	Audit     []store.Finding
	Checklist WatcherChecklistResult
}

// RunWatcherNow skips scheduling and runs the requested part or all configured parts in order.
// The daemon and importer share this lock with both preview and live runs.
func (m *Manager) RunWatcherNow(ctx context.Context, part string, dryRun bool) ([]WatcherRun, error) {
	if _, inJob := InsideJob(); inJob {
		return nil, errors.New("watcher run-now is unavailable inside a job")
	}
	cfg := m.Config()
	if !cfg.Watcher.Enabled && (!dryRun || part == "" || part == watcherDialogue) {
		return nil, errors.New("watcher is disabled")
	}
	parts := cfg.Watcher.Parts
	if part != "" {
		parts = []string{part}
	}
	if len(parts) == 0 {
		return nil, nil
	}
	unlock, err := m.watcherLock("watcher.lock")
	if err != nil {
		return nil, err
	}
	if unlock == nil {
		return nil, errors.New("watcher is running a pass")
	}
	defer unlock()

	var runs []WatcherRun
	var errs []error
	for _, name := range parts {
		if err := ctx.Err(); err != nil {
			errs = append(errs, err)
			break
		}
		run := WatcherRun{Part: name}
		var err error
		switch name {
		case watcherDialogue:
			if !dialogueConfigured(cfg) {
				err = errors.New("enable the watcher dialogue part and configure its input before running it")
				break
			}
			mode := dialogueManual
			if dryRun {
				mode = dialoguePreview
			}
			run.Dialogue, err = m.runDialoguePass(ctx, mode, m.watcherCall)
		case watcherAudit:
			run.Audit, err = m.runAudit(ctx, true, dryRun)
		case watcherChecklist:
			run.Checklist, err = m.runWatcherChecklistNow(ctx, dryRun)
		default:
			err = errors.New("unknown watcher part")
		}
		if err != nil {
			errs = append(errs, fmt.Errorf("%s: %w", name, err))
			continue
		}
		runs = append(runs, run)
	}
	return runs, errors.Join(errs...)
}

// StartWatcher schedules one background tick. The part lock is released before wake and export
// delivery. WaitWatcher keeps the store open while the daemon shuts down.
func (m *Manager) StartWatcher(ctx context.Context) bool {
	cfg := m.Config().Watcher
	if !cfg.Enabled || ctx.Err() != nil || !m.watcherMu.TryLock() {
		return false
	}
	m.watcherWG.Add(1)
	go func() {
		defer m.watcherWG.Done()
		defer m.watcherMu.Unlock()
		if err := m.runWatcherParts(ctx, cfg.Parts); err != nil {
			m.logf("watcher parts: %v", err)
		}
		if ctx.Err() != nil {
			return
		}
		if err := m.deliverWatcherWake(); err != nil {
			m.logf("watcher wake: %v", err)
		}
		if err := m.deliverWatcherExports(ctx); err != nil {
			m.logf("watcher export: %v", err)
		}
	}()
	return true
}

func (m *Manager) WaitWatcher() { m.watcherWG.Wait() }

func (m *Manager) runWatcherParts(ctx context.Context, parts []string) error {
	unlock, err := m.watcherLock("watcher.lock")
	if unlock == nil {
		return err
	}
	defer unlock()
	var errs []error
	for _, name := range parts {
		if ctx.Err() != nil {
			break
		}
		for _, part := range watcherParts {
			if part.name == name {
				if err := part.run(m, ctx); err != nil {
					errs = append(errs, fmt.Errorf("%s: %w", part.name, err))
				}
				break
			}
		}
	}
	return errors.Join(errs...)
}

// watcherLock returns a nil unlock on contention. Closing the descriptor releases the lock, including
// on process exit. Never hold the part lock while invoking a delivery sink.
func (m *Manager) watcherLock(name string) (func(), error) {
	f, err := os.OpenFile(filepath.Join(m.StateDir, name), os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, err
	}
	if err := unix.Flock(int(f.Fd()), unix.LOCK_EX|unix.LOCK_NB); err != nil {
		_ = f.Close()
		if errors.Is(err, unix.EWOULDBLOCK) {
			return nil, nil
		}
		return nil, err
	}
	return func() { _ = f.Close() }, nil
}

type WatcherStatus struct {
	Enabled                bool                          `json:"enabled"`
	Parts                  []string                      `json:"parts"`
	LastPass               map[string]*store.WatcherPass `json:"last_pass"`
	DialogueInput          *dialogueInputStats           `json:"dialogue_input,omitempty"`
	Dialogue               string                        `json:"dialogue"`
	UnreadBytes            *int64                        `json:"unread_bytes"`
	DialogueSkippedEntries int                           `json:"dialogue_skipped_entries"`
	Stalled                bool                          `json:"stalled"`
	RepositoriesNotFresh   []string                      `json:"repositories_not_fresh"`
	OpenFindingsByWord     map[string]int                `json:"open_findings_by_word"`
}

func (m *Manager) WatcherStatus() (*WatcherStatus, error) {
	cfg := m.Config()
	if !cfg.Watcher.Enabled {
		return nil, nil
	}
	st := &WatcherStatus{
		Enabled: true, Parts: append([]string{}, cfg.Watcher.Parts...),
		LastPass: make(map[string]*store.WatcherPass), RepositoriesNotFresh: []string{},
		Dialogue: "off",
	}
	for _, part := range cfg.Watcher.Parts {
		pass, err := m.Store.LastWatcherPass(part)
		if err != nil {
			return nil, err
		}
		st.LastPass[part] = pass
		switch part {
		case watcherDialogue:
			if err := m.watcherDialogueStatus(st); err != nil {
				return nil, err
			}
		case watcherAudit:
			if err := m.watcherAuditStatus(st); err != nil {
				return nil, err
			}
		}
	}
	counts, err := m.Store.OpenFindingCounts()
	st.OpenFindingsByWord = counts
	return st, err
}
