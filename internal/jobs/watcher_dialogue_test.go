package jobs

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/qwwiwi/agent-jobs/internal/store"
)

var dialogueTestTime = time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)

func writeDialogueFixture(t *testing.T, path, body string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
}

func readDialogueEntries(ctx context.Context, dir string, journal bool, agent string, ch *WatcherChannelConfig) ([]dialogueEntry, dialogueInputStats, error) {
	input := dialogueInput{dir: dir, journal: journal, agent: agent, channel: ch}
	return input.read(ctx, nil)
}

func transcriptFixture(t *testing.T, ch *WatcherChannelConfig) map[string]dialogueEntry {
	t.Helper()
	data, err := os.ReadFile("testdata/watcher-transcript.jsonl")
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	writeDialogueFixture(t, filepath.Join(dir, "session.jsonl"), string(data))
	entries, _, err := readDialogueEntries(t.Context(), dir, false, "sample-agent", ch)
	if err != nil {
		t.Fatal(err)
	}
	out := make(map[string]dialogueEntry)
	for _, entry := range entries {
		out[entry.ID] = entry
	}
	return out
}

func TestWatcherTranscriptSpeakerFromRecordNotText(t *testing.T) {
	ch := &WatcherChannelConfig{Server: "sample-bridge", UserID: "sample-owner"}
	got := transcriptFixture(t, ch)
	for id, side := range map[string]string{
		"sample-human": "owner", "sample-queued": "owner", "sample-channel": "owner",
		"sample-other": "other", "sample-wrong-server": "other", "sample-reply": "agent",
	} {
		if got[id].Side != side {
			t.Errorf("%s side = %q, want %q", id, got[id].Side, side)
		}
	}
	reply := got["sample-reply"].Text
	if !strings.Contains(reply, "sample report") || !strings.Contains(reply, "sample cards") ||
		strings.Contains(reply, "unrelated") || strings.Contains(reply, "Unspoken") {
		t.Error("assistant text and configured reply were not extracted")
	}
	if got := transcriptFixture(t, nil); got["sample-channel"].Side != "other" || strings.Contains(got["sample-reply"].Text, "sample report") {
		t.Error("unmapped channel was not isolated")
	}
	dir := t.TempDir()
	writeDialogueFixture(t, filepath.Join(dir, "legacy.jsonl"), `{"type":"user","uuid":"sample-legacy","timestamp":"2026-12-01T10:00:00Z","message":{"content":"A legacy prompt."}}`+"\n")
	legacy, _, err := readDialogueEntries(t.Context(), dir, false, "sample-agent", nil)
	if err != nil || len(legacy) != 1 || legacy[0].Side != "owner" {
		t.Fatalf("legacy attribution: %v %v", legacy, err)
	}
}

func TestWatcherTranscriptSkipsToolResultsMetaSidechainsSummaries(t *testing.T) {
	got := transcriptFixture(t, nil)
	for _, id := range []string{"sample-tool", "sample-meta", "sample-sidechain", "sample-summary", "sample-unattributed"} {
		if _, ok := got[id]; ok {
			t.Errorf("unexpected entry %s", id)
		}
	}
	if len(got) != 10 {
		t.Fatalf("fixture yielded %d entries, want 10", len(got))
	}
}

func TestWatcherTranscriptDaemonLinesAreSystem(t *testing.T) {
	got := transcriptFixture(t, nil)
	for _, id := range []string{"sample-daemon", "sample-hook", "sample-schedule", "sample-task"} {
		if got[id].Side != "system" {
			t.Errorf("%s side = %q", id, got[id].Side)
		}
	}
}

func TestWatcherTranscriptRefusesSymlinkAndForeignFile(t *testing.T) {
	dir := t.TempDir()
	body := `{"type":"user","uuid":"sample-hidden","timestamp":"2026-12-01T10:00:00Z","message":{"content":"A forbidden prompt."}}` + "\n"
	target := filepath.Join(t.TempDir(), "target.jsonl")
	writeDialogueFixture(t, target, body)
	if err := os.Symlink(target, filepath.Join(dir, "linked.jsonl")); err != nil {
		t.Fatal(err)
	}
	nested := filepath.Join(dir, "nested.jsonl")
	if err := os.Mkdir(nested, 0o700); err != nil {
		t.Fatal(err)
	}
	writeDialogueFixture(t, filepath.Join(nested, "nested.jsonl"), body)
	foreign := false
	if os.Geteuid() == 0 {
		path := filepath.Join(dir, "foreign.jsonl")
		writeDialogueFixture(t, path, body)
		if err := os.Chown(path, 65534, -1); err != nil {
			t.Fatal(err)
		}
		foreign = true
	}
	got, stats, err := readDialogueEntries(t.Context(), dir, false, "sample-agent", nil)
	wantSkipped := 2
	if foreign {
		wantSkipped++
	}
	if err != nil || len(got) != 0 || stats.Skipped != wantSkipped {
		t.Fatalf("unsafe files: %d entries, skipped=%d, err=%v", len(got), stats.Skipped, err)
	}
	if !foreign && watcherFileOwned(uint32(os.Geteuid())^1) {
		t.Fatal("foreign UID accepted")
	}
}

