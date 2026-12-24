package pluginrelease

import (
	"bytes"
	"encoding/json"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

// plugin-fetch.sh is what /agent-jobs:setup runs before `agent-jobs setup`: it fetches the program
// through plugin-bootstrap.sh --strict when the launcher is missing. A command file gets the plugin
// root as text (${CLAUDE_PLUGIN_ROOT} in the command line it shows), never as an environment variable
// of the shell that runs it, and the data directory may not reach it at all: then the script derives
// it from where Claude Code installed the plugin.

const fetchMarketplace = "agent-jobs"

// dataIDChars is the rule of internal/jobs/doctor_pluginbin.go for the name of a plugin's data
// directory: every character of "<plugin>@<marketplace>" outside this set becomes "-".
var dataIDChars = regexp.MustCompile(`[^A-Za-z0-9_-]`)

// fetchEnv is a bootEnv whose plugin lies where Claude Code installs one:
// <config>/plugins/cache/<marketplace>/agent-jobs/<version>, listed in installed_plugins.json.
type fetchEnv struct {
	*bootEnv
	config string
}

// copyScripts puts the plugin's two scripts into the plugin directory dir.
func copyScripts(t *testing.T, dir string) {
	t.Helper()
	for _, d := range []string{"scripts", "release"} {
		if err := os.MkdirAll(filepath.Join(dir, d), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	for _, name := range []string{"plugin-bootstrap.sh", "plugin-fetch.sh"} {
		b, err := os.ReadFile(filepath.Join(repoRoot(t), "scripts", name))
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if err := os.WriteFile(filepath.Join(dir, "scripts", name), b, 0o755); err != nil {
			t.Fatal(err)
		}
	}
}

func newFetchEnv(t *testing.T, marketplace string) *fetchEnv {
	t.Helper()
	e := newBootEnv(t, "box")
	f := &fetchEnv{bootEnv: e, config: filepath.Join(e.home, ".claude")}
	e.plugin = filepath.Join(f.config, "plugins", "cache", marketplace, "agent-jobs", "1.0.0")
	e.data = filepath.Join(f.config, "plugins", "data", dataIDChars.ReplaceAllString("agent-jobs@"+marketplace, "-"))
	copyScripts(t, e.plugin)
	f.register("agent-jobs@" + marketplace)
	return f
}

// register writes installed_plugins.json with the given plugin ids, as Claude Code lays it out.
func (f *fetchEnv) register(ids ...string) {
	f.t.Helper()
	plugins := map[string]any{}
	for _, id := range ids {
		plugins[id] = []map[string]string{{"scope": "user", "installPath": f.plugin, "version": "1.0.0"}}
	}
	b, err := json.MarshalIndent(map[string]any{"version": 2, "plugins": plugins}, "", "  ")
	if err != nil {
		f.t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(f.config, "plugins", "installed_plugins.json"), b, 0o600); err != nil {
		f.t.Fatal(err)
	}
}

// fetch runs plugin-fetch.sh the way the setup command does: by its full path, with the data directory
// as the one argument (empty when Claude Code did not fill it in) and no plugin variable in the
// environment.
func (f *fetchEnv) fetch(dataArg string) (string, int) {
	f.t.Helper()
	c := exec.Command(f.shell, filepath.Join(f.plugin, "scripts", "plugin-fetch.sh"), dataArg)
	c.Env = []string{
		"PATH=" + os.Getenv("PATH"),
		"HOME=" + f.home,
		"AGENT_JOBS_RELEASE_BASE_URL=" + f.srv.URL + "/releases/download",
		"CURL_CA_BUNDLE=" + f.caFile,
	}
	out, err := c.CombinedOutput()
	code := 0
	if err != nil {
		ee, ok := err.(*exec.ExitError)
		if !ok {
			f.t.Fatalf("run plugin-fetch.sh: %v", err)
		}
		code = ee.ExitCode()
	}
	return string(out), code
}

func TestPluginFetch(t *testing.T) {
	const v1 = "v1.0.0"

	t.Run("the data directory is derived from the install path and is the one a session start uses", func(t *testing.T) {
		for _, marketplace := range []string{fetchMarketplace, "my.market_2"} {
			f := newFetchEnv(t, marketplace)
			b := f.publish(v1)
			out, code := f.fetch("")
			if code != 0 {
				t.Fatalf("%s: exit %d, output %q", marketplace, code, out)
			}
			wantOneLine(t, out, code, "installed "+v1)
			f.wantActive(v1, b) // e.data is <config>/plugins/data/<id>, the id by doctor's rule
			// The next session start runs the bootstrap with Claude Code's own CLAUDE_PLUGIN_DATA: the
			// launcher is the plugin's, nothing is downloaded again and nothing is said.
			before := f.requests()
			if out, code := f.run(); out != "" || code != 0 || f.requests() != before {
				t.Fatalf("%s: session start after the fetch: exit %d, output %q, %d new requests", marketplace, code, out, f.requests()-before)
			}
		}
	})

	t.Run("a data directory given by Claude Code wins over the derived one", func(t *testing.T) {
		f := newFetchEnv(t, fetchMarketplace)
		derived := f.data
		f.data = filepath.Join(f.root, "given data")
		b := f.publish(v1)
		out, code := f.fetch(f.data)
		wantOneLine(t, out, code, "installed "+v1)
		f.wantActive(v1, b)
		if _, err := os.Lstat(derived); err == nil {
			t.Fatalf("the derived directory %s was used as well", derived)
		}
	})

	t.Run("a launcher that works is left alone without a request", func(t *testing.T) {
		f := newFetchEnv(t, fetchMarketplace)
		f.publish(v1)
		if err := os.MkdirAll(filepath.Dir(f.launcher()), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(f.launcher(), []byte("#!/bin/sh\necho my own build\n"), 0o755); err != nil {
			t.Fatal(err)
		}
		out, code := f.fetch("")
		if out != "" || code != 0 || f.requests() != 0 {
			t.Fatalf("exit %d, output %q, %d requests", code, out, f.requests())
		}
		if got, _ := os.ReadFile(f.launcher()); string(got) != "#!/bin/sh\necho my own build\n" {
			t.Fatalf("the hand-installed launcher changed: %q", got)
		}
	})

	t.Run("a hand-made link that does not resolve is not replaced", func(t *testing.T) {
		f := newFetchEnv(t, fetchMarketplace)
		f.publish(v1)
		if err := os.MkdirAll(filepath.Dir(f.launcher()), 0o755); err != nil {
			t.Fatal(err)
		}
		own := filepath.Join(f.home, "my-build-that-moved")
		if err := os.Symlink(own, f.launcher()); err != nil {
			t.Fatal(err)
		}
		out, code := f.fetch("")
		if code != 1 || !strings.Contains(out, "left untouched") || f.requests() != 0 {
			t.Fatalf("exit %d, output %q, %d requests", code, out, f.requests())
		}
		if target, _ := os.Readlink(f.launcher()); target != own {
			t.Fatalf("the link was repointed to %q", target)
		}
	})

	t.Run("a plugin outside Claude Code's cache gets no guessed data directory", func(t *testing.T) {
		for name, breakIt := range map[string]func(f *fetchEnv){
			"a plugin directory somewhere else": func(f *fetchEnv) {
				f.plugin = filepath.Join(f.root, "checkout")
				copyScripts(t, f.plugin)
			},
			"the marketplace is not in installed_plugins.json": func(f *fetchEnv) { f.register("agent-jobs@another", "other@"+fetchMarketplace) },
			"no installed_plugins.json": func(f *fetchEnv) {
				if err := os.Remove(filepath.Join(f.config, "plugins", "installed_plugins.json")); err != nil {
					t.Fatal(err)
				}
			},
			"another plugin's directory": func(f *fetchEnv) {
				f.plugin = filepath.Join(f.config, "plugins", "cache", fetchMarketplace, "not-agent-jobs", "1.0.0")
				copyScripts(t, f.plugin)
			},
		} {
			f := newFetchEnv(t, fetchMarketplace)
			breakIt(f)
			f.publish(v1)
			out, code := f.fetch("")
			if code != 1 || strings.Count(out, "\n") != 1 || !strings.HasPrefix(out, "agent-jobs: ") || !strings.Contains(out, "start a new Claude Code session") {
				t.Fatalf("%s: exit %d, output %q", name, code, out)
			}
			if f.requests() != 0 {
				t.Fatalf("%s: %d requests were made", name, f.requests())
			}
			if _, err := os.Lstat(f.launcher()); err == nil {
				t.Fatalf("%s: a launcher was created", name)
			}
		}
	})

	t.Run("a refused download is exit 1 with the reason", func(t *testing.T) {
		f := newFetchEnv(t, fetchMarketplace)
		good := binary(v1)
		f.pin(v1, len(good), sha256Hex(good))
		f.route(v1, func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write(bytes.ToUpper(good)) })
		out, code := f.fetch("")
		if code != 1 || !strings.Contains(out, "checksum mismatch") {
			t.Fatalf("exit %d, output %q", code, out)
		}
		f.wantNothingInstalled(v1)
	})

	// The plugin was removed after `agent-jobs uninstall` (Claude Code deletes its data directory with
	// it) and is installed again: the launcher is a link into the plugin's own data directory that
	// points at nothing. Neither the setup command nor a session start is held up by it.
	t.Run("a dangling link into the plugin's own data directory does not block a new install", func(t *testing.T) {
		for _, how := range []string{"setup command", "session start"} {
			f := newFetchEnv(t, fetchMarketplace)
			b := f.publish(v1)
			if out, code := f.fetch(""); code != 0 {
				t.Fatalf("first install: exit %d, output %q", code, out)
			}
			if err := os.RemoveAll(f.data); err != nil {
				t.Fatal(err)
			}
			if _, err := os.Stat(f.launcher()); err == nil {
				t.Fatal("the launcher still resolves after the data directory was removed")
			}
			var out string
			var code int
			if how == "setup command" {
				out, code = f.fetch("")
			} else {
				out, code = f.run()
			}
			wantOneLine(t, out, code, "installed "+v1)
			f.wantActive(v1, b)
			f.wantNoLeftovers()
		}
	})

	t.Run("the script is POSIX sh for shellcheck", func(t *testing.T) {
		if _, err := exec.LookPath("shellcheck"); err != nil {
			t.Skip("shellcheck not installed")
		}
		out, err := exec.Command("shellcheck", "-s", "sh", filepath.Join(repoRoot(t), "scripts", "plugin-fetch.sh")).CombinedOutput()
		if err != nil {
			t.Fatalf("shellcheck: %v\n%s", err, out)
		}
	})
}
