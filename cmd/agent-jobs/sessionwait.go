package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"strings"
	"time"

	"github.com/qwwiwi/agent-jobs/internal/jobs"
)

// A session without tmux is woken by its own waiter (internal/jobs/sessiondelivery.go has the record
// behind it):
//
//	hook wait --source plugin   the plugin's Stop hook with asyncRewake. It waits while the session has
//	                            unfinished jobs; when one ends it prints the job-done line on stderr and
//	                            exits 2, which wakes the idle session. It exits 0 at once when there is
//	                            nothing to wait for.
//	agent-jobs wait             the same wait as a background command of the session: it prints the
//	                            line on stdout and exits 0, and the end of a background command wakes
//	                            the session.
//
// And the safety net: the plugin's SessionStart and UserPromptSubmit hooks show the lines nobody
// delivered (sessionLinesFor).
//
// What waiting costs: once a tick the waiter reads the few bytes of the wake file, the waiter note of
// its session and its parent's pid. It opens the store only when the wake file changed, and every
// waitRecheck as a backstop; nothing is held open in between, and nothing grows.

var (
	// waitTick is how often a waiter looks at the wake file and at its own reasons to end.
	waitTick = time.Second
	// waitRecheck is how often a waiter looks at the store whatever the wake file says: a missed wake or
	// a stopped job is noticed this late at worst. (A daemon that died is noticed at the limit: atLimit.)
	waitRecheck = 30 * time.Second
	// hookWaitMax is the waiting hook's own limit. hooks.json gives the hook 7200 s, after which Claude
	// Code ends it without a word; the hook ends itself a little earlier, so that it can still say that
	// jobs are running and be started again by the Stop of the turn it wakes.
	hookWaitMax = 7000 * time.Second
	// backgroundWaitMax is the default limit of `agent-jobs wait`.
	backgroundWaitMax = 12 * time.Hour
	// waitStoreFailures is how many looks at the store in a row may fail before a waiter gives up.
	waitStoreFailures = 5
)

// daemonAlive reports whether the daemon of the state dir runs; a variable so that a test can say so.
var daemonAlive = jobs.DaemonAlive

// startParent is the process that started this one.
var startParent = os.Getppid()

// waitParentGone reports whether the process that started the waiter is gone: the session ended
// without ending its hooks and commands. A variable so that a test can say so.
var waitParentGone = func() bool { return os.Getppid() != startParent }

// How a wait ended.
const (
	waitNothing    = iota // nothing to wait for, or no reason to go on: end silently
	waitLines             // lines were taken: show them
	waitStill             // the limit passed while jobs still run
	waitTmux              // tmux delivers to this session
	waitOtherAlive        // the session already has a waiter
)

type waitOutcome struct {
	kind  int
	claim *jobs.SessionClaim
	// still is the one line a waiter says at its limit (waitStill).
	still string
}

// sessionWaiter is one wait for the lines of one session.
type sessionWaiter struct {
	agent, session, cwd, via string
	// mustServe: the session must be one the plugin's hooks serve (the hook; the command also serves a
	// session that was never recorded, by its directory).
	mustServe bool
	max       time.Duration
	// mustEnd: max is a time the caller asked for (`agent-jobs wait --timeout`), so the wait ends at it
	// whatever there is to say; without it a background wait whose lines are used up waits on.
	mustEnd bool
	opener  func(string) (*jobs.Manager, error)
}

// state reads what the session waits for, from a store opened for this one look.
func (w *sessionWaiter) state() (jobs.SessionWaitState, error) {
	m, err := openReadOnly(w.agent)
	if err != nil {
		return jobs.SessionWaitState{}, err
	}
	defer m.Close()
	return m.SessionWaitState(w.session, w.cwd)
}

func (w *sessionWaiter) claim() (*jobs.SessionClaim, error) {
	m, err := w.opener(w.agent)
	if err != nil {
		return nil, err
	}
	defer m.Close()
	return m.ClaimSessionLines(w.session, w.cwd, w.via)
}

