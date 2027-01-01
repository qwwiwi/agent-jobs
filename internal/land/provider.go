package land

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/qwwiwi/agent-jobs/internal/store"
)

type repository struct {
	ID         int64  `json:"id"`
	Name       string `json:"full_name"`
	Private    *bool  `json:"private"`
	Visibility string `json:"visibility"`
	Default    string `json:"default_branch"`
}

type prBranch struct {
	Ref  string
	SHA  string
	Repo repository
}

type pullRequest struct {
	ID        int64
	Number    int
	URL       string `json:"html_url"`
	State     string
	Title     string
	Body      string
	Head      prBranch
	Base      prBranch
	Merged    bool
	MergedBy  struct{ ID int64 } `json:"merged_by"`
	MergedSHA string             `json:"merge_commit_sha"`
	MergedAt  *time.Time         `json:"merged_at"`
}

type github struct {
	dir, gh, repo string
	env           []string
	pinnedAccount bool
}

func (g github) run(ctx context.Context, input []byte, args ...string) ([]byte, int) {
	return command(ctx, g.dir, g.env, input, g.gh, args...)
}

type providerExit int

func (e providerExit) Error() string { return fmt.Sprintf("provider request failed (exit=%d)", e) }

func (g github) api(ctx context.Context, endpoint string, out any, body any, extra ...string) error {
	args := append([]string{"api", "--hostname", "github.com", endpoint}, extra...)
	var input []byte
	if body != nil {
		var err error
		input, err = json.Marshal(body)
		if err != nil {
			return err
		}
		args = append(args, "--input", "-")
	}
	raw, code := g.run(ctx, input, args...)
	if code != 0 {
		return providerExit(code)
	}
	if err := json.Unmarshal(raw, out); err != nil {
		return errors.New("provider response was unreadable")
	}
	return nil
}

func (g github) endpoint(suffix string) string { return "repos/" + g.repo + suffix }

func (g github) verifyRepo(ctx context.Context, p Profile) error {
	var r repository
	if err := g.api(ctx, g.endpoint(""), &r, nil); err != nil {
		return err
	}
	if r.ID != p.RepoID || !strings.EqualFold(r.Name, p.ProviderRepo) || r.Default != p.Target || r.Private == nil ||
		*r.Private == p.Public || (p.Public && r.Visibility != "public") || (!p.Public && r.Visibility != "private" && r.Visibility != "internal") {
		return errors.New("provider repository, visibility or default branch does not match profile")
	}
	return nil
}

func (g github) freshBaseRequired(ctx context.Context, p Profile) bool {
	if p.SingleWriter {
		return true
	}
	var protection struct {
		Status struct {
			Strict   bool
			Contexts []string
			Checks   []struct{ Context string }
		} `json:"required_status_checks"`
		Admins struct{ Enabled bool } `json:"enforce_admins"`
	}
	if err := g.api(ctx, g.endpoint("/branches/"+url.PathEscape(p.Target)+"/protection"), &protection, nil); err != nil {
		return false
	}
	return protection.Admins.Enabled && protection.Status.Strict &&
		len(protection.Status.Contexts)+len(protection.Status.Checks) > 0
}

type githubAccount struct {
	ID    int64
	Login string
}

func (g github) account(ctx context.Context) (githubAccount, error) {
	var actor githubAccount
	if err := g.api(ctx, "user", &actor, nil); err != nil {
		return actor, err
	}
	if actor.ID <= 0 || !simple.MatchString(actor.Login) {
		return actor, errors.New("provider response lacks the authenticated account ID or login")
	}
	return actor, nil
}

func (g github) identity(ctx context.Context, p Profile) error {
	if !p.Public {
		return nil
	}
	const privacySetting = "GitHub Settings > Emails > Keep my email addresses private"
	proof := p.PublicIdentity
	if !g.pinnedAccount {
		return errors.New("public squash requires the daemon's GH_TOKEN or GITHUB_TOKEN")
	}
	if proof == nil || proof.AccountID <= 0 ||
		!repoName.MatchString(proof.ControlRepo) || proof.ControlPR <= 0 || !fullSHA.MatchString(proof.ControlSHA) ||
		!validIdentity(proof.Author) || !validIdentity(proof.Committer) ||
		!strings.HasSuffix(proof.Author.Email, "@users.noreply.github.com") ||
		!(strings.HasSuffix(proof.Committer.Email, "@users.noreply.github.com") ||
			proof.Committer == (Identity{Name: "GitHub", Email: "noreply@github.com"})) {
		return errors.New("configure public_identity with the account, public author and committer, and control squash")
	}
	actor, err := g.account(ctx)
	if err != nil {
		return fmt.Errorf("cannot read the account for public_identity.account_id; check the daemon's GH_TOKEN or GITHUB_TOKEN (%w)", err)
	}
	address := actor.Login + "@users.noreply.github.com"
	if actor.ID != proof.AccountID ||
		proof.Author.Email != address && proof.Author.Email != strconv.FormatInt(actor.ID, 10)+"+"+address {
		return errors.New("authenticated account differs from public_identity.account_id or public_identity.author.email")
	}
	var pages [][]struct {
		Primary    bool
		Visibility *string
	}
	if err := g.api(ctx, "user/emails?per_page=100", &pages, nil, "--paginate", "--slurp"); err != nil {
		return fmt.Errorf("cannot read %s; grant the daemon credential read access to Email addresses (classic scope user:email) (%w)", privacySetting, err)
	}
	var visibility *string
	foundPrimary := false
	for _, page := range pages {
		for _, address := range page {
			if address.Primary {
				if foundPrimary {
					return fmt.Errorf("cannot establish %s from multiple primary email records", privacySetting)
				}
				foundPrimary, visibility = true, address.Visibility
			}
		}
	}
	if visibility == nil || *visibility != "private" {
		return fmt.Errorf("public squash requires %s to be enabled and readable", privacySetting)
	}
	control := "repos/" + proof.ControlRepo
	var pr struct {
		Merged   bool
		SHA      string `json:"merge_commit_sha"`
		Head     prBranch
		MergedBy struct{ ID int64 } `json:"merged_by"`
	}
	if err := g.api(ctx, control+"/pulls/"+strconv.Itoa(proof.ControlPR), &pr, nil); err != nil {
		return fmt.Errorf("cannot read control PR; check public_identity.control_repo, public_identity.control_pr and the daemon credential (%w)", err)
	}
	if !pr.Merged || pr.SHA != proof.ControlSHA || pr.SHA == pr.Head.SHA || pr.MergedBy.ID != actor.ID {
		return errors.New("public_identity.control_pr and public_identity.control_sha must identify a squash by public_identity.account_id")
	}
	var squash struct {
		SHA     string
		Parents []struct{ SHA string }
		Commit  struct{ Author, Committer Identity }
	}
	if err := g.api(ctx, control+"/commits/"+proof.ControlSHA, &squash, nil); err != nil {
		return fmt.Errorf("cannot read control squash; check public_identity.control_repo and public_identity.control_sha (%w)", err)
	}
	if squash.SHA != proof.ControlSHA || len(squash.Parents) != 1 ||
		squash.Commit.Author != proof.Author || squash.Commit.Committer != proof.Committer {
		return errors.New("public_identity.author and public_identity.committer must match the configured control squash")
	}
	return nil
}

