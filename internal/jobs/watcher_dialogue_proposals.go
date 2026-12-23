package jobs

import (
	"encoding/json"
	"errors"
	"regexp"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/qwwiwi/agent-jobs/internal/store"
)

const (
	dialogueMaxProposals = 60
	dialogueMaxFindings  = 20
	dialogueMaxOutput    = 256 << 10
)

type dialogueProposal struct {
	Kind  string `json:"kind"`
	Entry string `json:"entry"`
	Side  string `json:"side"`
	Quote string `json:"quote"`
	Who   string `json:"who"`
	To    string `json:"to"`
	What  string `json:"what"`
	Due   string `json:"due"`
	bad   bool
}

var errDialogueBadAnswer = errors.New("bad-answer")

func decodeDialogueProposals(answer string) ([]dialogueProposal, error) {
	var raw struct {
		Findings []json.RawMessage `json:"findings"`
	}
	if len(answer) > dialogueMaxOutput || json.Unmarshal([]byte(answer), &raw) != nil || raw.Findings == nil {
		return nil, errDialogueBadAnswer
	}
	out := make([]dialogueProposal, min(len(raw.Findings), dialogueMaxProposals))
	for i := range out {
		if json.Unmarshal(raw.Findings[i], &out[i]) != nil {
			out[i].bad = true
		}
	}
	return out, nil
}

func validateDialogueProposals(entries []dialogueEntry, proposals []dialogueProposal, loc *time.Location, prior []store.Finding) ([]store.Finding, map[string]int) {
	byID := make(map[string]dialogueEntry, len(entries))
	for _, e := range entries {
		byID[e.ID] = e
	}
	spans := make(map[string][]store.Finding)
	for _, f := range prior {
		spans[f.Entry] = append(spans[f.Entry], f)
	}
	normalized := make(map[string]dialogueNormalized)
	refused := make(map[string]int)
	var findings []store.Finding
	for _, p := range proposals[:min(len(proposals), dialogueMaxProposals)] {
		if len(findings) == dialogueMaxFindings {
			refused["finding cap"]++
			continue
		}
		e, ok := byID[p.Entry]
		switch {
		case p.bad:
			refused["bad proposal"]++
			continue
		case !ok:
			refused["unknown entry"]++
			continue
		case p.Kind != "request" && p.Kind != "promise" && p.Kind != "client-promise":
			refused["bad kind"]++
			continue
		case p.Side != e.Side || !dialogueKindAllowsSide(p.Kind, p.Side):
			refused["bad side"]++
			continue
		}
		quote := normalizeDialogueQuote(p.Quote, false).Text
		if n := utf8.RuneCountInString(quote); n < 12 || n > 400 || utf8.RuneCountInString(p.Quote) > 400 {
			refused["bad quote length"]++
			continue
		}
		body, ok := normalized[e.ID]
		if !ok {
			body = normalizeDialogueQuote(e.Text, true)
			normalized[e.ID] = body
		}
		at := strings.Index(body.Text, quote)
		if at < 0 {
			refused["quote not found"]++
			continue
		}
		start := body.Offsets[at]
		last := body.Offsets[at+len(quote)-1]
		_, width := utf8.DecodeRuneInString(e.Text[last:])
		end := last + width
		verified := Printable(e.Text[start:end], 0)
		if utf8.RuneCountInString(verified) > 400 {
			refused["bad quote length"]++
			continue
		}
		if dialogueOverlap(spans[e.ID], body.Text, at, at+len(quote), start+e.offset, end+e.offset) {
			refused["overlap"]++
			continue
		}
		f := store.Finding{
			Source: watcherDialogue, Word: p.Kind, Entry: e.ID, Side: e.Side, SaidAt: &e.At,
			Quote: verified, QuoteStart: start + e.offset, QuoteEnd: end + e.offset,
			Who: RedactPrintable(p.Who, 40), To: RedactPrintable(p.To, 40), What: RedactPrintable(p.What, 160),
			DueAt: dialogueDue(p, quote, e.At, loc),
		}
		findings = append(findings, f)
		spans[e.ID] = append(spans[e.ID], f)
	}
	return findings, refused
}

