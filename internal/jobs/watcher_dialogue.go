package jobs

import "context"

// watchDialogue is the dialogue pass entry point.
func (m *Manager) watchDialogue(ctx context.Context) error { return nil }

func (m *Manager) watcherDialogueStatus(st *WatcherStatus) error {
	cfg := m.Config()
	st.Dialogue = "on"
	if cfg.OrchestratorDir == "" && cfg.Watcher.JournalDir == "" {
		st.Dialogue = "off, set orchestrator_dir or watcher.journal_dir"
	}
	return nil
}
