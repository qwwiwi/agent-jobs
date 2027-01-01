package jobs

import (
	"encoding/json"
	"fmt"
	"slices"
	"strings"

	"github.com/qwwiwi/agent-jobs/internal/checklist"
	"github.com/qwwiwi/agent-jobs/internal/store"
)

// release_check (Wave F, F7): it answers whether the code at a commit may ship under the repository's
// approved checklist. PASS only when every condition holds; a missing, unreadable or ambiguous record
// fails its condition (fail closed). Its one write is the pass record the merge hook reads (F9 (b),
// store.ReleasePass): stored on a pass, removed for the repository and sha on any other answer.

// Release-check condition names, in the order they are reported.
const (
	ReleaseApproval      = "approval"
	ReleaseManifestCheck = "manifest_check"
	ReleaseVerdict       = "verdict"
	ReleaseRequirements  = "requirements"
	ReleaseUnmapped      = "unmapped_brief"
	ReleaseBlind         = "enforced_blind"
)

// ReleaseConditions lists the conditions in report order. There is no family condition (owner decision
// 2026-10-26, msg 68041): the judge's independence is that it is a separate blind job of any model; the
// judge's and the coders' families are reported as information (JudgeFamily, CoderFamilies, SameFamily).
// suspect_tests is no condition either (#106, owner decision 2026-10-27): a test whose behaviour depends
// on a live model's choice can never be proven offline, so the judge's suspect tests are a non-blocking
// warning (ReleaseCheckResult.NeedsLiveCheck).
var ReleaseConditions = []string{ReleaseApproval, ReleaseManifestCheck, ReleaseVerdict, ReleaseRequirements, ReleaseUnmapped,
	ReleaseBlind}

// ReleaseCondition is one condition of release_check and whether it holds.
type ReleaseCondition struct {
	Name   string `json:"name"`
	OK     bool   `json:"ok"`
	Detail string `json:"detail,omitempty"`
}

// ReleaseRequirement is one live requirement as release_check saw it.
type ReleaseRequirement struct {
	ID string `json:"id"`
	// Verdict is the judge's ("" = none).
	Verdict       string `json:"verdict"`
	PlaceholderOK bool   `json:"placeholder_ok,omitempty"`
	// Waived: an owner waiver bound to this checklist hash and version covers it (any sha).
	Waived      bool   `json:"waived,omitempty"`
	WaiverQuote string `json:"waiver_quote,omitempty"`
	// Accepted: met, placeholder on a placeholder-ok row, or waived.
	Accepted bool `json:"accepted"`
	// CoveredBy are the succeeded feature jobs whose covers name it (informational: no condition reads it).
	CoveredBy []string `json:"covered_by"`
}

// ReleaseFeatureJob is a feature job of the checklist: a fix or general job of the repository started
// with size large (F9 (a)) whose covers name the checklist id (DEVIATIONS #34, #36). The reported coder
// families count only the succeeded ones (owner decision 2026-10-25); they are information, not a
// condition (owner decision 2026-10-26).
type ReleaseFeatureJob struct {
	ID     string   `json:"id"`
	Kind   string   `json:"kind"`
	Status string   `json:"status"`
	Family string   `json:"family"`
	Covers []string `json:"covers"`
	// LiveCovers are its covers that are live requirements of the approved checklist.
	LiveCovers []string `json:"live_covers"`
}