// run waits until there is something to show or no reason to wait. The claim it returns belongs to a
// store that is closed again; confirmClaim and releaseClaim open it for their one write.
func (w *sessionWaiter) run() (waitOutcome, error) {
	deadline := time.Now().Add(w.max)
	stateDir, err := jobs.StateDir(w.agent)
	if err != nil {
		return waitOutcome{}, err
	}
	var slot *jobs.WaiterSlot
	defer func() { slot.Close() }()
	failures, looks, hostUnsure := 0, 0, false
	for {
		// The wake file is read before the store, so a change between the two is seen at the next tick.
		wake, looked := jobs.ReadSessionWake(stateDir), time.Now()
		st, err := w.state()
		if err == nil {
			failures = 0
			switch {
			case st.Tmux:
				return waitOutcome{kind: waitTmux}, nil
			case w.mustServe && !st.Serves, st.Recorded && !st.Serves:
				return waitOutcome{}, nil // the session ended, or the plugin does not serve it
			case st.HostGone && looks == 0:
				// The session just started this waiter, so it lives: the process on record as its host
				// was not its host. It is forgotten, and this waiter does not look at it again.
				hostUnsure = true
				w.provedAlive()
			case st.HostGone && !hostUnsure:
				// The session's host process died while this waiter waited (a background wait outlives a
				// killed Claude Code under its shell): nobody would see the line. It is left for the next
				// session of the project.
				return waitOutcome{}, nil
			}
			looks++
			if slot == nil {
				if len(st.InFlight) == 0 && st.Pending == 0 {
					return waitOutcome{}, nil
				}
				var ok bool
				if slot, ok, err = jobs.TakeWaiterSlot(stateDir, w.session, w.via); err != nil {
					return waitOutcome{}, err
				} else if !ok {
					return waitOutcome{kind: waitOtherAlive}, nil
				}
			}
			if st.Pending > 0 {
				c, cerr := w.claim()
				switch {
				case cerr != nil:
					err = cerr // a store that did not answer: the lines stay due, the look is repeated
				case c != nil && slot.Superseded():
					// A newer waiter took the session over while this one looked: the lines are its to show.
					return waitOutcome{}, w.settle(c, false)
				case c != nil:
					return waitOutcome{kind: waitLines, claim: c}, nil
				}
				// Else another path holds the lines: it confirms them, or its claim expires and they are ours.
			} else if len(st.InFlight) == 0 {
				return waitOutcome{}, nil
			}
			if err == nil && !time.Now().Before(deadline) {
				line := ""
				if len(st.InFlight) > 0 {
					line = w.atLimit(stateDir, st)
				}
				switch {
				case line != "":
					return waitOutcome{kind: waitStill, still: line}, nil
				case w.mustEnd && len(st.InFlight) > 0:
					// The caller named the time to end at: it ends then, and says what it leaves behind.
					return waitOutcome{kind: waitStill, still: fmt.Sprintf("agent-jobs wait: the timeout of %s passed and these jobs of this session have not ended: %s. "+
						"Nothing more is said about them without news (this session got its %s lines already): do not start another wait for them now; "+
						"a [jobs:job-done] line is shown when a waiter or the next prompt finds one.",
						w.max, strings.Join(st.InFlight, ", "), strings.TrimSpace(jobs.StillRunningPrefix))}, nil
				case w.via == jobs.ViaWait && len(st.InFlight) > 0:
					// Nothing more to say, and the limit is the command's own default: the end of a
					// background command would wake the session without news, so it waits on, silently.
					deadline = time.Now().Add(w.max)
				default:
					return waitOutcome{}, nil
				}
			}
		}
		if err != nil {
			// A busy store is met again a tick later; one that keeps failing ends the wait, and the
			// safety net shows the line at the next prompt.
			if failures++; failures >= waitStoreFailures || errors.Is(err, jobs.ErrInJobSession) {
				return waitOutcome{}, err
			}
		}
		for {
			time.Sleep(waitTick)
			if (slot != nil && slot.Superseded()) || waitParentGone() {
				return waitOutcome{}, nil
			}
			if err != nil || jobs.ReadSessionWake(stateDir) != wake || time.Since(looked) >= waitRecheck || !time.Now().Before(deadline) {
				break
			}
		}
	}
}

// provedAlive records that the session lives although its recorded host is gone (jobs.SessionProvedAlive).
// A fault changes nothing: the waiter that calls this ignores the host anyway.
func (w *sessionWaiter) provedAlive() {
	m, err := w.opener(w.agent)
	if err != nil {
		return
	}
	defer m.Close()
	_ = m.SessionProvedAlive(w.session)
}

// settle records what became of a claim after its lines were written: shown, or given back.
func (w *sessionWaiter) settle(c *jobs.SessionClaim, shown bool) error {
	return settleClaim(w.opener, w.agent, c, shown)
}

