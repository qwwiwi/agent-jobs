package tests

import (
	"bytes"
	"os"
	"os/exec"
	"strings"
	"testing"

	"github.com/qwwiwi/agent-jobs/assets"
)

// Owner requirement 2026-11-03: the orchestrator never accepts or deploys a UI job without browser
// evidence, runs the check itself before merge or deploy, and again on the live URL after a frontend deploy.
func TestOrchestratorUIRule(t *testing.T) {
	for _, name := range []string{"prompts/orchestrator.md", "skills/agent-jobs/SKILL.md"} {
		// The prompt ships inside the binary; the skill ships as a file of the plugin.
		b, err := assets.Templates.ReadFile(name)
		if strings.HasPrefix(name, "skills/") {
			b, err = os.ReadFile(name)
		}
		if err != nil {
			t.Fatal(err)
		}
		s := string(b)
		for _, want := range []string{
			"UI job", "never accept or deploy", "`BROWSER CHECK NOT RUN`", "browser evidence",
			"ui-check.mjs", "before merge or deploy", "live URL", "after a frontend deploy",
			"`agent-jobs ui-check <base-url> <path>...", "embedded in the binary",
		} {
			if !strings.Contains(s, want) {
				t.Errorf("%s lacks %q", name, want)
			}
		}
		// #135: a job can rewrite its own job dir, so the orchestrator never runs the job-dir copy.
		for _, banned := range []string{"<job dir>/tools/ui-check.mjs", "node scripts/ui-check.mjs"} {
			if strings.Contains(s, banned) {
				t.Errorf("%s still tells the orchestrator to run %q", name, banned)
			}
		}
	}
}

// The script a job runs is the one shipped with the binary (copied to <job dir>/tools/ui-check.mjs).
func TestUICheckScriptEmbedded(t *testing.T) {
	disk, err := os.ReadFile("assets/scripts/ui-check.mjs")
	if err != nil {
		t.Fatal(err)
	}
	emb, err := assets.Templates.ReadFile("scripts/ui-check.mjs")
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(disk, emb) {
		t.Fatal("embedded scripts/ui-check.mjs differs from assets/scripts/ui-check.mjs")
	}
}

// assets/scripts/ui-check.mjs parses, and its pure logic (argument parsing, word segmentation, line grouping of
// a word's client rects, the CLS session window, the stick-out rule, the in-page probe it builds) passes
// assets/scripts/ui-check.test.mjs under node --test. Static: no browser starts here (check.sh runs without one;
// Playwright is resolved only by a real run). Skipped when node is not installed.
func TestUICheckScriptNode(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node not installed")
	}
	for _, args := range [][]string{
		{"--check", "assets/scripts/ui-check.mjs"},
		{"--test", "assets/scripts/ui-check.test.mjs"},
	} {
		cmd := exec.Command(node, args...)
		cmd.Env = append(os.Environ(), "NODE_OPTIONS=")
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("node %s: %v\n%s", strings.Join(args, " "), err, out)
		}
	}
}
