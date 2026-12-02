package cli

import (
	"encoding/json"
	"fmt"
	"io"
	"slices"
	"sort"
	"strings"

	"github.com/modulecollective/moe/internal/git"
	"github.com/modulecollective/moe/internal/input"
	"github.com/modulecollective/moe/internal/project"
	"github.com/modulecollective/moe/internal/run"
	"github.com/modulecollective/moe/internal/runcontrol"
	"github.com/modulecollective/moe/internal/runowner"
	"github.com/modulecollective/moe/internal/serve"
)

// ownedPRChecks is evidence from the recorded PR, never inferred from a
// branch name or a historical workflow run. Error means unavailable.
type ownedPRChecks struct {
	Run       string
	PR        string
	State     string
	Head      string
	Mergeable string
	Draft     bool
	Checks    []prCheck
	Error     string
	// MergeHold is the heartbeat's own reason it did not merge this green
	// PR — GitHub's refusal, or a hold it found under the run's guard —
	// carried so the sweep it wakes reads the same exception.
	MergeHold string `json:",omitempty"`
}

type prCheck struct {
	Name    string
	Verdict string
	URL     string
}

func (c prCheck) failed() bool {
	switch c.Verdict {
	case "FAILURE", "ERROR", "TIMED_OUT", "ACTION_REQUIRED":
		return true
	}
	return false
}

// pending is an allow-list for the same reason green is one: a verdict
// GitHub adds later must not turn a board row into a claim. Check-run
// statuses, plus a status context still expected.
func (c prCheck) pending() bool {
	switch c.Verdict {
	case "QUEUED", "IN_PROGRESS", "PENDING", "WAITING", "REQUESTED", "EXPECTED":
		return true
	}
	return false
}

// ciVerdict is what the board row says about this PR's checks: "failed"
// when any check failed (the same rule as actionable), else "pending"
// when any is still running, else "" — green and unknown read the same
// there, so neither crosses to serve. A PR with no checks is not pending,
// or a repo without CI would wait on it forever.
func (p ownedPRChecks) ciVerdict() string {
	if p.Error != "" || p.State != "OPEN" || p.Head == "" {
		return ""
	}
	if slices.ContainsFunc(p.Checks, prCheck.failed) {
		return serve.PRCIFailed
	}
	if slices.ContainsFunc(p.Checks, prCheck.pending) {
		return serve.PRCIPending
	}
	return ""
}

func (p ownedPRChecks) actionable() bool {
	if p.Error != "" || p.State != "OPEN" || p.Head == "" {
		return false
	}
	for _, c := range p.Checks {
		if c.failed() {
			return true
		}
	}
	return false
}

// green is an allow-list: every check passed or deliberately did not
// run, and at least one passed. Pending, cancelled, stale and unknown
// verdicts are neither green nor failures, so they neither merge nor
// trigger repair.
func (p ownedPRChecks) green() bool {
	if p.Error != "" || p.State != "OPEN" || p.Head == "" {
		return false
	}
	passed := false
	for _, c := range p.Checks {
		switch c.Verdict {
		case "SUCCESS":
			passed = true
		case "NEUTRAL", "SKIPPED":
		default:
			return false
		}
	}
	return passed
}