func settleClaim(opener func(string) (*jobs.Manager, error), agent string, c *jobs.SessionClaim, shown bool) error {
	m, err := opener(agent)
	if err != nil {
		return err
	}
	defer m.Close()
	c = c.On(m)
	if !shown {
		c.Release()
		return nil
	}
	return c.Confirm()
}

// atLimit is what the waiter says when its limit passes while st.InFlight has not ended: one line, or
// "" when the session's wakes without news are used up (jobs.WakeNote) and nothing is said.
//
//   - Jobs run and the daemon lives: the still-running line, at most jobs.MaxStillWakes times in a row.
//   - No job runs (queued only, held, waiting for an outcome), or the daemon is dead: waking at every
//     limit would change nothing, so one line says what is wrong and how to fix it, once.
//
// A prompt of the user or a shown job-done line starts both again. The note is written before the line
// is said: a waiter that cannot record a wake does not wake.
func (w *sessionWaiter) atLimit(stateDir string, st jobs.SessionWaitState) string {
	note := jobs.ReadWakeNote(stateDir, w.session)
	ids := strings.Join(st.InFlight, ", ")
	noun := fmt.Sprintf("%d jobs of this session have", len(st.InFlight))
	if len(st.InFlight) == 1 {
		noun = "1 job of this session has"
	}
	line := ""
	dead := !daemonAlive(stateDir)
	for i := 0; dead && i < 3; i++ {
		// A daemon that is being restarted (an upgrade) is away for a moment: look again before saying so.
		time.Sleep(waitTick)
		dead = !daemonAlive(stateDir)
	}
	switch {
	case dead || st.Running == 0:
		if note.Idle {
			return ""
		}
		note.Idle = true
		why := "none is running: they are queued, held or wait for an outcome. Look at job_status once (it says what each waits for: " +
			"a job slot, the start gate, auto-start held or switched off, a dependency) and tell the owner if it needs them"
		if dead {
			why = "the agent-jobs daemon is not running, so none of them can start or end. Tell the owner to run `agent-jobs setup --agent " +
				jobs.Printable(w.agent, 64) + "` (it starts the daemon again)"
		}
		line = fmt.Sprintf("%s%s not ended (%s) and %s. This is said once: the session is not woken for it again; a [jobs:job-done] line wakes it if a job ends within the next two hours, and is shown before the user's next prompt otherwise.",
			jobs.StillRunningPrefix, noun, ids, why)
	case note.Still >= jobs.MaxStillWakes:
		return ""
	default:
		note.Still++
		again := "end your turn and the wait goes on"
		if w.via == jobs.ViaWait {
			again = "start `agent-jobs wait` in the background again and end your turn"
		}
		if note.Still == jobs.MaxStillWakes {
		}
		comes := "the [jobs:job-done] line comes when a job ends"
		if note.Still == jobs.MaxStillWakes {
			comes = fmt.Sprintf("this is the last such line (after %d in a row the session is not woken without news): a job that ends within the next two hours "+
				"still wakes the session, one that ends later shows its [jobs:job-done] line before the user's next prompt", jobs.MaxStillWakes)
		}
		line = fmt.Sprintf("%s%s not ended and still running (%s). Nothing to do now: %s; %s.",
			jobs.StillRunningPrefix, noun, ids, again, comes)
	}
	if err := jobs.WriteWakeNote(stateDir, w.session, note); err != nil {
		return ""
	}
	return line
}

