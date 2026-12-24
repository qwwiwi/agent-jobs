package jobs

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/qwwiwi/agent-jobs/internal/store"
)

// Delivery of job-done lines to a session without tmux.
//
// The daemon cannot type into a session that has no tmux pane, so it records the line as due to the
// session that started the job (store session_deliveries), and the session's own processes fetch it:
//
//   - `hook wait --source plugin`, the plugin's Stop hook with asyncRewake: it waits while the session
//     has unfinished jobs and wakes the idle session with the line (exit 2, the line on stderr);
//   - `agent-jobs wait`, the same wait as a background command of the session (its exit wakes it);
//   - the plugin's UserPromptSubmit and SessionStart hooks, which show whatever neither delivered.
//
// All of them take a line through one claim in the store, so a line is shown once whichever comes
// first. A path that dies between taking and showing leaves a claim that expires after SessionClaimTTL:
// the line is then shown again by another path (a repeat after a crash, never a loss).
//
// Which session a line is due to: the one that started the job (RecordJobOrigin: the session id the
// MCP server or the CLI finds in its environment). When that session is gone (it ended, it was cleared
// and got a new session_id, or the id was never known) the line goes to a session that works in the
// same project directory. Two open sessions of one project each get their own jobs' lines.
//
// The tmux path is not changed: with a notify tmux target the line is typed as before, and the record
// only notes that tmux delivered it. A job that an open session without tmux started is typed into the
// pane as before and is also due to that session.

// SessionEnvVar is the variable Claude Code sets for the MCP servers, hooks and shell commands of a
// session: the session's id.
const SessionEnvVar = "CLAUDE_CODE_SESSION_ID"

// projectDirEnvVar is the variable Claude Code sets to the session's project directory.
const projectDirEnvVar = "CLAUDE_PROJECT_DIR"

// How a job-done line reached a session (session_deliveries.claimed_via).
const (
	ViaHookWait     = "hook-wait"
	ViaWait         = "wait"
	ViaPrompt       = "prompt"
	ViaSessionStart = "session-start"
	ViaTmux         = "tmux"
)

// StillRunningPrefix starts the line a waiter prints when its own limit passes while jobs still run.
const StillRunningPrefix = "[jobs:still-running] "

// SessionClaimTTL is how long a claimed line waits for its confirmation before another path may take
// it. Showing a line takes milliseconds; a claim this old belongs to a process that died.
var SessionClaimTTL = 60 * time.Second

// sessionDeliveryMaxAge is how long a finished record is kept.
const sessionDeliveryMaxAge = 30 * 24 * time.Hour

// sessionWakeFile is the file in the state dir the daemon rewrites whenever a waiter has a reason to
// look at the store again. A waiter reads these few bytes once a tick and opens the store only when
// they changed, so waiting costs next to nothing.
const sessionWakeFile = "session-wake"

// SessionWakeFile is the path of the wake file of the agent whose state is in stateDir.
func SessionWakeFile(stateDir string) string { return filepath.Join(stateDir, sessionWakeFile) }

// ReadSessionWake returns the current content of the wake file, "" when there is none. A waiter
// compares two reads: any difference means «look again».
func ReadSessionWake(stateDir string) string {
	b, err := os.ReadFile(SessionWakeFile(stateDir))
	if err != nil {
		return ""
	}
	return string(b)
}

// touchSessionWake tells the waiters to look at the store again. A failure only delays them until
// their next periodic look.
func (m *Manager) touchSessionWake() {
	var salt [4]byte
	_, _ = rand.Read(salt[:])
	content := strconv.FormatInt(time.Now().UnixNano(), 10) + "-" + hex.EncodeToString(salt[:]) + "\n"
	if err := os.WriteFile(SessionWakeFile(m.StateDir), []byte(content), 0o600); err != nil {
		m.logf("session wake: %v", err)
	}
}

// projectDir is the spelling of a directory that two sessions of one project share: absolute, with
// symlinks resolved when the directory exists. "" stays "".
func projectDir(dir string) string {
	if dir == "" {
		return ""
	}
	if real, err := filepath.EvalSymlinks(dir); err == nil {
		return real
	}
	return filepath.Clean(dir)
}

