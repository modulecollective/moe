package cli

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"

	"github.com/modulecollective/moe/internal/git"
	"github.com/modulecollective/moe/internal/input"
	"github.com/modulecollective/moe/internal/repolock"
	"github.com/modulecollective/moe/internal/run"
	"github.com/modulecollective/moe/internal/runcontrol"
	"github.com/modulecollective/moe/internal/runowner"
	"github.com/modulecollective/moe/internal/session"
	"github.com/modulecollective/moe/internal/trailers"
)

// repairEvidence is this tick's PR row for a pushed run. It does not
// require a failure: a pending note also admits a follow-up, and
// eligibility is what judges the row.
func repairEvidence(prs []ownedPRChecks, key string) (ownedPRChecks, bool) {
	for _, p := range prs {
		if p.Run == key {
			return p, true
		}
	}
	return ownedPRChecks{}, false
}

// This predicate is shared by the docket walk, the ride and the locked
// claim. It does not authorize execution without a live GitHub recheck.
func ciRepairEligibility(sc *boardScan, p ownedPRChecks) ([]int, string) {
	return ciRepairEligibilityExcept(sc, p, "")
}

func ciRepairEligibilityExcept(sc *boardScan, p ownedPRChecks, ownBranch string) ([]int, string) {
	md := sc.byKey[p.Run]
	if md == nil || md.Workflow != sdlcWorkflow || md.Status != run.StatusPushed || sc.idx.PRURL[p.Run] != p.PR {
		return nil, "run is no longer a pushed sdlc run with this recorded PR"
	}
	if p.Error != "" || p.State != "OPEN" || p.Head == "" {
		return nil, "PR is not open or could not be read"
	}
	fresh, spent, err := ciRepairSpent(sc, md, p)
	if err != nil {
		return nil, "could not read operator input: " + err.Error()
	}
	// A follow-up needs something to follow: a failure on an unspent head,
	// or an operator note no claim has used.
	if !p.actionable() && len(fresh) == 0 {
		return nil, "PR has no current actionable failure and no unused operator note"
	}
	if spent {
		return nil, "CI repair attempt already spent for this head; add a fresh operator note to retry"
	}
	if !sc.docketed[p.Run] {
		return nil, "run is not on the docket"
	}
	if why := reapHeldReason(md, sc.idx.LastOperatorActivity[p.Run]); why != "" {
		return nil, "is held — " + why
	}
	// A repair that stopped at quota journals a deferral and yields. The
	// walk and the repair's own re-ask must both hold it, or every tick
	// picks it again and nothing else on the docket rides.
	if hold := quotaWaitHold(sc, md); hold != "" {
		return nil, hold
	}
	if stage := openSessionStageExcept(sc.root, md, ownBranch); stage != "" {
		return nil, "run has an open session at " + stage
	}
	if hold := runOwnerHold(sc.local, md); hold != "" {
		return nil, "run " + hold
	}
	if hold := controlHoldPhrase(sc.root, md); hold != "" {
		return nil, "run " + hold
	}
	return fresh, ""
}

// ciRepairSpent is the durable half of eligibility: the journal's claims
// for this PR head and the run's unspent pending notes. A note-only claim
// spends its note ids, not the head's one CI attempt. Nothing here
// changes without a journal commit, so a spent head stays held across
// ticks and restarts until a note or a new head arrives.
func ciRepairSpent(sc *boardScan, md *run.Metadata, p ownedPRChecks) (fresh []int, spent bool, err error) {
	f, err := input.Load(sc.root, md.Project, md.ID)
	if err != nil {
		return nil, false, err
	}
	used := map[int]bool{}
	attempted := false
	for _, a := range sc.idx.CIRepairAttempts[p.Run] {
		if a.PR == p.PR && a.Head == p.Head && !a.Note {
			attempted = true
		}
		for _, id := range a.InputIDs {
			used[id] = true
		}
	}
	for _, e := range f.Pending() {
		if !used[e.ID] {
			fresh = append(fresh, e.ID)
		}
	}
	return fresh, attempted && len(fresh) == 0, nil
}

func claimCIRepair(root string, observed ownedPRChecks, reserved ...*session.Session) (*run.Metadata, error) {
	ownBranch := ""
	if len(reserved) != 0 {
		ownBranch = reserved[0].Branch
	}
	// Network is outside the short journal lock. The locked half validates
	// everything local against the new snapshot, including competing claims.
	current := gatherPRChecks(observed.Run, observed.PR)
	if current.Error != "" {
		return nil, errors.New(current.Error)
	}
	if current.Head != observed.Head || current.Error != "" || current.State != "OPEN" {
		return nil, errors.New("PR moved, closed, merged, or is unavailable")
	}
	var md *run.Metadata
	err := repolock.With(root, repolock.Options{Purpose: "ci-repair", Run: observed.Run}, func() error {
		sc, ok := newBoardScan(root)
		if !ok {
			return errors.New("could not read current run state")
		}
		ids, hold := ciRepairEligibilityExcept(sc, current, ownBranch)
		if hold != "" {
			return errors.New(hold)
		}
		entries, err := git.Status(root)
		if err != nil {
			return err
		}
		for _, entry := range entries {
			if !entry.Untracked() {
				return fmt.Errorf("journal has uncommitted changes at %s", entry.Path)
			}
		}
		md = sc.byKey[current.Run]
		payload, _ := json.Marshal(run.CIRepairAttempt{PR: current.PR, Head: current.Head, InputIDs: ids, Note: !current.actionable()})
		msg := fmt.Sprintf("Claim CI repair for %s\n\n", current.Run) + trailers.Block{
			Run: md.ID, Project: md.Project, Workflow: md.Workflow, Consent: walkConsent(), CIRepair: string(payload),
		}.String()
		return git.Run(root, "commit", "--allow-empty", "-m", msg)
	})
	return md, err
}

