package jobs

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/qwwiwi/agent-jobs/internal/store"
)

// The owner's word is "<message id>: <verbatim quote>": a positive decimal message id and a quote with
// at least two letters or digits; anything else is refused.
func TestParseOwnerWord(t *testing.T) {
	for in, want := range map[string]OwnerWord{
		"85630: Нет, ты должен сам уметь снимать": {MessageID: "85630", Quote: "Нет, ты должен сам уметь снимать"},
		" 7 :  «да»  ":   {MessageID: "7", Quote: "«да»"},
		"12: see 13: ok": {MessageID: "12", Quote: "see 13: ok"},
	} {
		if got, err := ParseOwnerWord(in); err != nil || got != want {
			t.Errorf("%q: %+v %v, want %+v", in, got, err, want)
		}
	}
	for _, in := range []string{"", " ", "85630", "85630:", "85630: ", "85630: ...", "85630: «»", "85630: \"\"", "85630: a",
		": retire", "retire it", "0: retire it", "-5: retire it", "msg: retire it", "12a: retire it", "85630: line\nbreak",
		"85630: " + strings.Repeat("x", 2000), strings.Repeat("9", 30) + ": retire it"} {
		if got, err := ParseOwnerWord(in); err == nil {
			t.Errorf("%q accepted: %+v", in, got)
		}
	}
}

// A line break or any other control character anywhere in the word is refused before the word is
// trimmed: a word that ends in a newline is not "one line of the owner's message".
func TestParseOwnerWordRefusesLineBreaksBeforeTrimming(t *testing.T) {
	for _, in := range []string{"7: approve\n", "\n7: approve", "7: approve\r\n", "7: approve\r", "7\n: approve", "7:\napprove",
		"7: approve\t", "\t7: approve", "7: approve ", "7: approve ", "\u00857: approve", "7: approve\x00",
		"7: approve\v", "7: approve\f"} {
		if got, err := ParseOwnerWord(in); err == nil {
			t.Errorf("%q accepted: %+v", in, got)
		}
	}
	if got, err := ParseOwnerWord("  7 :  approve it  "); err != nil || got != (OwnerWord{MessageID: "7", Quote: "approve it"}) {
		t.Fatalf("spaces around the word: %+v %v", got, err)
	}
}

// RetireRefusal: the plain form is refused and names the owner-word form; the owner-word form passes
// only as a literal top-level command; a command that runs no retire is not its business.
func TestRetireRefusalOwnerWord(t *testing.T) {
	plain := RetireRefusal("agent-jobs gate retire --agent a /r", "a")
	if !strings.HasPrefix(plain, MergeGatePrefix) || !strings.Contains(plain, "--owner-word") {
		t.Fatalf("plain: %q", plain)
	}
	if r := RetireRefusal(`agent-jobs gate retire --agent a --owner-word "5: retire it" /r`, "a"); r != "" {
		t.Fatalf("owner word: %q", r)
	}
	if r := RetireRefusal(`agent-jobs gate retire --agent a --owner-word "5: retire it" /r `+strings.Repeat("#", 70<<10), "a"); r == "" {
		t.Fatal("a command longer than the reader's limit passed")
	}
	for _, c := range []string{"echo agent-jobs gate retire", "agent-jobs gate release-check --agent a --repo /r --sha x", "gh pr merge 5"} {
		if r := RetireRefusal(c, "a"); r != "" {
			t.Errorf("%q: %q", c, r)
		}
	}
}

