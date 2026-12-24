package pluginrelease

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/pem"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"
)

// repoRoot walks up from the package directory to the directory holding go.mod.
func repoRoot(t *testing.T) string {
	t.Helper()
	dir, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	for {
		if _, err := os.Stat(filepath.Join(dir, "go.mod")); err == nil {
			return dir
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			t.Fatal("go.mod not found above the test directory")
		}
		dir = parent
	}
}

// hostPlatform is the os-arch pair the bootstrap script detects on this machine.
func hostPlatform(t *testing.T) string {
	t.Helper()
	switch runtime.GOOS + "-" + runtime.GOARCH {
	case "linux-amd64", "linux-arm64", "darwin-amd64", "darwin-arm64":
		return runtime.GOOS + "-" + runtime.GOARCH
	}
	t.Skipf("no release binary for %s/%s", runtime.GOOS, runtime.GOARCH)
	return ""
}

func sha256Hex(b []byte) string {
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

// bootEnv is one fake machine: a throwaway HOME, a plugin directory with the bootstrap script and
// its pinned checksums, a plugin data directory and a local TLS server standing in for the release
// host. Nothing reaches the real network or the real HOME.
type bootEnv struct {
	t        *testing.T
	root     string
	home     string
	data     string
	plugin   string
	platform string
	caFile   string
	srv      *httptest.Server
	shell    string
	pathDirs []string
	strict   bool

	mu     sync.Mutex
	hits   int
	routes map[string]http.HandlerFunc
}

func newBootEnv(t *testing.T, rootName string) *bootEnv {
	t.Helper()
	if _, err := exec.LookPath("curl"); err != nil {
		t.Skip("curl not installed")
	}
	e := &bootEnv{t: t, platform: hostPlatform(t), shell: "/bin/sh", routes: map[string]http.HandlerFunc{}}
	e.root = filepath.Join(t.TempDir(), rootName)
	e.home = filepath.Join(e.root, "home")
	e.data = filepath.Join(e.root, "plugin data")
	e.plugin = filepath.Join(e.root, "plugin")
	for _, d := range []string{e.home, e.data, filepath.Join(e.plugin, "scripts"), filepath.Join(e.plugin, "release")} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	script, err := os.ReadFile(filepath.Join(repoRoot(t), "scripts", "plugin-bootstrap.sh"))
	if err != nil {
		t.Fatalf("bootstrap script: %v", err)
	}
	if err := os.WriteFile(filepath.Join(e.plugin, "scripts", "plugin-bootstrap.sh"), script, 0o755); err != nil {
		t.Fatal(err)
	}
	e.srv = httptest.NewTLSServer(http.HandlerFunc(e.serve))
	t.Cleanup(e.srv.Close)
	e.caFile = filepath.Join(e.root, "ca.pem")
	ca := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: e.srv.Certificate().Raw})
	if err := os.WriteFile(e.caFile, ca, 0o644); err != nil {
		t.Fatal(err)
	}
	return e
}

func (e *bootEnv) serve(w http.ResponseWriter, r *http.Request) {
	e.mu.Lock()
	e.hits++
	h := e.routes[r.URL.Path]
	e.mu.Unlock()
	if h == nil {
		http.NotFound(w, r)
		return
	}
	h(w, r)
}

func (e *bootEnv) requests() int {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.hits
}

func (e *bootEnv) route(version string, h http.HandlerFunc) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.routes["/releases/download/"+version+"/"+e.fileName(version)] = h
}

func (e *bootEnv) fileName(version string) string {
	return "agent-jobs-" + version + "-" + e.platform
}

func (e *bootEnv) installed(version string) string {
	return filepath.Join(e.data, "bin", e.fileName(version))
}

func (e *bootEnv) launcher() string {
	return filepath.Join(e.home, ".agent-jobs", "bin", "agent-jobs")
}

// binary is the fake release file of a version: any bytes do, the bootstrap never runs it.
func binary(version string) []byte {
	return []byte("#!/bin/sh\necho agent-jobs " + version + "\n" + strings.Repeat("payload ", 512))
}

// pin writes the plugin's release/checksums.json in the layout scripts/release-build.sh produces.
func (e *bootEnv) pin(version string, size int, sum string) {
	e.t.Helper()
	e.pinRaw(version, e.platform, e.fileName(version), fmt.Sprint(size), sum)
}

func (e *bootEnv) pinRaw(version, platform, file, size, sum string) {
	e.t.Helper()
	body := fmt.Sprintf(`{
  "version": %q,
  "go": "go0.0.0",
  "files": [
    {"platform": "other-cpu", "file": "agent-jobs-%s-other-cpu", "size": 7, "sha256": "%s"},
    {"platform": %q, "file": %q, "size": %s, "sha256": %q}
  ]
}
`, version, version, strings.Repeat("0", 64), platform, file, size, sum)
	if err := os.WriteFile(filepath.Join(e.plugin, "release", "checksums.json"), []byte(body), 0o644); err != nil {
		e.t.Fatal(err)
	}
}