// OriginFromEnv is the session this process runs in, as far as its environment says: the session id
// ("" when Claude Code did not provide one) and the project directory.
func OriginFromEnv() (sessionID, cwd string) {
	cwd = os.Getenv(projectDirEnvVar)
	if cwd == "" {
		cwd, _ = os.Getwd()
	}
	return os.Getenv(SessionEnvVar), cwd
}

// RecordJobOrigin records that sessionID, working in project directory cwd, started (or resumed) the
// job: its job-done line is due to that session. Either may be empty when it is not known.
//
// A session id that /clear replaced is followed to the id that took its place: the MCP server of a
// cleared session still carries the old id in its environment.
func (m *Manager) RecordJobOrigin(jobID, sessionID, cwd string) error {
	if err := m.Store.SetJobOrigin(jobID, m.Store.ResolveSession(sessionID), projectDir(cwd), m.Now()); err != nil {
		return err
	}
	m.touchSessionWake()
	return nil
}

// RecordJobOriginFromEnv is RecordJobOrigin for the session this process runs in. It never fails the
// start of a job: without the record the line is still delivered by tmux, or shown by job_status.
func (m *Manager) RecordJobOriginFromEnv(jobID string) {
	sessionID, cwd := OriginFromEnv()
	if err := m.RecordJobOrigin(jobID, sessionID, cwd); err != nil {
		m.logf("job %s: session not recorded: %v", jobID, err)
	}
}

// RecordMilestoneOrigin records that sessionID, working in project directory cwd, switched auto_start on
// for the milestone: the jobs the daemon starts on it are that session's (queueAutoStarts), so their
// job-done lines wake it without tmux.
func (m *Manager) RecordMilestoneOrigin(id int64, sessionID, cwd string) error {
	if err := m.Store.SetMilestoneAutoOrigin(id, sessionID, projectDir(cwd)); err != nil {
		return err
	}
	m.touchSessionWake()
	return nil
}

// RecordMilestoneOriginFromEnv is RecordMilestoneOrigin for the session this process runs in. It never
// fails the call that switched auto_start on.
//
// Outside any session (a plain shell) the milestone stays with the session that owns it; with no owner
// yet, the shell's directory is recorded, so a session of that project gets the lines.
func (m *Manager) RecordMilestoneOriginFromEnv(id int64) {
	sessionID, cwd := OriginFromEnv()
	if sessionID == "" {
		if owner, _, err := m.Store.MilestoneAutoOrigin(id); err != nil || owner != "" {
			return
		}
	}
	if err := m.RecordMilestoneOrigin(id, sessionID, cwd); err != nil {
		m.logf("milestone %d: session not recorded: %v", id, err)
	}
}

// RecordJobResumeFromEnv is RecordJobOriginFromEnv for a resume: the session that resumed the job
// gets the new attempt's line. A resume from outside any session leaves the job with the session that
// started it.
func (m *Manager) RecordJobResumeFromEnv(jobID string) {
	if sessionID, _ := OriginFromEnv(); sessionID != "" {
		m.RecordJobOriginFromEnv(jobID)
	}
}

// hookOrigin reports whether an open session without tmux started the job: its line is then due to
// that session whatever tmux does.
//
// When the session that started the job is gone (it was cleared and has a new id, it ended, or its id
// was never known), the line belongs to the sessions of the same project directory, as for the
// waiter: an open session without tmux there makes the line due as well. With a tmux pane and such a
// session in one directory a line may so reach both; the other choice would be a session that waits
// for a job and is never woken.
func (m *Manager) hookOrigin(jobID string) bool {
	rec, err := m.Store.SessionDelivery(jobID)
	if err != nil || rec == nil {
		return false
	}
	return m.hookOriginOf(rec.SessionID, rec.Cwd)
}

// hookOriginOf is hookOrigin for an origin that is known without a job: a session id and its project
// directory (as projectDir spells it).
func (m *Manager) hookOriginOf(sessionID, cwd string) bool {
	if sessionID != "" {
		if hs, err := m.Store.HookSessionRecord(sessionID); err != nil {
			return false
		} else if hs.Open() {
			return hs.Transport == store.HookTransportHook
		}
	}
	if cwd == "" {
		return false
	}
	open, err := m.Store.OpenHookSessions()
	if err != nil {
		return false
	}
	for _, hs := range open {
		if hs.Transport == store.HookTransportHook && !hs.Gone && projectDir(hs.Cwd) == cwd {
			return true
		}
	}
	return false
}

