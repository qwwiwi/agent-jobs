package jobs

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"time"

	"github.com/qwwiwi/agent-jobs/internal/store"
)

// Sessions of the Claude Code plugin. The plugin's hooks (hooks/hooks.json, `hook … --source plugin`)
// run in every session of the user, in the CLI and in the desktop app, where there is no tmux. So a
// session is recorded by its session_id (store hook_sessions) instead of by a tmux pane:
//
//   - SessionStart (startup, resume, /clear, compaction) records or refreshes the session. In the notify
//     tmux pane it is bound exactly as `hook bind` always did (transport tmux); anywhere else, also with no
//     tmux at all, it is recorded with transport hook. A missing tmux is a normal state.
//   - Every recorded, open session is served: each has its own dedupe state, so two sessions in one
//     project do not repeat each other's blocks. /clear ends one session_id and starts another.
//   - SessionEnd closes the record. A session that never sends it (a crash) runs no hooks either; its
//     record is dropped after hookSessionMaxAge.
//
// The same hooks registered by hand in settings.json stay quiet in a session the plugin serves
// (SettingsHookYields), so nothing is injected twice.

const (
	// hookSessionsDir holds the dedupe state of the sessions without tmux, one file per session.
	hookSessionsDir = "hook-sessions"
	// hookDoubleStartWindow is how long after a SessionStart hook a second one for the same session counts
	// as the same event (the plugin's hook and the one in settings.json run side by side).
	hookDoubleStartWindow = 5 * time.Second
	// hookSessionMaxAge is how long a session's record is kept after its last SessionStart.
	hookSessionMaxAge = 30 * 24 * time.Hour
)

// sessionEmitPath is the dedupe state file of a session without tmux. The session id comes from the
// hook input, so the file is named by its hash.
func (m *Manager) sessionEmitPath(sessionID string) string {
	sum := sha256.Sum256([]byte(sessionID))
	return filepath.Join(m.StateDir, hookSessionsDir, hex.EncodeToString(sum[:12])+".json")
}

// hookEmitPath is where the dedupe state of sessionID lives: its own file for a session recorded
// without tmux, hook-emit.json (the tmux-bound session's, as before) for every other.
func (m *Manager) hookEmitPath(sessionID string) string {
	if rec, err := m.Store.HookSessionRecord(sessionID); err == nil && rec != nil && rec.Transport == store.HookTransportHook {
		return m.sessionEmitPath(sessionID)
	}
	return filepath.Join(m.StateDir, hookEmitFile)
}

// BindPluginSession is the plugin's SessionStart hook: it records in.SessionID as a session the hooks
// serve and returns its transport, "" when the session is not served (its cwd is outside a configured
// orchestrator_dir: a normal state, not an error). pane is the caller's $TMUX_PANE, "" outside tmux.
//
// The session is bound as the tmux session (store.HookTransportTmux) under exactly the rules of
// BindHookSession: a notify target, its pane, the orchestrator directory. In every other case it is
// recorded by its session_id alone (store.HookTransportHook) and the tmux binding is left as it is. A
// job session is refused before this, by the CLI.
func (m *Manager) BindPluginSession(in SessionStartInput, pane string) (string, error) {
	cfg := m.Config()
	if cfg.OrchestratorDir != "" && checkInsideDir(in.Cwd, cfg.OrchestratorDir) != nil {
		return "", nil
	}
	transport := store.HookTransportHook
	if cfg.NotifyTmuxTarget != "" && pane != "" && m.checkTmuxBind(in, pane) == nil {
		transport = store.HookTransportTmux
	}
	now := m.Now()
	if transport == store.HookTransportHook {
		m.adoptSharedHookState(in.SessionID)
	}
	// The directory on record is the project directory Claude Code names, as for a job's origin
	// (OriginFromEnv): the two must be one spelling for a line to find the project's next session.
	dir := in.Cwd
	if in.ProjectDir != "" {
		dir = in.ProjectDir
	}
	if err := m.Store.RecordHookSession(in.SessionID, transport, dir, now); err != nil {
		return "", err
	}
	m.recordSessionHost(in, dir, now)
	m.markGoneSessions(now)
	if transport == store.HookTransportTmux {
		if err := m.Store.BindHookSession(in.SessionID, now); err != nil {
			return "", err
		}
	}
	m.startBoundEpoch(in.SessionID)
	m.pruneHookSessions(now)
	m.pruneSessionDeliveries(now)
	return transport, nil
}

// adoptSharedHookState gives a session that is about to get its own dedupe state what hook-emit.json
// already holds for it: a hook from settings.json that ran moments ago for the same session (the
// watcher's hook-only mode) recorded its emission there, and the plugin's hook must not repeat it.
func (m *Manager) adoptSharedHookState(sessionID string) {
	if rec, err := m.Store.HookSessionRecord(sessionID); err != nil || (rec != nil && rec.Transport == store.HookTransportHook) {
		return
	}
	shared := filepath.Join(m.StateDir, hookEmitFile)
	if _, err := os.Stat(shared); err != nil {
		return
	}
	tx, err := m.lockHookStateAt(shared, sessionID)
	if err != nil {
		return
	}
	defer tx.close()
	if tx.st.Epoch == 0 && len(tx.st.Kinds) == 0 {
		return // the shared file holds another session's state, or none
	}
	own := m.sessionEmitPath(sessionID)
	if err := os.MkdirAll(filepath.Dir(own), 0o700); err != nil {
		m.logf("hook dedupe: %v", err)
		return
	}
	tx.path = own
	if err := tx.save(); err != nil {
		m.logf("hook dedupe: %v", err)
	}
}

