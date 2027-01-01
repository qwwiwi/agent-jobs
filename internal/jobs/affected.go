package jobs

import (
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode"

	"github.com/qwwiwi/agent-jobs/internal/checklist"
	"github.com/qwwiwi/agent-jobs/internal/store"
)

const (
	affectedProfilePath  = ".agent-jobs-checks.json"
	affectedSettingsFile = "affected-settings.json"
	affectedPromptLine   = "Run `agent-jobs checks run` from the worktree before you answer. One Bash call is limited to 10 minutes."
	maxAffectedProfile   = 64 << 10
	maxAffectedChecks    = 32
	maxAffectedSeconds   = 3600
	affectedTailBytes    = 2048

	affectedPassed = "passed"
	affectedFailed = "failed"
	affectedNotRun = "not_run"
	affectedEmpty  = "nothing_selected"

	// A stacked child's profile can only be pinned once its parent succeeds.
	affectedPendingProfile = "pending"
)

// Only advisory execution needs this launch file. The wrapper reads its pin from the database.
type affectedSettings struct {
	Base    string `json:"base"`
	Version string `json:"version"`
}

type affectedCheck struct {
	Command        []string `json:"command"`
	TimeoutSeconds int      `json:"timeout_seconds"`
	Heavy          bool     `json:"heavy,omitempty"`
	HostOnly       bool     `json:"host_only,omitempty"`
}

type affectedProfile struct {
	Checks     map[string]affectedCheck `json:"checks"`
	Paths      map[string][]string      `json:"paths"`
	Default    []string                 `json:"default"`
	InheritEnv []string                 `json:"inherit_env,omitempty"`
}

type AffectedCheckResult struct {
	Name       string `json:"name"`
	Status     string `json:"status"`
	Exit       *int   `json:"exit,omitempty"`
	DurationMS int64  `json:"duration_ms"`
	Tail       string `json:"tail,omitempty"`
	Reason     string `json:"reason,omitempty"`
}

// AffectedChecksResult is the wrapper's attempt-bound snapshot of checks on the result commit.
type AffectedChecksResult struct {
	ProfileVersion string                `json:"profile_version"`
	Commit         string                `json:"commit,omitempty"`
	Attempt        int                   `json:"attempt"`
	Status         string                `json:"status"`
	Checks         []AffectedCheckResult `json:"checks"`
	Reason         string                `json:"reason,omitempty"`
}

func (r *AffectedChecksResult) matches(version, commit string, attempt int) bool {
	return r != nil && r.ProfileVersion == version && r.Commit == commit && r.Attempt == attempt
}

func affectedGit(dir string, args ...string) ([]byte, error) {
	env := append(daemonGitEnv(), "GIT_GRAFT_FILE="+os.DevNull, "GIT_OPTIONAL_LOCKS=0")
	return gitBytes(gitLongTimeout, dir, env, append([]string{noReplace}, args...)...)
}

func loadAffectedProfile(repo, base string) (*affectedProfile, string, error) {
	if _, err := hex.DecodeString(base); (len(base) != 40 && len(base) != 64) || err != nil {
		return nil, "", errors.New("affected checks need a full base commit ID")
	}
	entry, err := affectedGit(repo, "ls-tree", base, "--", affectedProfilePath)
	if err != nil {
		return nil, "", fmt.Errorf("read affected checks profile: %w", err)
	}
	if len(entry) == 0 {
		return nil, "", fmt.Errorf("no affected checks profile (%s) at the base commit", affectedProfilePath)
	}
	fields := strings.Fields(string(entry))
	if len(fields) != 4 || (fields[0] != "100644" && fields[0] != "100755") || fields[1] != "blob" {
		return nil, "", fmt.Errorf("%s must be a regular file at the base commit", affectedProfilePath)
	}
	oid := fields[2]
	rawSize, err := affectedGit(repo, "cat-file", "-s", oid)
	if err != nil {
		return nil, "", fmt.Errorf("read affected checks profile size: %w", err)
	}
	size, err := strconv.Atoi(strings.TrimSpace(string(rawSize)))
	if err != nil || size > maxAffectedProfile {
		return nil, "", fmt.Errorf("%s must be at most %d bytes", affectedProfilePath, maxAffectedProfile)
	}
	data, err := affectedGit(repo, "cat-file", "blob", oid)
	if err != nil {
		return nil, "", fmt.Errorf("read affected checks profile: %w", err)
	}
	var p affectedProfile
	d := json.NewDecoder(bytes.NewReader(data))
	d.DisallowUnknownFields()
	if err := d.Decode(&p); err != nil {
		return nil, "", fmt.Errorf("invalid affected checks profile: %w", err)
	}
	if err := d.Decode(new(any)); err != io.EOF {
		return nil, "", errors.New("affected checks profile must contain one JSON object")
	}
	if err := p.validate(); err != nil {
		return nil, "", err
	}
	return &p, checklist.SHA256Hex(data), nil
}