// sessionLinesDue records the job-done line of every job of batch as due to the session that started
// it, before the job is marked notified: a crash in between repeats this step for the same attempt,
// which changes nothing. With a tmux target only the jobs of open sessions without tmux are due this
// way; every other line is tmux's to deliver (sessionLinesTmux). The line is the job's own
// (DoneLineFor), also when tmux coalesces several jobs into one line.
func (m *Manager) sessionLinesDue(target string, batch []*store.Job) error {
	// A session that crashed must not keep the line: its host is looked at before the line is due.
	m.markGoneSessions(m.Now())
	due := false
	for _, j := range batch {
		m.ensureAutoOrigin(j)
		if target != "" && !m.hookOrigin(j.ID) {
			continue
		}
		if err := m.Store.SessionLineDue(j.ID, j.Attempt, Printable(m.DoneLineFor(j), 0), m.Now()); err != nil {
			return err
		}
		due = true
	}
	if due {
		m.touchSessionWake()
	}
	return nil
}

// sessionLinesTmux notes in the record that tmux typed the lines of batch. It runs after tmux accepted
// the line, so a failure here loses nothing and is only logged.
func (m *Manager) sessionLinesTmux(batch []*store.Job) {
	bound, _, err := m.Store.HookSession()
	if err != nil {
		m.logf("session delivery: %v", err)
	}
	for _, j := range batch {
		if m.hookOrigin(j.ID) {
			continue
		}
		if err := m.Store.SessionLineDelivered(j.ID, j.Attempt, Printable(m.DoneLineFor(j), 0), bound, ViaTmux, m.Now()); err != nil {
			m.logf("session delivery: %v", err)
		}
	}
}

// pruneSessionDeliveries drops the finished records older than sessionDeliveryMaxAge.
func (m *Manager) pruneSessionDeliveries(now time.Time) {
	if err := m.Store.PruneSessionDeliveries(now.Add(-sessionDeliveryMaxAge)); err != nil {
		m.logf("session delivery: %v", err)
	}
}

// SessionWaitState is what a waiter decides on.
type SessionWaitState struct {
	// Recorded: the plugin's SessionStart hook recorded the session at some time.
	Recorded bool
	// Serves: the session is recorded and has not ended.
	Serves bool
	// Tmux: tmux delivers the job-done lines to this session, so nothing waits for them.
	Tmux bool
	// HostGone: the process recorded as the session's host is gone (the session crashed, or the host was
	// misidentified; a waiter tells the two apart by when it sees this).
	HostGone bool
	// InFlight are the session's jobs that have not ended, or ended and have no line yet.
	InFlight []string
	// Running counts the jobs of InFlight that run now.
	Running int
	// Pending counts the lines that are due and not confirmed as shown.
	Pending int
}

// sessionDir is the project directory of sessionID: the one its SessionStart hook recorded, else cwd.
func (m *Manager) sessionDir(sessionID, cwd string) (*store.HookSessionRecord, string, error) {
	var rec *store.HookSessionRecord
	if sessionID != "" {
		var err error
		if rec, err = m.Store.HookSessionRecord(sessionID); err != nil {
			return nil, "", err
		}
	}
	if rec != nil {
		cwd = rec.Cwd
	}
	return rec, projectDir(cwd), nil
}

// SessionWaitState returns what sessionID still waits for. cwd is the project directory to use for a
// session the plugin did not record (`agent-jobs wait` with the plugin's hooks off).
func (m *Manager) SessionWaitState(sessionID, cwd string) (SessionWaitState, error) {
	var st SessionWaitState
	rec, dir, err := m.sessionDir(sessionID, cwd)
	if err != nil {
		return st, err
	}
	st.Recorded = rec != nil
	st.Serves = rec != nil && !rec.Closed
	st.Tmux = rec != nil && rec.Transport == store.HookTransportTmux
	st.HostGone = rec != nil && rec.HostPID != 0 && (rec.Gone || sessionHostGone(rec.HostPID, rec.HostStart))
	if bound, _, err := m.Store.HookSession(); err != nil {
		return st, err
	} else if bound != "" && bound == sessionID {
		st.Tmux = true
	}
	// Without a target nothing is typed anywhere: a session once recorded as tmux is served by its hooks.
	st.Tmux = st.Tmux && m.Config().NotifyTmuxTarget != ""
	// "About to start" is read before the jobs: a start the daemon queues between the two reads is
	// named by the first as a task or by the second as a job (its origin is written with it), never by
	// neither.
	ahead := m.autoStartsAhead(sessionID, dir)
	betweenWaitReads()
	w, err := m.Store.SessionWaitState(sessionID, dir)
	if err != nil {
		return st, err
	}
	st.InFlight, st.Running, st.Pending = append(w.InFlight, ahead...), w.Running, w.Pending
	return st, nil
}