// mergeHold says why the clock must not merge a green owned PR, or ""
// when it may. Local reads only, plus the PR facts already observed; the
// heartbeat asks it before taking the run's guard and again under it, and
// the survey's PR block prints it. It decides only whether to ask GitHub:
// what makes the merge safe is --match-head-commit with the recorded head.
func mergeHold(sc *pulseScan, p ownedPRChecks, owner *runowner.Handle) string {
	md := sc.byKey[p.Run]
	if md == nil || md.Workflow != sdlcWorkflow || md.Status != run.StatusPushed || sc.idx.PRURL[p.Run] != p.PR {
		return "run is no longer a pushed sdlc run with this recorded PR"
	}
	guarded := owner.Owns(sc.root, md.Project, md.ID)
	load := runcontrol.Load
	if guarded {
		// A hold commit may have landed before its checkout publication.
		load = runcontrol.LoadCommitted
	}
	f, err := load(sc.root, md.Project, md.ID)
	if err != nil {
		return "could not read control record: " + err.Error()
	}
	if hold := f.MergeHoldPhrase(); hold != "" {
		return hold
	}
	pj, err := project.Load(sc.root, md.Project)
	if err != nil {
		return "could not read the project: " + err.Error()
	}
	if project.ModeOf(pj) == project.ModePaused {
		return "project is paused; the PR waits for a human"
	}
	if project.ShipOf(pj) != project.ShipPR {
		return "project ships by merge; a PR opened with --pr waits for a human"
	}
	recorded := sc.idx.PRHead[p.Run]
	if recorded == "" {
		return "MoE recorded no head for this PR; a push records one"
	}
	if p.Head != recorded {
		return fmt.Sprintf("PR head %s is not the head MoE shipped (%s)", git.ShortSHA(p.Head), git.ShortSHA(recorded))
	}
	clone, err := sandboxClonePath(sc.local, md)
	if err != nil {
		return "could not find the run's clone: " + err.Error()
	}
	tip, err := git.RevParse(clone, "refs/heads/"+branchPrefix+md.ID)
	if err != nil {
		return "could not read the clone's " + branchPrefix + md.ID + ": " + err.Error()
	}
	if tip != recorded {
		return fmt.Sprintf("the clone's %s%s is at %s, past the shipped head %s; push it first",
			branchPrefix, md.ID, git.ShortSHA(tip), git.ShortSHA(recorded))
	}
	notes, err := input.Load(sc.root, md.Project, md.ID)
	if err != nil {
		return "could not read operator input: " + err.Error()
	}
	if len(notes.Pending()) != 0 {
		return "run has a pending operator note"
	}
	if why := reapHeldReason(md, sc.idx.LastOperatorActivity[p.Run]); why != "" {
		return "run is held — " + why
	}
	if stage := openSessionStage(sc.root, md); stage != "" {
		return "run has an open session at " + stage
	}
	if !guarded {
		if hold := probeRunOwnerHold(sc.local, md); hold != "" {
			return "run " + hold
		}
	}
	if hold := controlHoldPhrase(sc.root, md); hold != "" {
		return "run " + hold
	}
	if p.Draft {
		return "PR is a draft"
	}
	switch p.Mergeable {
	case "MERGEABLE":
		return ""
	case "CONFLICTING":
		return "PR conflicts with its base; a fresh push rebases it"
	default:
		return "GitHub has not computed whether the PR can merge yet"
	}
}

const prCheckFields = "state,url,headRefOid,mergeable,isDraft,statusCheckRollup"

func gatherPRChecks(key, url string) ownedPRChecks {
	p := ownedPRChecks{Run: key, PR: url}
	raw, err := runGH("pr", "view", url, "--json", prCheckFields)
	if err != nil {
		p.Error = err.Error()
		return p
	}
	var v struct {
		State             string
		URL               string
		HeadRefOid        string
		Mergeable         string
		IsDraft           bool
		StatusCheckRollup []struct {
			Type         string `json:"__typename"`
			Name         string
			WorkflowName string
			Context      string
			Status       string
			Conclusion   string
			State        string
			DetailsURL   string
			TargetURL    string
		}
	}
	if err := json.Unmarshal(raw, &v); err != nil {
		p.Error = "parse gh pr view: " + err.Error()
		return p
	}
	if v.URL != url || v.HeadRefOid == "" || (v.State != "OPEN" && v.State != "CLOSED" && v.State != "MERGED") {
		p.Error = "gh pr view returned incomplete or mismatched PR identity"
		return p
	}
	p.State, p.Head, p.Mergeable, p.Draft = v.State, v.HeadRefOid, v.Mergeable, v.IsDraft
	for _, row := range v.StatusCheckRollup {
		var c prCheck
		switch row.Type {
		case "CheckRun":
			if row.Name == "" {
				p.Error = "gh pr view returned an unnamed CheckRun"
				return p
			}
			c.Name, c.URL = row.Name, row.DetailsURL
			if row.WorkflowName != "" {
				c.Name = row.WorkflowName + " / " + c.Name
			}
			c.Verdict = row.Status
			if row.Status == "COMPLETED" {
				c.Verdict = row.Conclusion
			}
		case "StatusContext":
			if row.Context == "" {
				p.Error = "gh pr view returned an unnamed StatusContext"
				return p
			}
			c.Name, c.Verdict, c.URL = row.Context, row.State, row.TargetURL
		default:
			// New rollup variants are unknown evidence, never failures.
			c = prCheck{Name: row.Name, Verdict: "UNKNOWN"}
		}
		if c.Verdict == "" {
			c.Verdict = "UNKNOWN"
		}
		p.Checks = append(p.Checks, c)
	}
	return p
}

