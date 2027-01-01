package land

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"unicode"
)

type Identity struct {
	Name  string `json:"name"`
	Email string `json:"email"`
}

// PublicIdentity is the owner's record of a control squash under the same account
// and merge method. The account and its current email privacy setting are checked again live.
type PublicIdentity struct {
	AccountID   int64    `json:"account_id"`
	Author      Identity `json:"author"`
	Committer   Identity `json:"committer"`
	ControlRepo string   `json:"control_repo"`
	ControlPR   int      `json:"control_pr"`
	ControlSHA  string   `json:"control_sha"`
}

type Profile struct {
	Repo           string          `json:"repo"`
	ProviderRepo   string          `json:"provider_repo"`
	RepoID         int64           `json:"repo_id"`
	Target         string          `json:"target"`
	Remote         string          `json:"remote"`
	FetchURL       string          `json:"fetch_url"`
	PushURLs       []string        `json:"push_urls"`
	SingleWriter   bool            `json:"single_writer"`
	Public         bool            `json:"public"`
	Reviews        int             `json:"required_reviews"`
	FollowUps      []string        `json:"follow_up_commits,omitempty"`
	Check          string          `json:"check"`
	RunArgv        []string        `json:"run_argv"`
	VerifyArgv     []string        `json:"verify_argv"`
	StatusArgv     []string        `json:"status_argv,omitempty"`
	TimeoutSeconds int             `json:"timeout_seconds"`
	RedExits       []int           `json:"red_exit_codes"`
	Author         Identity        `json:"integration_identity"`
	AllowedEmails  []string        `json:"allowed_emails,omitempty"`
	PublicIdentity *PublicIdentity `json:"public_identity,omitempty"`
}

var (
	fullSHA  = regexp.MustCompile(`^[a-f0-9]{40}$`)
	simple   = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9_.-]*$`)
	repoName = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9_.-]*/[a-zA-Z0-9][a-zA-Z0-9_.-]*$`)
	email    = regexp.MustCompile(`^[A-Za-z0-9._+%-]+@[A-Za-z0-9.-]+$`)
)

func safeText(s string) bool {
	return s != "" && strings.TrimSpace(s) == s && !strings.ContainsFunc(s, func(r rune) bool {
		return unicode.IsControl(r) || unicode.Is(unicode.Cf, r) || r == '\u2028' || r == '\u2029'
	})
}

func validTitle(s string) bool {
	return safeText(s) && len(s) <= 200 && !strings.Contains(s, "$(") && !strings.Contains(s, "`") &&
		!strings.ContainsFunc(s, func(r rune) bool { return unicode.In(r, unicode.Cyrillic) })
}

func validIdentity(i Identity) bool {
	return safeText(i.Name) && !strings.ContainsAny(i.Name, "<>") && email.MatchString(i.Email)
}

func allowedURL(s, provider string) bool {
	if !safeText(s) {
		return false
	}
	if filepath.IsAbs(s) {
		return filepath.Clean(s) == s
	}
	if strings.HasPrefix(s, "git@github.com:") {
		return strings.EqualFold(strings.TrimSuffix(strings.TrimPrefix(s, "git@github.com:"), ".git"), provider)
	}
	u, err := url.Parse(s)
	if err != nil || u.Host != "github.com" || u.RawQuery != "" || u.Fragment != "" || u.RawPath != "" {
		return false
	}
	if (u.Scheme != "https" || u.User != nil) &&
		(u.Scheme != "ssh" || u.User == nil || u.User.String() != "git") {
		return false
	}
	return strings.EqualFold(strings.TrimSuffix(u.Path, ".git"), "/"+provider)
}

func (p Profile) validate() error {
	if !filepath.IsAbs(p.Repo) || !repoName.MatchString(p.ProviderRepo) || p.RepoID < 1 ||
		!safeText(p.Target) || strings.HasPrefix(p.Target, "-") || !simple.MatchString(p.Remote) ||
		!simple.MatchString(p.Check) || p.Reviews < 1 || p.TimeoutSeconds < 1 || p.TimeoutSeconds > 86400 ||
		!validIdentity(p.Author) {
		return errors.New("invalid landing profile")
	}
	if !allowedURL(p.FetchURL, p.ProviderRepo) || len(p.PushURLs) == 0 || len(slices.Compact(slices.Sorted(slices.Values(p.PushURLs)))) != len(p.PushURLs) {
		return errors.New("invalid landing remote allowlist")
	}
	for _, u := range p.PushURLs {
		if !allowedURL(u, p.ProviderRepo) {
			return errors.New("invalid landing push destination")
		}
	}
	for _, e := range p.AllowedEmails {
		if !email.MatchString(e) {
			return errors.New("invalid allowed email")
		}
	}
	for _, h := range p.FollowUps {
		if !fullSHA.MatchString(h) {
			return errors.New("invalid follow-up commit")
		}
	}
	for _, code := range p.RedExits {
		if code < 1 || code == 75 || code >= 124 {
			return errors.New("invalid red exit code")
		}
	}
	for _, argv := range [][]string{p.RunArgv, p.VerifyArgv, p.StatusArgv} {
		if len(argv) > 0 && !filepath.IsAbs(argv[0]) {
			return errors.New("check commands require absolute executables")
		}
	}
	if len(p.RunArgv) == 0 || len(p.VerifyArgv) == 0 {
		return errors.New("run_argv and verify_argv are required")
	}
	if len(p.StatusArgv) > 0 && !slices.Contains(p.StatusArgv, "{run_key}") {
		return errors.New("status_argv must bind the run key")
	}
	return nil
}