// betweenWaitReads runs between the two reads of SessionWaitState. A variable so that a test can let
// the daemon queue a start exactly there.
var betweenWaitReads = func() {}

// originServes reports whether the session sessionID, working in project directory dir, stands for the
// origin (a session id and its project directory): it is that session, or that session is gone (not
// known, never recorded, ended, or its host process found gone) and this one works in the same
// directory. The rule of the job-done lines (store sessionEligible), for what has no job yet.
func (m *Manager) originServes(originSession, originCwd, sessionID, dir string) bool {
	originSession = m.Store.ResolveSession(originSession)
	if sessionID != "" && originSession == sessionID {
		return true
	}
	if originCwd == "" || originCwd != dir {
		return false
	}
	if originSession == "" {
		return true
	}
	rec, err := m.Store.HookSessionRecord(originSession)
	return err == nil && !rec.Open()
}

// autoStartsAhead names the tasks the daemon is about to start for this session: the ready tasks of
// the open milestones this session switched auto_start on for (autoStartsDue), as "milestone 3 task T2
// (about to start)". They count as in flight: a session that accepted T1 and ended its turn before
// the daemon's next tick waits for T2. Nothing is named while the config switch is off. A fault names
// nothing: the waiter then ends as it did without this.
func (m *Manager) autoStartsAhead(sessionID, dir string) []string {
	if !m.Config().AutoStartOn() {
		return nil
	}
	ctx := context.Background()
	list, err := m.Store.ListMilestones(ctx, store.MilestoneFilter{Status: store.MilestoneOpen})
	if err != nil {
		return nil
	}
	var out []string
	for _, ms := range list {
		if !ms.AutoStart {
			continue
		}
		session, cwd, err := m.Store.MilestoneAutoOrigin(ms.ID)
		if err != nil || (session == "" && cwd == "") || !m.originServes(session, cwd, sessionID, dir) {
			continue
		}
		due, err := m.autoStartsDue(ctx, ms)
		if err != nil {
			continue
		}
		for _, d := range due {
			out = append(out, fmt.Sprintf("milestone %d task %s (about to start)", ms.ID, d.task.Key))
		}
	}
	return out
}

// recordAutoOrigin makes the session that switched auto_start on for the milestone the origin of a job
// the daemon started on it. Without a recorded session or directory nothing is recorded.
func (m *Manager) recordAutoOrigin(milestoneID int64, jobID string) {
	session, cwd, err := m.Store.MilestoneAutoOrigin(milestoneID)
	if err == nil && (session != "" || cwd != "") {
		err = m.RecordJobOrigin(jobID, session, cwd)
	}
	if err != nil {
		m.logf("job %s: session not recorded: %v", jobID, err)
	}
}

// ensureAutoOrigin gives a job on a milestone that has no origin on record the milestone's one, before
// its line becomes due: a daemon that died between queueing an automatic start and recording its
// origin must not leave a line nobody can take. Every other start records its origin itself.
func (m *Manager) ensureAutoOrigin(j *store.Job) {
	if j.MilestoneID == 0 {
		return
	}
	if rec, err := m.Store.SessionDelivery(j.ID); err != nil || rec != nil {
		return
	}
	m.recordAutoOrigin(j.MilestoneID, j.ID)
}

// SessionClaim is a set of job-done lines taken for one session. The path that holds it shows the
// lines and then calls Confirm; when it could not show them it calls Release.
type SessionClaim struct {
	// Lines are the job-done lines, oldest first; JobIDs are their jobs, in the same order.
	Lines   []string
	JobIDs  []string
	token   string
	session string
	m       *Manager
}