func gatherOwnedPRChecks(sc *pulseScan, projectID string, stderr io.Writer) []ownedPRChecks {
	var out []ownedPRChecks
	for _, md := range sc.mds {
		if md.Project != projectID || md.Workflow != sdlcWorkflow || md.Status != run.StatusPushed {
			continue
		}
		key := md.Project + "/" + md.ID
		url := sc.idx.PRURL[key]
		if url == "" {
			continue
		}
		p := gatherPRChecks(key, url)
		if p.Error != "" {
			moePrintf(stderr, "pulse: PR checks: %s: %s\n", key, p.Error)
		}
		out = append(out, p)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Run < out[j].Run })
	return out
}

// Only actionable verdicts enter the wake-up fingerprint. Sorting removes
// API ordering and timestamps; healthy and pending changes spend no turn.
func prFailureSnapshot(prs []ownedPRChecks) string {
	var rows []string
	for _, p := range prs {
		if !p.actionable() {
			continue
		}
		for _, c := range p.Checks {
			if !c.failed() {
				continue
			}
			row, _ := json.Marshal([]string{p.Run, p.PR, p.Head, c.Name, c.URL, c.Verdict})
			rows = append(rows, string(row))
		}
	}
	sort.Strings(rows)
	return strings.Join(rows, "\n")
}

func renderOwnedPRChecks(sc *pulseScan, prs []ownedPRChecks) string {
	if len(prs) == 0 {
		return ""
	}
	var b strings.Builder
	b.WriteString("Checks on PRs owned by pushed runs (current PR rollup):\n")
	for _, p := range prs {
		fmt.Fprintf(&b, "- %s — %s, %s, head %s\n", p.Run, p.PR, p.State, p.Head)
		if p.Error != "" {
			fmt.Fprintf(&b, "  unavailable: %s\n", p.Error)
			continue
		}
		if len(p.Checks) == 0 {
			b.WriteString("  no checks reported (not a green verdict)\n")
		}
		for _, c := range p.Checks {
			fmt.Fprintf(&b, "  %s: %s — %s\n", c.Name, c.Verdict, c.URL)
		}
		for _, a := range sc.idx.CIRepairAttempts[p.Run] {
			kind := "CI repair"
			if a.Note {
				kind = "note follow-up"
			}
			fmt.Fprintf(&b, "  prior %s claim: PR %s, head %s, input IDs %v\n", kind, a.PR, a.Head, a.InputIDs)
		}
		noted := false
		if md := sc.byKey[p.Run]; md != nil {
			fresh, _, _ := ciRepairSpent(sc, md, p)
			noted = len(fresh) != 0
		}
		if noted {
			b.WriteString("  operator note waiting\n")
		}
		if p.actionable() || noted {
			if _, hold := ciRepairEligibility(sc, p); hold != "" {
				fmt.Fprintf(&b, "  repair hold: %s\n", hold)
			}
		}
		if p.green() {
			hold := p.MergeHold
			if hold == "" {
				hold = mergeHold(sc, p, nil)
			}
			if hold != "" {
				fmt.Fprintf(&b, "  merge hold: %s\n", hold)
			}
		}
	}
	return b.String()
}

// The heartbeat hands its exact observation to its child. The child uses
// it for the survey as well as nomination resolution, so exit acknowledges
// only evidence actually offered, even if GitHub changes during a ride.
var heartbeatPRChecks []ownedPRChecks
