package jobs

import (
	"errors"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func readFixtureFile(t *testing.T, name string) string {
	t.Helper()
	b, err := os.ReadFile("testdata/" + name)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// A real review report: every blocking ID arrives with its whole body, and nothing from the
// Non-blocking section leaks in. A fenced line that looks like a heading does not end the section.
func TestParseBlockingFindings(t *testing.T) {
	report := readFixtureFile(t, "review-blocking.md")
	got, _, err := ParseBlocking(report)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 || got[0].ID != "H1" || got[1].ID != "H2" {
		t.Fatalf("findings: %+v", got)
	}
	for _, want := range []string{"truncates `events`", "Reproduced with", "validate first, then truncate", "this fenced line is body text"} {
		if !strings.Contains(got[0].Body, want) {
			t.Errorf("H1 body lacks %q:\n%s", want, got[0].Body)
		}
	}
	for _, want := range []string{"advisory lock is taken after the read", "sub-point: the lock file", "take the lock before reading"} {
		if !strings.Contains(got[1].Body, want) {
			t.Errorf("H2 body lacks %q:\n%s", want, got[1].Body)
		}
	}
	if strings.Contains(got[1].Body, "M1") || strings.Contains(got[1].Body, "typo") {
		t.Errorf("H2 body took the Non-blocking section:\n%s", got[1].Body)
	}
	if v := ReviewVerdict(report); v != "BLOCK" {
		t.Errorf("verdict %q", v)
	}
}

// SHIP with «none»: nothing to fix, said as such.
func TestParseBlockingShipIsNothingToFix(t *testing.T) {
	report := readFixtureFile(t, "review-ship.md")
	if _, _, err := ParseBlocking(report); !errors.Is(err, ErrNothingToFix) {
		t.Fatalf("want ErrNothingToFix, got %v", err)
	}
	if v := ReviewVerdict(report); v != "SHIP" {
		t.Errorf("verdict %q", v)
	}
}

func TestParseBlockingShapes(t *testing.T) {
	wrap := func(section string) string {
		return "## Summary\nVerdict: BLOCK\n\n## Findings / Changes\n\n### Blocking\n" + section + "\n### Non-blocking\nnone\n\n## Evidence\nx\n"
	}
	ids := func(s string) string {
		got, _, err := ParseBlocking(s)
		if err != nil {
			return "error: " + err.Error()
		}
		var out []string
		for _, f := range got {
			out = append(out, f.ID)
		}
		return strings.Join(out, ",")
	}
	cases := map[string]struct{ report, want string }{
		"id first":            {wrap("- F1: first\n- F2. second\n- **C1** third\n- [M1] fourth\n"), "F1,F2,C1,M1"},
		"location then id":    {wrap("- `a.go:1` — H1: one\n- b.go:2 — H2: two\n- `c.go:3`: open H3 — three\n"), "H1,H2,H3"},
		"paragraph items":     {wrap("\na.go:1 — H1: one\nmore of one\n\nb.go:2 — H2: two\n"), "H1,H2"},
		"numbered":            {wrap("1. H1: one\n2. H2: two\n"), "H1,H2"},
		"heading in a fence":  {wrap("- H1: one\n```\n## Evidence\n```\n"), "H1"},
		"missing section":     {"## Summary\nVerdict: BLOCK\n", "error: " + ErrNoBlockingSection.Error()},
		"bullet without id":   {wrap("- `a.go:1` — H1: one\n- `b.go:2` — no id here\n"), "error:"},
		"no id at all":        {wrap("- `a.go:1` — first\n- `b.go:2` — second\n"), "error:"},
		"duplicate id":        {wrap("- H1: one\n- H1: again\n"), "error:"},
		"none with markup":    {wrap("**None.**\n"), "error: " + ErrNothingToFix.Error()},
		"empty section":       {wrap(""), "error: " + ErrNothingToFix.Error()},
		"lead-in has no id":   {wrap("The following must be fixed:\n- H1: one\n"), "error:"},
		"lowercase not an id": {wrap("- h1: one\n"), "error:"},
	}
	for name, c := range cases {
		got := ids(c.report)
		if strings.HasSuffix(c.want, "error:") {
			if !strings.HasPrefix(got, "error:") {
				t.Errorf("%s: got %q, want an error", name, got)
			}
			continue
		}
		if got != c.want {
			t.Errorf("%s: got %q, want %q", name, got, c.want)
		}
	}
	// The error for a bullet without an ID names the line, so the orchestrator can see what was lost.
	_, _, err := ParseBlocking(wrap("- `a.go:1` — H1: one\n- `b.go:2` — no id here\n"))
	if err == nil || !strings.Contains(err.Error(), "no id here") {
		t.Errorf("error does not name the line: %v", err)
	}
}

func idsOf(t *testing.T, section string) (string, error) {
	t.Helper()
	got, _, err := ParseBlocking("## Summary\nVerdict: BLOCK\n\n## Findings / Changes\n\n### Blocking\n" + section + "\n### Non-blocking\nnone\n\n## Evidence\nx\n")
	if err != nil {
		return "", err
	}
	var out []string
	for _, f := range got {
		out = append(out, f.ID)
	}
	return strings.Join(out, ","), nil
}

// H1 (#197 fix loop 1): every declared blocking ID survives, wherever it stands in its item.
func TestParseBlockingKeepsEveryDeclaredID(t *testing.T) {
	cases := map[string]struct{ section, want string }{
		"two ids in one bullet":       {"- H1: first problem; H2: second problem\n", "H1,H2"},
		"three ids with commas":       {"- H1: one, H2: two, H3: three\n", "H1,H2,H3"},
		"id on a wrapped line":        {"- H1: first problem that wraps\n  H2: second problem\n", "H1,H2"},
		"id after a wrapped location": {"- `internal/x.go:12` —\n  H2: late id\n", "H2"},
		"wrapped id at column zero":   {"- H1: first\nH2: second\n", "H1,H2"},
		"location severity then id":   {"- internal/x.go:12 — High: H2 the problem\n- internal/y.go:3 — **Critical** — H3: other\n", "H2,H3"},
		"backticked location":         {"- `internal/x.go:12` — High: H2 the problem\n", "H2"},
		"paragraph location severity": {"\ninternal/x.go:12 — High: H2 the problem\nwraps here\n\ninternal/y.go:3 — Medium: H3 other\n", "H2,H3"},
		"mention of another id":       {"- H1: breaks the contract that H2 relies on\n- H2: two\n", "H1,H2"},
		"id range is not two ids":     {"- H1: same cause as H2-H3 below\n- H2: two\n- H3: three\n", "H1,H2,H3"},
		"second id on sub-bullet":     {"- H1: first\n  - H2: nested\n", "H1,H2"},
		"same id twice in one item":   {"- H1: first; see H1: again\n", "H1"},
	}
	for name, c := range cases {
		got, err := idsOf(t, c.section)
		if err != nil {
			t.Errorf("%s: %v", name, err)
			continue
		}
		if got != c.want {
			t.Errorf("%s: got %q, want %q", name, got, c.want)
		}
	}
}

// An item whose IDs cannot be told apart is refused with the line named, not accepted as a subset.
func TestParseBlockingAmbiguousItemIsRefused(t *testing.T) {
	cases := map[string]struct{ section, line string }{
		"id in mid-sentence declaration": {"- H1 first problem and also H2: the second one\n", "H2: the second one"},
		"id with dash mid sentence":      {"- H1: a thing, so we need H3 — the other thing\n", "H3 — the other thing"},
	}
	for name, c := range cases {
		_, err := idsOf(t, c.section)
		if err == nil || !strings.Contains(err.Error(), c.line) {
			t.Errorf("%s: want an error naming %q, got %v", name, c.line, err)
		}
	}
}

// H4 (#197 fix loop 1): a finding's body is its complete detailed entry elsewhere in the report, plus the
// Blocking line. Fixture: the real layout of docs/benchmarks/2026-11-06/reports/M-154-opus-high-review.md.
func TestParseBlockingResolvesDetailedEntryM154(t *testing.T) {
	got, _, err := ParseBlocking(readFixtureFile(t, "review-m154.md"))
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 || got[0].ID != "H1" {
		t.Fatalf("findings: %+v", got)
	}
	body := got[0].Body
	for _, want := range []string{
		"internal/jobs/wrapper.go:133 — H1: Report-preservation condition remains open", // the Blocking line
		"Report detection can still lose the completed report",                          // the entry's heading
		"`isReport`, which only checks a case-sensitive",
		"Two verified consequences of this same open condition",
		"Summary-only notification also replaces the report",
		"**Minimal fix:** Select report candidates using the existing section parser",
		"**Verification:**", "**Brief coverage:**",
	} {
		if !strings.Contains(body, want) {
			t.Errorf("H1 body lacks %q:\n%s", want, body)
		}
	}
	for _, not := range []string{"Closed:", "Evidence", "git diff --check", "Non-blocking"} {
		if strings.Contains(body, not) {
			t.Errorf("H1 body took unrelated text %q:\n%s", not, body)
		}
	}
	if first, _, _ := strings.Cut(body, "\n"); !strings.HasPrefix(first, "internal/jobs/wrapper.go:133") {
		t.Errorf("the Blocking line is not first: %q", first)
	}
}

// The same, for the review report that found these defects: four detailed entries under ### Code, each
// reached from its one-line Blocking item, none leaking into its neighbour.
func TestParseBlockingResolvesDetailedEntriesChain1(t *testing.T) {
	got, _, err := ParseBlocking(readFixtureFile(t, "review-chain1.md"))
	if err != nil {
		t.Fatal(err)
	}
	var ids []string
	byID := map[string]string{}
	for _, f := range got {
		ids = append(ids, f.ID)
		byID[f.ID] = f.Body
	}
	if strings.Join(ids, ",") != "H1,H2,H3,H4" {
		t.Fatalf("ids %v", ids)
	}
	want := map[string][]string{
		"H1": {"preserve every declared blocking ID", "only H1 becomes a tracked finding", "Extract all declared IDs across the item"},
		"H2": {"make child creation/linking recoverably idempotent", "A crash after `Enqueue` succeeds", "recover existing children on retry"},
		"H3": {"qualify the published branch ref", "shares its name with an older tag", "Add collision coverage"},
		"H4": {"include complete finding bodies", "puts H1’s summary under Blocking", "test this actual report layout"},
	}
	for id, parts := range want {
		for _, p := range parts {
			if !strings.Contains(byID[id], p) {
				t.Errorf("%s body lacks %q:\n%s", id, p, byID[id])
			}
		}
	}
	if strings.Contains(byID["H1"], "A crash after `Enqueue`") || strings.Contains(byID["H2"], "shares its name with an older tag") {
		t.Error("an entry runs into the next finding")
	}
	for id, b := range byID {
		for _, not := range []string{"Item 6: partly met", "Non-blocking", "Evidence"} {
			if strings.Contains(b, not) {
				t.Errorf("%s body took unrelated text %q:\n%s", id, not, b)
			}
		}
	}
}

// A finding with no detailed entry keeps its Blocking item as the whole body (nothing is invented).
func TestParseBlockingWithoutDetailedEntry(t *testing.T) {
	got, _, err := ParseBlocking(readFixtureFile(t, "review-blocking.md"))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(got[0].Body, "H2") || strings.Contains(got[1].Body, "Reproduced with") {
		t.Errorf("bodies crossed:\n%s\n---\n%s", got[0].Body, got[1].Body)
	}
}

// H1 (#197 fix loop 2): a further ID takes the same declaration syntax as the first one, so a
// whitespace-delimited ID on a sub-bullet or wrapped line is tracked, not left as body text.
func TestParseBlockingNestedAndWrappedIDs(t *testing.T) {
	cases := map[string]struct{ section, want string }{
		"nested sub-bullet, no punctuation":   {"- H1: first\n  - H2 second\n", "H1,H2"},
		"wrapped location, no punctuation":    {"- a.go:1 — H1: first\n  b.go:2 — H2 second\n", "H1,H2"},
		"wrapped bare id, no punctuation":     {"- H1: first\n  H2 second\n", "H1,H2"},
		"after a semicolon, no punctuation":   {"- H1: first; H2 second\n", "H1,H2"},
		"numbered sub-bullet, no punctuation": {"- H1: first\n  1. H2 second\n", "H1,H2"},
	}
	for name, c := range cases {
		got, err := idsOf(t, c.section)
		if err != nil {
			t.Errorf("%s: %v", name, err)
			continue
		}
		if got != c.want {
			t.Errorf("%s: got %q, want %q", name, got, c.want)
		}
	}
	// The nested ID gets the item as its body: its own text is there.
	got, _, err := ParseBlocking("## Findings / Changes\n\n### Blocking\n- H1: first\n  - H2 second\n\n### Non-blocking\nnone\n")
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 || !strings.Contains(got[1].Body, "H2 second") {
		t.Errorf("H2 body: %+v", got)
	}
}

// An ID after a comma with nothing but a space after it reads as a mention as much as a declaration
// («same cause as M1, M2 and L3»): the item is refused with the line named, never accepted as a subset.
func TestParseBlockingCommaIDWithoutPunctuationIsRefused(t *testing.T) {
	_, err := idsOf(t, "- H1: same cause as the overflow, M2 and L3 too\n")
	if err == nil || !strings.Contains(err.Error(), "M2") {
		t.Errorf("want an error naming M2, got %v", err)
	}
}

// H4 (#197 fix loop 2): a detailed entry may put its severity before the ID («**High — H1: …**»).
// Fixture: docs/benchmarks/2026-11-06/reports/L-119-sonnet-medium-review.md, copied unchanged.
func TestParseBlockingResolvesSeverityFirstEntriesL119(t *testing.T) {
	got, _, err := ParseBlocking(readFixtureFile(t, "review-l119.md"))
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 || got[0].ID != "H1" || got[1].ID != "M1" {
		t.Fatalf("findings: %+v", got)
	}
	want := map[int][]string{
		0: {"H1: deliver the idle-slot nudge", "**High — H1: nudge never reaches the orchestrator.**",
			"only calls `m.Log.Printf`", "**Fix:** deliver through the existing notification channel"},
		1: {"M1: exclude blocked queued jobs", "**Medium — M1: blocked queue entries incorrectly consume slots.**",
			"computes zero free slots despite four available", "**Fix:** count occupied running slots"},
	}
	for i, parts := range want {
		for _, p := range parts {
			if !strings.Contains(got[i].Body, p) {
				t.Errorf("%s body lacks %q:\n%s", got[i].ID, p, got[i].Body)
			}
		}
	}
	for i, not := range map[int][]string{
		0: {"blocked queue entries", "L1:", "### Blocking", "Evidence"},
		1: {"nudge never reaches", "new HTTP field bypasses", "capField", "Evidence"},
	} {
		for _, n := range not {
			if strings.Contains(got[i].Body, n) {
				t.Errorf("%s body took unrelated text %q:\n%s", got[i].ID, n, got[i].Body)
			}
		}
	}
}

// Every review report of the benchmarks either parses with every ID of its Blocking section tracked
// and every detailed entry of a tracked ID attached, or is refused with an error: never a silent
// subset. The oracle is independent of the parser's patterns: any ID token in the Blocking section,
// and any heading or bold paragraph outside it that names the ID before its first colon.
func TestParseBlockingBenchmarkReportsDropNothing(t *testing.T) {
	files, err := filepath.Glob("../../docs/benchmarks/*/reports/*-review.md")
	if err != nil {
		t.Fatal(err)
	}
	if len(files) == 0 {
		t.Fatal("no benchmark review reports found")
	}
	parsed := 0
	for _, f := range files {
		b, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		report := string(b)
		name := filepath.Base(f)
		all := strings.Split(strings.ReplaceAll(report, "\r\n", "\n"), "\n")
		head, end, found := blockingSection(all)
		got, _, perr := ParseBlocking(report)
		switch {
		case errors.Is(perr, ErrNoBlockingSection):
			if found {
				t.Errorf("%s: ErrNoBlockingSection, but the section exists", name)
			}
			continue
		case errors.Is(perr, ErrNothingToFix):
			if ids := idToken.FindAllString(strings.Join(all[head+1:end], "\n"), -1); len(ids) > 0 {
				t.Errorf("%s: nothing to fix, but the Blocking section names %v", name, ids)
			}
			continue
		case perr != nil:
			// Refused loudly: nothing is accepted, so nothing is dropped silently.
			if !strings.Contains(perr.Error(), "Blocking item") {
				t.Errorf("%s: unexpected error %v", name, perr)
			}
			continue
		}
		parsed++
		bodies := map[string]string{}
		for _, g := range got {
			bodies[g.ID] = g.Body
		}
		for _, id := range idToken.FindAllString(strings.Join(all[head+1:end], "\n"), -1) {
			if _, ok := bodies[id]; !ok {
				t.Errorf("%s: %s is in the Blocking section but was not tracked (got %v)", name, id, slices.Collect(maps.Keys(bodies)))
			}
		}
		fenced := fencedLines(all)
		for i, line := range all {
			if (i >= head && i < end) || fenced[i] || !(strings.HasPrefix(line, "#") || strings.HasPrefix(line, "**") || strings.HasPrefix(line, "__")) {
				continue
			}
			lead, _, _ := strings.Cut(line, ":")
			for _, id := range idToken.FindAllString(lead, -1) {
				if body, ok := bodies[id]; ok && !strings.Contains(body, strings.TrimRight(line, " \t")) {
					t.Errorf("%s:%d: the detailed entry of %s is not in its body: %q", name, i+1, id, line)
				}
			}
		}
	}
	if parsed == 0 {
		t.Error("no benchmark report parsed: the check covers nothing")
	}
}

// assertNoLineLost checks that every line of an accepted section is in a body or in the unlabelled text.
func assertNoLineLost(t *testing.T, name, section string) {
	t.Helper()
	got, unlabelled, err := ParseBlocking("## Findings / Changes\n\n### Blocking\n" + section + "\n### Non-blocking\nnone\n")
	if err != nil {
		t.Errorf("%s: %v", name, err)
		return
	}
	out := unlabelled
	for _, f := range got {
		out += "\n" + f.Body
	}
	for _, line := range strings.Split(section, "\n") {
		if !strings.Contains(out, strings.TrimSpace(line)) {
			t.Errorf("%s: line %q is not in the output:\n%s", name, line, out)
		}
	}
}

// The shapes reviewers write naturally (GitHub issues 215, 218, 229, 234), and what stays refused
// next to each of them. want is the IDs, or "error: <text the error must hold>".
func TestParseBlockingLiveShapes(t *testing.T) {
	const closing = "Both findings were discoverable from the brief; no brief gap."
	cases := map[string]struct{ section, want string }{
		// 1. The ID right after file:line, with no separator between them.
		"no dash, id after location":    {"path/file.go:12 F1 — text\n", "F1"},
		"no dash, two lines":            {"path/file.go:12 F1 — text\npath/file.go:30 F2 — text\n", "F1,F2"},
		"no dash, two paragraphs":       {"path/file.go:12 F1 — text\n\npath/file.go:30 F2 — text\n", "F1,F2"},
		"bullet, id after location":     {"- `path/file.go:12` F1: text\n- `path/file.go:30` **F2**: text\n", "F1,F2"},
		"id after location, no colon":   {"- `a.go:5` F2 is the cause here\n", "error: F2 is the cause"},
		"mention after location":        {"- `a.go:5` — same cause as F2\n", "error: same cause as F2"},
		"wrapped mention":               {"- F1: same cause as\n  `b.go:9` F2.\n- F2: two\n", "F1,F2"},
		"mention after a comma":         {"- F1: as before, `b.go:9` F2.\n- F2: two\n", "F1,F2"},
		"wrapped mention, undeclared":   {"- F1: same cause as\n  `b.go:9` F2.\n", "error: names F2"},
		"comma mention, undeclared":     {"- F1: as before, `b.go:9` F2.\n", "error: names F2"},
		"sub-bullet, id after location": {"- F1: one\n  - `b.go:9` F2: two\n", "F1,F2"},
		"mention of a location and id":  {"- `a.go:5` — same cause as `b.go:9` F2: text\n", "error: F2"},
		"next line has no id":           {"a.go:1 F1 — one\nb.go:2 — two\n", "error: b.go:2"},
		"line under a bullet no id":     {"- `a.go:1` F1: one\n`b.go:2` — two\n", "error: b.go:2"},

		// 2. A parenthetical between file:line and the dash.
		"parenthetical then id":      {"- `path/file.py:2178` (reached from `:2393`) — B1. With a key or config fault the job dies.\n", "B1"},
		"parenthetical, then no id":  {"- `path/file.py:2178` (reached from `:2393`) — with a key fault the job dies.\n", "error: reached from"},
		"id only in a parenthetical": {"- `a.go:5` (same cause as F2) — text\n", "error: F2"},

		// 3. The ID inside emphasis, followed by a comma or colon and a severity.
		"emphasis, comma, severity":  {"- `backend/app/x.py:590` — **B1, High:** text\n- `backend/app/x.py:601` — **B2, medium**: text\n", "B1,B2"},
		"emphasis, colon, severity":  {"- `backend/app/x.py:590` — **B1: High.** text\n", "B1"},
		"severity closes emphasis":   {"- `backend/app/x.py:590` — **B1, Critical** text\n", "B1"},
		"comma and prose, no id":     {"- `a.go:5` — B1, highly unlikely to matter\n", "error: highly unlikely"},
		"two ids joined by a comma":  {"- **H1, M2:** text\n", "error: H1"},
		"severity-like id and an id": {"- `a.go:5` — **B1, P1:** text\n", "error: B1"},
		"comma id before a severity": {"- H1: one, H2, High: two\n", "error: H2"},
		"mention before a severity":  {"- `a.go:5` — same cause as F2, High: text\n", "error: same cause as F2"},
		"duplicate with a severity":  {"- **B1, High:** one\n- **B1, Low:** two\n", "error: appears twice"},
		"second id with a severity":  {"- H1: one; H2, High: two\n", "H1,H2"},

		// 4. A plain sentence after the last item.
		"closing sentence":                 {"- `a.go:1` — H1: one\n- `b.go:2` — H2: two\n\n" + closing + "\n", "H1,H2"},
		"closing sentence, no blank":       {"- `a.go:1` — H1: one\n" + closing + "\n", "H1"},
		"closing sentence, paragraphs":     {"a.go:1 — H1: one\n\n" + closing + "\n", "H1"},
		"two closing paragraphs":           {"- H1: one\n\n" + closing + "\n\nNothing else blocks.\n", "H1"},
		"closing sentence names ids":       {"- H1: one\n- H2: two\n\nBoth H1, H2 were discoverable from the brief.\n", "H1,H2"},
		"closing names an unknown id":      {"- H1: one\n\nThe same goes for H3 as well.\n", "error: The same goes"},
		"closing declares an id twice":     {"- H1: one\n\nH1: again.\n", "error: appears twice"},
		"closing declares mid-sentence":    {"- H1: one\n\nAlso H1: the second half.\n", "error: Also H1"},
		"closing has a location":           {"- H1: one\n\nThe lock at b.go:2 is never released.\n", "H1"},
		"closing opens with a path":        {"- H1: one\n\ncmd/x/main.go ignores the flag.\n", "H1"},
		"closing opens with severity":      {"- H1: one\n\nHigh: the lock is never released.\n", "H1"},
		"closing is bold":                  {"- H1: one\n\n**Lock never released.**\n", "H1"},
		"closing holds a list":             {"- H1: one\n\nAlso broken:\n  - the lock\n", "H1"},
		"closing opens with file:line":     {"- H1: one\n\nb.go:2 the lock is never released.\n", "error: b.go:2"},
		"file:line line without a blank":   {"- H1: one\nb.go:2 the lock is never released.\n", "error: b.go:2"},
		"sentence between items":           {"- H1: one\n\n" + closing + "\n\n- H2: two\n", "error: Both findings"},
		"bullet after the last without id": {"- H1: one\n- " + closing + "\n", "error: Both findings"},
		"only a sentence":                  {closing + "\n", "error: Both findings"},
	}
	for name, c := range cases {
		got, err := idsOf(t, c.section)
		if err == nil {
			assertNoLineLost(t, name, c.section)
		}
		if want, refused := strings.CutPrefix(c.want, "error: "); refused {
			if err == nil || !strings.Contains(err.Error(), want) {
				t.Errorf("%s: want an error holding %q, got ids %q, err %v", name, want, got, err)
			}
			continue
		}
		if err != nil {
			t.Errorf("%s: %v", name, err)
			continue
		}
		if got != c.want {
			t.Errorf("%s: got %q, want %q", name, got, c.want)
		}
	}
	// The closing sentence is returned apart from the last item: no text of the section is lost.
	got, unlabelled, err := ParseBlocking("## Findings / Changes\n\n### Blocking\n- H1: one\n- H2: two\n\n" + closing + "\n\n### Non-blocking\nnone\n")
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 || strings.Contains(got[0].Body+got[1].Body, closing) || unlabelled != closing {
		t.Errorf("closing sentence: %+v, unlabelled %q", got, unlabelled)
	}
}

// No finding of a review is lost silently (review 261224-102146-cb29, F1-F4 and notes 1, 2): each input
// is either refused with the text named, or every finding text is in the output: in the body of its
// own ID, or in the unlabelled text the fix job and the caller are shown.
func TestParseBlockingLosesNoFinding(t *testing.T) {
	section := func(s string) string {
		return "## Findings / Changes\n\n### Blocking\n" + s + "\n\n### Non-blocking\nnone\n"
	}
	// refused: inputs whose second finding has an ID the parser cannot declare.
	refused := map[string]struct{ section, names string }{
		"F1 next line, space":      {"a.go:1 F1 — one\nb.go:2 F2 the lock is never released", "b.go:2 F2"},
		"F1 next line, comma":      {"a.go:1 F1 — one\nb.go:2 F2, the lock is never released", "b.go:2 F2"},
		"F1 next line, severity":   {"a.go:1 F1 — one\nb.go:2 F2 (High) the lock is never released", "b.go:2 F2"},
		"F1 sub-bullet":            {"- a.go:1 F1: one\n  - `b.go:2` F2 two", "F2 two"},
		"F1 semicolon":             {"- a.go:1 F1: one; b.go:2 F2 - two", "F1"},
		"F2 two ids":               {"- a.go:1 F1, F2: both", "F1"},
		"F2 three ids":             {"- a.go:1 F1, F2, F3: all", "F1"},
		"F2 severity between":      {"- F1, High, F2: both", "F1"},
		"F4 two bold ids":          {"- **F1, High** and **F2, High**: both", "F2"},
		"F4 bold ids and location": {"- **F1, High** b.go:2 **F2, High** text", "F2"},
		"note 2 indented line":     {"- a.go:1 F1: one\n  b.go:2 F2 - two", "F2 - two"},
		"underscore emphasis":      {"- F1: one\n  and _F2_ too", "F2"},
		"declared prefix":          {"- S1: one\n  see also S3", "S3"},
		"one of the fixed letters": {"- F1: one\n  as in H7", "H7"},
		"exotic comma list":        {"- S1, T2: both", "S1"},
		"non-ASCII text after id":  {"- F1: one\n  see F2этот", "F2"},
		// A deeper heading is part of the Blocking section: it does not cut it short.
		"id in a deeper heading":   {"- F1: one\n\n#### F2: the lock is never released", "F2"},
		"items under a subheading": {"- F1: one\n\n#### Importer\n- F2: two", "Importer"},
	}
	for name, c := range refused {
		got, unlabelled, err := ParseBlocking(section(c.section))
		if err == nil || !strings.Contains(err.Error(), c.names) {
			t.Errorf("%s: want a refusal naming %q, got %+v, unlabelled %q, err %v", name, c.names, got, unlabelled, err)
		}
	}
	// apart: a finding with no ID after the last item (F3, note 1).
	for name, text := range map[string]string{
		"F3 Finding 2":       "Finding 2: the lock is never released.",
		"F3 F-2":             "F-2: the lock is never released.",
		"F3 Blocker 2":       "Blocker 2 — the lock is never released.",
		"F3 High severity":   "High severity: the lock is never released.",
		"F3 CRITICAL":        "CRITICAL (data loss): the lock is never released.",
		"F3 High dash":       "High - the lock is never released.",
		"F3 source file":     "main.go line 42 — ignores the flag.",
		"note 1 unlabelled":  "The importer also drops rows on retry.",
		"two paragraphs":     "The importer also drops rows on retry.\n\nAnd it never closes the file.",
		"names declared id":  "Finding 2: unlike F1, the lock is never released.",
		"ordinary S3 and P1": "The S3 upload is a P1 problem as well.",
		"table row":          "| lock.go | never released |",
		"deeper heading":     "#### The lock is never released",
	} {
		for _, item := range []string{"- F1: one", "a.go:1 F1 — one"} {
			got, unlabelled, err := ParseBlocking(section(item + "\n\n" + text))
			if err != nil || len(got) != 1 || got[0].ID != "F1" || got[0].Body != item || unlabelled != text {
				t.Errorf("%s after %q: got %+v, unlabelled %q, err %v", name, item, got, unlabelled, err)
			}
		}
	}
	// kept: every ID declared, or ordinary text that only looks like one.
	for name, c := range map[string]struct{ section, want string }{
		"real report shape":       {"- `a.go:1` F1: the first text\n- `b.go:2` F2: the second text", "F1,F2"},
		"S3 and P1 in an item":    {"- F1: the S3 upload is P1", "F1"},
		"ids in a code fence":     {"- F1: one\n```\n// the H7 and F9 fixtures\n```", "F1"},
		"identifier with an id":   {"- F1: `test_H7_case` and H7_LIMIT fail", "F1"},
		"mention declared later":  {"- F1: same cause as F2 below\n- F2: two", "F1,F2"},
		"mention in another item": {"- F1: one\n- F2: breaks F1 as well", "F1,F2"},
	} {
		got, unlabelled, err := ParseBlocking(section(c.section))
		var ids, bodies []string
		for _, f := range got {
			ids, bodies = append(ids, f.ID), append(bodies, f.Body)
		}
		if err != nil || strings.Join(ids, ",") != c.want || unlabelled != "" || strings.Join(bodies, "\n") != c.section {
			t.Errorf("%s: got %+v, unlabelled %q, err %v", name, got, unlabelled, err)
		}
	}
}

// Review da17 notes 1, 2 and 5: an undeclared ID of any letter after a file:line or in a comma list is
// refused, so is an unclosed code fence; a closed fence ends the paragraph; a «Non-blocking» heading of
// any level ends the section.
func TestParseBlockingReviewNotes(t *testing.T) {
	section := func(s string) string {
		return "## Findings / Changes\n\n### Blocking\n" + s + "\n\n### Non-blocking\nnone\n"
	}
	for name, c := range map[string]struct{ section, names string }{
		"after location, comma":       {"- a.go:1 R1, T2: both", "names R1"},
		"after location, sub-bullet":  {"- F1: one\n  - b.go:2 N2 two", "names N2"},
		"after location and dash":     {"- F1: one, see `b.go:2` — R2 too", "names R2"},
		"after location and severity": {"- F1: one, see b.go:2 — High: R2 too", "names R2"},
		"after a wrapped location":    {"- F1: one, see `b.go:2` —\n  R2; more", "names R2"},
		"after parenthetical":         {"- F1: one at `b.go:2` (from `:9`) R2", "names R2"},
		"comma list":                  {"- F1: same as T2, R3; before", "names T2"},
		"comma list with severity":    {"- F1: like R1, High, T2; before", "names R1"},
		"comma list with declared":    {"- F1: breaks F1, N4; too", "names N4"},
		"comma list with and":         {"- R1: one\n- F2: as R1, F2 and N4 do", "names N4"},
		"unclosed fence":              {"- F1: one\n```\n- b.go:2 F2 two", "code fence"},
		"unclosed fence, none":        {"none\n```\nb.go:2 F2 two", "code fence"},
		"text between fence and item": {"- F1: one\n```\ncode\n```\nFinding 2: the lock.\n- F2: two", "Finding 2"},
	} {
		got, unlabelled, err := ParseBlocking(section(c.section))
		if err == nil || !strings.Contains(err.Error(), c.names) {
			t.Errorf("%s: want a refusal naming %q, got %+v, unlabelled %q, err %v", name, c.names, got, unlabelled, err)
		}
	}
	for name, c := range map[string]struct{ section, want string }{
		"one ID before a comma":  {"- F1: the upload to S3, then a retry", "F1"},
		"ID later than location": {"- F1: at a.go:5 the S3 call fails", "F1"},
		"list in a code fence":   {"- F1: one\n```\n// a.go:1 R1\n// T2,R3;\n```", "F1"},
		"declared comma list":    {"- R1: one\n- T2: two\n- F3: breaks R1, and T2", "R1,T2,F3"},
	} {
		if got, err := idsOf(t, c.section); err != nil || got != c.want {
			t.Errorf("%s: got %q, err %v, want %q", name, got, err, c.want)
		}
	}

	const text = "The importer also drops rows."
	for _, item := range []string{"- F1: one\n```\ncode\n```", "a.go:1 F1 — one\n~~~\ncode\n~~~"} {
		got, unlabelled, err := ParseBlocking(section(item + "\n" + text))
		if err != nil || len(got) != 1 || got[0].Body != item || unlabelled != text {
			t.Errorf("after a fence, %q: got %+v, unlabelled %q, err %v", item, got, unlabelled, err)
		}
	}

	for name, report := range map[string]string{
		"deeper heading":   "## Blocking\n- F1: one\n\n### Non-blocking\n- b.go:2 N2 later\n",
		"deepest heading":  "### Blocking\n- F1: one\n###### non-blocking \n- b.go:2 later\n",
		"higher heading":   "### Blocking\n- F1: one\n## Non-blocking\n- b.go:2 later\n",
		"fenced is no end": "### Blocking\n- F1: one\n```\n#### Non-blocking\n```\n",
	} {
		got, unlabelled, err := ParseBlocking(report)
		if err != nil || len(got) != 1 || got[0].ID != "F1" || unlabelled != "" || strings.Contains(got[0].Body, "later") {
			t.Errorf("%s: got %+v, unlabelled %q, err %v", name, got, unlabelled, err)
		}
	}
}