// publish pins a version in the plugin and serves its file from the release host.
func (e *bootEnv) publish(version string) []byte {
	e.t.Helper()
	b := binary(version)
	e.pin(version, len(b), sha256Hex(b))
	e.route(version, func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write(b) })
	return b
}

func (e *bootEnv) cmd() *exec.Cmd {
	args := []string{filepath.Join(e.plugin, "scripts", "plugin-bootstrap.sh")}
	if e.strict {
		args = append(args, "--strict")
	}
	c := exec.Command(e.shell, args...)
	path := strings.Join(append(append([]string{}, e.pathDirs...), os.Getenv("PATH")), string(os.PathListSeparator))
	c.Env = []string{
		"PATH=" + path,
		"HOME=" + e.home,
		"CLAUDE_PLUGIN_ROOT=" + e.plugin,
		"CLAUDE_PLUGIN_DATA=" + e.data,
		"AGENT_JOBS_RELEASE_BASE_URL=" + e.srv.URL + "/releases/download",
		"CURL_CA_BUNDLE=" + e.caFile,
	}
	return c
}

func (e *bootEnv) run() (string, int) {
	e.t.Helper()
	out, err := e.cmd().CombinedOutput()
	code := 0
	if err != nil {
		ee, ok := err.(*exec.ExitError)
		if !ok {
			e.t.Fatalf("run bootstrap: %v", err)
		}
		code = ee.ExitCode()
	}
	return string(out), code
}

// setEnv replaces one variable in the environment of a prepared bootstrap command.
func setEnv(c *exec.Cmd, key, value string) {
	for i, kv := range c.Env {
		if strings.HasPrefix(kv, key+"=") {
			c.Env[i] = key + "=" + value
			return
		}
	}
	c.Env = append(c.Env, key+"="+value)
}

// otherPlugin is a second installed copy of the plugin that pins another version (two Claude Code
// sessions on different plugin versions share HOME and the plugin data directory). The returned
// command runs that copy's bootstrap.
func (e *bootEnv) otherPlugin(name, version string, b []byte) *exec.Cmd {
	e.t.Helper()
	first := e.plugin
	dir := filepath.Join(e.root, name)
	for _, d := range []string{filepath.Join(dir, "scripts"), filepath.Join(dir, "release")} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			e.t.Fatal(err)
		}
	}
	script, err := os.ReadFile(filepath.Join(first, "scripts", "plugin-bootstrap.sh"))
	if err != nil {
		e.t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "scripts", "plugin-bootstrap.sh"), script, 0o755); err != nil {
		e.t.Fatal(err)
	}
	e.plugin = dir
	e.pin(version, len(b), sha256Hex(b))
	c := e.cmd()
	e.plugin = first
	return c
}

// stamp is the file a failed download leaves so that the next sessions do not try again at once.
func (e *bootEnv) stamp() string {
	return filepath.Join(e.data, "bin", ".download-failed")
}

// setStamp leaves the stamp of a failed download as if it was written age ago (negative: ahead).
func (e *bootEnv) setStamp(age time.Duration) {
	e.t.Helper()
	if err := os.MkdirAll(filepath.Dir(e.stamp()), 0o755); err != nil {
		e.t.Fatal(err)
	}
	if err := os.WriteFile(e.stamp(), nil, 0o644); err != nil {
		e.t.Fatal(err)
	}
	when := time.Now().Add(-age)
	if err := os.Chtimes(e.stamp(), when, when); err != nil {
		e.t.Fatal(err)
	}
}

// fakeCurl puts a curl first in PATH that appends its arguments as one line to the returned file
// and fails the way a timed-out transfer does (exit 28), without touching the network.
func (e *bootEnv) fakeCurl() string {
	e.t.Helper()
	dir := filepath.Join(e.root, "fakecurl")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		e.t.Fatal(err)
	}
	calls := filepath.Join(dir, "calls")
	body := "#!/bin/sh\nprintf '%s\\n' \"$*\" >>'" + calls + "'\nexit 28\n"
	if err := os.WriteFile(filepath.Join(dir, "curl"), []byte(body), 0o755); err != nil {
		e.t.Fatal(err)
	}
	e.pathDirs = []string{dir}
	return calls
}

// lines returns the lines of a file; a missing file has none.
func lines(t *testing.T, path string) []string {
	t.Helper()
	b, err := os.ReadFile(path)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		t.Fatal(err)
	}
	return strings.Split(strings.TrimSuffix(string(b), "\n"), "\n")
}

// mustInstall runs the bootstrap and requires the version to be active afterwards.
func (e *bootEnv) mustInstall(version string, want []byte) string {
	e.t.Helper()
	out, code := e.run()
	if code != 0 {
		e.t.Fatalf("exit %d, output %q", code, out)
	}
	e.wantActive(version, want)
	return out
}

