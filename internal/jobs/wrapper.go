package jobs

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/qwwiwi/agent-jobs/internal/store"
)

// StreamResult is the final `result` event of claude's stream-json output (or, for a codex job, what
// ParseCodexStream reads from codex's JSON events).
type StreamResult struct {
	// Completion and provenance are written only by the wrapper into the token-bound DB record.
	Completed       bool
	ExitCode        int
	IdleReason      string
	SweepFailure    string
	ProcessLimit    *processLimitEvent `json:",omitempty"`
	ProcessLimitHit bool               `json:",omitempty"` // older wrappers recorded only a flag
	FallbackSession string
	Progressed      bool
	// uncharged is set by the daemon for an attempt that never reached the model (launchretry.go): its
	// cost is a known 0, whatever its missing result event would otherwise say.
	uncharged          bool
	Tokens             TokenUsage
	TokensInvalid      bool
	ReportPresent      bool
	ReportContractNote string
	// GateFailure is why a gate job's result was rejected and not stored ("" = stored, or not a gate job).
	GateFailure string
	// ProviderFailure is why an OpenRouter job failed in the wrapper: it could not start (config, key
	// file, routing) or its budget was spent and further requests were refused ("" = none).
	ProviderFailure string `json:",omitempty"`
	// ProviderCostUncertain: an OpenRouter job's CostUSD is not a settled figure (a request ended without
	// its final usage and counts at its reservation, or one was in flight); the attempt's cost is unknown.
	ProviderCostUncertain bool `json:",omitempty"`
	// Prepare is the job's prepare step (nil = none ran in this launch); PrepareFailure why it failed the
	// job before its runner started ("" = passed or none).
	Prepare        *PrepareResult `json:",omitempty"`
	PrepareFailure string         `json:",omitempty"`
	// AffectedCommit is the runner's result commit. It also pins the branch publication target.
	AffectedCommit string                `json:",omitempty"`
	AffectedChecks *AffectedChecksResult `json:",omitempty"`
	// NoLogin is what claude said when it ended without a login (loginRefusal; "" = it did not): the
	// result text itself is not kept in the wrapper's record.
	NoLogin string `json:",omitempty"`
	// CommitSkipped is why the wrapper did not commit a codex write job's changes ("" = it did, there were
	// none, or the commit was not the wrapper's to make).
	CommitSkipped string `json:",omitempty"`
	ReportText    string `json:"-"` // last report from trusted assistant stdout
	// Results counts the `result` events read from the runner's stdout (claude prints one per query: a
	// second one comes from a background task's notification waking the session for another turn, or is
	// a line another process wrote into the pipe), for codex its terminal turn events (turn.completed,
	// turn.failed: codex exec runs one turn).
	Results int `json:"-"`
	// AfterEnd counts the codex events read after its first terminal turn event.
	AfterEnd int `json:"-"`
	// Invalid counts the stdout lines that are not JSON (blank lines aside) or over the line limit: an
	// unterminated prefix written into the pipe joins the runner's next line into one of them.
	Invalid int `json:"-"`

	Found   bool
	Subtype string
	IsError bool
	Turns   int
	CostUSD float64
	Text    string
	// Runner is the program that wrote the stream; empty = claude.
	Runner string
	// Token usage (codex streams only).
	InputTokens, CachedInputTokens, OutputTokens int64
	// ReasoningTokens are the reasoning output tokens (part of OutputTokens; codex streams only).
	ReasoningTokens int64 `json:",omitempty"`
	// CodexThreadID is the thread of a codex attempt (its thread.started event), kept only for a run
	// that persisted it (no --ephemeral): what `codex exec resume` continues.
	CodexThreadID string `json:",omitempty"`
	// CodexThreadUsage is the usage as codex reported it, the thread's total: on a resumed thread it
	// includes the earlier attempts', which the four counts above leave out (codexUsageBase).
	CodexThreadUsage *codexUsage `json:",omitempty"`
	// CodexThreadBase is what the resumed thread had used before this attempt (codexResumeBase; nil = a
	// new thread or none): the four counts above are the reported total without it.
	CodexThreadBase *codexUsage `json:",omitempty"`
	// CodexUnreported is the part of CodexThreadBase no earlier attempt recorded (one killed before its
	// turn reported its usage), as the thread's rollout file had it: counted once in the job's usage, not
	// against this attempt's token cap.
	CodexUnreported *codexUsage `json:",omitempty"`
	// CodexStop is why the wrapper failed a codex attempt whatever codex wrote or however it exited: over
	// its token cap, or a resume that ran in another thread ("" = neither).
	CodexStop string `json:",omitempty"`
	// CodexThreadRejected: a resume ran in another thread than the one it was launched for (CodexThreadID
	// is that other thread, which has neither the brief nor the update): never adopted as the session.
	CodexThreadRejected bool `json:",omitempty"`
	// Skipped counts lines over the line limit that were skipped unread (codex streams only).
	Skipped int
	// Err is why the stream could not be read to its end ("" = read through; codex streams only).
	Err string
	// CodexCommands and CodexCommandsOK count the completed command_execution items and those that
	// exited 0; CodexSandboxError is the first bwrap error in a failed one's output; CodexRepo is set for
	// a job with a repository (from the job row, by the wrapper and again by the daemon), where a stream
	// without one successful command fails (codex streams only, issue #81).
	CodexCommands, CodexCommandsOK int
	CodexSandboxError              string
	CodexRepo                      bool
	// CodexMessageBwrap: an agent message quotes a bwrap error (untrusted model text: named in the
	// failure reason, never a verdict by itself).
	CodexMessageBwrap bool
}

// program names the runner of a stream result in messages.
func (r StreamResult) program() string {
	if r.Runner == "" {
		return store.RunnerClaude
	}
	return r.Runner
}

type resultEvent struct {
	Type         string  `json:"type"`
	Subtype      string  `json:"subtype"`
	IsError      bool    `json:"is_error"`
	NumTurns     int     `json:"num_turns"`
	TotalCostUSD float64 `json:"total_cost_usd"`
	Result       string  `json:"result"`
}

// ParseStream returns the `result` events in stream.jsonl merged by mergeResult (zero value if none).
func ParseStream(path string) StreamResult {
	var out StreamResult
	f, err := os.Open(path)
	if err != nil {
		return out
	}
	defer f.Close()
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 0, 1<<20), maxStreamLine)
	for sc.Scan() {
		if r, ok := parseResultLine(sc.Bytes()); ok {
			out = mergeResult(out, r)
		}
	}
	return out
}

// mergeResult folds the result event r into prev, the results read before it (issue #154). A background
// task's notification can wake a finished claude session for one more turn, which prints a second
// result: the run's state (subtype, error) is the last result's, but its turns are the sum of every
// result's num_turns (claude counts them per query), its cost the session's running total_cost_usd, and
// its text the last result text that is a report, so a short trailing turn does not replace the report.
func mergeResult(prev, r StreamResult) StreamResult {
	if !prev.Found {
		return r
	}
	r.Turns += prev.Turns
	r.CostUSD = max(r.CostUSD, prev.CostUSD)
	if reportRank(r.Text) < reportRank(prev.Text) {
		r.Text = prev.Text
	}
	return r
}

// reportRank grades a result text by the report sections it has, with the same section parser the
// final validation uses (reportContractNote): 2 = Summary and Not done / uncertain, 1 = Summary only,
// 0 = neither. A later text wins a tie, so only a strictly better earlier text is kept.
func reportRank(text string) int {
	_, secs := splitReport(text)
	if _, ok := sectionBody(secs, strings.TrimPrefix(reportHeading, "## ")); !ok {
		return 0
	}
	if _, ok := sectionBody(secs, SectionNotDone); !ok {
		return 1
	}
	return 2
}

// maxStreamLine is the longest stream line read; a longer one is skipped.
const maxStreamLine = 64 << 20

// parseResultLine parses one stream line; ok when it is a `result` event.
func parseResultLine(line []byte) (StreamResult, bool) {
	if !bytes.Contains(line, []byte(`"result"`)) || !json.Valid(line) {
		return StreamResult{}, false
	}
	var ev resultEvent
	if err := json.Unmarshal(line, &ev); err != nil || ev.Type != "result" {
		return StreamResult{}, false
	}
	return StreamResult{Found: true, Subtype: ev.Subtype, IsError: ev.IsError,
		Turns: ev.NumTurns, CostUSD: ev.TotalCostUSD, Text: ev.Result}, true
}