func kickCIRepair(root, key string, prChecks []ownedPRChecks, stdout, stderr io.Writer) int {
	observed, ok := repairEvidence(prChecks, key)
	if !ok {
		moePrintf(stderr, "docket: CI repair %s skipped — no PR evidence from this tick\n", key)
		return 0
	}
	label := followUpLabel(observed)
	projectID, runID, err := splitProjectRun(key)
	if err != nil {
		moePrintf(stderr, "docket: %s: %v\n", label, err)
		return 1
	}
	// Taken before the reload and held through the repair's push, so the
	// planner's busy read cannot be overtaken between scan and start.
	h, err := ownRun(root, projectID, runID, true)
	if runowner.IsBusy(err) {
		moePrintf(stderr, "docket: %s %s skipped — %v\n", label, key, err)
		return 0
	}
	if err != nil {
		moePrintf(stderr, "docket: %s: %v\n", label, err)
		return 1
	}
	defer func() {
		if err := h(); err != nil {
			moePrintf(stderr, "docket: %s: %v\n", label, err)
		}
	}()
	md, err := run.Load(root, projectID, runID)
	if err != nil {
		moePrintf(stderr, "docket: %s %s skipped — %v\n", label, key, err)
		return 0
	}
	code := driveCIRepair(root, md, observed, stdout, stderr)
	switch code {
	case exitYielded:
		moePrintf(stderr, "docket: %s %s yielded to operator control\n", label, key)
	case exitParked:
		// rideParked already named the gate it parked at, or a
		// nothing-to-ship stop printed its own line.
	case 0:
		moePrintf(stderr, "docket: %s %s updated existing PR %s\n", label, key, observed.PR)
	default:
		moePrintf(stderr, "docket: %s %s exited %d\n", label, key, code)
	}
	return code
}

