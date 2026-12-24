package jobs

import (
	"bytes"
	"encoding/json"
	"fmt"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// Issue 257: scripts/bench/realworld.py priced a model alias, and an id with a "[1m]" suffix or a
// snapshot date, at $0. It prices them as the daemon's list prices do, and a model without a price is
// named, its row's cost left unknown.
func TestBenchRealworldPricesModels(t *testing.T) {
	if _, err := exec.LookPath("python3"); err != nil {
		t.Skip("python3 not found")
	}
	projects := t.TempDir()
	// A different count of each kind of token, so that no two rates can stand in for each other.
	const inTok, outTok, readTok, write5mTok, write1hTok = 1_000_000, 2_000_000, 3_000_000, 5_000_000, 7_000_000
	subagent := func(id string, models ...string) {
		var lines strings.Builder
		for i, model := range models {
			n := 1
			if model == "<synthetic>" { // Claude Code's own messages: no tokens, nothing to price
				n = 0
			}
			fmt.Fprintf(&lines, `{"type":"assistant","timestamp":"2026-12-01T10:00:0%dZ","requestId":"r%d",`+
				`"message":{"id":"m%d","model":%q,"usage":{"input_tokens":%d,"output_tokens":%d,"cache_read_input_tokens":%d,`+
				`"cache_creation":{"ephemeral_5m_input_tokens":%d,"ephemeral_1h_input_tokens":%d}}}}`+"\n",
				i%10, i, i, model, n*inTok, n*outTok, n*readTok, n*write5mTok, n*write1hTok)
		}
		putFile(t, projects, "p/s/subagents/agent-"+id+".jsonl", lines.String())
	}
	priced := []string{"fable", "opus", "sonnet", "haiku", "claude-sonnet-5-6[1m]", "claude-haiku-4-5-20251001",
		"claude-opus-4-1-20250805", "claude-opus-5-6-20260901[1m]"}
	for name := range listPrices {
		if strings.Contains(name, "-") { // the aliases are above
			priced = append(priced, "claude-"+name)
		}
	}
	var want float64
	for _, model := range priced {
		p, ok := Config{}.PriceFor(model)
		if !ok {
			t.Fatalf("no list price for %s", model)
		}
		// The daemon has the 5-minute cache write rate only; the 1-hour one is twice the input rate.
		want += (inTok*p.Input + outTok*p.Output + readTok*p.CacheRead + write5mTok*p.CacheWrite + write1hTok*2*p.Input) / 1e6
	}
	subagent("known", append(priced, "<synthetic>")...)
	subagent("unknown", "sonnet", "claude-mystery-9", "claude-mystery-9")

	bench := filepath.Join("..", "..", "scripts", "bench")
	run := func(args ...string) (stdout, stderr []byte) {
		cmd := exec.Command("python3", append([]string{"-B"}, args...)...)
		var out, errOut bytes.Buffer
		cmd.Stdout, cmd.Stderr = &out, &errOut
		if err := cmd.Run(); err != nil {
			t.Fatalf("%v: %v\n%s", args, err, errOut.String())
		}
		return out.Bytes(), errOut.Bytes()
	}
	out, stderr := run(filepath.Join(bench, "realworld.py"), "--projects", projects, "--since", "2026-01-01")
	var got struct {
		Subagents []struct {
			USD      *float64 `json:"usd"`
			Calls    int      `json:"calls"`
			Unpriced int      `json:"unpriced_calls"`
		} `json:"subagents"`
		Unpriced map[string]int `json:"unpriced_models"`
	}
	if err := json.Unmarshal(out, &got); err != nil || len(got.Subagents) != 2 {
		t.Fatalf("output: %v\n%s", err, out)
	}
	for _, s := range got.Subagents {
		switch s.Calls {
		case len(priced) + 1:
			if s.USD == nil || math.Abs(*s.USD-want) > 1e-6 || s.Unpriced != 0 {
				t.Errorf("known models: usd %v (unpriced %d), want %v\n%s", s.USD, s.Unpriced, want, out)
			}
		case 3:
			if s.USD != nil || s.Unpriced != 2 {
				t.Errorf("unknown model: usd %v, unpriced calls %d; want null and 2\n%s", s.USD, s.Unpriced, out)
			}
		default:
			t.Errorf("unexpected row\n%s", out)
		}
	}
	if len(got.Unpriced) != 1 || got.Unpriced["claude-mystery-9"] != 2 || !bytes.Contains(stderr, []byte("claude-mystery-9")) {
		t.Errorf("unpriced models %v, stderr %q", got.Unpriced, stderr)
	}
	// The summary of that output counts the unknown cost as such, not as $0.
	report := filepath.Join(t.TempDir(), "realworld.json")
	if err := os.WriteFile(report, out, 0o600); err != nil {
		t.Fatal(err)
	}
	sum, _ := run(filepath.Join(bench, "summarize_realworld.py"), report)
	var summary struct {
		Subagents map[string]struct {
			N            int     `json:"n"`
			Sum          float64 `json:"usd_sum"`
			UnpricedRows int     `json:"usd_unpriced_n"`
		} `json:"subagents"`
	}
	if err := json.Unmarshal(sum, &summary); err != nil {
		t.Fatalf("summary: %v\n%s", err, sum)
	}
	if all := summary.Subagents["all"]; all.N != 2 || all.UnpricedRows != 1 || math.Abs(all.Sum-want) > 0.05 {
		t.Errorf("summary %+v, want n 2, one unpriced row, sum %v", all, want)
	}
}