// resultTee passes the runner's stdout through to stream.jsonl and keeps the last result event it saw
// on the way. stream.jsonl lies in the job dir, which the job can write (a result line appended there
// is the job's own); the pipe from the runner is the wrapper's, so only what the tee saw is trusted.
type resultTee struct {
	runner  string
	w       io.Writer
	line    []byte
	skip    bool // the current line is longer than maxStreamLine: dropped
	res     StreamResult
	mu      sync.Mutex // stdout copy and idle watcher run concurrently
	watch   streamWatch
	seen    map[string]bool
	observe func(StreamResult)
	tokens  streamTokenCounter
	codex   *codexWatch // a codex attempt's thread and token cap (nil = not held to any)
}

// codexWatch is what the wrapper holds a codex attempt to while it reads its stdout: the thread a
// resume must continue and the attempt's token cap. Either one broken sets CodexStop and ends the runner.
type codexWatch struct {
	persisted bool       // the run keeps its thread (no --ephemeral)
	resume    string     // the thread a resume must continue ("" = a new thread)
	base      codexUsage // what that thread had used before this attempt (codexResumeBase)
	// unreported is the part of base no earlier attempt recorded (nil = none).
	unreported *codexUsage
	limit      int64      // the attempt's token cap (0 = none)
	stop       func()     // ends the runner (nil = not started)
	reported   codexUsage // the usage as codex reported it so far
}

// applyCodex is applyCodexLine for the line read, with the attempt's own usage (the reported one without
// the resumed thread's base) and the two stops.
func (t *resultTee) applyCodex() {
	w, r := t.codex, &t.res
	if w == nil {
		applyCodexLine(r, t.line)
		return
	}
	r.InputTokens, r.CachedInputTokens, r.OutputTokens, r.ReasoningTokens = w.reported.Input, w.reported.Cached, w.reported.Output, w.reported.Reasoning
	applyCodexLine(r, t.line)
	w.reported = codexUsage{r.InputTokens, r.CachedInputTokens, r.OutputTokens, r.ReasoningTokens}
	own := w.reported.sub(w.base)
	r.InputTokens, r.CachedInputTokens, r.OutputTokens, r.ReasoningTokens = own.Input, own.Cached, own.Output, own.Reasoning
	if r.CodexStop == "" {
		switch {
		case w.resume != "" && r.CodexThreadID != "" && r.CodexThreadID != w.resume:
			r.CodexStop = fmt.Sprintf("codex did not resume thread %s: it started thread %s (it did not find the session), "+
				"so the wrapper stopped it; resume again for a fresh session", w.resume, r.CodexThreadID)
			r.CodexThreadRejected = true
		case w.limit > 0 && own.total() > w.limit:
			r.CodexStop = codexTokenCapStop(own.total(), w.limit)
		}
		if r.CodexStop != "" && w.stop != nil {
			w.stop()
		}
	}
	if !w.persisted {
		r.CodexThreadID = "" // an ephemeral thread has no session files: nothing to resume
	} else if w.reported != (codexUsage{}) {
		reported := w.reported
		r.CodexThreadUsage = &reported
	}
}

// codexTokenCapOf is the codex token cap from the agent's config.json (<state>/jobs/<id> = jobDir).
func codexTokenCapOf(jobDir string) (int64, error) {
	abs, err := filepath.Abs(jobDir)
	if err != nil {
		return 0, err
	}
	c, err := LoadConfig(filepath.Dir(filepath.Dir(abs)))
	if err != nil {
		return 0, err
	}
	return c.CodexTokenCap(), nil
}

// codexStopGrace is how long a codex stopped by the wrapper (SIGTERM) has before it is killed.
var codexStopGrace = 5 * time.Second

func (t *resultTee) Write(p []byte) (int, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	n, err := t.w.Write(p)
	if n > 0 {
		t.watch.active = time.Now()
	}
	t.scan(p[:n])
	return n, err
}

func (t *resultTee) scan(p []byte) {
	for len(p) > 0 {
		i := bytes.IndexByte(p, '\n')
		chunk := p
		if i >= 0 {
			chunk = p[:i]
		}
		if !t.skip {
			limit := maxStreamLine
			if t.runner == store.RunnerCodex {
				limit = codexMaxLineBytes
			}
			if len(t.line)+len(chunk) > limit {
				t.skip, t.line = true, nil
				t.res.Progressed = true // unreadable output cannot prove a pre-model resume failure
			} else {
				t.line = append(t.line, chunk...)
			}
		}
		if i < 0 {
			return
		}
		t.end()
		p = p[i+1:]
	}
}

// end parses the line read so far (also a last line without a newline) and starts the next one.
func (t *resultTee) end() {
	if t.skip || len(bytes.TrimSpace(t.line)) > 0 && !json.Valid(t.line) {
		t.res.Invalid++
	}
	if t.skip {
		t.tokens.invalid = true
		t.watch.lastResult = false
	} else {
		t.watch.line(t.line)
	}
	if t.runner == store.RunnerCodex {
		if t.skip {
			t.res.Skipped++
		} else {
			t.applyCodex()
		}
	} else if !t.skip {
		var kind struct {
			Type string `json:"type"`
		}
		if json.Unmarshal(t.line, &kind) == nil && (kind.Type == "assistant" || kind.Type == "result") {
			t.res.Progressed = true
		}
		var ev struct {
			Type    string          `json:"type"`
			Parent  json.RawMessage `json:"parent_tool_use_id"`
			Message struct {
				ID      string `json:"id"`
				Content []struct {
					Type string `json:"type"`
					Text string `json:"text"`
				} `json:"content"`
			} `json:"message"`
		}
		if json.Unmarshal(t.line, &ev) == nil {
			if ev.Type == "assistant" {
				if t.seen == nil {
					t.seen = map[string]bool{}
				}
				if !t.res.Found && (ev.Message.ID == "" || !t.seen[ev.Message.ID]) {
					t.res.Turns++
				}
				t.seen[ev.Message.ID] = true
				if parent := strings.TrimSpace(string(ev.Parent)); parent == "" || parent == "null" {
					for _, c := range ev.Message.Content {
						if c.Type == "text" && isReport(c.Text) {
							t.res.ReportText = c.Text
						}
					}
				}
			}
		}
		if r, ok := parseResultLine(t.line); ok {
			r.Progressed, r.ReportText, r.Results, r.Invalid = true, t.res.ReportText, t.res.Results+1, t.res.Invalid
			t.res = mergeResult(t.res, r)
		}
	}
	if !t.skip && bytes.Contains(t.line, []byte(`"usage"`)) {
		var ev statsEvent
		if json.Unmarshal(t.line, &ev) == nil {
			t.tokens.apply(ev)
		}
	}
	t.res.Tokens, t.res.TokensInvalid = t.tokens.total, t.tokens.invalid
	if t.codex != nil && !t.res.TokensInvalid {
		// Priced from the attempt's own usage: the counter above summed the thread's reported totals.
		t.res.Tokens = TokenUsage{Input: max(t.res.InputTokens-t.res.CachedInputTokens, 0), Output: t.res.OutputTokens,
			CacheRead: t.res.CachedInputTokens}
	}
	if t.observe != nil {
		t.observe(t.res)
	}
	t.line, t.skip = t.line[:0], false
}

// idleState reads only bytes received from runner stdout, never the diagnostic file.
func (t *resultTee) idleState() (bool, time.Time) {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.watch.lastResult && len(t.line) == 0 && !t.skip && t.watch.bgTasks == 0, t.watch.active
}

// openWrapperStore opens the protected state database for a job directory.
func openWrapperStore(jobDir string) (*store.Store, string, error) {
	abs, err := filepath.Abs(jobDir)
	if err != nil {
		return nil, "", err
	}
	st, err := store.Open(filepath.Join(filepath.Dir(filepath.Dir(abs)), "jobs.db"))
	return st, filepath.Base(abs), err
}

func storeResult(st *store.Store, id, token string, res StreamResult) error {
	res.NoLogin = loginRefusal(res) // read from the text before it is dropped
	res.Text = ""                   // reports stay out of the verdict record
	b, err := json.Marshal(res)
	if err != nil {
		return err
	}
	return st.SetWrapperResult(id, token, string(b))
}

// recordResult persists a token-bound progress or completion snapshot (also used by lifecycle tests).
func recordResult(jobDir, token string, res StreamResult) error {
	st, id, err := openWrapperStore(jobDir)
	if err != nil {
		return err
	}
	defer st.Close()
	return storeResult(st, id, token, res)
}

