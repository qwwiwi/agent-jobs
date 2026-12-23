package jobs

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"math"
	"slices"
	"time"

	"github.com/qwwiwi/agent-jobs/internal/store"
)

const (
	dialogueRetention = 35 * 24 * time.Hour
	dialogueBadDays   = 3
)

type dialogueRunMode int

const (
	dialogueScheduled dialogueRunMode = iota
	dialogueManual
	dialoguePreview
)

type WatcherDialogueRun struct {
	store.WatcherPass
	Preview  []store.Finding `json:"preview,omitempty"`
	Refusals map[string]int  `json:"refusals,omitempty"`
}

type dialogueCadence struct {
	lastStart, intervalStart, stalledSince time.Time
	failedIntervals, attempts              int
	errorClass                             string
}

func dialogueSchedule(history []store.WatcherPass, now time.Time, interval time.Duration) dialogueCadence {
	var s dialogueCadence
	for _, p := range history {
		s.lastStart = p.StartedAt
		if p.Result == "ok" {
			continue
		}
		if s.intervalStart.IsZero() || !p.StartedAt.Before(s.intervalStart.Add(interval)) {
			if s.failedIntervals == 3 && s.stalledSince.IsZero() {
				s.stalledSince = s.intervalStart.Add(interval)
			}
			s.intervalStart = p.StartedAt
			s.failedIntervals++
			s.attempts = 0
		}
		s.attempts++
		s.errorClass = p.ErrorClass
		if s.errorClass == "" {
			s.errorClass = "exit" // A start left unfinished by process death.
		}
		if s.stalledSince.IsZero() && s.failedIntervals == 3 && s.attempts >= 2 {
			s.stalledSince = p.StartedAt
			if p.FinishedAt != nil {
				s.stalledSince = *p.FinishedAt
			}
		}
	}
	if s.failedIntervals == 3 && s.stalledSince.IsZero() && !now.Before(s.intervalStart.Add(interval)) {
		s.stalledSince = s.intervalStart.Add(interval)
	}
	return s
}

func (s dialogueCadence) canRun(now time.Time, interval time.Duration) bool {
	switch {
	case s.lastStart.IsZero():
		return true
	case !s.stalledSince.IsZero():
		return !now.Before(s.lastStart.Add(24 * time.Hour))
	case s.attempts == 1:
		return !now.Before(s.lastStart.Add(time.Minute))
	case s.attempts > 1:
		return !now.Before(s.intervalStart.Add(interval))
	default:
		return !now.Before(s.lastStart.Add(interval))
	}
}

func (m *Manager) watchDialogue(ctx context.Context) error {
	_, err := m.runDialoguePass(ctx, dialogueScheduled, m.watcherCall)
	return err
}

func dialogueConfigured(cfg Config) bool {
	return cfg.Watcher.Enabled && slices.Contains(cfg.Watcher.Parts, watcherDialogue) &&
		(cfg.OrchestratorDir != "" || cfg.Watcher.JournalDir != "")
}

