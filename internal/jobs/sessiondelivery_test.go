package jobs

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/qwwiwi/agent-jobs/internal/store"
)

// The per-session delivery record: which session started a job, which job-done lines are due to it,
// and which path showed them. These tests cover the record and the daemon's side of it; the waiting
// hook and the command are covered in cmd/agent-jobs (HookWait).

// startedBy enqueues a job that session started from cwd.
func startedBy(t *testing.T, m *Manager, session, cwd string, mod func(*StartRequest)) *store.Job {
	t.Helper()
	j := enqueue(t, m, "brief", mod)
	if err := m.RecordJobOrigin(j.ID, session, cwd); err != nil {
		t.Fatal(err)
	}
	return j
}

// openSession records session as one the plugin's hooks serve, without tmux.
func openSession(t *testing.T, m *Manager, session, cwd string) {
	t.Helper()
	transport, err := m.BindPluginSession(SessionStartInput{SessionID: session, Cwd: cwd}, "")
	if err != nil || transport != store.HookTransportHook {
		t.Fatalf("bind %s: transport %q, %v", session, transport, err)
	}
}

// finishNow cancels the job and lets the daemon's notify step run once.
func finishNow(t *testing.T, m *Manager, id string) *store.Job {
	t.Helper()
	if err := m.Cancel(id); err != nil {
		t.Fatal(err)
	}
	if err := m.notifyPending(); err != nil {
		t.Fatal(err)
	}
	return get(t, m, id)
}

func waitState(t *testing.T, m *Manager, session string) SessionWaitState {
	t.Helper()
	st, err := m.SessionWaitState(session, "")
	if err != nil {
		t.Fatal(err)
	}
	return st
}

// claimLines takes the due lines of session over path via and confirms them.
func claimLines(t *testing.T, m *Manager, session, via string) []string {
	t.Helper()
	c, err := m.ClaimSessionLines(session, "", via)
	if err != nil {
		t.Fatal(err)
	}
	if c == nil {
		return nil
	}
	if err := c.Confirm(); err != nil {
		t.Fatal(err)
	}
	return c.Lines
}

// Without tmux the daemon records the job-done line as due to the session that started the job: the
// same line tmux delivery would type. It is taken once, and the record says by which path.
func TestSessionDeliveryLineDueWithoutTmux(t *testing.T) {
	m := newManager(t)
	cwd := t.TempDir()
	openSession(t, m, "s1", cwd)
	j := startedBy(t, m, "s1", cwd, nil)

	if st := waitState(t, m, "s1"); !st.Serves || st.Tmux || len(st.InFlight) != 1 || st.InFlight[0] != j.ID || st.Pending != 0 {
		t.Fatalf("while the job is queued: %+v", st)
	}
	if got := claimLines(t, m, "s1", ViaHookWait); got != nil {
		t.Fatalf("a line before the job ended: %q", got)
	}
	done := finishNow(t, m, j.ID)
	if done.NotifiedAt == nil {
		t.Fatal("the job is not marked notified: its cleanup would never run")
	}
	if st := waitState(t, m, "s1"); len(st.InFlight) != 0 || st.Pending != 1 {
		t.Fatalf("after the job ended: %+v", st)
	}
	want := m.DoneLineFor(done)
	got := claimLines(t, m, "s1", ViaHookWait)
	if len(got) != 1 || got[0] != want || !strings.HasPrefix(want, doneLinePrefix) {
		t.Fatalf("line\n got %q\nwant %q", got, want)
	}
	if again := claimLines(t, m, "s1", ViaPrompt); again != nil {
		t.Fatalf("delivered twice: %q", again)
	}
	if st := waitState(t, m, "s1"); len(st.InFlight) != 0 || st.Pending != 0 {
		t.Fatalf("after the delivery: %+v", st)
	}
	rec, err := m.Store.SessionDelivery(j.ID)
	if err != nil || rec == nil || rec.SessionID != "s1" || rec.Via != ViaHookWait || rec.ClaimedBy != "s1" || rec.DeliveredAt.IsZero() || rec.Line != want {
		t.Fatalf("record: %+v, %v", rec, err)
	}
	if _, err := os.Stat(SessionWakeFile(m.StateDir)); err != nil {
		t.Fatalf("the daemon did not touch the wake file: %v", err)
	}
}