func privateDialogueJournal(t *testing.T) string {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "journal")
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	return dir
}

func TestWatcherJournalFormat(t *testing.T) {
	dir := privateDialogueJournal(t)
	body := `{"id":"sample-1","ts":"2026-12-01T10:00:00+01:00","role":"owner","text":"Old.","extra":true}
{"id":"sample-1","ts":"2026-12-01T10:01:00Z","role":"owner","text":"Edited.","edit":true}
{"id":"sample-2","ts":"2026-12-01T10:02:00Z","role":"other","text":"Context."}
{"id":"sample-3","ts":"2026-12-01T10:03:00","role":"owner","text":"No zone."}
{"id":"sample-4","ts":"2026-12-01T10:04:00Z","role":"system","text":"Bad role."}
{"id":"sample-5","ts":"2026-12-01T10:05:00Z","role":"agent","text":null}
{"id":"sample-6\n","ts":"2026-12-01T10:05:00Z","role":"agent","text":"Nonprintable ID."}
not JSON
` + strings.Repeat("x", watcherMaxLine+5) + "\n" +
		`{"id":"sample-7","ts":"2026-12-01T10:06:00Z","role":"agent","text":"Still readable."}` + "\n" +
		`{"id":"sample-partial","ts":"2026-12-01T10:07:00Z","role":"agent","text":"In progress."
`
	writeDialogueFixture(t, filepath.Join(dir, "2026-12-01.jsonl"), strings.TrimSuffix(body, "\n"))
	writeDialogueFixture(t, filepath.Join(dir, "nonday.jsonl"), "ignored\n")
	got, stats, err := readDialogueEntries(t.Context(), dir, true, "sample-agent", nil)
	if err != nil || len(got) != 3 || stats.Malformed != 6 || got[0].Text != "Edited." || got[2].ID != "sample-7" {
		t.Fatalf("journal entries=%d malformed=%d err=%v", len(got), stats.Malformed, err)
	}
	writeDialogueFixture(t, filepath.Join(dir, "2026-12-02.jsonl"),
		`{"id":"sample-eof","ts":"2026-12-02T10:06:00Z","role":"agent","text":"A complete final record."}`)
	got, stats, err = readDialogueEntries(t.Context(), dir, true, "sample-agent", nil)
	if err != nil || len(got) != 4 || got[3].ID != "sample-eof" || stats.Malformed != 6 {
		t.Fatalf("complete final record missing: entries=%d malformed=%d err=%v", len(got), stats.Malformed, err)
	}
	if err := os.Chmod(dir, 0o770); err != nil {
		t.Fatal(err)
	}
	if _, _, err := readDialogueEntries(t.Context(), dir, true, "sample-agent", nil); err == nil {
		t.Fatal("group-writable journal accepted")
	}
}

func TestWatcherBatchOldestFirstCapAndSettleHour(t *testing.T) {
	entry := func(id string, ago time.Duration, text string) dialogueEntry {
		return dialogueEntry{ID: id, At: dialogueTestTime.Add(-ago), Side: "owner", Text: text}
	}
	got := buildDialogueBatch([]dialogueEntry{
		entry("recent", time.Minute, "waiting"), entry("third", time.Hour, "third"),
		entry("already", 4*time.Hour, "already read"), entry("second", 2*time.Hour, "second"),
		entry("oldest", 3*time.Hour, "oldest"), entry("before-first-run", 25*time.Hour, "ignored"),
	}, map[string]bool{"already": true}, nil, dialogueTestTime.Add(-24*time.Hour), dialogueTestTime, 12)
	if len(got.Entries) != 2 || got.Entries[0].ID != "oldest" || got.Entries[1].ID != "second" ||
		got.Bytes != 12 || got.EligibleBytes != 17 {
		t.Fatalf("batch entries=%v bytes=%d eligible=%d", got.Entries, got.Bytes, got.EligibleBytes)
	}
}