func (p *affectedProfile) validate() error {
	if len(p.Checks) == 0 || len(p.Checks) > maxAffectedChecks {
		return fmt.Errorf("affected checks profile needs 1..%d named checks", maxAffectedChecks)
	}
	var timeout int
	for name, check := range p.Checks {
		if name == "" || len(name) > 64 || strings.ContainsFunc(name, func(r rune) bool {
			return !(r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || strings.ContainsRune("._-", r))
		}) {
			return errors.New("affected check names must be 1..64 letters, digits, dots, underscores or hyphens")
		}
		if len(check.Command) == 0 || strings.TrimSpace(check.Command[0]) == "" {
			return fmt.Errorf("affected check %q needs a command", name)
		}
		for _, arg := range check.Command {
			if strings.ContainsRune(arg, 0) {
				return fmt.Errorf("affected check %q has a NUL in its command", name)
			}
		}
		if check.TimeoutSeconds < 1 || check.TimeoutSeconds > maxAffectedSeconds {
			return fmt.Errorf("affected check %q needs timeout_seconds between 1 and %d", name, maxAffectedSeconds)
		}
		timeout += check.TimeoutSeconds
	}
	if timeout > maxAffectedSeconds {
		return fmt.Errorf("affected checks profile timeout total exceeds %d seconds", maxAffectedSeconds)
	}
	validateNames := func(names []string) error {
		for _, name := range names {
			if _, ok := p.Checks[name]; !ok {
				return fmt.Errorf("affected checks selection refers to unknown check %q", name)
			}
		}
		return nil
	}
	validateGlob := func(glob string) error {
		for part := range strings.SplitSeq(glob, "/") {
			if _, err := path.Match(part, ""); err != nil || part == "" || part == "." || part == ".." {
				return fmt.Errorf("invalid affected checks path glob %q", glob)
			}
		}
		return nil
	}
	for glob, names := range p.Paths {
		if err := validateGlob(glob); err != nil {
			return err
		}
		if err := validateNames(names); err != nil {
			return err
		}
	}
	for _, name := range p.InheritEnv {
		if name != "GOMODCACHE" && name != "GOCACHE" {
			return fmt.Errorf("affected checks inherit_env permits only GOMODCACHE and GOCACHE, got %q", name)
		}
	}
	return validateNames(p.Default)
}

// A whole ** segment matches any number of segments, including zero.
func affectedGlob(glob, filename string) bool {
	parts := strings.Split(filename, "/")
	match := make([]bool, len(parts)+1)
	match[0] = true
	for pattern := range strings.SplitSeq(glob, "/") {
		if pattern == "**" {
			for i := 1; i < len(match); i++ {
				match[i] = match[i] || match[i-1]
			}
			continue
		}
		for i := len(parts); i > 0; i-- {
			ok, _ := path.Match(pattern, parts[i-1])
			match[i] = match[i-1] && ok
		}
		match[0] = false
	}
	return match[len(parts)]
}

func (p *affectedProfile) choose(files []string) []string {
	chosen := make(map[string]bool)
	add := func(names []string) {
		for _, name := range names {
			chosen[name] = true
		}
	}
	for _, file := range files {
		matched := false
		for glob, names := range p.Paths {
			if affectedGlob(glob, file) {
				add(names)
				matched = true
			}
		}
		if !matched {
			add(p.Default)
		}
	}
	names := make([]string, 0, len(chosen))
	for name := range chosen {
		names = append(names, name)
	}
	slices.Sort(names)
	return names
}