// Two paths that ask for the same line at the same moment: one gets it, the other gets nothing.
func TestSessionDeliveryClaimedOnce(t *testing.T) {
	m := newManager(t)
	cwd := t.TempDir()
	openSession(t, m, "s1", cwd)
	j := startedBy(t, m, "s1", cwd, nil)
	finishNow(t, m, j.ID)

	first, err := m.ClaimSessionLines("s1", "", ViaHookWait)
	if err != nil || first == nil || len(first.Lines) != 1 {
		t.Fatalf("first claim: %+v, %v", first, err)
	}
	second, err := m.ClaimSessionLines("s1", "", ViaWait)
	if err != nil || second != nil {
		t.Fatalf("second claim while the first is not confirmed: %+v, %v", second, err)
	}
	// Until the first path confirms, a waiter still has something to wait for.
	if st := waitState(t, m, "s1"); st.Pending != 1 {
		t.Fatalf("pending while claimed: %+v", st)
	}
	if err := first.Confirm(); err != nil {
		t.Fatal(err)
	}
	if third := claimLines(t, m, "s1", ViaPrompt); third != nil {
		t.Fatalf("claimed after the confirmation: %q", third)
	}
}

// A path that took a line and died before it showed it: the line is offered again once the claim is
// SessionClaimTTL old (a repeat, never a loss). A path that could not print gives the line back at once.
func TestSessionDeliveryCrashRepeatsNeverLoses(t *testing.T) {
	m := newManager(t)
	now := coalesceClock(m)
	cwd := t.TempDir()
	openSession(t, m, "s1", cwd)
	j := startedBy(t, m, "s1", cwd, nil)
	finishNow(t, m, j.ID)

	crashed, err := m.ClaimSessionLines("s1", "", ViaHookWait)
	if err != nil || crashed == nil {
		t.Fatalf("claim: %+v, %v", crashed, err)
	}
	*now = now.Add(SessionClaimTTL - time.Second)
	if c, _ := m.ClaimSessionLines("s1", "", ViaPrompt); c != nil {
		t.Fatalf("taken again inside the claim's lifetime: %+v", c)
	}
	*now = now.Add(time.Second)
	again, err := m.ClaimSessionLines("s1", "", ViaPrompt)
	if err != nil || again == nil || len(again.Lines) != 1 || again.Lines[0] != crashed.Lines[0] {
		t.Fatalf("the line of a dead claim was not offered again: %+v, %v", again, err)
	}
	// The dead path's late confirmation no longer owns the line.
	if err := crashed.Confirm(); err != nil {
		t.Fatal(err)
	}
	if rec, _ := m.Store.SessionDelivery(j.ID); rec == nil || !rec.DeliveredAt.IsZero() {
		t.Fatalf("a stale claim confirmed the line: %+v", rec)
	}
	again.Release()
	back, err := m.ClaimSessionLines("s1", "", ViaSessionStart)
	if err != nil || back == nil || len(back.Lines) != 1 {
		t.Fatalf("a released line was not offered at once: %+v, %v", back, err)
	}
	if err := back.Confirm(); err != nil {
		t.Fatal(err)
	}
	if rec, _ := m.Store.SessionDelivery(j.ID); rec == nil || rec.DeliveredAt.IsZero() || rec.Via != ViaSessionStart {
		t.Fatalf("record after the repeat: %+v", rec)
	}
}

// Two open sessions of one project: each gets the lines of its own jobs only.
func TestSessionDeliveryTwoSessionsOneProject(t *testing.T) {
	m := newManager(t)
	cwd := t.TempDir()
	openSession(t, m, "s1", cwd)
	openSession(t, m, "s2", cwd)
	a := startedBy(t, m, "s1", cwd, nil)
	b := startedBy(t, m, "s2", cwd, func(r *StartRequest) { r.Title = "second" })

	if st := waitState(t, m, "s2"); len(st.InFlight) != 1 || st.InFlight[0] != b.ID {
		t.Fatalf("s2 waits for %v, want only its own job", st.InFlight)
	}
	doneA := finishNow(t, m, a.ID)
	if got := claimLines(t, m, "s2", ViaHookWait); got != nil {
		t.Fatalf("s2 got the line of s1's job: %q", got)
	}
	if got := claimLines(t, m, "s1", ViaHookWait); len(got) != 1 || got[0] != m.DoneLineFor(doneA) {
		t.Fatalf("s1: %q", got)
	}
	doneB := finishNow(t, m, b.ID)
	if got := claimLines(t, m, "s1", ViaHookWait); got != nil {
		t.Fatalf("s1 got the line of s2's job: %q", got)
	}
	if got := claimLines(t, m, "s2", ViaPrompt); len(got) != 1 || got[0] != m.DoneLineFor(doneB) {
		t.Fatalf("s2: %q", got)
	}
}

