package jobs

import (
	"errors"
	"fmt"
	"math"
	"path/filepath"
	"slices"
	"strings"
	"time"
	"unicode"
)

const (
	watcherDialogue  = "dialogue"
	watcherAudit     = "audit"
	watcherChecklist = "checklist"
)

type WatcherConfig struct {
	Enabled         bool                  `json:"enabled"`
	Parts           []string              `json:"parts"`
	JournalDir      string                `json:"journal_dir"`
	Channel         *WatcherChannelConfig `json:"channel,omitempty"`
	Model           string                `json:"model"`
	MaxBudgetUSD    float64               `json:"max_budget_usd"`
	TimeoutSeconds  int                   `json:"timeout_seconds"`
	IntervalMinutes int                   `json:"interval_minutes"`
	DailyMaxPasses  int                   `json:"daily_max_passes"`
	MaxBatchKB      int                   `json:"max_batch_kb"`
	QuietDays       int                   `json:"quiet_days"`
	Fetch           bool                  `json:"fetch"`
	Deployed        []WatcherDeployed     `json:"deployed"`
	Command         []string              `json:"command"`
}

type WatcherChannelConfig struct {
	Server string `json:"server"`
	UserID string `json:"user_id"`
}

type WatcherDeployed struct {
	RepoGlob string   `json:"repo_glob"`
	Ref      string   `json:"ref,omitempty"`
	Command  []string `json:"command,omitempty"`
}

func defaultWatcherConfig() WatcherConfig {
	return WatcherConfig{
		Parts: []string{watcherDialogue, watcherAudit, watcherChecklist}, Model: "sonnet",
		MaxBudgetUSD: .5, TimeoutSeconds: 300, IntervalMinutes: 240, DailyMaxPasses: 6,
		MaxBatchKB: 120, QuietDays: 7,
	}
}

func (w WatcherConfig) validate() error {
	seen := map[string]bool{}
	for _, part := range w.Parts {
		if part != watcherDialogue && part != watcherAudit && part != watcherChecklist {
			return errors.New("watcher.parts must contain only dialogue, audit or checklist")
		}
		if seen[part] {
			return errors.New("watcher.parts must not repeat a part")
		}
		seen[part] = true
	}
	if w.JournalDir != "" && (!filepath.IsAbs(w.JournalDir) || filepath.Clean(w.JournalDir) == "/" || strings.ContainsRune(w.JournalDir, 0)) {
		return errors.New("watcher.journal_dir must be an absolute path other than /")
	}
	if ch := w.Channel; ch != nil {
		invalid := func(s string) bool {
			return strings.TrimSpace(s) == "" || s != strings.TrimSpace(s) || strings.ContainsFunc(s, unicode.IsControl)
		}
		if invalid(ch.Server) || invalid(ch.UserID) {
			return errors.New("watcher.channel requires a server name and a valid user_id")
		}
	}
	if w.Model == "" || strings.HasPrefix(strings.ToLower(w.Model), "openrouter:") ||
		strings.HasPrefix(w.Model, "-") || strings.ContainsFunc(w.Model, func(r rune) bool {
		return unicode.IsSpace(r) || unicode.IsControl(r)
	}) {
		return errors.New("watcher.model must be a Claude model alias or id")
	}
	if w.MaxBudgetUSD <= 0 || w.MaxBudgetUSD > 2 {
		return errors.New("watcher.max_budget_usd must be greater than 0 and at most 2")
	}
	for _, b := range []struct {
		key        string
		value, min int
		max        int
	}{
		{"timeout_seconds", w.TimeoutSeconds, 1, 900},
		{"interval_minutes", w.IntervalMinutes, 30, int(min(int64(math.MaxInt), math.MaxInt64/int64(time.Minute)))},
		{"daily_max_passes", w.DailyMaxPasses, 1, 24},
		{"max_batch_kb", w.MaxBatchKB, 16, 512},
		{"quiet_days", w.QuietDays, 1, 60},
	} {
		if b.value < b.min || b.value > b.max {
			return fmt.Errorf("watcher.%s must be %d..%d", b.key, b.min, b.max)
		}
	}
	if err := validateWatcherArgv("watcher.command", w.Command); err != nil {
		return err
	}
	for i, d := range w.Deployed {
		name := fmt.Sprintf("watcher.deployed[%d]", i)
		if _, err := filepath.Match(d.RepoGlob, ""); err != nil || strings.TrimSpace(d.RepoGlob) == "" || strings.ContainsRune(d.RepoGlob, 0) {
			return fmt.Errorf("%s.repo_glob must be a valid repository glob", name)
		}
		if (d.Ref != "") == (len(d.Command) > 0) {
			return fmt.Errorf("%s requires exactly one of ref or command", name)
		}
		if strings.HasPrefix(d.Ref, "-") || strings.ContainsFunc(d.Ref, func(r rune) bool {
			return unicode.IsSpace(r) || unicode.IsControl(r)
		}) {
			return fmt.Errorf("%s.ref must be a Git ref", name)
		}
		if err := validateWatcherArgv(name+".command", d.Command); err != nil {
			return err
		}
	}
	return nil
}

func validateWatcherArgv(key string, argv []string) error {
	if len(argv) > 0 && strings.TrimSpace(argv[0]) == "" {
		return fmt.Errorf("%s needs a program as its first argument", key)
	}
	if slices.ContainsFunc(argv, func(arg string) bool { return strings.ContainsRune(arg, 0) }) {
		return fmt.Errorf("%s has a NUL in an argument", key)
	}
	return nil
}