// pruneHookSessions drops the records not started for hookSessionMaxAge, with their dedupe state.
func (m *Manager) pruneHookSessions(now time.Time) {
	ids, err := m.Store.PruneHookSessions(now.Add(-hookSessionMaxAge))
	if err != nil {
		m.logf("hook sessions: %v", err)
	}
	for _, id := range ids {
		m.removeSessionEmitState(id, true)
	}
}

// removeSessionEmitState drops the dedupe state of a session without tmux. Its lock file goes only
// withLock, for a session long gone: removing the lock of a session whose hooks may still run would let
// a hook that holds the old file and one that creates a new file both own the lock.
func (m *Manager) removeSessionEmitState(sessionID string, withLock bool) {
	path := m.sessionEmitPath(sessionID)
	files := []string{path}
	if withLock {
		files = append(files, path+".lock")
		files = append(files, waiterFiles(m.StateDir, sessionID)...)
	}
	for _, f := range files {
		if err := os.Remove(f); err != nil && !os.IsNotExist(err) {
			m.logf("hook sessions: %v", err)
		}
	}
}

// PluginServes reports whether the plugin's hooks serve sessionID: its SessionStart hook recorded it
// and it has not ended.
func (m *Manager) PluginServes(sessionID string) (bool, error) {
	rec, err := m.Store.HookSessionRecord(sessionID)
	if err != nil {
		return false, err
	}
	return rec != nil && !rec.Closed, nil
}

// SettingsHookYields reports whether a hook registered by hand in settings.json stays quiet for
// sessionID because the plugin's hooks serve that session (the same hook would otherwise speak twice).
//
// starting is true for the SessionStart hook (`hook bind`). There a record the plugin did not refresh
// within hookDoubleStartWindow is stale for this start: either the plugin's own SessionStart hook has not
// run yet (it then finds the epoch already started and repeats nothing), or the plugin is gone. The
// record is dropped and the settings hook serves the session as it always did. Only the record that was
// read is dropped: when the plugin's hook refreshed it in between, it stays and the settings hook yields.
func (m *Manager) SettingsHookYields(sessionID string, starting bool) bool {
	rec, err := m.Store.HookSessionRecord(sessionID)
	if err != nil || rec == nil || rec.Closed {
		return false
	}
	if !starting {
		return true
	}
	if age := m.Now().Sub(rec.BoundAt); age >= 0 && age < hookDoubleStartWindow {
		return true
	}
	gone, err := m.Store.DeleteHookSessionBoundAt(sessionID, rec.BoundAt)
	if err != nil {
		m.logf("hook sessions: %v", err)
		return false
	}
	return !gone
}

// EndPluginSession is the plugin's SessionEnd hook: the session is no longer served, and its dedupe
// state is dropped. An unknown session is no error.
func (m *Manager) EndPluginSession(sessionID string) error {
	return m.EndPluginSessionWith(sessionID, "")
}

// EndPluginSessionWith is EndPluginSession with the reason the SessionEnd event gives. After "clear"
// the record also says so: the session id that starts next in the same host process continues it
// (recordSessionHost).
func (m *Manager) EndPluginSessionWith(sessionID, reason string) error {
	rec, err := m.Store.HookSessionRecord(sessionID)
	if err != nil || rec == nil {
		return err
	}
	if reason == "clear" {
		err = m.Store.MarkHookSessionCleared(sessionID, m.Now())
	} else {
		err = m.Store.CloseHookSession(sessionID, m.Now())
	}
	if err != nil {
		return err
	}
	if rec.Transport == store.HookTransportHook {
		m.removeSessionEmitState(sessionID, false)
	}
	// A waiter of this session ends now, and one of another session of the project looks again.
	m.touchSessionWake()
	return nil
}

// ParseSessionEndInput reads the SessionEnd-hook JSON and returns its session_id and its reason (clear,
// logout, …; "" when not given): a SessionEnd event with a non-empty session_id.
func ParseSessionEndInput(r io.Reader) (sessionID, reason string, err error) {
	raw, err := readHookInput(r)
	if err != nil {
		return "", "", err
	}
	if *raw.HookEventName != "SessionEnd" {
		return "", "", fmt.Errorf("hook input: event %q, want SessionEnd", Printable(*raw.HookEventName, 64))
	}
	if raw.SessionID == nil || *raw.SessionID == "" {
		return "", "", errors.New("hook input: SessionEnd event without session_id")
	}
	if raw.Reason != nil {
		reason = *raw.Reason
	}
	return *raw.SessionID, reason, nil
}