// ReleaseCheckResult is release_check's answer.
type ReleaseCheckResult struct {
	Pass            bool   `json:"pass"`
	Repo            string `json:"repo"`
	SHA             string `json:"sha"`
	ChecklistID     string `json:"checklist_id"`
	Version         int    `json:"version"`
	ChecklistSHA256 string `json:"checklist_sha256"`
	// Accepted of Live requirements are accepted (met, placeholder where placeholder-ok, or waived).
	Accepted     int                  `json:"accepted"`
	Live         int                  `json:"live"`
	Conditions   []ReleaseCondition   `json:"conditions"`
	Requirements []ReleaseRequirement `json:"requirements"`
	FeatureJobs  []ReleaseFeatureJob  `json:"feature_jobs"`
	// VerdictJob is the judge job whose verdict was read (the latest for the sha); Verdicts counts the
	// verdicts for the sha at this checklist version and hash (all must agree, each from a judge job that
	// ended succeeded at the verdict's attempt, each with that attempt's manifest-check at exit 0).
	VerdictJob string `json:"verdict_job,omitempty"`
	Verdicts   int    `json:"verdicts"`
	// JudgeFamily, CoderFamilies (of the succeeded feature jobs, recomputed now) and SameFamily (the
	// judge shares a coder's family) are information only: no condition reads them (owner decision
	// 2026-10-26, msg 68041). FamilyNote says it in one line.
	JudgeFamily   string   `json:"judge_family,omitempty"`
	CoderFamilies []string `json:"coder_families"`
	SameFamily    bool     `json:"same_family"`
	FamilyNote    string   `json:"family_note,omitempty"`
	// ManifestCheck is the record of the latest verdict's attempt (without a verdict: the latest for the sha).
	ManifestCheck *store.ManifestCheck `json:"manifest_check"`
	Mismatches    []string             `json:"mismatches"`
	// NeedsLiveCheck are the suspect tests of the counted verdicts for the sha (all of them, each once):
	// a warning, not a mismatch (#106); the check passes with them when every condition holds.
	NeedsLiveCheck []string `json:"needs_live_check"`
	// GateRetirement is the audit record of the repository's standing retirement from the merge gate
	// (absent when it is not retired): information, no condition reads it.
	GateRetirement *MergeGateRetirement `json:"gate_retirement,omitempty"`
	// OwnerLine is the one line for the owner: «Acceptance: N of M» or «Acceptance: N of M, mismatch: …»,
	// followed by «; live check needed: K test(s)» when NeedsLiveCheck is not empty.
	OwnerLine string `json:"owner_line"`
	// approvalSeq is the seq of the approval the check read (once) and checked: its pass ships only that
	// approval (#99), also when the checklist is re-approved before the pass is stored.
	approvalSeq int64
}

// maxReleaseReason bounds one mismatch reason.
const maxReleaseReason = 160

// ReleaseCheck is release_check(repo, sha) (and `agent-jobs gate release-check`). An error is returned
// only for a bad argument or an unreadable store or work tree; every missing record is a failed
// condition in the result. A pass is recorded for the merge hook (F9 (b)); any other answer removes the
// repository's passes for the sha, so the latest run decides. A pass whose record cannot be stored is an
// error: the hook would not see it.
func (m *Manager) ReleaseCheck(repo, sha string) (*ReleaseCheckResult, error) {
	return m.recordReleaseCheck(repo, sha, "")
}

func (m *Manager) recordReleaseCheck(repo, sha, objects string) (*ReleaseCheckResult, error) {
	out, err := m.releaseCheckAt(repo, sha, objects)
	if err != nil {
		return nil, err
	}
	if out.GateRetirement, err = m.gateRetirement(out.Repo); err != nil {
		return nil, err
	}
	if !out.Pass {
		if err := m.Store.DropReleasePasses(out.Repo, out.SHA); err != nil {
			return nil, fmt.Errorf("release_check did not pass, and the earlier pass record could not be removed: %w", err)
		}
		return out, nil
	}
	if err := m.RecordGateNames(out.Repo); err != nil {
		return nil, fmt.Errorf("release_check passed, but the remote names for the merge hook could not be stored: %w", err)
	}
	if err := m.Store.PutReleasePass(store.ReleasePass{Repo: out.Repo, SHA: out.SHA, ChecklistID: out.ChecklistID,
		Version: out.Version, ChecklistSHA256: out.ChecklistSHA256, VerdictJob: out.VerdictJob, CreatedAt: m.Now(),
		ApprovalSeq: out.approvalSeq}); err != nil {
		return nil, fmt.Errorf("release_check passed, but its record for the merge hook could not be stored: %w", err)
	}
	return out, nil
}

// releaseCheck computes release_check without writing anything.
func (m *Manager) releaseCheck(repo, sha string) (*ReleaseCheckResult, error) {
	return m.releaseCheckAt(repo, sha, "")
}