func marker(r store.LandRequest) string { return "<!-- agent-jobs land " + r.Ref + " -->" }

func validatePR(pr pullRequest, r store.LandRequest, p Profile) error {
	expectedURL := "https://github.com/" + p.ProviderRepo + "/pull/" + strconv.Itoa(pr.Number)
	if pr.Number <= 0 || pr.ID <= 0 || (r.PR != 0 && r.PR != pr.Number) || (r.PRID != 0 && r.PRID != pr.ID) ||
		!strings.EqualFold(pr.URL, expectedURL) || pr.Head.Repo.ID != p.RepoID || pr.Base.Repo.ID != p.RepoID ||
		pr.Head.Ref != r.Ref || pr.Head.SHA != r.Head || pr.Base.Ref != p.Target ||
		pr.Body != marker(r) || !fullSHA.MatchString(pr.Base.SHA) {
		return errors.New("provider PR does not match the recorded repository, marker, refs and head")
	}
	return nil
}

func (g github) readPR(ctx context.Context, r store.LandRequest, p Profile) (pullRequest, error) {
	if r.PR != 0 {
		var pr pullRequest
		if err := g.api(ctx, g.endpoint("/pulls/"+strconv.Itoa(r.PR)), &pr, nil); err != nil {
			return pr, err
		}
		return pr, validatePR(pr, r, p)
	}
	owner, _, _ := strings.Cut(p.ProviderRepo, "/")
	q := url.Values{"head": {owner + ":" + r.Ref}, "state": {"all"}, "per_page": {"100"}}
	var pages [][]pullRequest
	if err := g.api(ctx, g.endpoint("/pulls?"+q.Encode()), &pages, nil, "--paginate", "--slurp"); err != nil {
		return pullRequest{}, err
	}
	if len(pages) == 0 {
		return pullRequest{}, errors.New("provider response lacks a PR list")
	}
	var found pullRequest
	for _, page := range pages {
		if page == nil {
			return pullRequest{}, errors.New("provider response contains an unreadable PR page")
		}
		for _, pr := range page {
			if found.Number != 0 {
				return pullRequest{}, errors.New("multiple PRs match the attempt ref")
			}
			if err := validatePR(pr, r, p); err != nil {
				return pullRequest{}, err
			}
			found = pr
		}
	}
	return found, nil
}

func (g github) createPR(ctx context.Context, r store.LandRequest, p Profile) (pullRequest, error) {
	var pr pullRequest
	body := map[string]string{"head": r.Ref, "base": p.Target, "title": r.Title, "body": marker(r)}
	if err := g.api(ctx, g.endpoint("/pulls"), &pr, body, "--method", "POST"); err != nil {
		return pr, err
	}
	return pr, validatePR(pr, r, p)
}

func (g github) closePR(ctx context.Context, r store.LandRequest, p Profile) (pullRequest, error) {
	var pr pullRequest
	body := map[string]string{"state": "closed"}
	if r.PR <= 0 || r.PRID <= 0 {
		return pr, errors.New("missing recorded PR number or ID")
	}
	if err := g.api(ctx, g.endpoint("/pulls/"+strconv.Itoa(r.PR)), &pr, body, "--method", "PATCH"); err != nil {
		return pr, err
	}
	if err := validatePR(pr, r, p); err != nil {
		return pr, err
	}
	// The update response need not contain the full merge status.
	return g.readPR(ctx, r, p)
}

func (g github) merge(ctx context.Context, r store.LandRequest) int {
	var result struct {
		Merged bool
		SHA    string
	}
	payload := map[string]string{"sha": r.Head, "merge_method": "squash", "commit_title": r.Title, "commit_message": ""}
	if err := g.api(ctx, g.endpoint("/pulls/"+strconv.Itoa(r.PR)+"/merge"), &result, payload, "--method", "PUT"); err != nil {
		var exit providerExit
		if errors.As(err, &exit) {
			return int(exit)
		}
		return 125
	}
	if !result.Merged || !fullSHA.MatchString(result.SHA) {
		return 125
	}
	return 0
}