// Only owner config selects a profile. Its canonical checkout path must be unique.
func (e *Executor) profile(repo string) (Profile, string, error) {
	dir := filepath.Join(e.StateDir, "land-profiles")
	files, err := os.ReadDir(dir)
	if err != nil {
		return Profile{}, "", errors.New("landing profiles unavailable")
	}
	realDir, err := filepath.EvalSymlinks(dir)
	if err != nil || containsPath(repo, realDir) {
		return Profile{}, "", errors.New("landing profiles must be outside the checkout")
	}
	var found Profile
	var fingerprint string
	for _, file := range files {
		if file.IsDir() || filepath.Ext(file.Name()) != ".json" {
			continue
		}
		if !file.Type().IsRegular() {
			return found, "", errors.New("landing profile must be a regular file")
		}
		path := filepath.Join(dir, file.Name())
		b, err := readLimited(path, 1<<20)
		if err != nil {
			return found, "", err
		}
		var p Profile
		decoder := json.NewDecoder(bytes.NewReader(b))
		decoder.DisallowUnknownFields()
		if err := decoder.Decode(&p); err != nil || decoder.Decode(new(any)) != io.EOF {
			return found, "", errors.New("invalid landing profile JSON")
		}
		if p.Repo != repo {
			continue
		}
		if fingerprint != "" {
			return found, "", errors.New("multiple landing profiles for checkout")
		}
		if err := p.validate(); err != nil {
			return found, "", err
		}
		h := sha256.New()
		h.Write(b)
		for commandIndex, argv := range [][]string{p.RunArgv, p.VerifyArgv, p.StatusArgv} {
			for argIndex, arg := range argv {
				path := arg
				if argIndex != 0 && strings.HasPrefix(arg, "-") {
					_, value, ok := strings.Cut(arg, "=")
					if !ok {
						continue
					}
					path = value
				}
				if path == "" || slices.Contains([]string{"{repo}", "{sha}", "{check}", "{run_key}"}, path) {
					continue
				}
				if !filepath.IsAbs(path) {
					path = filepath.Join(repo, path)
				}
				stat, err := os.Stat(path)
				if argIndex != 0 && (os.IsNotExist(err) || err == nil && !stat.Mode().IsRegular()) {
					continue
				}
				if err != nil || !stat.Mode().IsRegular() {
					return found, "", errors.New("check executable or file argument unavailable")
				}
				resolved, err := filepath.EvalSymlinks(path)
				if err != nil {
					return found, "", errors.New("cannot resolve check file argument")
				}
				if argIndex == 0 && containsPath(repo, resolved) {
					return found, "", errors.New("check executables must be outside the checkout")
				}
				digest, err := fileDigest(resolved)
				if err != nil {
					return found, "", errors.New("cannot fingerprint check executable or file argument")
				}
				fmt.Fprintf(h, "%d/%d/%q/%x\n", commandIndex, argIndex, resolved, digest)
			}
		}
		found, fingerprint = p, fmt.Sprintf("%x", h.Sum(nil))
	}
	if fingerprint == "" {
		return found, "", errors.New("landing profile not found")
	}
	return found, fingerprint, nil
}

func fileDigest(path string) ([]byte, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	digest := sha256.New()
	if _, err := io.Copy(digest, f); err != nil {
		return nil, err
	}
	return digest.Sum(nil), nil
}

func containsPath(dir, path string) bool {
	rel, err := filepath.Rel(dir, path)
	return err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(os.PathSeparator))
}

func readLimited(path string, limit int64) ([]byte, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, errors.New("cannot open landing profile")
	}
	defer f.Close()
	data, err := io.ReadAll(io.LimitReader(f, limit+1))
	if err != nil || int64(len(data)) > limit {
		return nil, errors.New("cannot read landing profile")
	}
	return data, nil
}