// ClaimSessionLines takes the lines that are due to sessionID over path via; nil when there are none
// or another path holds them. cwd is as for SessionWaitState.
func (m *Manager) ClaimSessionLines(sessionID, cwd, via string) (*SessionClaim, error) {
	_, dir, err := m.sessionDir(sessionID, cwd)
	if err != nil {
		return nil, err
	}
	var raw [12]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return nil, fmt.Errorf("claim session lines: %w", err)
	}
	c := &SessionClaim{token: hex.EncodeToString(raw[:]), session: sessionID, m: m}
	rows, err := m.Store.ClaimSessionLines(sessionID, dir, via, c.token, m.Now(), SessionClaimTTL)
	if err != nil || len(rows) == 0 {
		return nil, err
	}
	// Oldest finish first, as the tmux lines come.
	finished := map[string]time.Time{}
	for _, r := range rows {
		if j, err := m.Store.Get(r.JobID); err == nil && j.FinishedAt != nil {
			finished[r.JobID] = *j.FinishedAt
		}
	}
	sort.SliceStable(rows, func(a, b int) bool { return finished[rows[a].JobID].Before(finished[rows[b].JobID]) })
	for _, r := range rows {
		c.Lines = append(c.Lines, r.Line)
		c.JobIDs = append(c.JobIDs, r.JobID)
	}
	return c, nil
}

// On returns the claim bound to m: a waiter closes the store between taking the lines and recording
// what became of them.
func (c *SessionClaim) On(m *Manager) *SessionClaim {
	return &SessionClaim{Lines: c.Lines, JobIDs: c.JobIDs, token: c.token, session: c.session, m: m}
}

// Confirm records the claim's lines as shown. A shown line is news: the session's count of wakes
// without news starts again.
func (c *SessionClaim) Confirm() error {
	if err := c.m.Store.ConfirmSessionLines(c.token, c.m.Now()); err != nil {
		return err
	}
	ResetWakeNote(c.m.StateDir, c.session)
	c.m.touchSessionWake()
	return nil
}

// Release gives the claim's lines back: they were not shown, and the next path shows them.
func (c *SessionClaim) Release() {
	if c == nil {
		return
	}
	if err := c.m.Store.ReleaseSessionLines(c.token); err != nil {
		c.m.logf("session delivery: %v", err)
	}
}

// The bound on wakes without news. A waiter whose limit passes while jobs still run wakes the session
// with a [jobs:still-running] line, and the Stop of that turn waits again: without a bound a job that
// never starts or never ends would cost a turn at every limit for ever. So each session has a note
// (hook-sessions/<hash>.wakes): how many such lines it got since the last news, and whether it was
// told that nothing is running. A prompt of the user and a shown job-done line are news and remove
// the note (ResetWakeNote).

// MaxStillWakes is how many [jobs:still-running] lines a session gets in a row without news.
const MaxStillWakes = 3

// WakeNote is a session's count of wakes without news.
type WakeNote struct {
	// Still counts the [jobs:still-running] lines since the last news.
	Still int `json:"still"`
	// Idle is set once the session was told that none of its jobs is running, or the daemon is not.
	Idle bool `json:"idle"`
}

func wakeNotePath(stateDir, sessionID string) string {
	return waiterBase(stateDir, sessionID) + ".wakes"
}

// ReadWakeNote returns the wake note of sessionID; the zero note when there is none.
func ReadWakeNote(stateDir, sessionID string) WakeNote {
	var n WakeNote
	if b, err := os.ReadFile(wakeNotePath(stateDir, sessionID)); err == nil {
		_ = json.Unmarshal(b, &n)
	}
	return n
}

// WriteWakeNote stores the wake note of sessionID. A waiter that cannot store it must not wake.
func WriteWakeNote(stateDir, sessionID string, n WakeNote) error {
	path := wakeNotePath(stateDir, sessionID)
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	b, _ := json.Marshal(n)
	return writeAtomic(path, b)
}

// ResetWakeNote removes the wake note of sessionID: there was news (a prompt, a shown line).
func ResetWakeNote(stateDir, sessionID string) {
	if sessionID != "" {
		_ = os.Remove(wakeNotePath(stateDir, sessionID))
	}
}