// A session that was cleared or resumed under a new session_id gets the lines of the old one by
// project directory: the old session is closed (or was never recorded), so nobody else can show them.
// A session of another project never does.
func TestSessionDeliveryClearedSessionByDirectory(t *testing.T) {
	m := newManager(t)
	cwd, other := t.TempDir(), t.TempDir()
	openSession(t, m, "old", cwd)
	j := startedBy(t, m, "old", cwd, nil)
	unknown := startedBy(t, m, "", cwd, func(r *StartRequest) { r.Title = "no session id" })
	if err := m.EndPluginSession("old"); err != nil {
		t.Fatal(err)
	}
	openSession(t, m, "new", cwd)
	openSession(t, m, "elsewhere", other)

	if st := waitState(t, m, "new"); len(st.InFlight) != 2 {
		t.Fatalf("the new session waits for %v, want both jobs of its directory", st.InFlight)
	}
	if st := waitState(t, m, "elsewhere"); len(st.InFlight) != 0 || st.Pending != 0 {
		t.Fatalf("a session of another project: %+v", st)
	}
	finishNow(t, m, j.ID)
	finishNow(t, m, unknown.ID)
	if got := claimLines(t, m, "elsewhere", ViaPrompt); got != nil {
		t.Fatalf("another project got the lines: %q", got)
	}
	got := claimLines(t, m, "new", ViaSessionStart)
	if len(got) != 2 {
		t.Fatalf("the new session got %q, want both lines", got)
	}
	// The old id coming back (a resume) finds nothing left to repeat.
	openSession(t, m, "old", cwd)
	if again := claimLines(t, m, "old", ViaSessionStart); again != nil {
		t.Fatalf("repeated to the resumed session: %q", again)
	}
	// A symlinked spelling of the same directory is the same project.
	link := filepath.Join(t.TempDir(), "link")
	if err := os.Symlink(cwd, link); err != nil {
		t.Fatal(err)
	}
	k := startedBy(t, m, "", link, func(r *StartRequest) { r.Title = "via link" })
	finishNow(t, m, k.ID)
	if got := claimLines(t, m, "new", ViaPrompt); len(got) != 1 {
		t.Fatalf("job started from a symlink of the directory: %q", got)
	}
}

// Several jobs that end together: every job's own line is due, oldest finish first, so one wake
// carries them all. Without tmux and without a notify sink the daemon holds no line back (the
// coalescing window belongs to those two), and an owner-waits job keeps its marker and its record.
func TestSessionDeliverySeveralJobsTogether(t *testing.T) {
	m := newManager(t)
	m.Cfg.NotifyCoalesceSeconds = 120
	now := coalesceClock(m)
	t0 := *now
	cwd := t.TempDir()
	openSession(t, m, "s1", cwd)
	a := startedBy(t, m, "s1", cwd, nil)
	b := startedBy(t, m, "s1", cwd, func(r *StartRequest) { r.Title = "second" })
	o := startedBy(t, m, "s1", cwd, func(r *StartRequest) { r.Title = "owner"; r.OwnerWaits = true })
	for i, id := range []string{b.ID, o.ID, a.ID} {
		*now = t0.Add(time.Duration(i) * 10 * time.Second)
		if err := m.Cancel(id); err != nil {
			t.Fatal(err)
		}
	}
	notifyAt(t, m, now, t0.Add(30*time.Second))
	got := claimLines(t, m, "s1", ViaHookWait)
	want := []string{m.DoneLineFor(get(t, m, b.ID)), m.DoneLineFor(get(t, m, o.ID)), m.DoneLineFor(get(t, m, a.ID))}
	if strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Fatalf("lines:\n got %q\nwant %q", got, want)
	}
	if !strings.HasSuffix(got[1], OwnerWaitsMarker) {
		t.Fatalf("the owner-waits line lost its marker: %q", got[1])
	}
	if pending, _, err := m.OwnerPending(); err != nil || len(pending) != 1 || pending[0].JobID != o.ID {
		t.Fatalf("owner reply pending: %+v, %v", pending, err)
	}
	if st := waitState(t, m, "s1"); len(st.InFlight) != 0 || st.Pending != 0 {
		t.Fatalf("after the delivery: %+v", st)
	}
}