// A repair is one bounded same-run continuation. Ordinary cascade terminal
// guards stay intact. The repair is a build turn whose canvases must be
// stamped ready (the derived gate) before a fresh review runs; neither old
// passes nor a push recovery can skip those checks.
func driveCIRepair(root string, md *run.Metadata, p ownedPRChecks, stdout, stderr io.Writer) (code int) {
	claimed := false
	// stopped is the repair step under way: a stop is the outcome of a
	// finish the operator asked for during the repair.
	stopped := "build"
	// gateStop marks a stop at a gate after a stage turn that ran cleanly:
	// the repair parked on its canvas, nothing failed.
	gateStop := false
	// nothingToShip marks a stop after every turn ran cleanly and found
	// nothing to push: no repair commit, or a nominated close. Clean for
	// the backoff like a gate stop; the spent attempt and the gate's prSeen
	// acknowledgement keep the head from being re-picked.
	nothingToShip := false
	wf, _ := LookupWorkflow(md.Workflow)
	label := followUpLabel(p)
	if clockQuota != nil {
		previous := clockQuota.repairClaimed
		defer func() { clockQuota.repairClaimed = previous }()
	}
	defer func() {
		if claimed && code == exitQuotaDeferred {
			moePrintf(stderr, "%s: stopped for quota after claim; attempt remains spent and requires operator recovery or fresh input\n", label)
			code = 1
		} else if claimed && code != 0 {
			moePrintf(stderr, "%s: stopped; attempt remains spent\n", label)
		}
		finishWalkStopped(root, md, cascadeResult{ran: []cascadeStepResult{{stage: stopped}}}, code, stderr)
		// After the message and the finish settlement, which both report
		// the stop as exit 1: only the sweep's backoff reads it as parked.
		if gateStop {
			code = rideParked(root, wf, md, cascadeResult{ran: []cascadeStepResult{{stage: stopped}}}, code, stderr)
		}
		if nothingToShip {
			code = exitParked
		}
	}()
	clone, err := sandboxClonePath(root, md)
	if err != nil {
		moePrintf(stderr, "%s: %v\n", label, err)
		return 1
	}
	var kickoff strings.Builder
	if p.actionable() {
		fmt.Fprintf(&kickoff, "Repair failing CI on the existing PR %s at head %s. Continue this run and branch.\n", p.PR, p.Head)
		for _, c := range p.Checks {
			if c.failed() {
				fmt.Fprintf(&kickoff, "- %s: %s — %s\n", c.Name, c.Verdict, c.URL)
			}
		}
		kickoff.WriteString("\nInvestigate the linked failures, fix and commit. Record the verification in the build test.md and stamp both build canvases ready. A fresh review turn follows, then this PR is updated. Operator input is delivered through the normal run input channel.\n")
	} else {
		fmt.Fprintf(&kickoff, "The operator left a note on this pushed run; its PR %s is open at head %s. Continue this run and branch.\n", p.PR, p.Head)
		kickoff.WriteString("\nThe note arrives through the normal run input channel. Act on it, commit, record the verification in the build test.md and stamp both build canvases ready. A fresh review turn follows, then this same PR is updated. Do not run `git push`.\n")
	}
	if code := runStageSession(md.Project, md.ID, "build", stageSessionOpts{
		ValidateEntry: sdlcSessionEntry,
		HarvestOnExit: true,
		NeedsSandbox:  true, Headless: true, InitialPrompt: kickoff.String(), NextStageOverride: "review",
		ExtraStagePaths: stageCommitPathsPresent,
		AfterAdmission: func(sess *session.Session) error {
			if _, err := claimCIRepair(root, p, sess); err != nil {
				return err
			}
			claimed = true
			if clockQuota != nil {
				clockQuota.repairClaimed = true
			}
			moePrintf(stderr, "docket: %s %s claimed for head %s\n", label, p.Run, p.Head)
			return repolock.With(root, repolock.Options{Purpose: "ci-repair-refresh", Run: p.Run}, func() error { return session.Reconcile(sess) })
		},
	}, stdout, stderr); code != 0 {
		return code
	}
	after, err := git.RevParse(clone, "refs/heads/"+branchPrefix+md.ID)
	if err != nil {
		moePrintf(stderr, "%s: %v\n", label, err)
		return 1
	}
	// Against the PR's head, not the tip before the turn: a clone already
	// ahead of its PR (a hand fix, then a note saying "ship it") has
	// something to ship even when this turn adds no commit.
	if after == p.Head || stageNominatedClose(root, md, "build") {
		nothingToShip = true
		moePrintf(stderr, "%s: build left the branch at the PR head or nominated close; keeping the pushed run and spent attempt\n", label)
		return 1
	}
	if code := requireStageReady(root, md, "build", stderr); code != 0 {
		gateStop = true
		return code
	}
	dispatcher := lookupCascadeDispatcher(md.Workflow)
	for _, stage := range []string{"review"} {
		stopped = stage
		if code := dispatcher(stage, md.Project, md.ID, true, stdout, stderr); code != 0 {
			return code
		}
		if ok, code := checkCascadeStageGate(wf, md, stage, stderr); !ok {
			gateStop = true
			return code
		}
		if stageNominatedClose(root, md, stage) {
			nothingToShip = true
			moePrintf(stderr, "%s: stage nominated close; keeping the existing PR\n", label)
			return 1
		}
	}
	stopped = "push"
	if cc := controlCheckpoint(root, md, "push", stderr); cc != 0 {
		return cc
	}
	// A finish asked during the repair ships through the repair's own PR
	// route: record it as applied before the push, done once it lands.
	finish, finishing := openFinish(root, md)
	if finishing {
		markFinishInFlight(finish.ID, true)
		defer markFinishInFlight(finish.ID, false)
		if err := runcontrol.Settle(root, md.Project, md.ID, finish.ID, runcontrol.Settlement{
			State: runcontrol.StateApplied, Boundary: "push",
		}, walkConsent()); err != nil {
			moePrintf(stderr, "control: finish %s: %v — not pushing\n", finish.ID, err)
			return 1
		}
	}
	// Force the PR route even if the project's default changed during the
	// ride. The push revalidates the recorded PR again after hooks, before
	// moving the remote, and cannot fall back to creating a replacement PR.
	code, err = pushFromCascade(md.Workflow, []string{"--pr", md.Project + "/" + md.ID}, pushRunOptions{
		Headless: true, RepairPR: p.PR, RepairHead: p.Head,
	}, stdout, stderr)
	if err != nil {
		moePrintf(stderr, "%s: %v; attempt remains spent\n", label, err)
		if code == 0 {
			code = 1
		}
	}
	if finishing {
		s := runcontrol.Settlement{State: runcontrol.StateCompleted, Boundary: "push", Outcome: "shipped: " + label + " updated the existing PR"}
		if code != 0 {
			s.State, s.Outcome = runcontrol.StateFailed, fmt.Sprintf("%s push stopped (exit %d)", label, code)
		}
		settleControl(root, md, finish.ID, s, stderr)
	}
	return code
}

// followUpLabel names a PR follow-up in its log lines: a CI repair when
// the PR has a current failure, else the ride of an operator note.
func followUpLabel(p ownedPRChecks) string {
	if p.actionable() {
		return "CI repair"
	}
	return "note follow-up"
}