// DaemonAlive reports whether a daemon of the state in stateDir runs now: the pid it published lives,
// and daemon.lock is held (a running daemon holds it for its whole life; the pid alone may be another
// process by now). The lock is looked at only when the published pid lives: a daemon takes the lock
// before it publishes itself, so a look never meets a daemon that is still taking it. It asks with a
// shared lock, so two that ask do not see each other.
func DaemonAlive(stateDir string) bool {
	if d, err := readDaemonInfo(stateDir); err != nil || !alive(d.PID) {
		return false
	}
	f, err := os.OpenFile(filepath.Join(stateDir, "daemon.lock"), os.O_RDWR, 0)
	if err != nil {
		return false
	}
	defer f.Close()
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_SH|syscall.LOCK_NB); err != nil {
		return err == syscall.EWOULDBLOCK
	}
	_ = syscall.Flock(int(f.Fd()), syscall.LOCK_UN)
	return false
}

// DaemonRestartPrefix starts the line that says the running daemon must be restarted.
const DaemonRestartPrefix = "[jobs:daemon-restart] "

// DaemonRestartNeeded says why the running daemon must be restarted before sessions are woken, "" when
// it need not be: a daemon runs, and it is another version than this binary, or the binary it was
// started from was replaced on disk since. A daemon from before the session delivery marks a job
// notified without recording its line, so no waiter and no safety net ever shows it.
func (m *Manager) DaemonRestartNeeded() string {
	d, err := m.ReadDaemonInfo()
	if err != nil || !DaemonAlive(m.StateDir) {
		return ""
	}
	why := ""
	if d.Version != Version {
		why = fmt.Sprintf("the running agent-jobs daemon is version %s, the installed binary is %s", Printable(d.Version, 64), Version)
	} else if d.Binary.Path != "" {
		if now, err := StatIdentity(d.Binary.Path); err == nil && !d.Binary.Same(now) {
			why = "the running agent-jobs daemon was started from a binary that has been replaced since"
		}
	}
	if why == "" {
		return ""
	}
	return why + ": restart it with `agent-jobs setup --agent " + Printable(m.Agent, 64) + "` (it waits while jobs run). " +
		"Until then a job that ends may not wake this session and its job-done line may not be shown: read job_status."
}

// One waiter per session. Its state is three files next to the session's dedupe state
// (hook-sessions/<hash>.*): who waits (.waiter: a token, the path and when), and one lock per kind of
// waiter, held for as long as the process lives, so a waiter that was killed frees its place at once.
//
//   - A newer Stop hook takes over from an older one of the same session: the older hook may belong to a
//     turn Claude Code no longer listens to, the newest never does. The older one sees the new token and
//     ends silently.
//   - A hook and a background `agent-jobs wait` never wait side by side: whichever comes second ends
//     at once. Otherwise the one that lost the line would wake the session with nothing to say.

type waiterNote struct {
	Token   string `json:"token"`
	Via     string `json:"via"`
	PID     int    `json:"pid"`
	ArmedAt int64  `json:"armed_at"`
}

// WaiterSlot is a waiting process's place as the waiter of one session.
type WaiterSlot struct {
	base  string
	via   string
	token string
	lock  *os.File // this kind's lock once it is held
}

func waiterBase(stateDir, sessionID string) string {
	sum := sha256.Sum256([]byte(sessionID))
	return filepath.Join(stateDir, hookSessionsDir, hex.EncodeToString(sum[:12]))
}

// waiterFiles are the files of a session's waiter slot, for the pruning of a session long gone.
func waiterFiles(stateDir, sessionID string) []string {
	base := waiterBase(stateDir, sessionID)
	return []string{base + ".waiter", base + ".waiter.hook.lock", base + ".waiter.bg.lock", base + ".wakes"}
}

func waiterLockPath(base, via string) string {
	if via == ViaWait {
		return base + ".waiter.bg.lock"
	}
	return base + ".waiter.hook.lock"
}

// tryWaiterLock takes the lock file at path without waiting; nil when another process holds it.
func tryWaiterLock(path string) (*os.File, error) {
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, err
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		_ = f.Close()
		if err == syscall.EWOULDBLOCK {
			return nil, nil
		}
		return nil, err
	}
	return f, nil
}