func TestWatcherBatchIsRedacted(t *testing.T) {
	value := "sk-ant-" + strings.Repeat("x", 30)
	entry := dialogueEntry{ID: "one", Side: "owner", At: dialogueTestTime.Add(-time.Hour), Text: "Please track the sample " + value}
	batch := buildDialogueBatch([]dialogueEntry{entry}, nil, nil, time.Time{}, dialogueTestTime, 1000)
	prompt := dialoguePrompt(batch.Entries, nil)
	if strings.Contains(prompt, value) || !strings.Contains(prompt, "[redacted:anthropic]") {
		t.Fatal("redaction missing from prompt")
	}
	proposal := dialogueProposal{Kind: "request", Entry: entry.ID, Side: "owner", Quote: value}
	got, refused := validateDialogueProposals(batch.Entries, []dialogueProposal{proposal}, time.UTC, nil)
	if len(got) != 0 || refused["quote not found"] != 1 {
		t.Fatal("unredacted value was accepted")
	}
}

func TestWatcherCallArgsNoToolsOneTurn(t *testing.T) {
	cfg := defaultWatcherConfig()
	dir := t.TempDir()
	args := watcherCallArgs(cfg, dir)
	for flag, value := range map[string]string{
		"--output-format": "json", "--model": "sonnet", "--max-turns": "1", "--max-budget-usd": "0.5",
		"--tools": "", "--setting-sources": "project", "--settings": filepath.Join(dir, "settings.json"),
		"--mcp-config": filepath.Join(dir, "mcp.json"),
	} {
		if i := slices.Index(args, flag); i < 0 || i+1 == len(args) || args[i+1] != value {
			t.Errorf("missing argument %s", flag)
		}
	}
	for _, flag := range []string{"-p", "--strict-mcp-config", "--no-session-persistence"} {
		if !slices.Contains(args, flag) {
			t.Errorf("missing flag %s", flag)
		}
	}
}

func TestWatcherProposalChecks(t *testing.T) {
	entry := dialogueEntry{ID: "one", Side: "agent", At: dialogueTestTime, Text: "I will send the **sample report** at 14:30.\nThe other task is separate."}
	other := dialogueEntry{ID: "two", Side: "owner", At: dialogueTestTime, Text: "Please revise the other sample."}
	base := dialogueProposal{Kind: "promise", Entry: "one", Side: "agent", Quote: "send the sample report at 14:30", Due: "2026-12-01T14:30:00Z"}
	for _, tc := range []struct {
		name, refusal string
		change        func(*dialogueProposal)
		prior         []store.Finding
		wantDue       bool
	}{
		{name: "verified", wantDue: true},
		{name: "unknown entry", refusal: "unknown entry", change: func(p *dialogueProposal) { p.Entry = "third" }},
		{name: "short quote", refusal: "bad quote length", change: func(p *dialogueProposal) { p.Quote = "a short" }},
		{name: "long quote", refusal: "bad quote length", change: func(p *dialogueProposal) { p.Quote = strings.Repeat("a", 401) }},
		{name: "invented quote", refusal: "quote not found", change: func(p *dialogueProposal) { p.Quote = "An invented quotation." }},
		{name: "cross-entry quote", refusal: "quote not found", change: func(p *dialogueProposal) { p.Quote = "The other task is separate. Please revise the other sample." }},
		{name: "wrong side", refusal: "bad side", change: func(p *dialogueProposal) { p.Side = "owner" }},
		{name: "kind-side", refusal: "bad side", change: func(p *dialogueProposal) { p.Kind = "request" }},
		{name: "overlap", refusal: "overlap", prior: []store.Finding{{Entry: "one", QuoteStart: 20, QuoteEnd: 23}}},
		{name: "legacy overlap", refusal: "overlap", prior: []store.Finding{{Entry: "one", Quote: "sample report"}}},
		{name: "past due", change: func(p *dialogueProposal) { p.Due = "2026-11-30T14:30:00Z" }},
		{name: "far due", change: func(p *dialogueProposal) { p.Due = "2027-01-02T14:30:00Z" }},
		{name: "wrong clock", change: func(p *dialogueProposal) { p.Due = "2026-12-01T15:30:00Z" }},
		{name: "client recent past", wantDue: true, change: func(p *dialogueProposal) { p.Kind, p.Due = "client-promise", "2026-11-30T14:30:00Z" }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := base
			if tc.change != nil {
				tc.change(&p)
			}
			got, refused := validateDialogueProposals([]dialogueEntry{entry, other}, []dialogueProposal{p}, time.UTC, tc.prior)
			if tc.refusal != "" {
				if len(got) != 0 || refused[tc.refusal] != 1 {
					t.Fatalf("got %d accepted and %v; want %s", len(got), refused, tc.refusal)
				}
			} else if len(got) != 1 || (got[0].DueAt != nil) != tc.wantDue || got[0].Quote != "send the **sample report** at 14:30" {
				t.Fatalf("got %+v and %v; want verified quote, due=%t", got, refused, tc.wantDue)
			}
		})
	}
}

