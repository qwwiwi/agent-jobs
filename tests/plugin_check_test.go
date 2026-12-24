package tests

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// fakePluginCheckTree is fakeCheckTree, with or without its `claude` stand-in on PATH.
func fakePluginCheckTree(t *testing.T, withClaude bool) (string, []string) {
	t.Helper()
	root, env := fakeCheckTree(t, false)
	if !withClaude {
		if err := os.Remove(filepath.Join(root, "fakebin/claude")); err != nil {
			t.Fatal(err)
		}
	}
	return root, env
}

// hidePath returns env with PATH reduced to the fake bin and the directories of the given tools, so a
// `claude` installed on the host is not found.
func hidePath(t *testing.T, root string, env []string, tools ...string) []string {
	t.Helper()
	dirs := []string{filepath.Join(root, "fakebin")}
	for _, tool := range tools {
		p, err := exec.LookPath(tool)
		if err != nil {
			t.Skip(tool, " not found")
		}
		dir := filepath.Dir(p)
		if _, err := os.Stat(filepath.Join(dir, "claude")); err == nil {
			t.Skipf("claude sits next to %s in %s: cannot hide it", tool, dir)
		}
		dirs = append(dirs, dir)
	}
	out := append([]string{}, env...)
	return append(out, "PATH="+strings.Join(dirs, string(os.PathListSeparator)))
}

// [R02] scripts/check.sh checks the plugin: always the manifest check that needs no network, and
// `claude plugin validate` when the claude CLI is installed. Either one failing fails the check.
func TestCheckScriptValidatesPlugin(t *testing.T) {
	const manifests = "go run ./cmd/plugincheck"
	t.Run("with the claude CLI: both run", func(t *testing.T) {
		root, env := fakePluginCheckTree(t, true)
		out, code, log := runFakeCheck(t, root, env)
		if code != 0 {
			t.Fatalf("exit %d:\n%s", code, out)
		}
		for _, want := range []string{manifests, "claude plugin validate ."} {
			if !strings.Contains(log, want) {
				t.Errorf("check.sh did not run %q; calls:\n%s", want, log)
			}
		}
	})
	t.Run("claude plugin validate fails: the check fails", func(t *testing.T) {
		root, env := fakePluginCheckTree(t, true)
		out, code, _ := runFakeCheck(t, root, env, "FAKE_CLAUDE_EXIT=1")
		if code == 0 || strings.Contains(out, "check.sh: OK") {
			t.Fatalf("exit %d with a failing claude plugin validate:\n%s", code, out)
		}
	})
	t.Run("the manifest check fails: the check fails", func(t *testing.T) {
		root, env := fakePluginCheckTree(t, true)
		out, code, _ := runFakeCheck(t, root, env, "FAKE_GO_RUN_FAIL=./cmd/plugincheck")
		if code == 0 || strings.Contains(out, "check.sh: OK") {
			t.Fatalf("exit %d with a failing manifest check:\n%s", code, out)
		}
	})
	t.Run("without the claude CLI: the manifest check still runs, the skip is said", func(t *testing.T) {
		root, env := fakePluginCheckTree(t, false)
		env = hidePath(t, root, env, "bash", "sh", "tee", "mktemp", "rm", "grep", "dirname", "awk")
		out, code, log := runFakeCheck(t, root, env)
		if code != 0 {
			t.Fatalf("exit %d:\n%s", code, out)
		}
		if !strings.Contains(log, manifests) || strings.Contains(log, "claude ") {
			t.Errorf("calls:\n%s", log)
		}
		if !strings.Contains(out, "claude CLI not found") {
			t.Errorf("the skipped validation is not said:\n%s", out)
		}
	})
}