// runDialoguePass must run with watcher.lock held. All mutable dialogue state is scoped to the batch.
func (m *Manager) runDialoguePass(ctx context.Context, mode dialogueRunMode, call dialogueCall) (*WatcherDialogueRun, error) {
	cfg, now := m.Config(), m.Now()
	if !dialogueConfigured(cfg) {
		return nil, nil
	}
	if mode == dialogueScheduled {
		history, err := m.Store.WatcherDialogueHistory()
		if err != nil {
			return nil, err
		}
		interval := time.Duration(cfg.Watcher.IntervalMinutes) * time.Minute
		if !dialogueSchedule(history, now, interval).canRun(now, interval) {
			return nil, nil
		}
	}
	count, err := m.Store.WatcherDialoguePassCount(now.Add(-24 * time.Hour))
	if err != nil {
		return nil, err
	}
	if count >= cfg.Watcher.DailyMaxPasses {
		if mode != dialogueScheduled {
			return nil, errors.New("watcher dialogue has reached its daily pass cap")
		}
		return nil, nil
	}

	from, err := m.Store.WatcherDialogueReadFrom()
	if err != nil {
		return nil, err
	}
	if from.IsZero() {
		from = now.Add(-dialogueQuietAge).Truncate(time.Second)
		if mode != dialoguePreview {
			if err := m.Store.StartWatcherDialogueReading(from); err != nil {
				return nil, err
			}
		}
	}
	batch, stats, err := m.loadDialogueBatch(ctx, cfg, from, now)
	if err != nil {
		return nil, err
	}
	if len(batch.Entries) == 0 || mode == dialogueScheduled && batch.EligibleBytes < 100 &&
		batch.Oldest.After(now.Add(-dialogueQuietAge)) {
		if mode == dialogueScheduled && stats.Skipped == 0 {
			floor := dialogueRetentionFloor(now, batch.Oldest, batch.OldestLeft)
			if floor.After(from) {
				return nil, m.Store.PruneWatcherDialogueMarks(floor)
			}
		}
		return nil, nil
	}
	first := batch.Entries[0]
	digest := fmt.Sprintf("%x", sha256.Sum256(fmt.Appendf(nil, "%q,%d,%s", first.ID, first.offset, first.Text)))
	var recovery store.WatcherDialogueRecovery
	if mode != dialoguePreview {
		recovery, err = m.Store.WatcherDialogueRecovery()
		if err != nil {
			return nil, err
		}
		if recovery.Digest != digest {
			recovery = store.WatcherDialogueRecovery{Digest: digest, Skipped: recovery.Skipped}
		}
		if recovery.SingleEntry {
			batch.keepFirstEntry()
		}
	}
	records, err := m.dialogueRecords(ctx, first.At)
	if err != nil {
		return nil, err
	}
	keys := make([]string, len(batch.Entries))
	for i, entry := range batch.Entries {
		keys[i] = entry.ID
	}
	prior, err := m.Store.WatcherDialogueFindings(keys)
	if err != nil {
		return nil, err
	}

	pass := WatcherDialogueRun{WatcherPass: store.WatcherPass{
		Part: watcherDialogue, StartedAt: m.Now(), Entries: len(batch.Entries), Bytes: batch.Bytes, Result: "running",
	}}
	if mode == dialoguePreview {
		pass.Result = "preview-running"
	}
	pass.ID, err = m.Store.StartWatcherDialoguePass(pass.WatcherPass)
	if err != nil {
		return nil, err
	}
	answer, cost, callErr := call(ctx, pass.ID, dialoguePrompt(batch.Entries, records))
	if cost >= 0 && !math.IsInf(cost, 0) {
		pass.CostUSD = cost
	}
	finished := m.Now()
	pass.FinishedAt = &finished
	if callErr != nil {
		return m.failDialoguePass(pass, mode, callErr, first, recovery)
	}
	proposals, err := decodeDialogueProposals(answer)
	if err != nil {
		return m.failDialoguePass(pass, mode, err, first, recovery)
	}
	findings, refused := validateDialogueProposals(batch.Entries, proposals, m.loc(), prior)
	pass.Refusals = refused
	for _, n := range refused {
		pass.Refused += n
	}
	if mode == dialoguePreview {
		pass.Result, pass.Recorded, pass.Preview = "preview", len(findings), findings
		return &pass, m.Store.FinishWatcherDialogueAttempt(pass.WatcherPass)
	}

	marks := make([]store.WatcherReadEntry, 0, len(batch.Entries))
	var progress *store.WatcherDialogueProgress
	for _, e := range batch.Entries {
		mark := store.WatcherReadEntry{Key: e.ID, Day: e.At.UTC().Format(time.DateOnly)}
		if e.remaining {
			progress = &store.WatcherDialogueProgress{WatcherReadEntry: mark, Digest: e.digest, Offset: e.offset + len(e.Text)}
		} else {
			marks = append(marks, mark)
		}
	}
	var nextFrom time.Time
	if stats.Skipped == 0 {
		// Retire only old days already drained. A long outage must not age unread entries out.
		if floor := dialogueRetentionFloor(now, batch.OldestLeft); floor.After(from) {
			nextFrom = floor
		}
	}
	pass.Result = "ok"
	pass.Recorded, err = m.Store.FinishWatcherDialoguePass(pass.WatcherPass, findings, marks, progress, nextFrom)
	return &pass, err
}