func (e *bootEnv) wantActive(version string, want []byte) {
	e.t.Helper()
	path := e.installed(version)
	got, err := os.ReadFile(path)
	if err != nil {
		e.t.Fatalf("installed binary: %v", err)
	}
	if !bytes.Equal(got, want) {
		e.t.Fatalf("installed binary differs from the release file (%d vs %d bytes)", len(got), len(want))
	}
	st, err := os.Stat(path)
	if err != nil {
		e.t.Fatal(err)
	}
	if st.Mode().Perm()&0o111 == 0 {
		e.t.Fatalf("installed binary is not executable: %v", st.Mode())
	}
	target, err := os.Readlink(e.launcher())
	if err != nil {
		e.t.Fatalf("launcher is not a link: %v", err)
	}
	if target != path {
		e.t.Fatalf("launcher points at %q, want %q", target, path)
	}
}

// wantOneLine requires exactly one output line that mentions every given fragment, and exit 0:
// a failed bootstrap never breaks the session.
func wantOneLine(t *testing.T, out string, code int, fragments ...string) {
	t.Helper()
	if code != 0 {
		t.Fatalf("exit %d, want 0 (fail open); output %q", code, out)
	}
	if strings.Count(out, "\n") != 1 || !strings.HasSuffix(out, "\n") || !strings.HasPrefix(out, "agent-jobs: ") {
		t.Fatalf("want exactly one line starting with %q, got %q", "agent-jobs: ", out)
	}
	for _, f := range fragments {
		if !strings.Contains(out, f) {
			t.Fatalf("output %q does not mention %q", out, f)
		}
	}
}

// wantNothingInstalled requires that no file of the version exists, no executable was left behind
// and no temporary download survives.
func (e *bootEnv) wantNothingInstalled(version string) {
	e.t.Helper()
	if _, err := os.Lstat(e.installed(version)); err == nil {
		e.t.Fatalf("%s was installed", e.installed(version))
	}
	e.wantNoLeftovers()
}

func (e *bootEnv) wantNoLeftovers() {
	e.t.Helper()
	for _, dir := range []string{filepath.Join(e.data, "bin"), filepath.Dir(e.launcher())} {
		entries, err := os.ReadDir(dir)
		if err != nil {
			continue
		}
		for _, en := range entries {
			if strings.HasPrefix(en.Name(), ".") && en.Name() != filepath.Base(e.stamp()) {
				e.t.Fatalf("temporary file left behind: %s", filepath.Join(dir, en.Name()))
			}
		}
	}
}