// With a notify tmux target nothing changes for the tmux session: the same keystrokes, and the record
// only notes that tmux delivered the line. A job another open session started without tmux is typed
// into the pane as before and is also due to that session.
func TestSessionDeliveryTmuxPathUnchanged(t *testing.T) {
	m := newManager(t)
	logf := notifyTo(t, m)
	cwd := t.TempDir()
	if err := m.Store.BindHookSession("tmux-session", m.Now()); err != nil {
		t.Fatal(err)
	}
	if err := m.Store.RecordHookSession("tmux-session", store.HookTransportTmux, cwd, m.Now()); err != nil {
		t.Fatal(err)
	}
	if err := m.Store.RecordHookSession("desktop", store.HookTransportHook, cwd, m.Now()); err != nil {
		t.Fatal(err)
	}
	plain := enqueue(t, m, "brief", nil) // started by nobody we know (a schedule, the CLI)
	own := startedBy(t, m, "tmux-session", cwd, func(r *StartRequest) { r.Title = "from tmux" })
	far := startedBy(t, m, "desktop", cwd, func(r *StartRequest) { r.Title = "from the app" })
	var want []string
	for _, j := range []*store.Job{plain, own, far} {
		want = append(want, m.DoneLineFor(finishNow(t, m, j.ID)))
	}
	got := tmuxLines(t, logf)
	if strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Fatalf("tmux lines changed:\n got %q\nwant %q", got, want)
	}
	if st := waitState(t, m, "tmux-session"); !st.Tmux {
		t.Fatalf("the tmux session is not seen as one: %+v", st)
	}
	if got := claimLines(t, m, "tmux-session", ViaPrompt); got != nil {
		t.Fatalf("the tmux session got a line a second time: %q", got)
	}
	for _, id := range []string{plain.ID, own.ID} {
		rec, err := m.Store.SessionDelivery(id)
		if err != nil || rec == nil || rec.Via != ViaTmux || rec.DeliveredAt.IsZero() {
			t.Fatalf("record of %s: %+v, %v", id, rec, err)
		}
	}
	if got := claimLines(t, m, "desktop", ViaHookWait); len(got) != 1 || got[0] != want[2] {
		t.Fatalf("the session without tmux: %q, want its own job's line", got)
	}
}

// The record lives in the store: a daemon restart loses nothing and repeats nothing, and a notify
// step that runs again for the same attempt does not make a delivered line due again.
func TestSessionDeliveryDaemonRestart(t *testing.T) {
	m := newManager(t)
	cwd := t.TempDir()
	openSession(t, m, "s1", cwd)
	a := startedBy(t, m, "s1", cwd, nil)
	b := startedBy(t, m, "s1", cwd, func(r *StartRequest) { r.Title = "second" })
	doneA := finishNow(t, m, a.ID)

	m2, err := Open("test")
	if err != nil {
		t.Fatal(err)
	}
	defer m2.Close()
	if st := waitState(t, m2, "s1"); st.Pending != 1 || len(st.InFlight) != 1 || st.InFlight[0] != b.ID {
		t.Fatalf("after the restart: %+v", st)
	}
	if got := claimLines(t, m2, "s1", ViaHookWait); len(got) != 1 || got[0] != m.DoneLineFor(doneA) {
		t.Fatalf("line after the restart: %q", got)
	}
	// A crash between «line due» and «marked notified»: the notify step runs again for the same attempt.
	if err := m2.sessionLinesDue("", []*store.Job{doneA}); err != nil {
		t.Fatal(err)
	}
	if got := claimLines(t, m2, "s1", ViaPrompt); got != nil {
		t.Fatalf("a delivered line became due again: %q", got)
	}
}

// A job that ended before its origin was recorded (it ended between job_start and the record, or
// before the first Stop): the line is still due to the session that started it.
func TestSessionDeliveryOriginAfterFinish(t *testing.T) {
	m := newManager(t)
	cwd := t.TempDir()
	openSession(t, m, "s1", cwd)
	j := enqueue(t, m, "brief", nil)
	done := finishNow(t, m, j.ID)
	if err := m.RecordJobOrigin(j.ID, "s1", cwd); err != nil {
		t.Fatal(err)
	}
	if got := claimLines(t, m, "s1", ViaHookWait); len(got) != 1 || got[0] != m.DoneLineFor(done) {
		t.Fatalf("line of a job that ended before its origin was known: %q", got)
	}
}