// Retired on the owner's word: the gate lifts as with the owner's own retire, and the record (agent,
// message id, quote, checklist id, version and hash) shows in the merge-gate view (system_doctor,
// status) and in release_check; the owner's own retire shows as by the owner; other states carry none.
func TestMergeGateRetireOnOwnerWord(t *testing.T) {
	m, repo := mergeGateRepo(t)
	main := mainWorktree(repo)
	views, err := m.MergeGates()
	if err != nil || len(views) != 1 || views[0].State != MergeGateGated || views[0].Retirement != nil {
		t.Fatalf("gated: %+v %v", views, err)
	}
	if _, err := m.RetireGateOnOwnerWord(repo, OwnerWord{MessageID: "85630", Quote: ""}, AgentSession{}); err == nil {
		t.Fatal("an empty quote retired")
	}
	if r := gateAnswer(t, m, repo, "gh pr merge 5", ""); !strings.Contains(r, "without --match-head-commit") {
		t.Fatalf("still gated: %q", r)
	}
	last, err := m.Store.LatestApproval(main)
	if err != nil || last == nil {
		t.Fatal(err)
	}
	const quote = "Нет, ты должен сам уметь снимать"
	if got, err := m.RetireGateOnOwnerWord(repo, OwnerWord{MessageID: "85630", Quote: quote}, AgentSession{Runtime: "claude", PID: 7, Via: "process ancestry"}); err != nil || got != main {
		t.Fatalf("retire: %q %v", got, err)
	}
	if r := gateAnswer(t, m, repo, "gh pr merge 5", ""); r != "" {
		t.Fatalf("after retire: %q", r)
	}
	views, err = m.MergeGates()
	if err != nil || len(views) != 1 || views[0].State != MergeGateRetired || views[0].Retirement == nil {
		t.Fatalf("retired: %+v %v", views, err)
	}
	rt := *views[0].Retirement
	if rt.By != store.RetiredByAgent || rt.Agent != m.Agent || rt.MessageID != "85630" || rt.Quote != quote ||
		rt.Session != "claude pid 7 (process ancestry)" || rt.ChecklistID != last.ChecklistID || rt.Version != last.Version || rt.ChecklistSHA256 != last.ChecklistSHA256 || rt.At == "" {
		t.Fatalf("retirement: %+v (approval %+v)", rt, last)
	}
	text := MergeGateText(views[0])
	for _, want := range []string{"retired", "agent " + m.Agent, "owner's word", "85630", quote, "a new approval gates it again", "session claude pid 7",
		"checklist hash " + shortHash(last.ChecklistSHA256)} {
		if !strings.Contains(text, want) {
			t.Errorf("text %q lacks %q", text, want)
		}
	}
	b, err := json.Marshal(views[0])
	if err != nil || !strings.Contains(string(b), `"retirement":{`) || !strings.Contains(string(b), `"message_id":"85630"`) {
		t.Fatalf("json: %s %v", b, err)
	}
	out, err := m.ReleaseCheck(repo, gitT(t, repo, "rev-parse", "HEAD"))
	if err != nil {
		t.Fatal(err)
	}
	if out.GateRetirement == nil || out.GateRetirement.MessageID != "85630" || out.GateRetirement.Quote != quote {
		t.Fatalf("release_check: %+v", out.GateRetirement)
	}

	// The owner's own retire (a terminal): recorded as by the owner, shown as before.
	if _, err := m.RetireGate(repo); err != nil {
		t.Fatal(err)
	}
	views, err = m.MergeGates()
	if err != nil || len(views) != 1 || views[0].Retirement == nil || views[0].Retirement.By != store.RetiredByOwner {
		t.Fatalf("owner retire: %+v %v", views, err)
	}
	if text := MergeGateText(views[0]); !strings.Contains(text, "retired (by the owner, ") ||
		!strings.Contains(text, "; checklist hash "+shortHash(last.ChecklistSHA256)+"; a new approval gates it again)") {
		t.Fatalf("owner text: %q", text)
	}

	// Approved again: gated, and release_check carries no retirement.
	approveBrief(t, m, repo)
	views, err = m.MergeGates()
	if err != nil || len(views) != 1 || views[0].State != MergeGateGated || views[0].Retirement != nil {
		t.Fatalf("approved again: %+v %v", views, err)
	}
	if out, err = m.ReleaseCheck(repo, gitT(t, repo, "rev-parse", "HEAD")); err != nil || out.GateRetirement != nil {
		t.Fatalf("release_check after approval: %+v %v", out, err)
	}
}