// waiterAlive reports whether a waiter of the given kind lives for the slot at base. It asks with a
// shared lock, so two processes that ask at the same moment do not see each other as a waiter.
func waiterAlive(base, via string) bool {
	f, err := os.OpenFile(waiterLockPath(base, via), os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return false
	}
	defer f.Close()
	return syscall.Flock(int(f.Fd()), syscall.LOCK_SH|syscall.LOCK_NB) == syscall.EWOULDBLOCK
}

func readWaiterNote(base string) (waiterNote, bool) {
	var n waiterNote
	b, err := os.ReadFile(base + ".waiter")
	if err != nil || json.Unmarshal(b, &n) != nil {
		return n, false
	}
	return n, true
}

// TakeWaiterSlot makes this process the waiter of sessionID, on path via (ViaHookWait or ViaWait). ok
// is false when the session already has a waiter this one must not replace: for a hook, a living
// background wait; for a background wait, any living waiter.
func TakeWaiterSlot(stateDir, sessionID, via string) (slot *WaiterSlot, ok bool, err error) {
	base := waiterBase(stateDir, sessionID)
	if err := os.MkdirAll(filepath.Dir(base), 0o700); err != nil {
		return nil, false, err
	}
	w := &WaiterSlot{base: base, via: via}
	if via == ViaWait {
		if w.lock, err = tryWaiterLock(waiterLockPath(base, ViaWait)); err != nil || w.lock == nil {
			return nil, false, err
		}
		if waiterAlive(base, ViaHookWait) {
			w.Close()
			return nil, false, nil
		}
	} else if waiterAlive(base, ViaWait) {
		return nil, false, nil
	}
	var raw [8]byte
	if _, err := rand.Read(raw[:]); err != nil {
		w.Close()
		return nil, false, err
	}
	w.token = hex.EncodeToString(raw[:])
	b, _ := json.Marshal(waiterNote{Token: w.token, Via: via, PID: os.Getpid(), ArmedAt: time.Now().Unix()})
	tmp := base + ".waiter." + w.token
	if err := os.WriteFile(tmp, b, 0o600); err != nil {
		w.Close()
		return nil, false, err
	}
	if err := os.Rename(tmp, base+".waiter"); err != nil {
		_ = os.Remove(tmp)
		w.Close()
		return nil, false, err
	}
	w.hold()
	return w, true, nil
}

// hold takes this kind's lock when it is free. A hook that took over waits for the older hook to let go.
func (w *WaiterSlot) hold() {
	if w.lock == nil {
		w.lock, _ = tryWaiterLock(waiterLockPath(w.base, w.via))
	}
}

// Superseded reports whether this waiter must end without a word: a newer hook took the session
// over, or (for a hook) a background wait started beside it.
func (w *WaiterSlot) Superseded() bool {
	if w.via == ViaWait {
		return false
	}
	if n, ok := readWaiterNote(w.base); ok && n.Token != w.token {
		return true
	}
	if waiterAlive(w.base, ViaWait) {
		return true
	}
	w.hold()
	return false
}

// Close frees the slot.
func (w *WaiterSlot) Close() {
	if w == nil || w.lock == nil {
		return
	}
	_ = syscall.Flock(int(w.lock.Fd()), syscall.LOCK_UN)
	_ = w.lock.Close()
	w.lock = nil
}

func viaWords(via string) string {
	switch via {
	case ViaHookWait:
		return "the Stop hook woke the session"
	case ViaWait:
		return "a background agent-jobs wait woke the session"
	case ViaPrompt:
		return "shown before a prompt"
	case ViaSessionStart:
		return "shown when the session started"
	case ViaTmux:
		return "typed into the tmux pane"
	}
	return via
}