func dialogueKindAllowsSide(kind, side string) bool {
	return side == "owner" && (kind == "request" || kind == "client-promise") ||
		side == "agent" && (kind == "promise" || kind == "client-promise")
}

func dialogueOverlap(previous []store.Finding, body string, normalizedStart, normalizedEnd, start, end int) bool {
	for _, f := range previous {
		if f.QuoteEnd > f.QuoteStart {
			if f.QuoteStart < end && start < f.QuoteEnd {
				return true
			}
			continue
		}
		// An imported legacy finding may only have its quote. Search its possible positions
		// in the current entry and refuse a proposal for any overlapping position.
		legacy := normalizeDialogueQuote(f.Quote, false).Text
		if legacy == "" {
			continue
		}
		first := max(0, normalizedStart-len(legacy)+1)
		last := min(len(body), normalizedEnd+len(legacy)-1)
		if strings.Contains(body[first:last], legacy) {
			return true
		}
	}
	return false
}

type dialogueNormalized struct {
	Text    string
	Offsets []int
}

var dialogueTag = regexp.MustCompile(`</?[A-Za-z][A-Za-z0-9_:-]*(?:\s+(?:"[^"]*"|'[^']*'|[^"'><])*)?\s*/?>`)

// Offsets map each byte of normalized text back to the start of its original rune in the redacted
// entry. Spans use byte offsets in that entry and exclude any leading or trailing markup.
func normalizeDialogueQuote(text string, offsets bool) dialogueNormalized {
	var out dialogueNormalized
	var b strings.Builder
	tags := dialogueTag.FindAllStringIndex(text, -1)
	space := -1
	appendRune := func(r rune, pos int) {
		width, _ := b.WriteRune(r)
		if offsets {
			for range width {
				out.Offsets = append(out.Offsets, pos)
			}
		}
	}
	for i := 0; i < len(text); {
		if len(tags) > 0 && tags[0][0] == i {
			i, tags = tags[0][1], tags[1:]
			continue
		}
		r, n := utf8.DecodeRuneInString(text[i:])
		switch {
		case unicode.IsSpace(r):
			if b.Len() > 0 && space < 0 {
				space = i
			}
		case r == '*' || r == '_' || r == '`' || !unicode.IsPrint(r):
		default:
			if space >= 0 {
				appendRune(' ', space)
				space = -1
			}
			appendRune(r, i)
		}
		i += n
	}
	out.Text = b.String()
	return out
}

var dialogueClock = regexp.MustCompile(`(?i)\b([01]?\d|2[0-3]):([0-5]\d)(?:\s*(a\.?m\.?|p\.?m\.?))?\b|\b(0?[1-9]|1[0-2])\s*(a\.?m\.?|p\.?m\.?)\b`)

func dialogueDue(p dialogueProposal, quote string, said time.Time, loc *time.Location) *time.Time {
	if p.Kind == "request" || p.Due == "" {
		return nil
	}
	due, err := time.Parse(time.RFC3339, p.Due)
	if err != nil || due.After(said.Add(30*24*time.Hour)) {
		return nil
	}
	if !due.After(said) && (p.Kind != "client-promise" || due.Before(said.Add(-7*24*time.Hour))) {
		return nil
	}
	if matches := dialogueClock.FindAllStringSubmatch(quote, 2); len(matches) == 1 {
		clock := matches[0]
		hourText, minuteText, suffix := clock[1], clock[2], clock[3]
		if hourText == "" {
			hourText, suffix = clock[4], clock[5]
		}
		hour, _ := strconv.Atoi(hourText)
		minute, _ := strconv.Atoi(minuteText)
		if suffix != "" {
			if hour < 1 || hour > 12 {
				return nil
			}
			hour %= 12
			if strings.HasPrefix(strings.ToLower(suffix), "p") {
				hour += 12
			}
		}
		if loc == nil {
			loc = time.Local
		}
		local, utc := due.In(loc), due.UTC()
		if (local.Hour() != hour || local.Minute() != minute) && (utc.Hour() != hour || utc.Minute() != minute) {
			return nil
		}
	}
	return &due
}