func writeAtomic(path string, data []byte) error {
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, data, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

// WrapperInfo is wrapper.json: the wrapper registers itself here before claude starts, so a
// daemon that died between spawning it and recording the pid can adopt it on the next tick.
type WrapperInfo struct {
	PID   int    `json:"pid"`
	PGID  int    `json:"pgid"`
	Token string `json:"launch_token"`
}

// ReadWrapperInfo reads <jobdir>/wrapper.json.
func ReadWrapperInfo(jobDir string) (WrapperInfo, error) {
	var w WrapperInfo
	b, err := os.ReadFile(filepath.Join(jobDir, "wrapper.json"))
	if err != nil {
		return w, err
	}
	if err := json.Unmarshal(b, &w); err != nil {
		return w, fmt.Errorf("parse wrapper.json: %w", err)
	}
	if w.PID <= 0 || w.Token == "" {
		return w, errors.New("wrapper.json is incomplete")
	}
	return w, nil
}

// admitLock takes <jobdir>/admit.lock exclusively. The wrapper holds it while it checks the job
// row and registers in wrapper.json; Cancel and the launch-grace failure hold it while they read
// wrapper.json and finish the row. So either the wrapper registers first (and is then found and
// killed), or the row is terminal first (and the wrapper refuses to start claude).
func admitLock(jobDir string) (func(), error) {
	f, err := os.OpenFile(filepath.Join(jobDir, "admit.lock"), os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, fmt.Errorf("open admit lock: %w", err)
	}
	for {
		err = syscall.Flock(int(f.Fd()), syscall.LOCK_EX)
		if !errors.Is(err, syscall.EINTR) {
			break
		}
	}
	if err != nil {
		_ = f.Close()
		return nil, fmt.Errorf("admit flock: %w", err)
	}
	return func() {
		_ = syscall.Flock(int(f.Fd()), syscall.LOCK_UN)
		_ = f.Close()
	}, nil
}

// lockAdmitIfExists takes the admit lock when the job dir exists (no dir = no wrapper can exist).
func lockAdmitIfExists(jobDir string) (func(), error) {
	if _, err := os.Stat(jobDir); err != nil {
		return func() {}, nil
	}
	return admitLock(jobDir)
}

// admitted checks, in <state>/jobs.db (jobDir = <state>/jobs/<id>), that the job is still running
// under this launch token and, for a codex job, that its argv's sandbox was authorized (admittedCodex).
func admitted(jobDir, token string, argv []string) error {
	abs, err := filepath.Abs(jobDir)
	if err != nil {
		return err
	}
	dbPath := filepath.Join(filepath.Dir(filepath.Dir(abs)), "jobs.db")
	if _, err := os.Stat(dbPath); err != nil {
		return fmt.Errorf("job database: %w", err)
	}
	st, err := store.Open(dbPath)
	if err != nil {
		return err
	}
	defer st.Close()
	j, err := st.Get(filepath.Base(abs))
	if err != nil {
		return err
	}
	if j.Status != store.StatusRunning || j.LaunchToken != token {
		return fmt.Errorf("job is %s under another launch or no longer running", j.Status)
	}
	if raw, ok, err := st.WrapperResult(j.ID, token); err != nil {
		return err
	} else if ok {
		var res StreamResult
		if json.Unmarshal([]byte(raw), &res) != nil || res.Completed {
			return errors.New("job already completed this launch")
		}
	}
	if j.Runner == store.RunnerCodex {
		ca, err := codexArgvSandbox(argv)
		if err == nil {
			err = admittedCodexAddDirs(abs, ca.sandbox, ca.addDirs)
		}
		if err == nil {
			err = admittedCodexNetwork(st, j, token, ca)
		}
		if err == nil && ca.resume != "" && (ca.ephemeral || j.RunMode != store.RunResume || j.SessionID != ca.resume) {
			// Only the thread the daemon recorded for this launch is resumed.
			err = fmt.Errorf("codex resume of thread %s was not recorded for this launch", ca.resume)
		}
		if err != nil {
			return fmt.Errorf("codex command line was not authorized by the launching daemon: %w", err)
		}
		return admittedCodex(st, j, token, ca.sandbox)
	}
	return nil
}

// admittedCodexNetwork checks a codex launch's CodexNetworkOverride against the launching daemon's
// authorization: only under workspace-write and only when the launch recorded network for this attempt.
func admittedCodexNetwork(st *store.Store, j *store.Job, token string, ca codexArgv) error {
	if !ca.network {
		return nil
	}
	if ca.sandbox != CodexSandboxWrite {
		return fmt.Errorf("codex network override under sandbox %q", ca.sandbox)
	}
	if a, err := st.ReadLaunchAuthorization(j.ID, token); err != nil || !a.CodexNetwork {
		return errors.New("codex network was not recorded for this launch")
	}
	return nil
}

// admittedCodexAddDirs checks a codex launch's extra writable roots (`--add-dir`) against what CodexArgs
// builds (issue #92): none, or under workspace-write exactly one, the job's own progress folder, which
// must be a real directory (a symlink there would widen the root to its target).
func admittedCodexAddDirs(jobDir, sandbox string, addDirs []string) error {
	if len(addDirs) == 0 {
		return nil
	}
	want := codexProgressRoot(sandbox, jobDir)
	if want == "" || len(addDirs) > 1 {
		return fmt.Errorf("codex writable roots %q under sandbox %q", addDirs, sandbox)
	}
	// Absolute only: codex resolves a relative root against its own working dir, not the wrapper's.
	if got := addDirs[0]; !filepath.IsAbs(got) || filepath.Clean(got) != want {
		return fmt.Errorf("codex writable root %q is not the job's progress folder", got)
	}
	fi, err := os.Lstat(want)
	if err != nil || !fi.IsDir() {
		return fmt.Errorf("codex writable root %q is not a real directory", addDirs[0])
	}
	return nil
}

// admittedCodex checks a codex launch's sandbox (codexArgvSandbox of its argv) against the launching
// daemon's authorization: the kind's read-only sandbox needs none; workspace-write needs
// codex_write_allowed; danger-full-access (codex_sandbox worktree-full-access) needs codex_write_allowed
// and the recorded sandbox; any other sandbox is refused.
func admittedCodex(st *store.Store, j *store.Job, token, sandbox string) error {
	native := CodexSandbox(j.Kind)
	if sandbox == native && native != CodexSandboxWrite {
		return nil
	}
	a, err := st.ReadLaunchAuthorization(j.ID, token)
	if native == CodexSandboxWrite && (err != nil || !a.CodexWriteAllowed) {
		return errors.New("codex_write_allowed was not authorized by the launching daemon")
	}
	switch {
	case sandbox == native:
		return nil
	case sandbox == CodexSandboxFullAccess && err == nil && a.CodexWriteAllowed && a.CodexSandbox == CodexSandboxFullAccess:
		return nil
	}
	return fmt.Errorf("codex sandbox %q was not authorized by the launching daemon", sandbox)
}

// codexArgv is what codexArgvSandbox reads from a codex command line.
type codexArgv struct {
	sandbox string   // the --sandbox value
	addDirs []string // the --add-dir values (extra writable roots)
	network bool     // CodexNetworkOverride is given
	// ephemeral: --ephemeral is given (no session files); resume: the thread id of `resume <id>` ("" = a
	// new thread).
	ephemeral bool
	resume    string
}

// codexArgvSandbox is the sandbox of a codex command line (argv[0] is the binary), read with codex's
// option boundaries: options end at `--` (what follows is the prompt); `-s X`, `-sX`, `-s=X`,
// `--sandbox X` and `--sandbox=X` name the sandbox; `--add-dir X` values (extra writable roots) are
// returned for admittedCodexAddDirs, and CodexNetworkOverride, the one sandbox key override admitted
// (once, exactly as CodexArgs writes it), for admittedCodexNetwork. Only the options CodexArgs builds
// are known and anything else is an error, since an unknown option may take a value or change the
// sandbox: a sandbox or approval bypass flag (--dangerously-bypass-approvals-and-sandbox, --yolo,
// --full-auto), a profile, any other `-c` / `--config` override of a sandbox or profile key, a value
// starting with "-", a repeated or missing sandbox, and a positional other than the leading `exec` and
// the stdin prompt "-".
func codexArgvSandbox(argv []string) (codexArgv, error) {
	var out codexArgv
	seenSandbox := false
	fail := func(err error) (codexArgv, error) { return codexArgv{}, err }
	for i := 1; i < len(argv); i++ {
		a := argv[i]
		if a == "--" {
			break
		}
		if (a == "exec" && i == 1) || (a == "-" && i > 1 && argv[1] == "exec") {
			continue
		}
		// `resume <thread_id>` only as codexArgs writes it: after every option, right before the stdin prompt.
		if a == "resume" && argv[1] == "exec" && i+3 == len(argv) && argv[i+2] == "-" && ValidCodexThreadID(argv[i+1]) {
			out.resume = argv[i+1]
			i++
			continue
		}
		if !strings.HasPrefix(a, "-") || a == "-" {
			return fail(fmt.Errorf("unexpected codex argument %q", a))
		}
		name, value, attached := a, "", false
		if strings.HasPrefix(a, "--") {
			if k, v, ok := strings.Cut(a, "="); ok {
				name, value, attached = k, v, true
			}
		} else if len(a) > 2 {
			name, value, attached = a[:2], strings.TrimPrefix(a[2:], "="), true
		}
		switch name {
		case "--json", "--ignore-user-config", "--ignore-rules", "--ephemeral", "--skip-git-repo-check":
			if attached {
				return fail(fmt.Errorf("codex option %q takes no value", a))
			}
			out.ephemeral = out.ephemeral || name == "--ephemeral"
			continue
		case "-s", "--sandbox", "-c", "--config", "-m", "--model", "--disable", "--add-dir":
		default:
			return fail(fmt.Errorf("codex option %q is not one the daemon passes", a))
		}
		if !attached {
			if i+1 >= len(argv) {
				return fail(fmt.Errorf("codex option %s has no value", name))
			}
			i++
			value = argv[i]
		}
		if value == "" || strings.HasPrefix(value, "-") {
			return fail(fmt.Errorf("codex option %s has value %q", name, value))
		}
		switch name {
		case "-s", "--sandbox":
			if seenSandbox {
				return fail(errors.New("codex sandbox given more than once"))
			}
			out.sandbox, seenSandbox = value, true
		case "-c", "--config":
			if value == CodexNetworkOverride && !out.network {
				out.network = true
				continue
			}
			key, _, _ := strings.Cut(value, "=")
			for _, part := range strings.Split(key, ".") {
				if part = strings.Trim(part, " \t\"'"); strings.Contains(part, "sandbox") || part == "profile" {
					return fail(fmt.Errorf("codex config override %q changes the sandbox", key))
				}
			}
		case "--add-dir":
			out.addDirs = append(out.addDirs, value)
		}
	}
	if !seenSandbox {
		return fail(errors.New("codex sandbox not given"))
	}
	return out, nil
}

// RunWrapper runs claude with prompt.md on stdin, stdout→stream.jsonl, stderr→stderr.log,
// cwd=<jobdir>/work; then extracts the final result text into report.md and writes exit_code.
// The token-bound DB completion is authoritative; exit_code is diagnostic only.
// It holds an exclusive lock on <jobdir>/wrapper.lock for its whole life: a second wrapper
// for the same job refuses to run, so a job is never executed twice. Before registering it checks
// (under admit.lock) that the row is still running under its token; a late wrapper whose job was
// cancelled or failed meanwhile exits 4 without running claude and without writing exit_code.
//
// opts.Prompt names the stdin file in the job dir (default prompt.md). With opts.FallbackPrompt and
// opts.FallbackSession (a resume launch: argv holds --resume <id>), a claude that fails before any
// progress (no assistant or result event: the session could not be resumed) is run once more in a
// fresh session: --resume <id> becomes --session-id <FallbackSession>, stdin is FallbackPrompt, the
// failed stream is kept as stream-resume-failed.jsonl and FallbackMarker records the new session id.
func RunWrapper(jobDir, token string, argv []string, opts WrapperOptions) int {
	if len(argv) == 0 || token == "" {
		fmt.Fprintln(os.Stderr, "run-wrapper: missing launch token or claude command")
		return 2
	}
	if err := opts.validate(); err != nil {
		fmt.Fprintln(os.Stderr, "run-wrapper:", err)
		return 2
	}
	lock, err := os.OpenFile(filepath.Join(jobDir, "wrapper.lock"), os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		fmt.Fprintln(os.Stderr, "run-wrapper:", err)
		return 2
	}
	defer lock.Close()
	if err := syscall.Flock(int(lock.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		fmt.Fprintln(os.Stderr, "run-wrapper: another wrapper already runs this job:", err)
		return 3
	}
	unlockAdmit, err := admitLock(jobDir)
	if err != nil {
		fmt.Fprintln(os.Stderr, "run-wrapper:", err)
		return 2
	}
	if err := admitted(jobDir, token, argv); err != nil {
		unlockAdmit()
		fmt.Fprintln(os.Stderr, "run-wrapper: refused:", err)
		return 4
	}
	pgid, err := syscall.Getpgid(0)
	if err != nil {
		pgid = os.Getpid()
	}
	info, _ := json.Marshal(WrapperInfo{PID: os.Getpid(), PGID: pgid, Token: token})
	err = writeAtomic(filepath.Join(jobDir, "wrapper.json"), info)
	unlockAdmit()
	if err != nil {
		fmt.Fprintln(os.Stderr, "run-wrapper: register:", err)
		return 2
	}
	stderrLog, err := os.OpenFile(filepath.Join(jobDir, "stderr.log"), os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		fmt.Fprintln(os.Stderr, "run-wrapper:", err)
		return 2
	}
	defer stderrLog.Close()
	// The idle-after-result rule reads claude's result events; a codex job ends by itself or by the timeout.
	idle := time.Duration(0)
	if opts.Runner != store.RunnerCodex {
		idle = idleGrace(jobDir, stderrLog)
	}
	st, id, err := openWrapperStore(jobDir)
	if err != nil {
		fmt.Fprintln(stderrLog, "run-wrapper: result database:", err)
		return 2
	}
	defer st.Close()
	var prepared *PrepareResult   // the prepare step's result goes into every record of this launch
	var openRouter *openRouterJob // an OpenRouter job's proxy: its cost goes into every record
	var costJournal *orJournal    // an OpenRouter job's line in the cost journal
	scope := ownJobScope(wrapperScope(jobDir))
	record := func(res StreamResult) error {
		res.Prepare = prepared
		if res.Completed {
			res.ProcessLimit = readProcessLimit(scope)
		}
		if openRouter != nil {
			openRouter.apply(&res)
		}
		return storeResult(st, id, token, res)
	}
	observe := func(res StreamResult) {
		if err := record(res); err != nil {
			fmt.Fprintln(stderrLog, "run-wrapper: record progress:", err)
		}
	}
	// Before anything of the job runs (B6, #136): with providers.openrouter configured, every process the
	// wrapper starts for the job is kept from reading the key file, an openrouter job or not.
	if fail := wrapperSandbox(jobDir); fail != "" {
		fmt.Fprintln(stderrLog, "run-wrapper:", fail)
		return finishBeforeRunner(jobDir, StreamResult{Runner: opts.Runner, ProviderFailure: fail}, record, stderrLog)
	}
	if fail, warn := codexKeySandbox(opts.Runner, argv); fail != "" {
		fmt.Fprintln(stderrLog, "run-wrapper:", fail)
		return finishBeforeRunner(jobDir, StreamResult{Runner: opts.Runner, ProviderFailure: fail}, record, stderrLog)
	} else if warn != "" {
		fmt.Fprintln(stderrLog, "run-wrapper:", warn)
	}
	if opts.ManifestCheck {
		// The judge's manifest-check (Wave F, F5): before the runner starts, never after; a failure ends the
		// job here, with nothing recorded but the failure.
		fail, rc := runManifestStep(jobDir, token, st, id, &opts, stderrLog)
		if rc != 0 {
			return rc
		}
		if fail != "" {
			fmt.Fprintln(stderrLog, "run-wrapper:", fail)
			return finishBeforeRunner(jobDir, StreamResult{Runner: opts.Runner, GateFailure: fail}, record, stderrLog)
		}
	}
	if opts.Prepare {
		// The prepare step (issue #120): before the runner starts, never after; a failure ends the job here.
		// The step is recorded as unfinished before its command runs, and as it ended before the runner
		// starts: a wrapper killed in between leaves an unfinished prepare, which a resume runs again.
		// Either record failing stops the job there (fail closed): no command runs without its
		// "unfinished" record, no runner starts while the record still says "unfinished".
		snapshot := func(r *PrepareResult) error {
			prepared = r
			if err := injectedPrepareRecordFault(*r); err != nil {
				return err
			}
			return record(StreamResult{Runner: opts.Runner})
		}
		r, rc := runPrepareStep(jobDir, token, st, id, stderrLog, func(r PrepareResult) error { return snapshot(&r) })
		if rc != 0 {
			if r != nil {
				_ = snapshot(r) // best effort: the daemon is ending the job
			}
			return rc
		}
		if r != nil {
			fail := prepareFailure(*r)
			if fail == "" {
				if err := snapshot(r); err != nil {
					fail = prepareReasonPrefix + "failed: its passed result could not be recorded: " +
						RedactPrintable(err.Error(), 300) + "; the runner is not started"
				}
			}
			if fail != "" {
				fmt.Fprintln(stderrLog, "run-wrapper:", fail)
				prepared = r
				return finishBeforeRunner(jobDir, StreamResult{Runner: opts.Runner, PrepareFailure: fail},
					withPrepareRecordFault(record), stderrLog)
			}
		}
	}
	var runEnv func([]string) []string
	if opts.Runner != store.RunnerCodex {
		// An OpenRouter job (issue #136) is decided by the job's row, never by an argument or a job file.
		j, err := st.Get(id)
		if err != nil {
			fmt.Fprintln(stderrLog, "run-wrapper: job row:", err)
			return 2
		}
		if IsOpenRouterJob(j) {
			// The attempt's line in the cost journal is written whatever ends it: a start failure here, the
			// completion below, a SIGTERM from the daemon (onKill), or an early return (the deferred end).
			costJournal = newORJournal(jobDir, j, stderrLog)
			orj, fail := wrapperOpenRouter(jobDir, j, stderrLog)
			if fail != "" {
				fmt.Fprintln(stderrLog, "run-wrapper:", fail)
				costJournal.end(nil, store.StatusFailed, fail, nil)
				return finishBeforeRunner(jobDir, StreamResult{Runner: opts.Runner, ProviderFailure: fail}, record, stderrLog)
			}
			openRouter, runEnv = orj, orj.env
			defer orj.proxy.close()
			defer costJournal.onKill(orj)()
			defer costJournal.end(orj, store.StatusFailed, "the wrapper ended without recording the attempt's completion (see stderr.log)", nil)
		}
	}
	var watch *codexWatch
	if opts.Runner == store.RunnerCodex {
		// The command line was admitted above, so it parses; the cap is read where the job cannot write.
		ca, _ := codexArgvSandbox(argv)
		limit, err := codexTokenCapOf(jobDir)
		if err != nil {
			fail := "codex token cap unknown (config.json unreadable: " + RedactPrintable(err.Error(), 200) + "); codex is not started"
			fmt.Fprintln(stderrLog, "run-wrapper:", fail)
			return finishBeforeRunner(jobDir, StreamResult{Runner: opts.Runner, ProviderFailure: fail}, record, stderrLog)
		}
		watch = &codexWatch{persisted: !ca.ephemeral, resume: ca.resume, limit: limit}
		if ca.resume != "" {
			if j, err := st.Get(id); err == nil {
				// The thread was admitted as the one the daemon recorded for this job: its rollout is the job's.
				// Its rollout counts only where the job cannot write it (codexResumeBase).
				watch.base, watch.unreported = codexResumeBase(st, id, ca.resume, j.Attempt, codexHome(os.Environ()), ca.sandbox)
			}
		}
	}
	code, idleClosed, res := runClaude(jobDir, opts.prompt(), argv, opts.Runner, idle, stderrLog, runEnv, watch, observe)
	// Not after exit 127: the runner binary was not found, and the fallback would not find it either (the
	// daemon puts the job back into the queue, launchretry.go).
	if !idleClosed && opts.FallbackPrompt != "" && code != 0 && code != 127 && code < 128 &&
		!res.Progressed && !res.Found && readProcessLimit(scope) == nil {
		code, idleClosed, res = runFallback(jobDir, argv, opts, idle, stderrLog, code, res, record, runEnv)
	}
	if openRouter != nil {
		// claude has exited: nothing of the job may reach OpenRouter any more.
		openRouter.proxy.close()
		fmt.Fprintln(stderrLog, "run-wrapper:", openRouter.proxy.summary())
	}
	// A sandbox container is not in the job's process group: it goes with the job (G02).
	if j, err := st.Get(id); err == nil && len(j.Sources) > 0 {
		cleanupContainers(jobDir, id, func(f string, a ...any) { fmt.Fprintf(stderrLog, "run-wrapper: "+f+"\n", a...) })
	}
	// Nothing the job started may outlive it: every other process of the wrapper's session goes now,
	// before trusted completion says the job is over (a markerless orphan could otherwise start a nested job
	// once the session leader is gone; it also leaves no ghost preview servers or browsers).
	sw := sweepJob(jobDir, stderrLog, false)
	if sw.Signalled > 0 {
		fmt.Fprintf(stderrLog, "run-wrapper: ended %d leftover process(es) of the job's session\n", sw.Signalled)
	}
	if sw.Incomplete() {
		// Persist the actual sweep failure with completion; the marker is diagnostic.
		fmt.Fprintf(stderrLog, "run-wrapper: sweep incomplete: survivors %v, error: %v\n", sw.Survivors, sw.Err)
		if err := writeSweepMarker(jobDir, sw); err != nil {
			fmt.Fprintln(stderrLog, "run-wrapper: write sweep marker:", err)
			return 2 // no completion: the daemon fails the job as a dead wrapper
		}
	}
	if opts.Runner == store.RunnerCodex {
		// A codex write job cannot commit inside its sandbox (codex_commit.go): its changes are committed
		// here, once nothing of the job runs any more. Under danger-full-access the job commits itself.
		if ca, err := codexArgvSandbox(argv); err == nil && ca.sandbox == CodexSandboxWrite {
			if sw.Incomplete() {
				res.CommitSkipped = commitSkipField("processes of the job could not all be ended")
			} else if line := commitCodexWork(jobDir, id); line != "" {
				fmt.Fprintln(stderrLog, "run-wrapper:", line)
				res.CommitSkipped = codexSkipReason(line)
			}
		}
		res.CodexRepo = codexRepoJob(st, id, jobDir)
		writeCodexResultReport(jobDir, res, stderrLog)
	} else if idleClosed {
		code, res.IdleReason = finishIdleClosed(jobDir, res, stderrLog)
	} else if text := res.Text; text != "" || !hasReport(jobDir) {
		if text == "" && res.Found && !res.IsError && res.Subtype == "success" {
			// A successful result without text and no report.md of the job's own: the last top-level
			// assistant text that is a report is the report.
			text = res.ReportText
		}
		if text != "" {
			if err := writeAtomic(filepath.Join(jobDir, "report.md"), []byte(text+"\n")); err != nil {
				fmt.Fprintln(stderrLog, "run-wrapper: write report.md:", err)
			}
		}
	}
	// The acceptance command (if the job has one) runs only after a clean claude run: exit 0, a report,
	// a complete sweep. Its result goes into the job row before exit_code says the job is over.
	terminalOK := res.Found && !res.IsError && res.Subtype == "success"
	if opts.Runner == store.RunnerCodex {
		terminalOK = codexStreamFailure(res) == ""
	}
	if code == 0 && terminalOK && !sw.Incomplete() && hasReport(jobDir) {
		j, err := st.Get(id)
		if err != nil {
			fmt.Fprintln(stderrLog, "run-wrapper: check job row:", err)
			return 2
		}
		if j.AffectedProfileVersion != "" {
			res.AffectedCommit, _ = affectedHead(filepath.Join(jobDir, "work"))
			// Preserve the runner's commit for publication even if a command moves HEAD
			// and the wrapper dies before it can record completion.
			if err := record(res); err != nil {
				fmt.Fprintln(stderrLog, "run-wrapper: record result commit:", err)
				return 2
			}
		}
		// The journal logs stop signals while acceptance handles process cleanup and exit.
		costJournal.stopsCaughtElsewhere(true)
		rc := runAcceptanceStep(jobDir, token, st, j, stderrLog, &res)
		costJournal.stopsCaughtElsewhere(false)
		if rc != 0 {
			if rc > 128 {
				costJournal.end(openRouter, ORStatusKilled, "the acceptance step was ended by a stop signal", nil)
			}
			return rc
		}
		// A gate job's result (Wave F) is validated and stored here, by the wrapper, never by the orchestrator,
		// from the runner's final message as the wrapper read it from the runner's stdout (res.Text): never
		// from report.md or another file the job can write.
		if res.GateFailure = gateStep(st, id, token, res, opts.ChecklistLockDir, time.Now()); res.GateFailure != "" {
			fmt.Fprintln(stderrLog, "run-wrapper:", res.GateFailure)
		}
	}
	if sw.Incomplete() {
		res.SweepFailure = sweepResultFailure(sw)
	}
	res.Completed, res.ExitCode = true, code
	res.ReportPresent = hasReport(jobDir)
	if report, err := readSmall(filepath.Join(jobDir, "report.md"), maxContractReportBytes+1); err == nil && len(report) <= maxContractReportBytes {
		// The covers (F4) come from the job's row; an unreadable row fails closed.
		res.ReportContractNote = wrapperContractNote(report, func() (*store.Job, error) { return st.Get(id) })
	}
	if err := record(res); err != nil {
		fmt.Fprintln(stderrLog, "run-wrapper: record completion:", err)
		return 2
	}
	if costJournal != nil {
		final := res
		openRouter.apply(&final)
		status, msg := Verdict(code, final, jobDir)
		// The completion and its settled cost are recorded: the daemon can collect the job from here on,
		// and whatever ends the wrapper now, its journal line carries this verdict.
		costJournal.settle(status, msg)
		// Only then OpenRouter's own record of the attempt's requests (it lags a little): an optional
		// lookup that cannot change the job's result, bounded by what is left of the job's deadline.
		var deadline time.Time
		if j, err := st.Get(id); err == nil && j.StartedAt != nil {
			deadline = jobDeadline(j)
		}
		costJournal.end(openRouter, status, msg, openRouter.lookup(deadline))
	}
	err = writeAtomic(filepath.Join(jobDir, "exit_code"), []byte(fmt.Sprintf("%d\n", code)))
	// The completion is stored: the daemon can collect the job and refill its slot now (G12). Sent last,
	// once the wrapper has nothing left to do: collecting the job stops its scope, which ends the wrapper.
	kickDaemonOf(jobDir, stderrLog)
	if err != nil {
		fmt.Fprintln(stderrLog, "run-wrapper: write exit_code:", err)
		return 2
	}
	return 0
}

// wrapperSandbox sets this wrapper's key sandbox from the agent's config.json (<state>/jobs/<id> =
// jobDir): the failure reason, redacted, when the job must not start (the config unreadable, so whether
// a key must be protected is unknown; a key placement the sandbox cannot protect; no Landlock).
func wrapperSandbox(jobDir string) string {
	abs, err := filepath.Abs(jobDir)
	if err != nil {
		return "job not started: " + RedactPrintable(err.Error(), 400)
	}
	state := filepath.Dir(filepath.Dir(abs))
	c, err := LoadConfig(state)
	if err != nil {
		// A config the daemon would refuse (it keeps its last good one) still names the key file it has.
		var raw struct {
			Providers struct {
				OpenRouter *OpenRouterConfig `json:"openrouter"`
			} `json:"providers"`
		}
		b, rerr := os.ReadFile(filepath.Join(state, "config.json"))
		if rerr != nil || json.Unmarshal(b, &raw) != nil {
			return "job not started: the agent config could not be read, so the openrouter key protection is unknown: " +
				RedactPrintable(err.Error(), 400)
		}
		c = Config{}
		c.Providers.OpenRouter = raw.Providers.OpenRouter
	}
	s, err := wrapperKeySandbox(c, state)
	if err != nil {
		return "job not started: openrouter key protection: " + RedactPrintable(err.Error(), 600)
	}
	setJobSandbox(s)
	return ""
}

// wrapperOpenRouter prepares an OpenRouter job's launch from the agent's config.json (<state>/jobs/<id>
// = jobDir) and the job's row: the failure reason, redacted, when it cannot start.
func wrapperOpenRouter(jobDir string, j *store.Job, log io.Writer) (*openRouterJob, string) {
	// A job queued with sources before they were refused at start (#146) does not run either.
	if len(j.SourceFiles) > 0 || len(j.Sources) > 0 {
		return nil, "openrouter job not started: " + errOpenRouterSources.Error()
	}
	abs, err := filepath.Abs(jobDir)
	if err != nil {
		return nil, "openrouter: " + err.Error()
	}
	c, err := LoadConfig(filepath.Dir(filepath.Dir(abs)))
	if err == nil {
		var orj *openRouterJob
		if orj, err = setupOpenRouter(c, j.Model, j.Kind, j.RepoPath, abs, j.ID, j.MaxBudgetUSD, log); err == nil {
			fmt.Fprintln(log, "run-wrapper:", RedactPrintable(orj.note, 2000))
			return orj, ""
		}
	}
	return nil, "openrouter job not started: " + RedactPrintable(err.Error(), 400)
}

// finishBeforeRunner records the completion of a job that ends before its runner starts (exit 1, the
// reason in res) and writes exit_code.
func finishBeforeRunner(jobDir string, res StreamResult, record func(StreamResult) error, log io.Writer) int {
	res.Completed, res.ExitCode = true, 1
	if err := record(res); err != nil {
		fmt.Fprintln(log, "run-wrapper: record completion:", err)
		return 2
	}
	err := writeAtomic(filepath.Join(jobDir, "exit_code"), []byte("1\n"))
	kickDaemonOf(jobDir, log) // the completion is stored (G12); sent last, as in RunWrapper
	if err != nil {
		fmt.Fprintln(log, "run-wrapper: write exit_code:", err)
		return 2
	}
	return 0
}

// WrapperOptions are the run-wrapper options of a resume launch (see RunWrapper).
type WrapperOptions struct {
	Prompt          string // stdin file name in the job dir; empty = prompt.md
	FallbackPrompt  string // stdin file name for the fresh-session fallback; empty = no fallback
	FallbackSession string // the fallback's session id
	Runner          string // the program argv runs: claude (default) or codex
	// ChecklistLockDir is the agent-jobs home's checklist lock dir (a gate job's launch only): a slicing
	// result is stored under the repository's checklist lock there.
	ChecklistLockDir string
	// ManifestCheck runs the judge's manifest-check step before the runner (the daemon passes
	// --manifest-check for a judge job's launch only): decided at launch, never from a row read here.
	ManifestCheck bool
	// Prepare runs the repository's prepare step (config prepare) before the runner (the daemon passes
	// --prepare for the first launch of a job whose repository has one).
	Prepare bool
}

func (o WrapperOptions) prompt() string {
	if o.Prompt == "" {
		return "prompt.md"
	}
	return o.Prompt
}

func (o WrapperOptions) validate() error {
	for _, f := range []string{o.Prompt, o.FallbackPrompt} {
		if f != "" && (f != filepath.Base(f) || f == "." || f == "..") {
			return fmt.Errorf("prompt file %q must be a file name in the job dir", f)
		}
	}
	if (o.FallbackPrompt == "") != (o.FallbackSession == "") {
		return errors.New("--fallback-prompt and --fallback-session go together")
	}
	switch o.Runner {
	case "", store.RunnerClaude:
	case store.RunnerCodex:
		if o.FallbackPrompt != "" {
			return errors.New("a codex job has no resume fallback")
		}
	default:
		return fmt.Errorf("runner %q must be claude or codex", o.Runner)
	}
	if o.ChecklistLockDir != "" && !filepath.IsAbs(o.ChecklistLockDir) {
		return fmt.Errorf("checklist lock dir %q is not an absolute path", o.ChecklistLockDir)
	}
	if o.FallbackSession != "" && !ValidSessionID(o.FallbackSession) {
		return fmt.Errorf("fallback session %q is not a session id", o.FallbackSession)
	}
	return nil
}

// FallbackMarker is the job-dir file the wrapper writes when a resume fell back to a fresh session;
// it holds the new session id.
const FallbackMarker = "fallback_session"

// runFallback reruns claude in a fresh session after a failed resume (see RunWrapper).
func runFallback(jobDir string, argv []string, opts WrapperOptions, idle time.Duration, stderrLog *os.File, code int,
	res StreamResult, record func(StreamResult) error, runEnv func([]string) []string) (int, bool, StreamResult) {
	fresh := make([]string, 0, len(argv))
	replaced := false
	for i := 0; i < len(argv); i++ {
		if argv[i] == "--resume" && i+1 < len(argv) && !replaced {
			fresh = append(fresh, "--session-id", opts.FallbackSession)
			i++
			replaced = true
			continue
		}
		fresh = append(fresh, argv[i])
	}
	if !replaced {
		return code, false, res
	}
	fmt.Fprintf(stderrLog, "run-wrapper: resume failed (exit %d, no progress); falling back to a fresh session %s\n",
		code, opts.FallbackSession)
	if err := os.Rename(filepath.Join(jobDir, "stream.jsonl"), filepath.Join(jobDir, "stream-resume-failed.jsonl")); err != nil {
		fmt.Fprintln(stderrLog, "run-wrapper: keep failed resume stream:", err)
	}
	if err := writeAtomic(filepath.Join(jobDir, FallbackMarker), []byte(opts.FallbackSession+"\n")); err != nil {
		fmt.Fprintln(stderrLog, "run-wrapper: write fallback marker:", err)
	}
	// Persist actual fallback use before starting the fresh runner, including a later killed attempt.
	res = StreamResult{FallbackSession: opts.FallbackSession}
	if err := record(res); err != nil {
		fmt.Fprintln(stderrLog, "run-wrapper: record fallback:", err)
		return code, false, res
	}
	observe := func(r StreamResult) {
		r.FallbackSession = opts.FallbackSession
		if err := record(r); err != nil {
			fmt.Fprintln(stderrLog, "run-wrapper: record progress:", err)
		}
	}
	code, closed, res := runClaude(jobDir, opts.FallbackPrompt, fresh, opts.Runner, idle, stderrLog, runEnv, nil, observe)
	res.FallbackSession = opts.FallbackSession
	return code, closed, res
}

// idleGrace is the idle-after-result grace from the agent's config.json (<state>/jobs/<id> = jobDir);
// an unreadable config falls back to the default.
func idleGrace(jobDir string, log io.Writer) time.Duration {
	abs, err := filepath.Abs(jobDir)
	if err == nil {
		var c Config
		if c, err = LoadConfig(filepath.Dir(filepath.Dir(abs))); err == nil {
			return c.IdleAfterResult()
		}
	}
	fmt.Fprintln(log, "run-wrapper: config (idle-after-result grace falls back to the default):", err)
	return DefaultIdleAfterResult
}

// teeWaitDelay bounds the wait for descendants that inherited runner stdout.
var teeWaitDelay = 10 * time.Second

// runClaude runs the job's runner (claude, or codex when runner is codex) and returns its exit code,
// whether the idle-after-result rule ended it, and the result parsed from its stdout. runEnv (nil =
// none) finishes the runner's environment last (an OpenRouter job's, openRouterEnv).
func runClaude(jobDir, promptFile string, argv []string, runner string, idle time.Duration, stderrLog *os.File,
	runEnv func([]string) []string, watch *codexWatch, observe ...func(StreamResult)) (int, bool, StreamResult) {
	stdin, err := os.Open(filepath.Join(jobDir, promptFile))
	if err != nil {
		fmt.Fprintln(stderrLog, "run-wrapper:", err)
		return 127, false, StreamResult{}
	}
	defer stdin.Close()
	stdout, err := os.OpenFile(filepath.Join(jobDir, "stream.jsonl"), os.O_CREATE|os.O_TRUNC|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		fmt.Fprintln(stderrLog, "run-wrapper:", err)
		return 127, false, StreamResult{}
	}
	defer stdout.Close()
	env, err := RunnerEnv(jobDir, os.Environ(), runner)
	if err != nil {
		fmt.Fprintln(stderrLog, "run-wrapper:", err)
		return 127, false, StreamResult{}
	}
	if runEnv != nil {
		env = runEnv(env)
	}
	cmd := exec.Command(argv[0], argv[1:]...)
	cmd.Dir = filepath.Join(jobDir, "work")
	cmd.Env = env
	cmd.Stdin, cmd.Stdout, cmd.Stderr = stdin, stdout, stderrLog
	tee := &resultTee{w: stdout, runner: runner}
	tee.watch.active = time.Now()
	if len(observe) > 0 {
		tee.observe = observe[0]
	}
	if runner == store.RunnerCodex {
		tee.res.Runner = runner
		if tee.codex = watch; watch != nil {
			if watch.base != (codexUsage{}) {
				base := watch.base
				tee.res.CodexThreadBase = &base
			}
			tee.res.CodexUnreported = watch.unreported
			// Called from the tee, so after the runner started: SIGTERM, then a kill for one that stays.
			watch.stop = func() {
				proc := cmd.Process
				if proc == nil {
					return
				}
				_ = proc.Signal(syscall.SIGTERM)
				time.AfterFunc(codexStopGrace, func() { _ = proc.Kill() })
			}
		}
	}
	cmd.Stdout, cmd.WaitDelay = tee, teeWaitDelay
	closed, err := runIdleWatched(cmd, tee, idle, stderrLog)
	tee.end()
	res := tee.res
	if errors.Is(err, exec.ErrWaitDelay) {
		fmt.Fprintf(stderrLog, "run-wrapper: runner stdout still open %s after exit; stopped reading\n", teeWaitDelay)
		err = nil // runner exited 0; sweep handles descendants holding the pipe
	}
	if err != nil {
		var ee *exec.ExitError
		if errors.As(err, &ee) {
			if ws, ok := ee.Sys().(syscall.WaitStatus); ok && ws.Signaled() {
				return 128 + int(ws.Signal()), closed, res
			}
			return ee.ExitCode(), closed, res
		}
		fmt.Fprintln(stderrLog, "run-wrapper: run claude:", err)
		return 127, closed, res
	}
	return 0, closed, res
}

// RunnerEnv is the environment a job's runner starts with, built from env: the job's git environment
// (GitEnv), the job marker without the user bus (JobEnv), the job's gate settings (gateSettingsEnv),
// the job's temp dir (TempEnv) and, for a claude runner, no fork subagents (ForkSubagentEnv). An
// advisor call of a crew job gets it too.
func RunnerEnv(jobDir string, env []string, runner string) ([]string, error) {
	env, err := GitEnv(jobDir, env)
	if err != nil {
		return nil, fmt.Errorf("git environment: %w", err)
	}
	if env, err = JobEnv(jobDir, env); err != nil {
		return nil, fmt.Errorf("job marker: %w", err)
	}
	if env, err = gateSettingsEnv(jobDir, env); err != nil {
		return nil, fmt.Errorf("gate settings: %w", err)
	}
	// Created by prepare; again here for an attempt prepared by an older build.
	tmp, err := ensureJobTmp(jobDir)
	if err != nil {
		return nil, fmt.Errorf("job temp dir: %w", err)
	}
	env = TempEnv(env, tmp)
	if runner != store.RunnerCodex {
		env = ForkSubagentEnv(env)
	}
	return env, nil
}

// JobTmpDir is the job's own temp dir inside its folder (<jobDir>/tmp): what the job's tools leave in
// the temp dir (go build work dirs of a killed `go test`) is pruned with the folder.
const JobTmpDir = "tmp"

// tempEnvKeys are the variables tools read for the temp dir (TempEnv sets them all).
var tempEnvKeys = []string{"TMPDIR", "GOTMPDIR", "TMP", "TEMP"}

// TempEnv returns env without any inherited tempEnvKeys, then each of them set to dir.
func TempEnv(env []string, dir string) []string {
	out := make([]string, 0, len(env)+len(tempEnvKeys))
	for _, kv := range env {
		if k, _, _ := strings.Cut(kv, "="); !slices.Contains(tempEnvKeys, k) {
			out = append(out, kv)
		}
	}
	for _, k := range tempEnvKeys {
		out = append(out, k+"="+dir)
	}
	return out
}

// ensureJobTmp creates the job's temp dir (0700) if it is missing and returns its absolute path. The
// job can write its folder: anything there but a real directory (a symlink) is refused.
func ensureJobTmp(jobDir string) (string, error) { return ensureJobSubdir(jobDir, JobTmpDir) }

// ensureJobSubdir creates the folder name (0700) in the job dir if it is missing and returns its
// absolute path; anything there but a real directory (a symlink) is refused.
func ensureJobSubdir(jobDir, name string) (string, error) {
	abs, err := filepath.Abs(jobDir)
	if err != nil {
		return "", err
	}
	p := filepath.Join(abs, name)
	if err := os.Mkdir(p, 0o700); err != nil && !errors.Is(err, fs.ErrExist) {
		return "", err
	}
	fi, err := os.Lstat(p)
	if err != nil {
		return "", err
	}
	if !fi.IsDir() {
		return "", fmt.Errorf("%s is not a real directory (%s)", p, fi.Mode().Type())
	}
	return p, nil
}

// ForkSubagentEnvVar switches Claude Code's fork subagents (on by default in `claude -p` since the
// 2026-10-16 release); a claude job always runs with it set to 0 (owner decision 2026-10-18).
const ForkSubagentEnvVar = "CLAUDE_CODE_FORK_SUBAGENT"

// ForkSubagentEnv returns env with every inherited ForkSubagentEnvVar dropped and
// ForkSubagentEnvVar=0 appended, so claude starts no fork subagents. Ordinary subagents are unaffected.
func ForkSubagentEnv(env []string) []string {
	out := make([]string, 0, len(env)+1)
	for _, kv := range env {
		if k, _, _ := strings.Cut(kv, "="); k != ForkSubagentEnvVar {
			out = append(out, kv)
		}
	}
	return append(out, ForkSubagentEnvVar+"=0")
}

// JobEnvVar marks every process of a job: the wrapper sets AGENT_JOBS_JOB=<job id> on claude, and
// children inherit it. The agent-jobs binary refuses its control commands under it (no nested jobs);
// doctor procs will find a job's processes by it. The guard rejects unsetting or changing it.
const JobEnvVar = "AGENT_JOBS_JOB"

// InsideJob returns the job id when this process runs inside a job (the marker is set, even empty).
func InsideJob() (string, bool) { return os.LookupEnv(JobEnvVar) }

// userBusVars point at the user's D-Bus session (systemd user manager). They are removed from the job's
// environment: with them, `systemd-run --user` or a D-Bus call would start a process in a new unit,
// outside the job's scope (not a sandbox: a script can rebuild the address; the guard rejects the
// direct spellings).
var userBusVars = map[string]bool{"DBUS_SESSION_BUS_ADDRESS": true, "XDG_RUNTIME_DIR": true}

// JobEnv returns env without any inherited marker and without the user bus variables, plus
// AGENT_JOBS_JOB=<id of jobDir> and AGENT_JOBS_JOB_DIR=<jobDir, absolute>.
func JobEnv(jobDir string, env []string) ([]string, error) {
	abs, err := filepath.Abs(jobDir)
	if err != nil {
		return nil, err
	}
	out := make([]string, 0, len(env)+1)
	for _, kv := range env {
		if k, _, _ := strings.Cut(kv, "="); k != JobEnvVar && k != JobDirEnvVar && !userBusVars[k] {
			out = append(out, kv)
		}
	}
	// The job's folder too: a gate inside the job records its lock wait there (#208).
	return append(out, JobEnvVar+"="+filepath.Base(abs), JobDirEnvVar+"="+abs), nil
}

// Job git environment: files in the job dir (written by prepare; created empty here if missing).
const (
	gitConfigFile = "gitconfig" // GIT_CONFIG_GLOBAL: only the job identity
	noHooksDir    = "no-hooks"  // core.hooksPath: empty, so repository hooks never run
)

// GitEnv returns env without any GIT_*, PAGER, EDITOR, VISUAL variable, plus the job's git
// environment: no system config, <jobdir>/gitconfig as the only global config, cat as pager, true as
// editor, no terminal prompt, and the gitOverrides (core.hooksPath=<jobdir>/no-hooks, no fsmonitor,
// ssh command or credential helper; cat/true as pager/editor) at command-line level (via
// GIT_CONFIG_COUNT), which wins over any repository config, and the job identity of the gitconfig as
// GIT_AUTHOR_NAME/EMAIL and GIT_COMMITTER_NAME/EMAIL, which win over the repository's own identity (all
// four or none: a gitconfig with only one of user.name and user.email is an error). So
// git run by the job does not execute hooks, a pager, an editor or a credential prompt the guard does
// not see, and its commits carry the job identity.
func GitEnv(jobDir string, env []string) ([]string, error) {
	abs, err := filepath.Abs(jobDir)
	if err != nil {
		return nil, err
	}
	cfg, hooks := filepath.Join(abs, gitConfigFile), filepath.Join(abs, noHooksDir)
	if err := ensureGitFiles(cfg, hooks); err != nil {
		return nil, err
	}
	out := make([]string, 0, len(env)+12)
	for _, kv := range env {
		k, _, _ := strings.Cut(kv, "=")
		if strings.HasPrefix(k, "GIT_") || k == "PAGER" || k == "EDITOR" || k == "VISUAL" {
			continue
		}
		out = append(out, kv)
	}
	out = append(out,
		"GIT_CONFIG_NOSYSTEM=1",
		"GIT_CONFIG_GLOBAL="+cfg,
		"GIT_PAGER=cat", "PAGER=cat",
		"GIT_EDITOR=true", "EDITOR=true", "VISUAL=true",
		"GIT_TERMINAL_PROMPT=0",
	)
	// The job identity outranks the repository's config (its local user.name/user.email, author.*,
	// committer.*, an include or includeIf), which would otherwise win over GIT_CONFIG_GLOBAL. Both
	// halves or neither: with one alone git would take the other from that config.
	name, email, err := gitFileIdentity(cfg, out)
	if err != nil {
		return nil, err
	}
	if (name == "") != (email == "") {
		return nil, fmt.Errorf("the job identity in %s is incomplete (user.name %q, user.email %q): both or neither", cfg, name, email)
	}
	if name != "" {
		out = append(out, "GIT_AUTHOR_NAME="+name, "GIT_COMMITTER_NAME="+name,
			"GIT_AUTHOR_EMAIL="+email, "GIT_COMMITTER_EMAIL="+email)
	}
	overrides := gitOverrides(hooks)
	if fi, err := os.Lstat(filepath.Join(abs, SourcesDir)); err == nil && fi.IsDir() {
		overrides = append(overrides, jobGitOverrides...)
	}
	out = append(out, fmt.Sprintf("GIT_CONFIG_COUNT=%d", len(overrides)))
	for i, kv := range overrides {
		out = append(out, fmt.Sprintf("GIT_CONFIG_KEY_%d=%s", i, kv[0]), fmt.Sprintf("GIT_CONFIG_VALUE_%d=%s", i, kv[1]))
	}
	return out, nil
}

// gitFileIdentity reads user.name and user.email from the job's gitconfig ("" = unset); env is the
// scrubbed git environment being built.
func gitFileIdentity(cfg string, env []string) (name, email string, err error) {
	out, _, err := runGitFor(gitTimeout, "", env, "config", "--file", cfg, "-z", "--get-regexp", `^user\.(name|email)$`)
	if errors.Is(err, errGitTimeout) {
		return "", "", fmt.Errorf("read the job identity from %s: %w after %s", cfg, err, gitTimeout)
	}
	var ee *exec.ExitError
	if errors.As(err, &ee) && ee.ExitCode() == 1 {
		return "", "", nil // neither is set
	}
	if err != nil {
		return "", "", fmt.Errorf("read the job identity from %s: %w", cfg, err)
	}
	for _, rec := range strings.Split(string(out), "\x00") {
		key, value, _ := strings.Cut(rec, "\n")
		switch strings.ToLower(key) {
		case "user.name":
			name = value
		case "user.email":
			email = value
		}
	}
	return name, email, nil
}

// gitOverrides are set at command-line level (GIT_CONFIG_COUNT), which beats repository config: a
// repo-local config the job edits directly cannot bring back hooks, an fsmonitor or ssh command, a
// credential helper, a pager or an editor.
//
// diff.external is deliberately NOT overridden: git has no value that disables it (an empty value
// makes every `git diff` fail with "cannot run : No such file or directory"). The daemon's own diffs
// pass --no-ext-diff --no-textconv instead; inside the job a repo-local diff.external is only reachable
// by editing .git/config directly, which the guard rejects as a direct spelling (not a sandbox).
func gitOverrides(hooks string) [][2]string {
	return [][2]string{
		{"core.hooksPath", hooks},
		{"core.fsmonitor", "false"},
		{"core.sshCommand", "false"},
		{"credential.helper", ""}, // an empty value resets the helper list
		{"core.pager", "cat"},
		{"core.editor", "true"},
	}
}

// jobGitOverrides are set for the job's git only, after gitOverrides (the daemon's own git works in bare
// repositories it finds by their path): git never takes a folder for a bare repository by itself, so one
// laid out inside a cloned source (sources/<name>/x with HEAD, objects, refs and a config with a diff
// textconv, G02) cannot run its programs on the host. A bare repository works with --git-dir or GIT_DIR.
// Only for a job with sources (<jobdir>/sources, made before the job starts): elsewhere it would break git
// run inside a .git folder or a bare repository for every job.
var jobGitOverrides = [][2]string{{"safe.bareRepository", "explicit"}}

// ensureGitFiles creates an empty read-only gitconfig and an empty read-only hooks dir when missing.
func ensureGitFiles(cfg, hooks string) error {
	if _, err := os.Lstat(cfg); errors.Is(err, os.ErrNotExist) {
		if err := os.WriteFile(cfg, nil, 0o400); err != nil {
			return err
		}
	} else if err != nil {
		return err
	}
	if err := os.Mkdir(hooks, 0o500); err != nil && !errors.Is(err, os.ErrExist) {
		return err
	}
	fi, err := os.Lstat(hooks)
	if err != nil {
		return err
	}
	if !fi.IsDir() {
		return fmt.Errorf("%s is not a directory", hooks)
	}
	return nil
}