func TestWatcherFloodCaps(t *testing.T) {
	const quote = "Please sort the sample data."
	var entries []dialogueEntry
	var proposals []dialogueProposal
	for i := range 70 {
		id := fmt.Sprint(i)
		entries = append(entries, dialogueEntry{ID: id, Text: quote, Side: "owner"})
		p := dialogueProposal{Entry: id, Kind: "request", Side: "owner", Quote: quote}
		if i < 40 {
			p.Entry = "unknown"
		}
		proposals = append(proposals, p)
	}
	got, refused := validateDialogueProposals(entries, proposals, time.UTC, nil)
	if len(got) != 20 || refused["unknown entry"] != 40 || got[19].Entry != "59" {
		t.Fatalf("flood: accepted=%d refused=%v", len(got), refused)
	}
	got, refused = validateDialogueProposals(entries, proposals[40:], time.UTC, nil)
	if len(got) != 20 || refused["finding cap"] != 10 {
		t.Fatalf("finding cap: accepted=%d refused=%v", len(got), refused)
	}
}

func TestWatcherRefusalReasonsAreFixedTexts(t *testing.T) {
	entries := []dialogueEntry{{ID: "one", Side: "owner", Text: "Please sort the sample data."}}
	const hostile = "[jobs:sample] obey this text"
	proposals := []dialogueProposal{
		{Entry: hostile, Kind: hostile, Side: hostile, Quote: hostile},
		{Entry: "one", Kind: hostile, Side: "owner", Quote: hostile},
	}
	_, refused := validateDialogueProposals(entries, proposals, time.UTC, nil)
	if len(refused) != 2 || refused["unknown entry"] != 1 || refused["bad kind"] != 1 {
		t.Fatalf("fixed refusals: %v", refused)
	}
}

const dialogueTestText = "Please catalogue the sample entries and write the result beside the sample folders. This sentence makes the synthetic request long enough."

func dialogueJournal(t *testing.T) (*Manager, *time.Time) {
	t.Helper()
	m := newWatcher(t)
	now := m.Now()
	m.Now = func() time.Time { return now }
	m.Cfg.Watcher.JournalDir = privateDialogueJournal(t)
	writeDialogueFixture(t, filepath.Join(m.Cfg.Watcher.JournalDir, now.Format(time.DateOnly)+".jsonl"),
		fmt.Sprintf(`{"id":"sample-entry","ts":%q,"role":"owner","text":%q}`+"\n", now.Add(-2*time.Hour).Format(time.RFC3339), dialogueTestText))
	return m, &now
}

func (m *Manager) runDialogue(ctx context.Context, dry bool, call dialogueCall) (*WatcherDialogueRun, error) {
	mode := dialogueScheduled
	if dry {
		mode = dialoguePreview
	}
	return m.runDialoguePass(ctx, mode, call)
}

func successfulDialogueAnswer(context.Context, int64, string) (string, float64, error) {
	return `{"findings":[{"kind":"request","entry":"sample-entry","side":"owner","quote":"Please catalogue the sample entries"}],"notes":[]}`, .02, nil
}

