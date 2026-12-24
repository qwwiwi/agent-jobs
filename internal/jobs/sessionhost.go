package jobs

import (
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

// The host process of a session: the Claude Code process the session runs in. hooks/hooks.json hands
// its pid to the plugin's SessionStart hook (AGENT_JOBS_HOST_PID=$PPID: the parent of the shell that
// runs the hook command), and the hook records it with its start time (store hook_sessions). Two things
// rest on it:
//
//   - A session that died without a SessionEnd (a kill, a reboot) is told from a living one: once its
//     host is gone its lines go to the next session of the project directory (markGoneSessions), and a
//     background `agent-jobs wait` ends instead of recording a line as shown to nobody.
//   - /clear: the session id that starts in the same host process, in the same project directory,
//     seconds after one ended by /clear, is that session's successor (AdoptClearedSession).
//
// That the hook's shell is a child of the Claude Code process is how hooks are started as far as we know,
// not something Claude Code promises. So nothing depends on it:
//
//   - A host is recorded only when it is certain: a living ancestor of the hook's own process whose start
//     time can be read (Linux, through /proc). Everywhere else no host is recorded and every rule is the
//     one from before: lines by session id, then by project directory.
//   - A host found gone never closes a session's record: the session's own hooks keep serving it. Only
//     its lines become available to the other sessions of its directory, as after a SessionEnd.
//   - A session that proves alive while its recorded host is gone (its own hook runs) had its host
//     misidentified: the host is forgotten (SessionProvedAlive).

// HostPIDEnvVar is the variable hooks.json sets for the plugin's SessionStart hook: the pid of the
// process that started the hook's shell.
const HostPIDEnvVar = "AGENT_JOBS_HOST_PID"

// clearAdoptWindow is how long after a SessionEnd by /clear a SessionStart by /clear in the same host
// process counts as its continuation.
const clearAdoptWindow = 60 * time.Second

// hostAncestryDepth bounds the walk from the hook's process up to the host.
const hostAncestryDepth = 12

// ProcessStartTime returns the start time of process pid as the kernel counts it (an opaque string
// that differs between two processes that had the same pid), false when it cannot be read.
func ProcessStartTime(pid int) (string, bool) {
	if pid <= 1 {
		return "", false
	}
	p, err := procStatFull(pid)
	if err != nil || p.state == "Z" || p.start == 0 {
		return "", false
	}
	return strconv.FormatUint(p.start, 10), true
}

// pidNamespace names the pid namespace of this process ("" where it cannot be read). A pid means
// something only inside the namespace it was read in: a session in a container and a daemon outside it
// share the state but not the process table.
func pidNamespace() string {
	ns, err := os.Readlink(filepath.Join(procRoot, "self", "ns", "pid"))
	if err != nil {
		return ""
	}
	return ns
}

// sessionHostOf identifies pid as the host of the session whose hook this process is: its stamp (the
// pid namespace and the start time, "pid:[4026531836]:8123456"), and true only when pid is a living
// ancestor of this process (never this process itself, never init).
func sessionHostOf(pid int) (stamp string, ok bool) {
	start, ok := ancestorStart(pid)
	if !ok {
		return "", false
	}
	return pidNamespace() + ":" + start, true
}

func ancestorStart(pid int) (start string, ok bool) {
	if pid <= 1 || pid == os.Getpid() {
		return "", false
	}
	cur := os.Getpid()
	for i := 0; i < hostAncestryDepth; i++ {
		parent, err := procParent(cur)
		if err != nil || parent <= 1 {
			return "", false
		}
		if parent == pid {
			return ProcessStartTime(pid)
		}
		cur = parent
	}
	return "", false
}

// sessionHostGone reports whether the recorded host (pid, its stamp) is gone for certain: no such
// process, or another process under the same pid. A process table that cannot be read says nothing, and
// neither does a host recorded in another pid namespace than this process's.
func sessionHostGone(pid int, start string) bool {
	if pid <= 1 || start == "" {
		return false
	}
	if i := strings.LastIndexByte(start, ':'); i >= 0 {
		if start[:i] != pidNamespace() {
			return false
		}
		start = start[i+1:]
	}
	p, err := procStatFull(pid)
	if err != nil {
		return errors.Is(err, os.ErrNotExist) && !alive(pid)
	}
	return p.state == "Z" || strconv.FormatUint(p.start, 10) != start
}

// recordSessionHost records the host of the session in (see the top of this file) and, for a session
// that /clear started, makes it the successor of the session /clear ended in the same host process and
// directory dir, taking over that session's lines and jobs. Faults are logged: the session is served
// without a host, by the rules from before.
func (m *Manager) recordSessionHost(in SessionStartInput, dir string, now time.Time) {
	start, ok := sessionHostOf(in.HostPID)
	if !ok {
		return
	}
	if err := m.Store.SetHookSessionHost(in.SessionID, in.HostPID, start); err != nil {
		m.logf("hook sessions: %v", err)
		return
	}
	if in.Source != "clear" {
		return
	}
	old, err := m.Store.AdoptClearedSession(in.SessionID, in.HostPID, start, dir, now.Add(-clearAdoptWindow))
	if err != nil {
		m.logf("hook sessions: %v", err)
	} else if old != "" {
		m.touchSessionWake()
	}
}

// markGoneSessions marks the open sessions whose recorded host process is gone: their lines then go to
// the next session of their project directory. The daemon runs it before a line becomes due, and the
// plugin's SessionStart hook before it shows what is due.
func (m *Manager) markGoneSessions(now time.Time) {
	open, err := m.Store.OpenHookSessions()
	if err != nil {
		m.logf("hook sessions: %v", err)
		return
	}
	marked := false
	for _, rec := range open {
		if rec.Gone || !sessionHostGone(rec.HostPID, rec.HostStart) {
			continue
		}
		if err := m.Store.MarkHookSessionGone(rec.SessionID, now); err != nil {
			m.logf("hook sessions: %v", err)
			continue
		}
		marked = true
	}
	if marked {
		m.touchSessionWake()
	}
}

// SessionProvedAlive is called by a process that the session itself started (its Stop hook, its prompt
// hook, a background wait at its start) when the session's recorded host is gone: the host was not the
// session's process after all, so it is forgotten and the session is served by the rules from before.
func (m *Manager) SessionProvedAlive(sessionID string) error {
	rec, err := m.Store.HookSessionRecord(sessionID)
	if err != nil || rec == nil || rec.HostPID == 0 {
		return err
	}
	if !rec.Gone && !sessionHostGone(rec.HostPID, rec.HostStart) {
		return nil
	}
	if err := m.Store.ForgetHookSessionHost(sessionID); err != nil {
		return err
	}
	m.touchSessionWake()
	return nil
}