// One waiter per session. A newer Stop hook takes over from an older one (the newest is the one Claude
// Code listens to); a background `agent-jobs wait` and a hook never wait side by side.
func TestSessionDeliveryWaiterSlot(t *testing.T) {
	dir := t.TempDir()
	old, ok, err := TakeWaiterSlot(dir, "s1", ViaHookWait)
	if err != nil || !ok || old.Superseded() {
		t.Fatalf("first hook waiter: %v %v", ok, err)
	}
	if _, ok, err := TakeWaiterSlot(dir, "s1", ViaWait); err != nil || ok {
		t.Fatalf("a background wait started beside a waiting hook: %v %v", ok, err)
	}
	if old.Superseded() {
		t.Fatal("a refused background wait superseded the hook")
	}
	other, ok, err := TakeWaiterSlot(dir, "s2", ViaHookWait)
	if err != nil || !ok || old.Superseded() {
		t.Fatalf("another session's waiter touched this one: %v %v", ok, err)
	}
	other.Close()
	newer, ok, err := TakeWaiterSlot(dir, "s1", ViaHookWait)
	if err != nil || !ok {
		t.Fatalf("second hook waiter: %v %v", ok, err)
	}
	if !old.Superseded() || newer.Superseded() {
		t.Fatalf("takeover: old superseded %v, newer superseded %v", old.Superseded(), newer.Superseded())
	}
	old.Close()
	newer.Close()

	bg, ok, err := TakeWaiterSlot(dir, "s1", ViaWait)
	if err != nil || !ok {
		t.Fatalf("background wait with no waiter alive: %v %v", ok, err)
	}
	if _, ok, _ := TakeWaiterSlot(dir, "s1", ViaWait); ok {
		t.Fatal("two background waits of one session")
	}
	if _, ok, _ := TakeWaiterSlot(dir, "s1", ViaHookWait); ok {
		t.Fatal("a hook started waiting beside a background wait")
	}
	if bg.Superseded() {
		t.Fatal("a hook that yielded superseded the background wait")
	}
	bg.Close()
	if w, ok, _ := TakeWaiterSlot(dir, "s1", ViaHookWait); !ok {
		t.Fatal("the slot was not free after the background wait ended")
	} else {
		w.Close()
	}
}

// doctor says in plain words how the lines reach a session.
func TestSessionDeliveryPath(t *testing.T) {
	m := newManager(t)
	cwd := t.TempDir()
	text := func(session string) string { return strings.Join(m.DeliveryPath(session), "\n") }
	if got := text("nobody"); !strings.Contains(got, "not recorded") {
		t.Errorf("unknown session: %q", got)
	}
	openSession(t, m, "s1", cwd)
	if got := text("s1"); !strings.Contains(got, "Stop hook") || !strings.Contains(got, "has not waited") {
		t.Errorf("a session whose Stop hook never ran: %q", got)
	}
	w, _, err := TakeWaiterSlot(m.StateDir, "s1", ViaHookWait)
	if err != nil {
		t.Fatal(err)
	}
	if got := text("s1"); !strings.Contains(got, "waiting now") {
		t.Errorf("a session with a waiting hook: %q", got)
	}
	w.Close()
	j := startedBy(t, m, "s1", cwd, nil)
	finishNow(t, m, j.ID)
	claimLines(t, m, "s1", ViaHookWait)
	if got := text("s1"); !strings.Contains(got, "last line") || !strings.Contains(got, j.ID) {
		t.Errorf("after a delivery: %q", got)
	}
	if err := m.Store.RecordHookSession("t1", store.HookTransportTmux, cwd, m.Now()); err != nil {
		t.Fatal(err)
	}
	if got := text("t1"); !strings.Contains(got, "tmux") {
		t.Errorf("tmux session: %q", got)
	}
	if got := text(""); !strings.Contains(got, "s1") || !strings.Contains(got, "t1") {
		t.Errorf("without a session id every open session is listed: %q", got)
	}
}