// hookWait is `hook wait --source plugin`. Exit 2 with text on stderr wakes the session; every other
// end is exit 0 without output on stdout. It fails open like every hook of the plugin: a fault is an
// exit 0 and a line on stderr, which Claude Code shows to nobody, and the safety net shows the job's
// line at the next prompt.
func hookWait(args []string, stdin io.Reader, stderr io.Writer, opener func(string) (*jobs.Manager, error)) (code int) {
	// A Go panic exits 2, which would wake the session with a stack trace.
	defer func() {
		if r := recover(); r != nil {
			code = 0
		}
	}()
	fail := func(err error) int {
		if err != nil && !errors.Is(err, jobs.ErrInJobSession) {
			fmt.Fprintln(stderr, "agent-jobs hook wait:", jobs.Printable(err.Error(), 300), "(plugin hook: nothing done)")
		}
		return 0
	}
	fs := flag.NewFlagSet("hook wait", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	agent := agentFlag(fs)
	pos, err := parse(fs, args)
	if err != nil {
		return fail(err)
	}
	if len(pos) > 0 {
		return fail(errors.New("no positional arguments"))
	}
	if err := agentIsSetUp(*agent); err != nil {
		return fail(err)
	}
	// stop_hook_active is not a reason to skip: the turn a wake started ends with it set, and the job that
	// turn started must be waited for. This hook never blocks a stop, so it cannot loop.
	in, err := jobs.ParseStopHookInput(stdin)
	if err != nil || in.HookEventName != "Stop" {
		return fail(err)
	}
	w := &sessionWaiter{agent: *agent, session: in.SessionID, via: jobs.ViaHookWait, mustServe: true, max: hookWaitMax, opener: opener}
	out, err := w.run()
	if err != nil {
		return fail(err)
	}
	switch out.kind {
	case waitLines:
		_, werr := io.WriteString(stderr, strings.Join(out.claim.Lines, "\n")+"\n")
		if err := w.settle(out.claim, werr == nil); err != nil {
			// The lines were written and the session wakes; an unrecorded delivery may repeat, never vanish.
			fmt.Fprintln(stderr, "agent-jobs hook wait:", jobs.Printable(err.Error(), 300), "(delivery not recorded)")
		}
		if werr != nil {
			return 0
		}
		return 2
	case waitStill:
		if _, err := fmt.Fprintln(stderr, out.still); err != nil {
			return 0
		}
		return 2
	}
	return 0
}

// runWait is `agent-jobs wait --agent A [--session ID] [--timeout D]`: the wait as a background
// command. It always says in one line why it ended, because its end wakes the session.
func runWait(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("wait", flag.ContinueOnError)
	fs.SetOutput(stderr)
	agent := agentFlag(fs)
	session := fs.String("session", os.Getenv(jobs.SessionEnvVar), "the session to wait for (default: $"+jobs.SessionEnvVar+")")
	max := fs.Duration("timeout", backgroundWaitMax, "end after this long and say which jobs still run; without it the wait says so every "+
		backgroundWaitMax.String()+", at most three times without news, and then waits on silently")
	fail := func(err error) int {
		fmt.Fprintln(stderr, "agent-jobs wait:", err)
		return 1
	}
	pos, err := parse(fs, args)
	if err != nil {
		return fail(err)
	}
	if len(pos) > 0 {
		return fail(errors.New("usage: agent-jobs wait --agent A [--session ID] [--timeout 12h]"))
	}
	if err := agentIsSetUp(*agent); err != nil {
		return fail(err)
	}
	cwd, _ := os.Getwd()
	explicit := false
	fs.Visit(func(f *flag.Flag) { explicit = explicit || f.Name == "timeout" })
	w := &sessionWaiter{agent: *agent, session: *session, cwd: cwd, via: jobs.ViaWait, max: *max, mustEnd: explicit, opener: open}
	out, err := w.run()
	if err != nil {
		return fail(err)
	}
	switch out.kind {
	case waitLines:
		_, werr := io.WriteString(stdout, strings.Join(out.claim.Lines, "\n")+"\n")
		if err := w.settle(out.claim, werr == nil); err != nil {
			fmt.Fprintln(stderr, "agent-jobs wait:", jobs.Printable(err.Error(), 300), "(delivery not recorded)")
		}
		if werr != nil {
			return 1
		}
	case waitStill:
		fmt.Fprintln(stdout, out.still)
	case waitTmux:
		fmt.Fprintln(stdout, "agent-jobs wait: tmux delivers the job-done lines to this session; nothing to wait for here.")
	case waitOtherAlive:
		fmt.Fprintln(stdout, "agent-jobs wait: the plugin's Stop hook or an earlier agent-jobs wait already waits for this session; nothing to do, end your turn.")
	default:
		fmt.Fprintln(stdout, "agent-jobs wait: nothing to wait for: no job of this session is running and no job-done line is waiting.")
	}
	return 0
}

// sessionLinesFor is the safety net: it takes the job-done lines that are due to the session and that
// no waiter delivered, for the hook that is about to add context (via says which). nil when there are
// none. It looks first without writing, so a prompt with nothing due costs one read.
func sessionLinesFor(agent, session, via string, opener func(string) (*jobs.Manager, error)) (*jobs.SessionClaim, error) {
	w := &sessionWaiter{agent: agent, session: session, via: via, opener: opener}
	st, err := w.state()
	if err == nil && st.HostGone {
		w.provedAlive() // a hook of the session runs: its recorded host was not its host
	}
	if err != nil || !st.Serves || st.Tmux || st.Pending == 0 {
		return nil, err
	}
	return w.claim()
}

// writeSessionLines is the safety net of a hook that already holds the store: it writes the lines
// that are due to the session to stdout and records them as shown; a failed write gives them back.
func writeSessionLines(m *jobs.Manager, session, via string, stdout, stderr io.Writer) {
	st, err := m.SessionWaitState(session, "")
	if err != nil || !st.Serves || st.Tmux || st.Pending == 0 {
		return
	}
	c, err := m.ClaimSessionLines(session, "", via)
	if err != nil || c == nil {
		return
	}
	if _, err := io.WriteString(stdout, strings.Join(c.Lines, "\n")+"\n"); err != nil {
		c.Release()
		return
	}
	if err := c.Confirm(); err != nil {
		fmt.Fprintln(stderr, "agent-jobs hook:", jobs.Printable(err.Error(), 300), "(delivery not recorded)")
	}
}

// promptNet runs the safety net of the plugin's UserPromptSubmit hook beside the reminders, so that it
// does not add to the time the prompt waits.
type promptNet struct {
	agent string
	done  chan *jobs.SessionClaim
}

// startPromptNet reads the hook input, starts the safety net for its session and returns the input
// for the reminders to read again.
func startPromptNet(args []string, stdin io.Reader) (io.Reader, *promptNet) {
	b, err := io.ReadAll(io.LimitReader(stdin, jobs.MaxHookInputBytes+1))
	if err != nil {
		return bytes.NewReader(b), nil
	}
	fs := flag.NewFlagSet("hook brief-reminder", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	agent := agentFlag(fs)
	var in struct {
		SessionID string `json:"session_id"`
		Prompt    string `json:"prompt"`
	}
	if _, err := parse(fs, args); err != nil || agentIsSetUp(*agent) != nil || json.Unmarshal(b, &in) != nil || in.SessionID == "" {
		return bytes.NewReader(b), nil
	}
	// A prompt of the user is news: the session's count of wakes without news starts again. The prompt
	// Claude Code submits when a waiter woke the session is not (jobs.NotificationPrompt): it would start
	// the count at every wake. The safety net below runs for both: the woken session reads its lines too,
	// and a hook of the session proves it alive whoever spoke.
	if dir, err := jobs.StateDir(*agent); err == nil && !jobs.NotificationPrompt(in.Prompt) {
		jobs.ResetWakeNote(dir, in.SessionID)
	}
	n := &promptNet{agent: *agent, done: make(chan *jobs.SessionClaim, 1)}
	go func() {
		c, _ := sessionLinesFor(n.agent, in.SessionID, jobs.ViaPrompt, open)
		n.done <- c
	}()
	return bytes.NewReader(b), n
}

// finish prints the lines the safety net took, when it answers within wait; a late answer is given
// back, and the lines come with the next hook.
func (n *promptNet) finish(stdout io.Writer, wait time.Duration) {
	if n == nil {
		return
	}
	select {
	case c := <-n.done:
		if c == nil {
			return
		}
		_, err := io.WriteString(stdout, strings.Join(c.Lines, "\n")+"\n")
		_ = settleClaim(open, n.agent, c, err == nil)
	case <-time.After(wait):
		go func() {
			if c := <-n.done; c != nil {
				_ = settleClaim(open, n.agent, c, false)
			}
		}()
	}
}

// doctorDelivery is `agent-jobs doctor delivery --agent A [--session ID]`: how job-done lines reach
// the session, in plain words. Without a session id (and outside a session) it lists every open one.
func doctorDelivery(args []string, stdout io.Writer) error {
	fs := flag.NewFlagSet("doctor delivery", flag.ContinueOnError)
	agent := agentFlag(fs)
	session := fs.String("session", os.Getenv(jobs.SessionEnvVar), "the session to describe (default: $"+jobs.SessionEnvVar+", else every open session)")
	if _, err := parse(fs, args); err != nil {
		return err
	}
	if err := agentIsSetUp(*agent); err != nil {
		return err
	}
	m, err := openReadOnly(*agent)
	if err != nil {
		return err
	}
	defer m.Close()
	for _, line := range m.DeliveryPath(*session) {
		fmt.Fprintln(stdout, line)
	}
	return nil
}
