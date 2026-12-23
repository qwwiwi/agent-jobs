package jobs

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/qwwiwi/agent-jobs/internal/store"
)

const (
	watcherTag          = "[jobs:watcher]"
	watcherWakeDailyMax = 6
	watcherWakeMaxIDs   = 8
	watcherWakeMaxBytes = 300
	watcherExportBatch  = 8
)

// WatcherHookInDirectory scopes a hook-only installation when there is no tmux pane to bind.
func (m *Manager) WatcherHookInDirectory(cwd string) bool {
	cfg := m.Config()
	return cfg.Watcher.Enabled && cfg.NotifyTmuxTarget == "" && cfg.OrchestratorDir != "" &&
		cwd != "" && checkInsideDir(cwd, cfg.OrchestratorDir) == nil
}

func (m *Manager) WatcherReminder(sessionID string) (*HookEmission, error) {
	return m.WatcherPromptReminder(sessionID, "", nil)
}

// WatcherPromptReminder can share the pending-outcome emission's lock. The caller commits both
// decisions together after printing, or releases both when stdout fails.
func (m *Manager) WatcherPromptReminder(sessionID, cwd string, previous *HookEmission) (*HookEmission, error) {
	if !m.Config().Watcher.Enabled {
		return nil, nil
	}
	if !m.WatcherHookInDirectory(cwd) {
		bound, err := m.StopHookHolds(sessionID)
		if err != nil || !bound {
			return nil, err
		}
	}
	now := m.Now()
	rows, err := m.Store.WatcherHookFindings(now)
	if err != nil {
		return nil, err
	}
	var hash string
	items := make([]string, 0, len(rows))
	if len(rows) > 0 {
		// Dedupe on the whole visible set, even when the line can only show a few members.
		for _, f := range rows {
			items = append(items, watcherFindingText(f, now, true))
		}
		sorted := slices.Clone(items)
		slices.Sort(sorted)
		sum := sha256.Sum256([]byte(strings.Join(sorted, "\n")))
		hash = hex.EncodeToString(sum[:])
	}
	em := m.planHook(sessionID, InjectWatcher, hash, previous)
	if em == nil {
		return nil, nil
	}
	head := fmt.Sprintf("%s %d open findings: ", watcherTag, len(items))
	const foot = " · finding_list"
	budget := m.Config().Hooks.Max()
	line := head
	for i, item := range items {
		suffix := watcherMore(len(items) - i - 1)
		sep := ""
		if i > 0 {
			sep = ", "
		}
		if len(line)+len(sep)+len(item)+len(suffix)+len(foot) > budget {
			line += watcherMore(len(items) - i)
			break
		}
		line += sep + item
	}
	em.Text = line + foot
	return em, nil
}

func watcherMore(n int) string {
	if n == 0 {
		return ""
	}
	return fmt.Sprintf(" (+%d more)", n)
}

func watcherFindingText(f store.Finding, now time.Time, hook bool) string {
	if f.Overdue(now) {
		if hook {
			return fmt.Sprintf("F%d %s overdue %s", f.ID, f.Word, f.DueAt.UTC().Format("01-02T15:04Z"))
		}
		return fmt.Sprintf("F%d overdue", f.ID)
	}
	return fmt.Sprintf("F%d %s", f.ID, f.Word)
}

func (m *Manager) deliverWatcherWake() error {
	cfg := m.Config()
	if !cfg.Watcher.Enabled || cfg.NotifyTmuxTarget == "" {
		return nil
	}
	unlock, err := m.watcherLock("watcher-wake.lock")
	if unlock == nil {
		return err
	}
	defer unlock()
	now := m.Now()
	if now.Unix() < m.watcherWakeRetryAt.Load() {
		return nil
	}
	fresh, riders, err := m.Store.WatcherWakeFindings(now, watcherWakeMaxIDs)
	if err != nil || len(fresh) == 0 {
		return err
	}
	batch := append(fresh, riders...)
	head := fmt.Sprintf("%s %d new: ", watcherTag, len(fresh))
	const foot = " · act on it yourself, not a message for the owner · finding_list"
	items := make([]string, 0, len(batch))
	ids := make([]int64, 0, len(batch))
	bytes := len(head) + len(foot)
	for _, f := range batch {
		item := watcherFindingText(f, now, false)
		size := len(item)
		if len(items) > 0 {
			size += len(", ")
		}
		if bytes+size > watcherWakeMaxBytes {
			break
		}
		bytes += size
		items = append(items, item)
		ids = append(ids, f.ID)
	}
	// The character cap always fits at least one id. Report the actual number named if it cut new ids.
	if len(ids) < len(fresh) {
		head = fmt.Sprintf("%s %d new: ", watcherTag, len(ids))
	}
	line := head + strings.Join(items, ", ") + foot
	members := idStrings(ids)
	ref := WakeWatcher + ":" + newToken()
	day := localMidnight(now, m.loc())
	claimed, err := m.Store.ClaimWatcherWake(WakeWatcher, day, now, watcherWakeDailyMax)
	if err != nil {
		// If a write fails, keep the finding pending and pause locally. Never type without a claim.
		m.watcherWakeRetryAt.Store(now.Add(time.Minute).Unix())
		return err
	}
	if !claimed {
		return nil
	}
	return m.sendCounted(cfg.NotifyTmuxTarget, WakeWatcher, ref, members, line, func(w store.Wake) error {
		return m.Store.RecordWatcherWake(w, day, batch[:len(ids)])
	})
}

func (m *Manager) deliverWatcherExports(ctx context.Context) error {
	cfg := m.Config().Watcher
	if !cfg.Enabled || len(cfg.Command) == 0 {
		return nil
	}
	unlock, err := m.watcherLock("watcher-export.lock")
	if unlock == nil {
		return err
	}
	defer unlock()
	rows, err := m.Store.UnexportedFindings(m.Now(), watcherExportBatch)
	if err != nil {
		return err
	}
	var errs []error
	for _, f := range rows {
		if ctx.Err() != nil {
			break
		}
		body, err := json.Marshal(f)
		if err != nil {
			return err
		}
		// Retry indefinitely, at most once per hour once the exponential back-off reaches it.
		delay := min(time.Hour, checkAlertBackoff(min(f.ExportTries, 6)+1))
		if err := m.Store.StartFindingExport(f.ID, m.Now().Add(delay)); err != nil {
			return err
		}
		if err := runNotifyCommandContext(ctx, cfg.Command, string(body)); err != nil {
			// The helper's output and argv may contain private data.
			errs = append(errs, fmt.Errorf("command failed for F%d", f.ID))
			continue
		}
		if err := m.Store.MarkFindingExported(f.ID, m.Now()); err != nil {
			return err
		}
	}
	return errors.Join(errs...)
}