func affectedPaths(repo, base, head string, includeWorking bool) ([]string, error) {
	diff := []string{"diff", "--name-only", "-z", "--no-renames", "--no-ext-diff", "--no-textconv", "--ignore-submodules=none"}
	commands := [][]string{append(slices.Clone(diff), base, head, "--")}
	if includeWorking {
		commands = append(commands,
			append(slices.Clone(diff), "--cached", head, "--"),
			append(slices.Clone(diff), "--"),
			[]string{"ls-files", "--others", "--exclude-standard", "-z", "--"})
	}
	var paths []string
	for _, args := range commands {
		raw, err := affectedGit(repo, args...)
		if err != nil {
			return nil, err
		}
		for filename := range strings.SplitSeq(string(raw), "\x00") {
			if filename != "" {
				paths = append(paths, filename)
			}
		}
	}
	slices.Sort(paths)
	return slices.Compact(paths), nil
}

func affectedHead(work string) (string, error) {
	out, err := affectedGit(work, "rev-parse", "--verify", "HEAD^{commit}")
	return strings.TrimSpace(string(out)), err
}

func runAffectedCommand(ctx context.Context, work string, env []string, check affectedCheck, onStart func(int)) AffectedCheckResult {
	out := &tailBuffer{max: AcceptanceLogBytes}
	var startLog bytes.Buffer
	start := time.Now()
	started := false
	code := runCommandGroup(ctx, work, env, check.Command, time.Duration(check.TimeoutSeconds)*time.Second, out, &startLog, func(pgid int) {
		started = true
		if onStart != nil {
			onStart(pgid)
		}
	})
	body, _ := keptTail(out)
	tail := RedactText(strings.Map(func(r rune) rune {
		if r == '\n' || r == '\t' || unicode.IsPrint(r) {
			return r
		}
		return -1
	}, string(body)))
	if len(tail) > affectedTailBytes {
		tail = tail[len(tail)-affectedTailBytes:]
		_, tail, _ = strings.Cut(tail, "\n")
	}
	r := AffectedCheckResult{DurationMS: time.Since(start).Milliseconds(), Tail: tail}
	switch {
	case ctx.Err() != nil:
		r.Status, r.Reason = affectedNotRun, "interrupted"
	case !started:
		r.Status, r.Reason = affectedNotRun, RedactPrintable(strings.TrimSpace(startLog.String()), 240)
	case code == 0:
		r.Status, r.Exit = affectedPassed, &code
	default:
		r.Status, r.Exit = affectedFailed, &code
		if code == store.AcceptanceTimedOut {
			r.Reason = "timed out"
		}
	}
	return r
}

func (r *AffectedChecksResult) setUnavailable(reason string) {
	r.Status, r.Reason = affectedNotRun, RedactPrintable(reason, 240)
	for i := range r.Checks {
		if r.Checks[i].Status == "" {
			r.Checks[i].Status, r.Checks[i].Reason = affectedNotRun, r.Reason
		}
	}
}

func (r *AffectedChecksResult) run(ctx context.Context, profile *affectedProfile, names []string,
	run func(string, affectedCheck) AffectedCheckResult) {
	for _, name := range names {
		r.Checks = append(r.Checks, AffectedCheckResult{Name: name})
	}
	r.Status = affectedPassed
	for i, name := range names {
		if ctx.Err() != nil {
			r.setUnavailable("interrupted")
			return
		}
		check := run(name, profile.Checks[name])
		check.Name = name
		r.Checks[i] = check
		if check.Status == affectedFailed || (check.Status == affectedNotRun && r.Status == affectedPassed) {
			r.Status = check.Status
		}
	}
}

