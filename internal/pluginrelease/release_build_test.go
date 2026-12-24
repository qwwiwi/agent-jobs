package pluginrelease

import (
	"bytes"
	"encoding/json"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

type checksumsFile struct {
	Version string `json:"version"`
	Go      string `json:"go"`
	Files   []struct {
		Platform string `json:"platform"`
		File     string `json:"file"`
		Size     int64  `json:"size"`
		SHA256   string `json:"sha256"`
	} `json:"files"`
}

// releaseBuild runs scripts/release-build.sh for the host platform only (the four-platform run is
// the release itself; here one platform keeps the suite fast).
func releaseBuild(t *testing.T, args ...string) (string, error) {
	t.Helper()
	root := repoRoot(t)
	full := append([]string{filepath.Join(root, "scripts", "release-build.sh"),
		"--platforms", runtime.GOOS + "/" + runtime.GOARCH}, args...)
	cmd := exec.Command("bash", full...)
	cmd.Dir = t.TempDir() // the script must not depend on the caller's directory
	out, err := cmd.CombinedOutput()
	return string(out), err
}

func TestReleaseBuild(t *testing.T) {
	if testing.Short() {
		t.Skip("builds the binary twice")
	}
	platform := hostPlatform(t)
	const version = "v0.0.0-test.1"
	file := "agent-jobs-" + version + "-" + platform
	dirs := []string{filepath.Join(t.TempDir(), "first run"), filepath.Join(t.TempDir(), "second run")}
	for _, d := range dirs {
		out, err := releaseBuild(t, "--version", version, "--out", d, "--checksums", filepath.Join(d, "checksums.json"))
		if err != nil {
			t.Fatalf("release-build: %v\n%s", err, out)
		}
	}
	bin := filepath.Join(dirs[0], file)
	first, err := os.ReadFile(bin)
	if err != nil {
		t.Fatal(err)
	}
	sumsPath := filepath.Join(dirs[0], "checksums.json")
	sums, err := os.ReadFile(sumsPath)
	if err != nil {
		t.Fatal(err)
	}

	t.Run("[R03] two runs give identical bytes and identical checksums", func(t *testing.T) {
		second, err := os.ReadFile(filepath.Join(dirs[1], file))
		if err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(first, second) {
			t.Fatalf("the two builds differ (%d vs %d bytes)", len(first), len(second))
		}
		sums2, err := os.ReadFile(filepath.Join(dirs[1], "checksums.json"))
		if err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(sums, sums2) {
			t.Fatalf("checksums differ:\n%s\n%s", sums, sums2)
		}
	})

	t.Run("[R03] checksums.json names version, file, size and SHA-256", func(t *testing.T) {
		var c checksumsFile
		if err := json.Unmarshal(sums, &c); err != nil {
			t.Fatalf("checksums.json is not JSON: %v\n%s", err, sums)
		}
		if c.Version != version || c.Go != runtime.Version() || len(c.Files) != 1 {
			t.Fatalf("unexpected checksums: %+v", c)
		}
		f := c.Files[0]
		if f.Platform != platform || f.File != file || f.Size != int64(len(first)) || f.SHA256 != sha256Hex(first) {
			t.Fatalf("entry %+v does not describe the built file (%d bytes, %s)", f, len(first), sha256Hex(first))
		}
	})

	t.Run("[R03] the binary is static, stamped and carries no build tags or VCS state", func(t *testing.T) {
		out, err := exec.Command(bin, "version").CombinedOutput()
		if err != nil || strings.TrimSpace(string(out)) != "agent-jobs "+version {
			t.Fatalf("version: %q, %v", out, err)
		}
		info, err := exec.Command("go", "version", "-m", bin).CombinedOutput()
		if err != nil {
			t.Fatalf("go version -m: %v\n%s", err, info)
		}
		for _, want := range []string{"CGO_ENABLED=0", "-trimpath=true"} {
			if !strings.Contains(string(info), want) {
				t.Fatalf("build info lacks %s:\n%s", want, info)
			}
		}
		for _, bad := range []string{"-tags=", "vcs."} {
			if strings.Contains(string(info), bad) {
				t.Fatalf("build info has %s:\n%s", bad, info)
			}
		}
	})

	t.Run("[R03] the bootstrap installs what the release build pinned", func(t *testing.T) {
		e := newBootEnv(t, "box")
		if err := os.WriteFile(filepath.Join(e.plugin, "release", "checksums.json"), sums, 0o644); err != nil {
			t.Fatal(err)
		}
		e.route(version, func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write(first) })
		e.mustInstall(version, first)
		out, err := exec.Command(e.launcher(), "version").CombinedOutput()
		if err != nil || strings.TrimSpace(string(out)) != "agent-jobs "+version {
			t.Fatalf("launcher version: %q, %v", out, err)
		}
	})

	t.Run("[R03] verify rebuilds and compares against the pinned checksums", func(t *testing.T) {
		out, err := releaseBuild(t, "--verify", "--checksums", sumsPath)
		if err != nil {
			t.Fatalf("verify of an honest file failed: %v\n%s", err, out)
		}
		tampered := filepath.Join(t.TempDir(), "checksums.json")
		sum := sha256Hex(first)
		bad := strings.Replace(string(sums), sum, strings.Repeat("0", 64), 1)
		if err := os.WriteFile(tampered, []byte(bad), 0o644); err != nil {
			t.Fatal(err)
		}
		out, err = releaseBuild(t, "--verify", "--checksums", tampered)
		if err == nil || !strings.Contains(out, sum) {
			t.Fatalf("verify accepted a tampered file (err %v):\n%s", err, out)
		}
		if after, _ := os.ReadFile(tampered); string(after) != bad {
			t.Fatal("verify rewrote the checksums file")
		}
	})

	t.Run("[R03] a version the bootstrap would refuse is not built", func(t *testing.T) {
		d := t.TempDir()
		out, err := releaseBuild(t, "--version", "v1 $(id)", "--out", d, "--checksums", filepath.Join(d, "checksums.json"))
		if err == nil {
			t.Fatalf("accepted a bad version:\n%s", out)
		}
		if entries, _ := os.ReadDir(d); len(entries) != 0 {
			t.Fatalf("files written for a bad version: %v", entries)
		}
	})
}