// With a tmux target, a session without tmux that was cleared keeps its wake: the job's recorded
// origin is the old session_id, which is gone, so the line is due by project directory as well as
// typed into the pane. And a session once recorded as tmux is not treated as one after the target
// was removed from the config: its lines then come through the hooks.
func TestSessionDeliveryTmuxTargetAndGoneOrigin(t *testing.T) {
	m := newManager(t)
	logf := notifyTo(t, m)
	cwd := t.TempDir()
	openSession(t, m, "before-clear", cwd)
	j := startedBy(t, m, "before-clear", cwd, nil)
	if err := m.EndPluginSession("before-clear"); err != nil {
		t.Fatal(err)
	}
	openSession(t, m, "after-clear", cwd)
	if st := waitState(t, m, "after-clear"); len(st.InFlight) != 1 {
		t.Fatalf("the new session waits for %v", st.InFlight)
	}
	want := m.DoneLineFor(finishNow(t, m, j.ID))
	if got := tmuxLines(t, logf); len(got) != 1 || got[0] != want {
		t.Fatalf("tmux line: %q, want %q", got, want)
	}
	if got := claimLines(t, m, "after-clear", ViaHookWait); len(got) != 1 || got[0] != want {
		t.Fatalf("the session after the clear got %q, want its line", got)
	}

	if err := m.Store.RecordHookSession("was-tmux", store.HookTransportTmux, cwd, m.Now()); err != nil {
		t.Fatal(err)
	}
	if st := waitState(t, m, "was-tmux"); !st.Tmux {
		t.Fatalf("with a target: %+v", st)
	}
	m.Cfg.NotifyTmuxTarget = ""
	if st := waitState(t, m, "was-tmux"); st.Tmux {
		t.Fatalf("without a target the session is still seen as tmux: %+v", st)
	}
}

// DaemonAlive is true only while a daemon holds the daemon lock: a dead daemon's files prove nothing.
func TestSessionDeliveryDaemonAlive(t *testing.T) {
	m := newManager(t)
	if DaemonAlive(m.StateDir) {
		t.Fatal("alive without a daemon")
	}
	unlock, err := m.LockDaemon()
	if err != nil {
		t.Fatal(err)
	}
	// A daemon that has not published itself yet is starting: its lock is not even looked at, so a
	// look can never get in the way of the lock it is taking.
	if DaemonAlive(m.StateDir) {
		t.Fatal("alive before the daemon published its pid")
	}
	if err := m.WriteDaemonInfo(); err != nil {
		t.Fatal(err)
	}
	if !DaemonAlive(m.StateDir) {
		t.Fatal("not alive while the daemon holds its lock and its pid lives")
	}
	unlock()
	if DaemonAlive(m.StateDir) {
		t.Fatal("alive after the daemon let go of its lock")
	}
}

// A resumed job that is cancelled while it is still queued ends a second time under the attempt number
// its first end had. Its line is due again all the same: the resume starts the record afresh.
func TestSessionDeliveryResumedJobCancelledInTheQueueGetsItsLine(t *testing.T) {
	m := newManager(t)
	sessionsHome(t, true)
	cwd := t.TempDir()
	openSession(t, m, "s1", cwd)
	repo := newRepo(t)
	st := startAndStop(t, m, func(r *StartRequest) { r.RepoPath = repo; r.Kind = "fix" })
	if err := m.RecordJobOrigin(st.ID, "s1", cwd); err != nil {
		t.Fatal(err)
	}
	// The line of its first end (as a failed or timed-out attempt leaves it) was shown.
	if err := m.Store.SessionLineDue(st.ID, st.Attempt, "the line of the first end", m.Now()); err != nil {
		t.Fatal(err)
	}
	if lines := claimLines(t, m, "s1", ViaHookWait); len(lines) != 1 {
		t.Fatalf("the first line: %q", lines)
	}
	if _, err := m.Resume(st.ID, "one more try", Limits{MaxBudgetUSD: 4}); err != nil {
		t.Fatal(err)
	}
	if st := waitState(t, m, "s1"); len(st.InFlight) != 1 {
		t.Fatalf("in flight after the resume: %v", st.InFlight)
	}
	j := finishNow(t, m, st.ID)
	if j.Status != store.StatusCancelled || j.NotifiedAt == nil || j.Attempt != st.Attempt {
		t.Fatalf("the cancelled resume: %s notified %v attempt %d", j.Status, j.NotifiedAt, j.Attempt)
	}
	if lines := claimLines(t, m, "s1", ViaHookWait); len(lines) != 1 || !strings.Contains(lines[0], "cancelled") {
		t.Fatalf("lines after the resumed job was cancelled in the queue: %q", lines)
	}
}