func (m *Manager) releaseCheckAt(repo, sha, objects string) (*ReleaseCheckResult, error) {
	top, main, err := ChecklistRepo(repo)
	if err != nil {
		return nil, err
	}
	sha = strings.TrimSpace(sha)
	if objects == "" {
		objects = main
	}
	if err := CheckCommit(objects, sha); err != nil {
		return nil, fmt.Errorf("release_check: %w", err)
	}
	out := &ReleaseCheckResult{Repo: main, SHA: sha, Requirements: []ReleaseRequirement{}, FeatureJobs: []ReleaseFeatureJob{},
		CoderFamilies: []string{}, Mismatches: []string{}, NeedsLiveCheck: []string{}}
	conds := map[string]ReleaseCondition{}
	set := func(name string, ok bool, format string, a ...any) {
		conds[name] = ReleaseCondition{Name: name, OK: ok, Detail: RedactPrintable(fmt.Sprintf(format, a...), 600)}
	}
	defer func() {
		out.Conditions = make([]ReleaseCondition, 0, len(ReleaseConditions))
		out.Pass = true
		for _, n := range ReleaseConditions {
			c, ok := conds[n]
			if !ok {
				c = ReleaseCondition{Name: n, Detail: "not checked: the checklist is not approved"}
			}
			out.Conditions = append(out.Conditions, c)
			out.Pass = out.Pass && c.OK
			if !c.OK && n != ReleaseRequirements {
				out.Mismatches = append(out.Mismatches, n+" — "+RedactPrintable(c.Detail, maxReleaseReason))
			}
		}
		out.OwnerLine = fmt.Sprintf("Acceptance: %d of %d", out.Accepted, out.Live)
		if !out.Pass {
			out.OwnerLine += ", mismatch: " + strings.Join(out.Mismatches, "; ")
		}
		if len(out.NeedsLiveCheck) > 0 {
			out.OwnerLine += fmt.Sprintf("; live check needed: %d test(s)", len(out.NeedsLiveCheck))
		}
	}()

	c, brief, why, err := m.releaseChecklist(top)
	if err != nil {
		return nil, err
	}
	if why != "" {
		set(ReleaseApproval, false, "%s", why)
		return out, nil
	}
	out.ChecklistID, out.Version, out.Live = c.ID, c.Version, len(c.LiveIDs())
	approved, hash, reason, last, err := m.ChecklistStatus(main, c, brief)
	if err != nil {
		return nil, err
	}
	out.ChecklistSHA256 = hash
	switch {
	case last == nil:
		set(ReleaseApproval, false, "the repository has no stored owner approval")
		return out, nil
	case !approved:
		set(ReleaseApproval, false, "checklist %s version %d is not approved: %s", c.ID, c.Version, reason)
		return out, nil
	case last.ChecklistID != c.ID || last.Version != c.Version || last.ChecklistSHA256 != hash:
		set(ReleaseApproval, false, "the latest approval is of %s version %d, not of the checklist as it is", last.ChecklistID, last.Version)
		return out, nil
	}
	set(ReleaseApproval, true, "checklist %s version %d approved, hash unchanged", c.ID, c.Version)
	out.approvalSeq = last.Seq
	live := c.LiveIDs()
	if len(live) == 0 {
		set(ReleaseRequirements, false, "the checklist has no live requirements")
	}

	// The verdicts for this sha at the approved checklist id and version (and hash): the latest is read,
	// and every other one must agree with it, so no verdict is passed over by judging again.
	all, err := m.Store.VerdictsAt(main, c.ID, c.Version, sha)
	if err != nil {
		return nil, err
	}
	var verdicts []*store.JudgeVerdict
	for _, v := range all {
		if v.ChecklistSHA256 == hash {
			verdicts = append(verdicts, v)
		}
	}
	out.Verdicts = len(verdicts)
	var latest *store.JudgeVerdict
	var lo *JudgeOutput
	if len(verdicts) == 0 {
		set(ReleaseVerdict, false, "no judge verdict for %s at checklist %s version %d", shortSHA(sha), c.ID, c.Version)
	} else {
		latest = verdicts[len(verdicts)-1]
		out.VerdictJob = latest.JobID
		if lo, err = verdictOutput(latest); err != nil {
			set(ReleaseVerdict, false, "verdict of job %s unreadable: %v", latest.JobID, err)
			lo = nil
		} else if why := m.verdictJobsWhy(verdicts); why != "" {
			set(ReleaseVerdict, false, "%s", why)
		} else if why := verdictsDisagree(verdicts, lo); why != "" {
			set(ReleaseVerdict, false, "ambiguous: %s", why)
		} else {
			set(ReleaseVerdict, true, "job %s (%d verdict(s) for this sha, all agree)", latest.JobID, len(verdicts))
		}
		out.NeedsLiveCheck = liveChecks(verdicts)
	}

	// The manifest-check record (F5) of every counted verdict's attempt, so a red run is not passed over
	// by judging again; without a verdict, the latest record for the sha. Any red record for the sha at
	// the approved checklist id, version and hash fails it too, so a red run whose judge was cancelled or
	// stored no verdict is not passed over either.
	red, err := m.Store.RedManifestCheck(main, sha, c.ID, c.Version, hash)
	if err != nil {
		return nil, err
	}
	if latest == nil {
		mc, err := m.Store.LatestManifestCheck(main, sha)
		if err != nil {
			return nil, err
		}
		out.ManifestCheck = mc
		if why := manifestRecordWhy(mc, "", sha); why != "" {
			set(ReleaseManifestCheck, false, "%s", why)
		} else if red != nil {
			set(ReleaseManifestCheck, false, "%s", manifestRecordWhy(red, red.JobID, sha))
		} else {
			set(ReleaseManifestCheck, true, "%s exit 0 (job %s)", mc.Script, mc.JobID)
		}
	} else {
		why := ""
		for _, v := range verdicts {
			mc, err := m.Store.ManifestCheckByJob(v.JobID, v.Attempt)
			if err != nil {
				return nil, err
			}
			if v == latest {
				out.ManifestCheck = mc
			}
			if why == "" {
				why = manifestRecordWhy(mc, v.JobID, sha)
			}
		}
		if why == "" && red != nil {
			why = manifestRecordWhy(red, red.JobID, sha)
		}
		if why != "" {
			set(ReleaseManifestCheck, false, "%s", why)
		} else {
			set(ReleaseManifestCheck, true, "%s exit 0 (job %s; %d judge attempt(s), each exit 0)", out.ManifestCheck.Script, latest.JobID,
				len(verdicts))
		}
	}

	waivers, err := m.Store.Waivers(main, c.ID, hash, c.Version)
	if err != nil {
		return nil, err
	}
	coders, familyOf, err := familyCoders(m.Store, main, c.ID)
	if err != nil {
		return nil, err
	}
	var reqMismatch []string
	for _, id := range live {
		row, _ := c.Row(id)
		r := ReleaseRequirement{ID: id, PlaceholderOK: row.PlaceholderOK, CoveredBy: []string{}}
		for _, w := range waivers {
			// Bound to the checklist id, hash and version (Waivers) and the requirement, not to a commit
			// (owner decision 2026-10-25): a fix commit after the waiver does not void it. Waivers lists the
			// oldest first, so the newest quote is the one kept.
			if w.Requirement == id {
				r.Waived, r.WaiverQuote = true, RedactPrintable(w.Quote, 300)
			}
		}
		for _, cj := range coders {
			if cj.Status == store.StatusSucceeded && slices.Contains(cj.Covers, id) {
				r.CoveredBy = append(r.CoveredBy, cj.ID)
			}
		}
		why := ""
		if lo != nil {
			var found []JudgeRequirement
			for _, jr := range lo.Requirements {
				if jr.ID == id {
					found = append(found, jr)
				}
			}
			if len(found) == 1 {
				r.Verdict = found[0].Verdict
				why = r.Verdict
				if n := strings.TrimSpace(found[0].Note); n != "" {
					why += ": " + n
				}
			} else {
				why = fmt.Sprintf("the verdict lists it %d times", len(found))
			}
		} else {
			why = "no readable verdict"
		}
		r.Accepted = r.Verdict == "met" || r.Verdict == "placeholder" && r.PlaceholderOK || r.Waived && r.Verdict != ""
		if r.Accepted {
			out.Accepted++
		} else {
			reqMismatch = append(reqMismatch, id+" — "+RedactPrintable(why, maxReleaseReason))
		}
		out.Requirements = append(out.Requirements, r)
	}
	out.Mismatches = append(out.Mismatches, reqMismatch...)
	if _, done := conds[ReleaseRequirements]; !done {
		if len(reqMismatch) == 0 {
			set(ReleaseRequirements, true, "%d of %d accepted", out.Accepted, len(live))
		} else {
			set(ReleaseRequirements, false, "%d of %d accepted", out.Accepted, len(live))
		}
	}

	switch {
	case lo == nil:
		set(ReleaseUnmapped, false, "no readable verdict")
	case len(lo.UnmappedBrief) == 0:
		set(ReleaseUnmapped, true, "empty")
	default:
		set(ReleaseUnmapped, false, "%d entr(ies): %s", len(lo.UnmappedBrief), quoteList(lo.UnmappedBrief[:min(len(lo.UnmappedBrief), 3)]))
	}

	if latest == nil {
		set(ReleaseBlind, false, "no verdict")
	} else if latest.EnforcedBlind {
		set(ReleaseBlind, true, "the judge was held to its input by the guard")
	} else {
		set(ReleaseBlind, false, "the judge (runner %s) was not blind by enforcement", latest.JudgeRunner)
	}

	// The families, recomputed now (the verdict's are a snapshot taken when it was stored), as
	// information only (owner decision 2026-10-26, msg 68041): a same-family verdict passes. Only the
	// succeeded feature jobs count (familyCoders, owner decision 2026-10-25).
	var same []string
	for _, cj := range familyOf {
		f := ModelFamily(cj.Runner, cj.Model)
		if !slices.Contains(out.CoderFamilies, f) {
			out.CoderFamilies = append(out.CoderFamilies, f)
		}
		if latest != nil && f == ModelFamily(latest.JudgeRunner, latest.JudgeModel) {
			same = append(same, cj.ID)
		}
	}
	if latest != nil {
		out.JudgeFamily = ModelFamily(latest.JudgeRunner, latest.JudgeModel)
		out.SameFamily = len(same) > 0
		switch {
		case len(familyOf) == 0:
			out.FamilyNote = fmt.Sprintf("judge %s; no succeeded feature job covers checklist %s (information only)", out.JudgeFamily, c.ID)
		case out.SameFamily:
			out.FamilyNote = RedactPrintable(fmt.Sprintf("judge %s (model %s) shares its family with coder job(s) %s (information only)",
				out.JudgeFamily, latest.JudgeModel, strings.Join(same, ", ")), 600)
		default:
			out.FamilyNote = fmt.Sprintf("judge %s, coders %s (information only)", out.JudgeFamily, strings.Join(out.CoderFamilies, ", "))
		}
	}

	// The feature jobs and their covers, informational only: the trace condition was cut (owner decision
	// 2026-10-25), CoveredBy and LiveCovers stay for the owner's view.
	for _, cj := range coders {
		fj := ReleaseFeatureJob{ID: cj.ID, Kind: cj.Kind, Status: cj.Status, Family: ModelFamily(cj.Runner, cj.Model),
			Covers: nonNilSlice(cj.Covers), LiveCovers: []string{}}
		for _, id := range cj.Covers {
			if slices.Contains(live, id) {
				fj.LiveCovers = append(fj.LiveCovers, id)
			}
		}
		out.FeatureJobs = append(out.FeatureJobs, fj)
	}
	return out, nil
}