// DeliveryPath says in plain words how job-done lines reach sessionID, one line per fact (`agent-jobs
// doctor delivery`, system_doctor). With an empty sessionID it describes every open session.
func (m *Manager) DeliveryPath(sessionID string) (out []string) {
	if sessionID == "" {
		open, err := m.Store.OpenHookSessions()
		if err != nil {
			return []string{"delivery: the sessions cannot be read: " + Printable(err.Error(), 200)}
		}
		if len(open) == 0 {
			return []string{m.noSessionWords()}
		}
		var out []string
		for _, rec := range open {
			out = append(out, m.DeliveryPath(rec.SessionID)...)
		}
		return out
	}
	name := "session " + Printable(sessionID, 64)
	if msg := m.DaemonRestartNeeded(); msg != "" {
		defer func() { out = append([]string{"daemon: " + msg}, out...) }()
	}
	rec, err := m.Store.HookSessionRecord(sessionID)
	if err != nil {
		return []string{name + ": its record cannot be read: " + Printable(err.Error(), 200)}
	}
	if rec == nil {
		return []string{name + ": not recorded. " + m.noSessionWords()}
	}
	base := waiterBase(m.StateDir, sessionID)
	switch {
	case rec.Closed:
		out = append(out, name+": ended. Lines it did not get are shown to the next session of the same project directory ("+Printable(rec.Cwd, 200)+").")
	case rec.Transport == store.HookTransportTmux:
		out = append(out, name+": tmux. Job-done lines are typed into the tmux pane "+Printable(m.Config().NotifyTmuxTarget, 64)+
			", as always; the Stop hook does not wait in this session.")
	case waiterAlive(base, ViaWait):
		out = append(out, name+": a background agent-jobs wait is waiting now. The session wakes by itself when one of its jobs ends.")
	case waiterAlive(base, ViaHookWait):
		out = append(out, name+": the plugin's Stop hook is waiting now. The session wakes by itself when one of its jobs ends.")
	default:
		if n, ok := readWaiterNote(base); ok {
			out = append(out, name+": the plugin's Stop hook. It is not waiting now (it last started to wait at "+
				time.Unix(n.ArmedAt, 0).UTC().Format("2006-01-02 15:04 UTC")+"): it waits only while a job of this session runs, "+
				"and starts again each time the session ends a turn.")
		} else {
			out = append(out, name+": the plugin's Stop hook, which has not waited in this session yet: it waits only when a turn ends "+
				"while a job this session started is running. If a job runs and it still does not wait, the plugin's option "+
				"hook_wait is off: lines are then shown before the next prompt, and `agent-jobs wait` as a background command "+
				"wakes the session instead.")
		}
	}
	if !rec.Closed {
		switch {
		case rec.HostPID == 0:
			out = append(out, "  host process: not identified, so after /clear and after a crash the lines go by project directory ("+Printable(rec.Cwd, 200)+")")
		case rec.Gone || sessionHostGone(rec.HostPID, rec.HostStart):
			out = append(out, fmt.Sprintf("  host process: pid %d is gone; lines of this session go to the next session of %s", rec.HostPID, Printable(rec.Cwd, 200)))
		default:
			out = append(out, fmt.Sprintf("  host process: pid %d (a /clear in it keeps this session's lines and jobs)", rec.HostPID))
		}
	}
	if st, err := m.SessionWaitState(sessionID, ""); err == nil && !rec.Closed {
		if len(st.InFlight) > 0 {
			out = append(out, fmt.Sprintf("  jobs of this session that have not ended: %s", strings.Join(st.InFlight, ", ")))
		}
		if st.Pending > 0 {
			out = append(out, fmt.Sprintf("  lines waiting to be shown: %d (before the next prompt at the latest)", st.Pending))
		}
	}
	if last, err := m.Store.LastSessionDelivery(sessionID); err == nil && last != nil {
		out = append(out, fmt.Sprintf("  last line: job %s at %s (%s)", last.JobID,
			last.DeliveredAt.UTC().Format("2006-01-02 15:04 UTC"), viaWords(last.Via)))
	}
	return out
}

// noSessionWords is what doctor says where no session is recorded.
func (m *Manager) noSessionWords() string {
	if t := m.Config().NotifyTmuxTarget; t != "" {
		return "Job-done lines are typed into the tmux pane " + Printable(t, 64) + " (notify_tmux_target). " +
			"No session of the Claude Code plugin is recorded."
	}
	return "The plugin's SessionStart hook has not recorded this session (the plugin is not installed, its option hook_bind is off, " +
		"or the session works outside orchestrator_dir), so nothing wakes it: read results with job_status and job_result, " +
		"or start `agent-jobs wait` as a background command."
}