// RunAffectedChecks runs advisory checks inside the caller's sandbox. Its result has no effect on
// the wrapper's result record.
func RunAffectedChecks(ctx context.Context, output io.Writer) (int, error) {
	jobDir := os.Getenv(JobDirEnvVar)
	if !filepath.IsAbs(jobDir) || os.Getenv(JobEnvVar) != filepath.Base(jobDir) {
		return 2, errors.New("checks run needs a job started with checks: affected")
	}
	work := filepath.Join(jobDir, "work")
	cwd, err := os.Getwd()
	if err != nil || !samePath(cwd, work) {
		return 2, errors.New("run checks from the job worktree root")
	}
	raw, err := readSmall(filepath.Join(jobDir, affectedSettingsFile), 1024)
	if errors.Is(err, os.ErrNotExist) {
		return 2, errors.New("checks run needs a job started with checks: affected")
	}
	var settings affectedSettings
	if err != nil || len(raw) >= 1024 || json.Unmarshal([]byte(raw), &settings) != nil || settings.Version == "" {
		return 2, errors.New("cannot read the job's pinned affected checks settings")
	}
	p, hash, err := loadAffectedProfile(work, settings.Base)
	if err != nil {
		return 2, err
	}
	if hash != settings.Version {
		return 2, errors.New("affected checks profile does not match the job's pinned version")
	}
	head, err := affectedHead(work)
	if err != nil {
		return 2, err
	}
	files, err := affectedPaths(work, settings.Base, head, true)
	if err != nil {
		return 2, err
	}
	names := p.choose(files)
	if len(names) == 0 {
		fmt.Fprintln(output, "Affected checks: nothing selected")
		return 0, nil
	}
	fmt.Fprintf(output, "Affected checks: %s\n", strings.Join(names, ", "))
	result := AffectedChecksResult{}
	result.run(ctx, p, names, func(_ string, check affectedCheck) AffectedCheckResult {
		if check.HostOnly {
			return AffectedCheckResult{Status: affectedNotRun, Reason: "requires the wrapper environment"}
		}
		if check.Heavy {
			slots, _ := gateMaxParallelFromEnv(os.Environ())
			lease, err := acquireGateLock(ctx, gateLockReq{path: GateLockPath(), wait: DefaultGateLockWait,
				job: filepath.Base(jobDir), detail: "affected checks", notes: output,
				waits: newGateWaitRecorder(jobDir), repo: gateRepoKey(work), slots: slots})
			if err != nil {
				return AffectedCheckResult{Status: affectedNotRun, Reason: RedactPrintable(err.Error(), 240)}
			}
			defer lease.release()
		}
		return runAffectedCommand(ctx, work, os.Environ(), check, nil)
	})
	if ctx.Err() != nil {
		result.setUnavailable("interrupted")
	}
	for _, check := range result.Checks {
		fmt.Fprintf(output, "%s: %s", check.Name, check.Status)
		if check.Exit != nil {
			fmt.Fprintf(output, " (exit %d)", *check.Exit)
		}
		if check.Reason != "" {
			fmt.Fprintf(output, " — %s", check.Reason)
		}
		fmt.Fprintln(output)
		if check.Tail != "" {
			fmt.Fprintln(output, check.Tail)
		}
	}
	switch result.Status {
	case affectedPassed:
		return 0, nil
	case affectedFailed:
		return 1, nil
	default:
		return 2, nil
	}
}

func admitAffectedChecks(mode, kind, repo, base string, allowed bool) (string, error) {
	switch {
	case mode == "":
		return "", nil
	case mode != "affected":
		return "", errors.New("checks must be affected or omitted")
	case kind != "fix" && kind != "general":
		return "", errors.New("checks: affected applies to fix and general jobs")
	case repo == "":
		return "", errors.New("checks: affected needs a repository")
	}
	version := affectedPendingProfile // A stack's final base is resolved during admission or before claim.
	if base != "" {
		_, hash, err := loadAffectedProfile(repo, base)
		if err != nil {
			return "", err
		}
		version = hash
	}
	if !allowed {
		return "", errors.New("checks: affected requires acceptance_allowed: true in config.json")
	}
	return version, nil
}

func (m *Manager) AffectedChecksOf(j *store.Job) *AffectedChecksResult {
	if j.AffectedProfileVersion == "" {
		return nil
	}
	res := m.endedResult(j)
	r := res.AffectedChecks
	if r.matches(j.AffectedProfileVersion, res.AffectedCommit, j.Attempt) {
		return r
	}
	version := j.AffectedProfileVersion
	if version == affectedPendingProfile {
		version = ""
	}
	if finished(j.Status) {
		return &AffectedChecksResult{ProfileVersion: version, Attempt: j.Attempt,
			Commit: res.AffectedCommit, Status: affectedNotRun, Reason: "wrapper did not finish affected checks"}
	}
	return &AffectedChecksResult{ProfileVersion: version, Attempt: j.Attempt, Status: "pending"}
}