// releaseChecklist reads and parses the work tree's checklist (redacted) and BRIEF.md; why says what is
// missing ("" = both read).
func (m *Manager) releaseChecklist(top string) (c *checklist.Checklist, brief []byte, why string, err error) {
	f, err := m.readWorkTreeBrief(top)
	if err != nil {
		return nil, nil, "", err
	}
	if f.Checklist == nil {
		return nil, nil, "the work tree has no " + checklist.ChecklistRel, nil
	}
	if f.Brief == nil {
		return nil, nil, "the work tree has no " + checklist.BriefRel, nil
	}
	text, _ := Redact(string(f.Checklist))
	if c, err = checklist.Parse(text); err != nil {
		return nil, nil, fmt.Sprintf("%s does not parse: %v", checklist.ChecklistRel, err), nil
	}
	return c, f.Brief, "", nil
}

// verdictJobsWhy is why a verdict for the sha does not count ("" = each does): each must come from a
// judge job whose row ended succeeded at the verdict's attempt.
func (m *Manager) verdictJobsWhy(vs []*store.JudgeVerdict) string {
	for _, v := range vs {
		j, err := m.Store.Get(v.JobID)
		switch {
		case err != nil:
			return fmt.Sprintf("the verdict of job %s: the job row is unreadable: %v", v.JobID, err)
		case j.Kind != KindJudge:
			return fmt.Sprintf("the verdict of job %s: the job is a %s job, not a judge", v.JobID, j.Kind)
		case j.Status != store.StatusSucceeded:
			return fmt.Sprintf("the verdict of job %s: the job is %s, not succeeded", v.JobID, j.Status)
		case j.Attempt != v.Attempt:
			return fmt.Sprintf("the verdict of job %s is of attempt %d, the job ended attempt %d", v.JobID, v.Attempt, j.Attempt)
		}
	}
	return ""
}