func dialogueRetentionFloor(now time.Time, oldestUnread ...time.Time) time.Time {
	floor := now.Add(-dialogueRetention)
	for _, at := range oldestUnread {
		if !at.IsZero() && at.Before(floor) {
			floor = at
		}
	}
	return floor.UTC().Truncate(24 * time.Hour)
}

func (m *Manager) failDialoguePass(pass WatcherDialogueRun, mode dialogueRunMode, reason error, first dialogueEntry, recovery store.WatcherDialogueRecovery) (*WatcherDialogueRun, error) {
	// Never carry child output, parser diagnostics or model text into the error path.
	switch class := reason.Error(); class {
	case "timeout", "not-json", "bad-answer":
		pass.ErrorClass = class
	default:
		pass.ErrorClass = "exit"
	}
	pass.Result = "failed"
	if mode == dialoguePreview {
		pass.Result = "preview-failed"
	}
	var saveErr error
	if mode == dialoguePreview || (pass.ErrorClass != "not-json" && pass.ErrorClass != "bad-answer") {
		saveErr = m.Store.FinishWatcherDialogueAttempt(pass.WatcherPass)
	} else {
		day := pass.StartedAt.In(m.loc()).Format(time.DateOnly)
		single := pass.Entries == 1
		var skip *store.WatcherReadEntry
		// Isolate the head of the queue after three bad days, and set it aside only
		// after three bad days on its own. Outages and previews never advance this count.
		if day > recovery.Day {
			recovery.Day = day
			recovery.Days++
			if recovery.Days >= dialogueBadDays {
				if single && recovery.SingleEntry {
					skip = &store.WatcherReadEntry{Key: first.ID, Day: first.At.UTC().Format(time.DateOnly)}
				} else {
					recovery.Days, recovery.SingleEntry = 0, true
				}
			}
		}
		saveErr = m.Store.FinishWatcherDialogueBadAnswer(pass.WatcherPass, recovery, skip)
	}
	return &pass, errors.Join(errors.New(pass.ErrorClass), saveErr)
}

func (m *Manager) watcherDialogueStatus(st *WatcherStatus) error {
	cfg := m.Config()
	if !dialogueConfigured(cfg) {
		st.Dialogue = "off, set orchestrator_dir or watcher.journal_dir"
		return nil
	}
	history, err := m.Store.WatcherDialogueHistory()
	if err != nil {
		return err
	}
	now := m.Now()
	cadence := dialogueSchedule(history, now, time.Duration(cfg.Watcher.IntervalMinutes)*time.Minute)
	recovery, err := m.Store.WatcherDialogueRecovery()
	if err != nil {
		return err
	}
	st.DialogueSkippedEntries = recovery.Skipped
	st.Dialogue = "on"
	if !cadence.stalledSince.IsZero() {
		st.Stalled = true
		st.Dialogue = fmt.Sprintf("stalled since %s (%s)", cadence.stalledSince.UTC().Format(time.RFC3339), cadence.errorClass)
	}
	from, err := m.Store.WatcherDialogueReadFrom()
	if err != nil {
		return err
	}
	if from.IsZero() {
		from = now.Add(-dialogueQuietAge)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	batch, stats, err := m.loadDialogueBatch(ctx, cfg, from, now)
	if err == nil {
		st.UnreadBytes, st.DialogueInput = &batch.UnreadBytes, &stats
	} else if !st.Stalled {
		st.Dialogue = "on, input unavailable"
	}
	return nil
}