func TestPluginBootstrap(t *testing.T) {
	const v1, v2, v3 = "v1.0.0", "v1.1.0", "v1.2.0"

	t.Run("[R03] good download installs the verified binary and the launcher", func(t *testing.T) {
		for _, shell := range []string{"/bin/sh", "bash"} {
			if _, err := exec.LookPath(shell); err != nil {
				continue
			}
			e := newBootEnv(t, "box")
			e.shell = shell
			b := e.publish(v1)
			out := e.mustInstall(v1, b)
			wantOneLine(t, out, 0, "installed "+v1, e.platform)
			e.wantNoLeftovers()
		}
	})

	t.Run("[R03] an installed version needs no network and prints nothing", func(t *testing.T) {
		e := newBootEnv(t, "box")
		b := e.publish(v1)
		e.mustInstall(v1, b)
		before := e.requests()
		e.srv.Close()
		out := e.mustInstall(v1, b)
		if out != "" || e.requests() != before {
			t.Fatalf("second run: output %q, %d new requests", out, e.requests()-before)
		}
		// The cost every later session start pays. The bound is loose for a loaded machine; the
		// log line carries the measured value.
		const runs = 50
		start := time.Now()
		for i := 0; i < runs; i++ {
			if err := e.cmd().Run(); err != nil {
				t.Fatal(err)
			}
		}
		per := time.Since(start) / runs
		t.Logf("already installed: %s per run", per)
		if per > 100*time.Millisecond {
			t.Fatalf("already installed costs %s per run", per)
		}
	})

	t.Run("[R03] wrong hash refuses and keeps the previous version", func(t *testing.T) {
		e := newBootEnv(t, "box")
		old := e.publish(v1)
		e.mustInstall(v1, old)
		good := binary(v2)
		evil := bytes.ToUpper(good) // same size, other bytes
		e.pin(v2, len(good), sha256Hex(good))
		e.route(v2, func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write(evil) })
		out, code := e.run()
		wantOneLine(t, out, code, "checksum mismatch", "keeping "+e.fileName(v1))
		e.wantNothingInstalled(v2)
		e.wantActive(v1, old)
	})

	t.Run("[R03] wrong hash on a first install leaves nothing behind", func(t *testing.T) {
		e := newBootEnv(t, "box")
		good := binary(v1)
		e.pin(v1, len(good), sha256Hex(good))
		e.route(v1, func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write(bytes.ToUpper(good)) })
		out, code := e.run()
		wantOneLine(t, out, code, "checksum mismatch", "nothing installed")
		e.wantNothingInstalled(v1)
		if _, err := os.Lstat(e.launcher()); err == nil {
			t.Fatal("launcher created for an unverified binary")
		}
	})

	t.Run("[R03] truncated file is refused", func(t *testing.T) {
		e := newBootEnv(t, "box")
		good := binary(v1)
		e.pin(v1, len(good), sha256Hex(good))
		// A complete, well-formed response that is simply shorter than the pinned size.
		e.route(v1, func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write(good[:len(good)/2]) })
		out, code := e.run()
		wantOneLine(t, out, code, "size mismatch")
		e.wantNothingInstalled(v1)
	})

	t.Run("[R03] connection cut mid-download is refused", func(t *testing.T) {
		e := newBootEnv(t, "box")
		good := binary(v1)
		e.pin(v1, len(good), sha256Hex(good))
		e.route(v1, func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Length", fmt.Sprint(len(good)))
			_, _ = w.Write(good[:len(good)/2])
			if f, ok := w.(http.Flusher); ok {
				f.Flush()
			}
			panic(http.ErrAbortHandler)
		})
		out, code := e.run()
		wantOneLine(t, out, code, "download", "failed")
		e.wantNothingInstalled(v1)
	})

	t.Run("[R03] size mismatch with a matching hash is refused", func(t *testing.T) {
		e := newBootEnv(t, "box")
		good := binary(v1)
		e.pin(v1, len(good)+1, sha256Hex(good))
		e.route(v1, func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write(good) })
		out, code := e.run()
		wantOneLine(t, out, code, "size mismatch")
		e.wantNothingInstalled(v1)
	})

	t.Run("[R03] a file larger than the pinned size is refused", func(t *testing.T) {
		e := newBootEnv(t, "box")
		good := binary(v1)
		e.pin(v1, len(good), sha256Hex(good))
		e.route(v1, func(w http.ResponseWriter, _ *http.Request) {
			_, _ = w.Write(append(append([]byte{}, good...), good...))
		})
		out, code := e.run()
		if !strings.Contains(out, "size mismatch") && !strings.Contains(out, "failed") {
			t.Fatalf("output %q", out)
		}
		wantOneLine(t, out, code)
		e.wantNothingInstalled(v1)
	})

	t.Run("[R03] redirect to another https host is followed and still verified", func(t *testing.T) {
		e := newBootEnv(t, "box")
		good := binary(v1)
		e.pin(v1, len(good), sha256Hex(good))
		var served []byte
		other := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write(served) }))
		defer other.Close()
		e.route(v1, func(w http.ResponseWriter, r *http.Request) {
			http.Redirect(w, r, other.URL+"/asset", http.StatusFound)
		})

		// The release host of GitHub redirects to a storage host: the hash decides, not the host.
		served = bytes.ToUpper(good)
		out, code := e.run()
		wantOneLine(t, out, code, "checksum mismatch")
		e.wantNothingInstalled(v1)

		// The refused download started the retry pause; this test is about the redirect.
		if err := os.Remove(e.stamp()); err != nil {
			t.Fatal(err)
		}
		served = good
		e.mustInstall(v1, good)
	})

	t.Run("[R03] redirect to plain http is refused without a request", func(t *testing.T) {
		e := newBootEnv(t, "box")
		good := binary(v1)
		e.pin(v1, len(good), sha256Hex(good))
		var plainHits int
		var mu sync.Mutex
		plain := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			mu.Lock()
			plainHits++
			mu.Unlock()
			_, _ = w.Write(good)
		}))
		defer plain.Close()
		e.route(v1, func(w http.ResponseWriter, r *http.Request) {
			http.Redirect(w, r, plain.URL+"/asset", http.StatusFound)
		})
		out, code := e.run()
		wantOneLine(t, out, code, "download", "failed")
		e.wantNothingInstalled(v1)
		mu.Lock()
		defer mu.Unlock()
		if plainHits != 0 {
			t.Fatalf("the plain http host got %d requests", plainHits)
		}
	})

	t.Run("[R03] a release URL that is not https is refused", func(t *testing.T) {
		e := newBootEnv(t, "box")
		good := e.publish(v1)
		plain := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write(good) }))
		defer plain.Close()
		c := e.cmd()
		for i, kv := range c.Env {
			if strings.HasPrefix(kv, "AGENT_JOBS_RELEASE_BASE_URL=") {
				c.Env[i] = "AGENT_JOBS_RELEASE_BASE_URL=" + plain.URL
			}
		}
		out, err := c.CombinedOutput()
		if err != nil {
			t.Fatalf("%v: %s", err, out)
		}
		wantOneLine(t, string(out), 0, "https")
		e.wantNothingInstalled(v1)
	})

	t.Run("[R03] unsupported platform says so", func(t *testing.T) {
		e := newBootEnv(t, "box")
		e.publish(v1)
		fake := filepath.Join(e.root, "fakebin")
		if err := os.MkdirAll(fake, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(fake, "uname"), []byte("#!/bin/sh\necho 'SunOS sun4u'\n"), 0o755); err != nil {
			t.Fatal(err)
		}
		e.pathDirs = []string{fake}
		before := e.requests()
		out, code := e.run()
		wantOneLine(t, out, code, "unsupported platform", "SunOS sun4u")
		e.wantNothingInstalled(v1)
		if e.requests() != before {
			t.Fatal("a request was made for an unsupported platform")
		}
	})

	t.Run("[R03] a platform missing from the checksums says so", func(t *testing.T) {
		e := newBootEnv(t, "box")
		b := binary(v1)
		e.pinRaw(v1, "plan9-mips", "agent-jobs-"+v1+"-plan9-mips", fmt.Sprint(len(b)), sha256Hex(b))
		out, code := e.run()
		wantOneLine(t, out, code, "no", e.platform)
		e.wantNothingInstalled(v1)
	})

	t.Run("[R03] malformed checksums are refused before any request", func(t *testing.T) {
		b := binary(v1)
		sum := sha256Hex(b)
		cases := map[string][5]string{
			"file name with a path":    {v1, "", "../../../home/.profile", fmt.Sprint(len(b)), sum},
			"file name of another":     {v1, "", "agent-jobs-v9.9.9-linux-amd64", fmt.Sprint(len(b)), sum},
			"short hash":               {v1, "", "", fmt.Sprint(len(b)), sum[:40]},
			"hash with other letters":  {v1, "", "", fmt.Sprint(len(b)), strings.Repeat("z", 64)},
			"size not a number":        {v1, "", "", "\"big\"", sum},
			"version with a path":      {"../v1", "", "", fmt.Sprint(len(b)), sum},
			"version with shell chars": {"v1;$(id)", "", "", fmt.Sprint(len(b)), sum},
		}
		for name, c := range cases {
			e := newBootEnv(t, "box")
			platform, file := c[1], c[2]
			if platform == "" {
				platform = e.platform
			}
			if file == "" {
				file = "agent-jobs-" + c[0] + "-" + e.platform
			}
			e.pinRaw(c[0], platform, file, c[3], c[4])
			out, code := e.run()
			if code != 0 || strings.Count(out, "\n") != 1 || !strings.Contains(out, "checksums.json") {
				t.Fatalf("%s: exit %d, output %q", name, code, out)
			}
			if e.requests() != 0 {
				t.Fatalf("%s: %d requests made", name, e.requests())
			}
			if entries, _ := os.ReadDir(filepath.Join(e.data, "bin")); len(entries) != 0 {
				t.Fatalf("%s: files written: %v", name, entries)
			}
		}
	})

	t.Run("[R03] no checksums file in the plugin says so", func(t *testing.T) {
		e := newBootEnv(t, "box")
		out, code := e.run()
		wantOneLine(t, out, code, "checksums.json")
	})

	t.Run("[R03] two parallel runs both end with a correct install", func(t *testing.T) {
		e := newBootEnv(t, "box")
		b := binary(v1)
		e.pin(v1, len(b), sha256Hex(b))
		e.route(v1, func(w http.ResponseWriter, _ *http.Request) {
			// Slow, in two parts, so the runs overlap inside the download.
			_, _ = w.Write(b[:len(b)/2])
			if f, ok := w.(http.Flusher); ok {
				f.Flush()
			}
			time.Sleep(300 * time.Millisecond)
			_, _ = w.Write(b[len(b)/2:])
		})
		const runs = 4
		outs := make([]string, runs)
		codes := make([]error, runs)
		var wg sync.WaitGroup
		for i := 0; i < runs; i++ {
			wg.Add(1)
			go func(i int) {
				defer wg.Done()
				out, err := e.cmd().CombinedOutput()
				outs[i], codes[i] = string(out), err
			}(i)
		}
		wg.Wait()
		for i := range outs {
			if codes[i] != nil || !strings.Contains(outs[i], "installed "+v1) {
				t.Fatalf("run %d: %v, output %q", i, codes[i], outs[i])
			}
		}
		e.wantActive(v1, b)
		e.wantNoLeftovers()
	})

	t.Run("[R03] upgrade switches the launcher, rollback needs no network", func(t *testing.T) {
		e := newBootEnv(t, "box")
		b1 := e.publish(v1)
		e.mustInstall(v1, b1)
		b2 := e.publish(v2)
		out := e.mustInstall(v2, b2)
		wantOneLine(t, out, 0, "installed "+v2, "was "+e.fileName(v1))
		if _, err := os.Stat(e.installed(v1)); err != nil {
			t.Fatalf("previous version removed by the upgrade: %v", err)
		}

		// Rollback: the plugin pins the previous version again and the release host is gone.
		e.pin(v1, len(b1), sha256Hex(b1))
		before := e.requests()
		e.srv.Close()
		out = e.mustInstall(v1, b1)
		wantOneLine(t, out, 0, "switched to "+v1, "was "+e.fileName(v2))
		if e.requests() != before {
			t.Fatal("rollback made a request")
		}
		if _, err := os.Stat(e.installed(v2)); err != nil {
			t.Fatalf("the newer version was removed by the rollback: %v", err)
		}
	})

	t.Run("[R03] every older version is still on disk after two upgrades", func(t *testing.T) {
		// A daemon keeps running the versioned file it was started from, and running jobs call it
		// by that path: the bootstrap cannot know that, so it never deletes a version.
		e := newBootEnv(t, "box")
		b1 := e.publish(v1)
		e.mustInstall(v1, b1)
		b2 := e.publish(v2)
		e.mustInstall(v2, b2)
		b3 := e.publish(v3)
		e.mustInstall(v3, b3)
		for v, want := range map[string][]byte{v1: b1, v2: b2} {
			got, err := os.ReadFile(e.installed(v))
			if err != nil {
				t.Fatalf("%s was removed by a later upgrade: %v", v, err)
			}
			if !bytes.Equal(got, want) {
				t.Fatalf("%s changed on disk", v)
			}
		}
	})

	t.Run("[R03] two versions starting in parallel leave a launcher that resolves", func(t *testing.T) {
		// The window is short (both runs must finish their install within the same few
		// milliseconds), so the scenario is repeated on fresh machines.
		const rounds = 12
		for round := 0; round < rounds; round++ {
			e := newBootEnv(t, "box")
			b1 := e.publish(v1)
			e.mustInstall(v1, b1)
			b2, b3 := binary(v2), binary(v3)
			// Both downloads are answered at the same moment, so both runs install together.
			var arrived sync.WaitGroup
			arrived.Add(2)
			release := make(chan struct{})
			for v, b := range map[string][]byte{v2: b2, v3: b3} {
				e.route(v, func(w http.ResponseWriter, _ *http.Request) {
					arrived.Done()
					<-release
					_, _ = w.Write(b)
				})
			}
			cmds := []*exec.Cmd{e.otherPlugin("plugin-a", v2, b2), e.otherPlugin("plugin-b", v3, b3)}
			outs := make([]string, len(cmds))
			errs := make([]error, len(cmds))
			var wg sync.WaitGroup
			for i, c := range cmds {
				c.Args = append(c.Args, "--strict")
				wg.Add(1)
				go func() {
					defer wg.Done()
					out, err := c.CombinedOutput()
					outs[i], errs[i] = string(out), err
				}()
			}
			arrived.Wait()
			close(release)
			wg.Wait()
			for i := range cmds {
				if errs[i] != nil || !strings.Contains(outs[i], "installed ") {
					t.Fatalf("round %d, run %d: %v, output %q", round, i, errs[i], outs[i])
				}
			}
			got, err := os.ReadFile(e.launcher())
			if err != nil {
				t.Fatalf("round %d: the launcher does not resolve: %v", round, err)
			}
			if !bytes.Equal(got, b2) && !bytes.Equal(got, b3) {
				t.Fatalf("round %d: the launcher resolves to neither of the two versions", round)
			}
			for _, v := range []string{v1, v2, v3} {
				if _, err := os.Stat(e.installed(v)); err != nil {
					t.Fatalf("round %d: %s is gone: %v", round, v, err)
				}
			}
			e.wantNoLeftovers()
		}
	})

	t.Run("[R03] a failed download is not retried for 10 minutes", func(t *testing.T) {
		e := newBootEnv(t, "box")
		e.publish(v1)
		calls := e.fakeCurl()

		out, code := e.run()
		wantOneLine(t, out, code, "download", "failed", "curl exit 28")
		got := lines(t, calls)
		if len(got) != 1 {
			t.Fatalf("want one download attempt, got %d", len(got))
		}
		// The limits that bound how long a session start can be held by a slow network.
		for _, limit := range []string{"--connect-timeout 10 ", "--max-time 120 "} {
			if !strings.Contains(got[0], limit) {
				t.Fatalf("curl was run without %q: %s", limit, got[0])
			}
		}

		// The next sessions start within the pause: no attempt, one line, exit 0.
		for i := 0; i < 3; i++ {
			out, code = e.run()
			wantOneLine(t, out, code, "10 minutes", "nothing installed")
		}
		if n := len(lines(t, calls)); n != 1 {
			t.Fatalf("%d download attempts within the pause, want 1", n)
		}

		// A setup or doctor command asked for it explicitly: it tries now.
		e.strict = true
		if out, code = e.run(); code != 1 || !strings.Contains(out, "curl exit 28") {
			t.Fatalf("strict run within the pause: exit %d, output %q", code, out)
		}
		e.strict = false
		if n := len(lines(t, calls)); n != 2 {
			t.Fatalf("%d download attempts after a strict run, want 2", n)
		}

		// Just inside the pause still waits; just past it tries again.
		for _, c := range []struct {
			age   time.Duration
			calls int
		}{{9 * time.Minute, 2}, {11 * time.Minute, 3}} {
			old := time.Now().Add(-c.age)
			if err := os.Chtimes(e.stamp(), old, old); err != nil {
				t.Fatalf("the failed download left no stamp: %v", err)
			}
			out, code = e.run()
			wantOneLine(t, out, code)
			if n := len(lines(t, calls)); n != c.calls {
				t.Fatalf("stamp %s old: %d download attempts, want %d", c.age, n, c.calls)
			}
		}

		// With the network back and the pause over, the install succeeds and ends the pause.
		e.pathDirs = nil
		old := time.Now().Add(-11 * time.Minute)
		if err := os.Chtimes(e.stamp(), old, old); err != nil {
			t.Fatal(err)
		}
		e.mustInstall(v1, binary(v1))
		if _, err := os.Lstat(e.stamp()); err == nil {
			t.Fatal("the stamp of a failed download survived a good install")
		}
	})

	t.Run("[R03] a refused download starts the pause as well", func(t *testing.T) {
		e := newBootEnv(t, "box")
		good := binary(v1)
		e.pin(v1, len(good), sha256Hex(good))
		e.route(v1, func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write(bytes.ToUpper(good)) })
		out, code := e.run()
		wantOneLine(t, out, code, "checksum mismatch")
		before := e.requests()
		out, code = e.run()
		wantOneLine(t, out, code, "10 minutes")
		if e.requests() != before {
			t.Fatal("the refused file was downloaded again within the pause")
		}
	})

	t.Run("[R03] a stamp from the future does not hold back an install", func(t *testing.T) {
		// The clock was ahead when a download failed (the certificate check fails then) and has
		// been corrected since.
		e := newBootEnv(t, "box")
		b := e.publish(v1)
		e.setStamp(-time.Hour)
		out := e.mustInstall(v1, b)
		wantOneLine(t, out, 0, "installed "+v1)
		e.wantNoLeftovers()
	})

	t.Run("[R03] a stamp 1 minute old waits, blames no version and leaves no temp file", func(t *testing.T) {
		e := newBootEnv(t, "box")
		b1 := e.publish(v1)
		e.mustInstall(v1, b1)
		e.publish(v2)
		e.setStamp(time.Minute)
		before := e.requests()
		out, code := e.run()
		wantOneLine(t, out, code, "a download failed less than 10 minutes ago; not tried again yet")
		if strings.Contains(out, v2) {
			t.Fatalf("output %q says which version failed; the stamp does not know it", out)
		}
		if e.requests() != before {
			t.Fatal("a download was made within the pause")
		}
		e.wantNothingInstalled(v2)
		e.wantActive(v1, b1)
	})

	t.Run("[R03] a stamp 11 minutes old tries again", func(t *testing.T) {
		e := newBootEnv(t, "box")
		b := e.publish(v1)
		e.setStamp(11 * time.Minute)
		e.mustInstall(v1, b)
		if e.requests() != 1 {
			t.Fatalf("%d requests, want 1", e.requests())
		}
	})

	t.Run("[R03] a directory in place of the stamp gives at most one line", func(t *testing.T) {
		// Only the age of the stamp itself counts, not of what a directory holds.
		e := newBootEnv(t, "box")
		b := e.publish(v1)
		if err := os.MkdirAll(e.stamp(), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(e.stamp(), "inside"), nil, 0o644); err != nil {
			t.Fatal(err)
		}
		old := time.Now().Add(-11 * time.Minute)
		if err := os.Chtimes(e.stamp(), old, old); err != nil {
			t.Fatal(err)
		}
		out := e.mustInstall(v1, b)
		wantOneLine(t, out, 0, "installed "+v1)
	})

	t.Run("[R03] an empty installed file is downloaded again", func(t *testing.T) {
		// What a power loss right after the install can leave: the name with no content.
		e := newBootEnv(t, "box")
		b := e.publish(v1)
		e.mustInstall(v1, b)
		if err := os.Truncate(e.installed(v1), 0); err != nil {
			t.Fatal(err)
		}
		out := e.mustInstall(v1, b)
		wantOneLine(t, out, 0, "installed "+v1)
		e.wantNoLeftovers()
	})

	t.Run("[R03] a relative CLAUDE_PLUGIN_DATA is refused", func(t *testing.T) {
		e := newBootEnv(t, "box")
		e.publish(v1)
		c := e.cmd()
		c.Dir = e.root
		setEnv(c, "CLAUDE_PLUGIN_DATA", "plugin data")
		out, err := c.CombinedOutput()
		if err != nil {
			t.Fatalf("%v: %s", err, out)
		}
		wantOneLine(t, string(out), 0, "CLAUDE_PLUGIN_DATA", "absolute")
		if e.requests() != 0 {
			t.Fatal("a download was made for a relative data directory")
		}
		if _, err := os.Lstat(e.launcher()); err == nil {
			t.Fatal("launcher created for a relative data directory")
		}
		e.wantNothingInstalled(v1)
	})

	t.Run("[R03] unwritable data directory says so", func(t *testing.T) {
		if os.Getuid() == 0 {
			t.Skip("root writes anywhere")
		}
		e := newBootEnv(t, "box")
		e.publish(v1)
		if err := os.Chmod(e.data, 0o555); err != nil {
			t.Fatal(err)
		}
		defer os.Chmod(e.data, 0o755)
		out, code := e.run()
		wantOneLine(t, out, code, "cannot", e.data)
		if _, err := os.Lstat(e.launcher()); err == nil {
			t.Fatal("launcher created without a binary")
		}
	})

	t.Run("[R03] unwritable launcher directory says so and keeps the binary", func(t *testing.T) {
		if os.Getuid() == 0 {
			t.Skip("root writes anywhere")
		}
		e := newBootEnv(t, "box")
		e.publish(v1)
		dir := filepath.Dir(e.launcher())
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(dir, 0o555); err != nil {
			t.Fatal(err)
		}
		defer os.Chmod(dir, 0o755)
		out, code := e.run()
		wantOneLine(t, out, code, "cannot", e.launcher())
	})

	t.Run("[R03] paths with spaces work", func(t *testing.T) {
		e := newBootEnv(t, "my box (2) with $pace's")
		b := e.publish(v1)
		e.mustInstall(v1, b)
		e.wantNoLeftovers()
	})

	t.Run("[R03] no network is one line and exit 0", func(t *testing.T) {
		e := newBootEnv(t, "box")
		e.publish(v1)
		// A port nothing listens on: the connection is refused at once.
		l, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		addr := l.Addr().String()
		l.Close()
		c := e.cmd()
		for i, kv := range c.Env {
			if strings.HasPrefix(kv, "AGENT_JOBS_RELEASE_BASE_URL=") {
				c.Env[i] = "AGENT_JOBS_RELEASE_BASE_URL=https://" + addr
			}
		}
		out, err := c.CombinedOutput()
		if err != nil {
			t.Fatalf("%v: %s", err, out)
		}
		wantOneLine(t, string(out), 0, "download", "failed", "nothing installed")
		e.wantNothingInstalled(v1)
	})

	t.Run("[R03] a hand-installed launcher is never touched", func(t *testing.T) {
		for _, kind := range []string{"file", "link"} {
			e := newBootEnv(t, "box")
			e.publish(v1)
			if err := os.MkdirAll(filepath.Dir(e.launcher()), 0o755); err != nil {
				t.Fatal(err)
			}
			own := filepath.Join(e.home, "my-build")
			if err := os.WriteFile(own, []byte("my own newer build"), 0o755); err != nil {
				t.Fatal(err)
			}
			if kind == "file" {
				if err := os.WriteFile(e.launcher(), []byte("my own newer build"), 0o755); err != nil {
					t.Fatal(err)
				}
			} else if err := os.Symlink(own, e.launcher()); err != nil {
				t.Fatal(err)
			}
			out, code := e.run()
			wantOneLine(t, out, code, e.launcher(), "left untouched", v1)
			got, err := os.ReadFile(e.launcher())
			if err != nil || string(got) != "my own newer build" {
				t.Fatalf("%s launcher changed: %q, %v", kind, got, err)
			}
			if kind == "link" {
				if target, _ := os.Readlink(e.launcher()); target != own {
					t.Fatalf("launcher link repointed to %q", target)
				}
			}
			if e.requests() != 0 {
				t.Fatalf("%s: a download was made behind a hand-installed launcher", kind)
			}
		}
	})

	t.Run("[R03] strict mode turns a failure into exit 1", func(t *testing.T) {
		e := newBootEnv(t, "box")
		good := binary(v1)
		e.pin(v1, len(good), sha256Hex(good))
		e.route(v1, func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write(bytes.ToUpper(good)) })
		e.strict = true
		out, code := e.run()
		if code != 1 || !strings.Contains(out, "checksum mismatch") {
			t.Fatalf("exit %d, output %q", code, out)
		}
	})

	t.Run("[R03] the script is POSIX sh for shellcheck", func(t *testing.T) {
		if _, err := exec.LookPath("shellcheck"); err != nil {
			t.Skip("shellcheck not installed")
		}
		out, err := exec.Command("shellcheck", "-s", "sh", filepath.Join(repoRoot(t), "scripts", "plugin-bootstrap.sh")).CombinedOutput()
		if err != nil {
			t.Fatalf("shellcheck: %v\n%s", err, out)
		}
	})
}