// manifestRecordWhy is why a manifest-check record does not let the sha ship ("" = it does): none (of
// judge job when named), one for another sha, or a non-zero exit.
func manifestRecordWhy(mc *store.ManifestCheck, job, sha string) string {
	switch {
	case mc == nil && job != "":
		return fmt.Sprintf("no manifest-check record of judge job %s", job)
	case mc == nil:
		return fmt.Sprintf("no manifest-check record for %s", shortSHA(sha))
	case mc.SHA != sha:
		return fmt.Sprintf("the record of job %s is for %s, not %s", mc.JobID, shortSHA(mc.SHA), shortSHA(sha))
	case mc.ExitCode != 0:
		return fmt.Sprintf("%s exited %d (job %s)", mc.Script, mc.ExitCode, mc.JobID)
	}
	return ""
}

// verdictOutput decodes a stored verdict's block.
func verdictOutput(v *store.JudgeVerdict) (*JudgeOutput, error) {
	b, err := json.Marshal(v.Verdict)
	if err != nil {
		return nil, err
	}
	var o JudgeOutput
	if err := json.Unmarshal(b, &o); err != nil {
		return nil, err
	}
	return &o, nil
}

// liveChecks are the suspect tests of the verdicts vs, each once, in the order first listed (redacted,
// one line each): the tests the owner checks on a live run (#106). An unreadable verdict adds none (the
// verdict condition fails on it).
func liveChecks(vs []*store.JudgeVerdict) []string {
	out := []string{}
	for _, v := range vs {
		o, err := verdictOutput(v)
		if err != nil {
			continue
		}
		for _, s := range o.SuspectTests {
			if s = RedactPrintable(s, maxReleaseReason); s != "" && !slices.Contains(out, s) {
				out = append(out, s)
			}
		}
	}
	return out
}