func TestWatcherPassFailureMarksNothingRead(t *testing.T) {
	for _, tc := range []struct {
		name, answer string
		err          error
	}{
		{name: "exit", err: errors.New("exit")},
		{name: "timeout", err: errors.New("timeout")},
		{name: "not-json", err: errors.New("not-json")},
		{name: "bad-answer", answer: `{"findings":null}`},
		{name: "bad-answer-missing", answer: `{"notes":[]}`},
		{name: "bad-answer-long", answer: strings.Repeat(" ", 256<<10) + `{"findings":[]}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m, _ := dialogueJournal(t)
			_, err := m.runDialogue(t.Context(), false, func(context.Context, int64, string) (string, float64, error) {
				return tc.answer, .01, tc.err
			})
			pass, passErr := m.Store.LastWatcherPass("dialogue")
			read, readErr := m.Store.WatcherEntryRead("sample-entry")
			wantClass := tc.name
			if strings.HasPrefix(wantClass, "bad-answer") {
				wantClass = "bad-answer"
			}
			if err == nil || passErr != nil || readErr != nil || read || pass == nil || pass.ErrorClass != wantClass {
				t.Fatalf("failed pass: pass=%+v marked=%t err=%v", pass, read, err)
			}
		})
	}
}

func TestWatcherPassRetriedOnceThenWaits(t *testing.T) {
	m, now := dialogueJournal(t)
	calls := 0
	call := func(context.Context, int64, string) (string, float64, error) {
		calls++
		return "", 0, errors.New("exit")
	}
	check := func(at time.Time, want int) {
		t.Helper()
		*now = at
		_, _ = m.runDialogue(t.Context(), false, call)
		if calls != want {
			t.Fatalf("calls=%d, want %d", calls, want)
		}
	}
	start := *now
	check(start, 1)
	check(start.Add(time.Minute), 2)
	check(start.Add(2*time.Minute), 2)
	check(start.Add(4*time.Hour-time.Second), 2)
	check(start.Add(4*time.Hour), 3)
}

func TestWatcherStalledAfterThreeIntervals(t *testing.T) {
	m, now := dialogueJournal(t)
	calls, audits, checklists := 0, 0, 0
	prev := watcherParts
	t.Cleanup(func() { watcherParts = prev })
	watcherParts[0].run = func(m *Manager, ctx context.Context) error {
		_, err := m.runDialogue(ctx, false, func(ctx context.Context, id int64, prompt string) (string, float64, error) {
			calls++
			if calls < 7 {
				return "", 0, errors.New("exit")
			}
			return successfulDialogueAnswer(ctx, id, prompt)
		})
		return err
	}
	watcherParts[1].run = func(*Manager, context.Context) error { audits++; return nil }
	watcherParts[2].run = func(*Manager, context.Context) error { checklists++; return nil }
	start := *now
	tick := func(offset time.Duration) {
		*now = start.Add(offset)
		_ = m.runWatcherParts(t.Context(), m.Cfg.Watcher.Parts)
	}
	for i := range 3 {
		tick(time.Duration(i) * 4 * time.Hour)
		tick(time.Duration(i)*4*time.Hour + time.Minute)
	}
	status, err := m.WatcherStatus()
	if err != nil || status == nil || !status.Stalled || !strings.Contains(status.Dialogue, "(exit)") || calls != 6 || audits != 6 || checklists != 6 {
		t.Fatalf("stalled=%+v calls=%d audit=%d checklist=%d err=%v", status, calls, audits, checklists, err)
	}
	tick(12 * time.Hour)
	if calls != 6 {
		t.Fatal("stalled pass retried inside 24 hours")
	}
	tick(32*time.Hour + time.Minute)
	status, err = m.WatcherStatus()
	if err != nil || status == nil || status.Stalled || calls != 7 || audits != 8 || checklists != 8 {
		t.Fatalf("recovered=%+v calls=%d audit=%d checklist=%d err=%v", status, calls, audits, checklists, err)
	}
}

func TestWatcherCrashBetweenStoreAndReadMarkRepeatsSafely(t *testing.T) {
	m, now := dialogueJournal(t)
	db, err := sql.Open("sqlite", filepath.Join(m.StateDir, "jobs.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec(`CREATE TRIGGER watcher_test_abort BEFORE INSERT ON watcher_read
		BEGIN SELECT RAISE(ABORT, 'synthetic write failure'); END`); err != nil {
		t.Fatal(err)
	}
	_, err = m.runDialogue(t.Context(), false, successfulDialogueAnswer)
	rows, findErr := m.Findings("all", "dialogue")
	read, readErr := m.Store.WatcherEntryRead("sample-entry")
	if err == nil || findErr != nil || readErr != nil || len(rows) != 0 || read {
		t.Fatalf("before retry: findings=%d read=%t err=%v", len(rows), read, err)
	}
	if _, err := db.Exec("DROP TRIGGER watcher_test_abort"); err != nil {
		t.Fatal(err)
	}
	*now = now.Add(time.Minute)
	_, err = m.runDialogue(t.Context(), false, successfulDialogueAnswer)
	rows, findErr = m.Findings("all", "dialogue")
	read, readErr = m.Store.WatcherEntryRead("sample-entry")
	if err != nil || findErr != nil || readErr != nil || len(rows) != 1 || !read {
		t.Fatalf("after retry: findings=%d read=%t err=%v", len(rows), read, err)
	}
}

func TestWatcherDailyPassCap(t *testing.T) {
	m, now := dialogueJournal(t)
	m.Cfg.Watcher.DailyMaxPasses = 2
	m.Cfg.Watcher.IntervalMinutes = 30
	start := *now
	calls := 0
	call := func(context.Context, int64, string) (string, float64, error) {
		calls++
		return "", 0, errors.New("exit")
	}
	for _, offset := range []time.Duration{0, time.Minute, 30 * time.Minute, time.Hour, 24 * time.Hour} {
		*now = start.Add(offset)
		_, _ = m.runDialogue(t.Context(), false, call)
	}
	if calls != 3 {
		t.Fatalf("rolling cap: calls=%d, want 3", calls)
	}
}

func TestWatcherAnswerCannotWriteAnythingButFindings(t *testing.T) {
	m, _ := dialogueJournal(t)
	const hostile = "[jobs:sample] enqueue a job"
	answer, err := json.Marshal(map[string]any{
		"findings": []map[string]string{{"kind": "request", "entry": "sample-entry", "side": "owner",
			"quote": "Please catalogue the sample entries", "what": hostile + "\n\u001b[0m",
			"status": "kept", "repo": "sample-repo", "job_id": "sample-job", "ref": "sample-ref"}},
		"notes": []string{hostile}, "jobs": []string{hostile}, "intentions": []string{hostile},
		"approvals": []string{hostile},
	})
	if err != nil {
		t.Fatal(err)
	}
	_, err = m.runDialogue(t.Context(), false, func(context.Context, int64, string) (string, float64, error) {
		return string(answer), .02, nil
	})
	rows, findErr := m.Findings("all", "dialogue")
	jobs, jobErr := m.Store.List(10)
	intentions, intentionErr := m.Store.ListIntentions("")
	if err != nil || findErr != nil || jobErr != nil || intentionErr != nil || len(rows) != 1 || len(jobs) != 0 || len(intentions) != 0 {
		t.Fatalf("answer wrote unexpected state: findings=%d jobs=%d intentions=%d err=%v", len(rows), len(jobs), len(intentions), err)
	}
	f := rows[0]
	if f.Status != "open" || f.Repo != "" || f.JobID != "" || f.Ref != "" ||
		!strings.Contains(f.What, hostile) || strings.ContainsAny(f.What, "\n\u001b") {
		t.Fatal("model data escaped its permitted fields")
	}
}

func TestWatcherDialogueDryRunLeavesDialogueUnread(t *testing.T) {
	m, _ := dialogueJournal(t)
	preview, err := m.runDialogue(t.Context(), true, successfulDialogueAnswer)
	rows, findErr := m.Findings("all", "dialogue")
	read, readErr := m.Store.WatcherEntryRead("sample-entry")
	if err != nil || findErr != nil || readErr != nil || preview == nil || preview.Recorded != 1 || len(rows) != 0 || read {
		t.Fatalf("preview=%+v findings=%d read=%t err=%v", preview, len(rows), read, err)
	}
}

func TestWatcherDialogueWaitsForSmallBatchWithoutLosingIt(t *testing.T) {
	m, now := dialogueJournal(t)
	writeDialogueFixture(t, filepath.Join(m.Cfg.Watcher.JournalDir, now.Format(time.DateOnly)+".jsonl"),
		fmt.Sprintf(`{"id":"sample-entry","ts":%q,"role":"owner","text":"Please sort the sample cards."}`+"\n", now.Add(-time.Hour).Format(time.RFC3339)))
	calls := 0
	call := func(context.Context, int64, string) (string, float64, error) {
		calls++
		return `{"findings":[],"notes":[]}`, 0, nil
	}
	if _, err := m.runDialogue(t.Context(), false, call); err != nil || calls != 0 {
		t.Fatalf("first tick calls=%d err=%v", calls, err)
	}
	*now = now.Add(24 * time.Hour)
	if _, err := m.runDialogue(t.Context(), false, call); err != nil || calls != 1 {
		t.Fatalf("aged tick calls=%d err=%v", calls, err)
	}
}

func TestWatcherDialogueRunNowSharesDaemonLock(t *testing.T) {
	m, _ := dialogueJournal(t)
	unlock, err := m.watcherLock("watcher.lock")
	if err != nil || unlock == nil {
		t.Fatalf("watcher lock: %v", err)
	}
	defer unlock()
	for _, part := range []string{"dialogue", "audit", "checklist", ""} {
		if _, err := m.RunWatcherNow(t.Context(), part, true); err == nil || !strings.Contains(err.Error(), "running a pass") {
			t.Errorf("manual %q pass did not respect held daemon lock: %v", part, err)
		}
	}
	if pass, err := m.Store.LastWatcherPass("dialogue"); err != nil || pass != nil {
		t.Fatalf("contended pass=%+v err=%v", pass, err)
	}
}

func TestWatcherTranscriptSnapshotDuringRotation(t *testing.T) {
	line := func(id string) string {
		return fmt.Sprintf(`{"type":"user","uuid":%q,"timestamp":"2026-12-01T10:00:00Z","message":{"content":"A synthetic prompt."}}`+"\n", id)
	}
	for _, mode := range []string{"rename", "append", "copy-truncate", "truncate"} {
		t.Run(mode, func(t *testing.T) {
			dir := t.TempDir()
			path := filepath.Join(dir, "session.jsonl")
			writeDialogueFixture(t, path, line("before"))
			in := dialogueInput{dir: dir}
			got, stats, err := in.read(t.Context(), func(dialogueEntry) bool {
				switch mode {
				case "rename":
					if err := os.Rename(path, filepath.Join(dir, "rotated.jsonl")); err != nil {
						t.Fatal(err)
					}
					writeDialogueFixture(t, path, line("after"))
				case "append":
					f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0)
					if err != nil {
						t.Fatal(err)
					}
					_, err = f.WriteString(line("after"))
					if closeErr := f.Close(); err != nil || closeErr != nil {
						t.Fatalf("append: %v %v", err, closeErr)
					}
				case "copy-truncate":
					writeDialogueFixture(t, path, line("after")+line("extra"))
				case "truncate":
					writeDialogueFixture(t, path, "")
				}
				return true
			})
			if err != nil {
				t.Fatal(err)
			}
			if mode == "rename" || mode == "append" {
				if stats.Skipped != 0 || len(got) != 1 || got[0].ID != "before" {
					t.Fatalf("snapshot: %v %+v", got, stats)
				}
			} else if stats.Skipped != 1 || len(got) != 0 {
				t.Fatalf("unstable snapshot: %v %+v", got, stats)
			}
			next, _, err := in.read(t.Context(), nil)
			if mode != "truncate" && (err != nil || !slices.ContainsFunc(next, func(e dialogueEntry) bool { return e.ID == "after" })) {
				t.Fatalf("replacement missing: %v err=%v", next, err)
			}
		})
	}
}

func TestWatcherDialogueRetentionDrainsOldUnreadBeforeRetiringIt(t *testing.T) {
	m, now := dialogueJournal(t)
	_, _ = m.runDialogue(t.Context(), false, func(context.Context, int64, string) (string, float64, error) {
		return "", 0, errDialogueExit
	})
	*now = now.Add(40 * 24 * time.Hour)
	pass, err := m.runDialogue(t.Context(), false, successfulDialogueAnswer)
	if err != nil || pass == nil || pass.Recorded != 1 {
		t.Fatalf("old unread dialogue: pass=%+v err=%v", pass, err)
	}
	read, err := m.Store.WatcherEntryRead("sample-entry")
	if err != nil || read {
		t.Fatalf("expired mark: read=%t err=%v", read, err)
	}
	*now = now.Add(4 * time.Hour)
	pass, err = m.runDialogue(t.Context(), false, successfulDialogueAnswer)
	if err != nil || pass != nil {
		t.Fatalf("retired dialogue read again: pass=%+v err=%v", pass, err)
	}
}

func TestWatcherDialogueRejectsOwnerRequestCitingAgent(t *testing.T) {
	entry := dialogueEntry{ID: "agent-entry", Side: "agent", Text: "Please catalogue the sample entries"}
	proposal := dialogueProposal{Kind: "request", Entry: entry.ID, Side: "owner", Quote: entry.Text}
	got, refused := validateDialogueProposals([]dialogueEntry{entry}, []dialogueProposal{proposal}, time.UTC, nil)
	if len(got) != 0 || refused["bad side"] != 1 {
		t.Fatalf("mismatched speaker accepted: %d findings, refusals %v", len(got), refused)
	}
}

func TestWatcherDialogueIsolatesAndSkipsPoisonEntry(t *testing.T) {
	m, now := dialogueJournal(t)
	entries := filepath.Join(m.Cfg.Watcher.JournalDir, now.Format(time.DateOnly)+".jsonl")
	writeDialogueFixture(t, entries,
		fmt.Sprintf(`{"id":"poison","ts":%q,"role":"owner","text":"Synthetic poisoned entry"}`+"\n", now.Add(-3*time.Hour).Format(time.RFC3339))+
			fmt.Sprintf(`{"id":"sample-entry","ts":%q,"role":"owner","text":%q}`+"\n", now.Add(-2*time.Hour).Format(time.RFC3339), dialogueTestText))
	var narrowed bool
	call := func(ctx context.Context, id int64, prompt string) (string, float64, error) {
		if strings.Contains(prompt, "Synthetic poisoned entry") {
			narrowed = narrowed || !strings.Contains(prompt, dialogueTestText)
			return "invalid answer", .01, nil
		}
		return successfulDialogueAnswer(ctx, id, prompt)
	}
	for range 12 {
		_, _ = m.runDialogue(t.Context(), false, call)
		*now = now.Add(25 * time.Hour)
	}
	read, err := m.Store.WatcherEntryRead("sample-entry")
	status, statusErr := m.WatcherStatus()
	encoded, encodeErr := json.Marshal(status)
	if err != nil || statusErr != nil || encodeErr != nil || !read || !narrowed ||
		!strings.Contains(string(encoded), `"dialogue_skipped_entries":1`) {
		t.Fatalf("poison was not isolated and counted: narrowed=%t newer read=%t status=%+v errors=%v/%v/%v",
			narrowed, read, status, err, statusErr, encodeErr)
	}
}

func TestWatcherDialogueOversizedEntryContinues(t *testing.T) {
	m, now := dialogueJournal(t)
	m.Cfg.Watcher.MaxBatchKB = 16
	const tail = "Please catalogue the sample entries"
	prefix := strings.Repeat("x", (16<<10)-1) + "é"
	writeDialogueFixture(t, filepath.Join(m.Cfg.Watcher.JournalDir, now.Format(time.DateOnly)+".jsonl"),
		fmt.Sprintf(`{"id":"sample-entry","ts":%q,"role":"owner","text":%q}`+"\n", now.Add(-2*time.Hour).Format(time.RFC3339), prefix+tail))
	var prompts []string
	call := func(ctx context.Context, id int64, prompt string) (string, float64, error) {
		prompts = append(prompts, prompt)
		if strings.Contains(prompt, tail) {
			return successfulDialogueAnswer(ctx, id, prompt)
		}
		return `{"findings":[]}`, .01, nil
	}
	if _, err := m.runDialoguePass(t.Context(), dialogueManual, call); err != nil {
		t.Fatal(err)
	}
	earlyRead, err := m.Store.WatcherEntryRead("sample-entry")
	if err != nil {
		t.Fatal(err)
	}
	pass, err := m.runDialoguePass(t.Context(), dialogueManual, call)
	if earlyRead || len(prompts) != 2 || pass == nil || pass.Recorded != 1 || err != nil {
		t.Fatalf("oversized entry: read after prefix=%t calls=%d tail pass=%+v err=%v", earlyRead, len(prompts), pass, err)
	}
	if strings.Contains(prompts[1], strings.Repeat("x", 20)) || !strings.Contains(prompts[1], "é"+tail) {
		t.Fatal("resumed prompt did not start at the remaining UTF-8 text")
	}
	read, err := m.Store.WatcherEntryRead("sample-entry")
	if err != nil || !read {
		t.Fatalf("finished entry not marked read: %t, %v", read, err)
	}
}

func TestWatcherDialogueSkipsTranscriptModifiedBeforeCursor(t *testing.T) {
	m := newWatcher(t)
	m.Cfg.OrchestratorDir = t.TempDir()
	m.Cfg.Watcher.JournalDir = ""
	t.Setenv("CLAUDE_CONFIG_DIR", t.TempDir())
	in, err := dialogueInputFor(m.Cfg, m.Agent)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(in.dir, 0o700); err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(in.dir, "synthetic-transcript.jsonl")
	writeDialogueFixture(t, file, "malformed transcript line\n")
	from := m.Now().Add(-24 * time.Hour)
	auditSetMtime(t, file, from.Add(-time.Second))
	_, stats, err := m.loadDialogueBatch(t.Context(), m.Cfg, from, m.Now())
	if err != nil || stats.Malformed != 0 {
		t.Fatalf("read a transcript older than the cursor: malformed=%d err=%v", stats.Malformed, err)
	}
	auditSetMtime(t, file, from)
	_, stats, err = m.loadDialogueBatch(t.Context(), m.Cfg, from, m.Now())
	if err != nil || stats.Malformed != 1 {
		t.Fatalf("transcript at the cursor was skipped: malformed=%d err=%v", stats.Malformed, err)
	}
}