// verdictsDisagree is why the verdicts for one sha and checklist version do not agree with the latest
// one's block lo ("" = they agree): a requirement judged differently, or unmapped_brief empty in one and
// not in the other. suspect_tests may differ (#106): they block nothing, and liveChecks lists them all.
func verdictsDisagree(vs []*store.JudgeVerdict, lo *JudgeOutput) string {
	want := map[string]string{}
	for _, r := range lo.Requirements {
		want[r.ID] = r.Verdict
	}
	latest := vs[len(vs)-1]
	for _, v := range vs[:len(vs)-1] {
		o, err := verdictOutput(v)
		if err != nil {
			return fmt.Sprintf("verdict of job %s unreadable: %v", v.JobID, err)
		}
		got := map[string]string{}
		for _, r := range o.Requirements {
			got[r.ID] = r.Verdict
		}
		ids := make([]string, 0, len(want)+len(got))
		for id := range want {
			ids = append(ids, id)
		}
		for id := range got {
			if _, ok := want[id]; !ok {
				ids = append(ids, id)
			}
		}
		slices.Sort(ids)
		for _, id := range ids {
			if got[id] != want[id] {
				return fmt.Sprintf("jobs %s and %s disagree on %s (%q, %q)", v.JobID, latest.JobID, id, got[id], want[id])
			}
		}
		if (len(o.UnmappedBrief) == 0) != (len(lo.UnmappedBrief) == 0) {
			return fmt.Sprintf("jobs %s and %s disagree on unmapped_brief", v.JobID, latest.JobID)
		}
	}
	return ""
}
