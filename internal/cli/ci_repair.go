package cli

import (
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"
	"time"

	"github.com/modulecollective/moe/internal/docket"
	"github.com/modulecollective/moe/internal/git"
	"github.com/modulecollective/moe/internal/input"
	"github.com/modulecollective/moe/internal/journal"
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

type repairDecision struct {
	ids       []int
	hold      string
	exhausted bool
	noWork    bool
	// wait names what clears hold with no operator act (a wait* word), or
	// "" when the hold needs the operator. The docket walk reads it.
	wait string
}

var ciRepairNow = time.Now

// ciRepairLimit is how many automatic CI repairs each PR may claim before
// it waits for an operator note. Fixed: a var only so tests can shorten it.
var ciRepairLimit = 3

const ciRepairEntryStage = "build"

// The docket and the locked claim use the same eligibility decision.
func ciRepairEligibility(sc *boardScan, p ownedPRChecks, ownBranch string) repairDecision {
	md := sc.byKey[p.Run]
	if md == nil || md.Workflow != sdlcWorkflow || md.Status != run.StatusPushed || sc.idx.PRURL[p.Run] != p.PR {
		return repairDecision{hold: "run is no longer a pushed sdlc run with this recorded PR"}
	}
	if p.Error == "" && p.State == "MERGED" {
		// The next reconcile flips the run to merged.
		return repairDecision{hold: "PR is merged; the run settles on the next reconcile", wait: waitMerge}
	}
	if p.Error != "" || p.State != "OPEN" || p.Head == "" {
		return repairDecision{hold: "PR is not open or could not be read"}
	}
	f, err := input.Load(sc.root, md.Project, md.ID)
	if err != nil {
		return repairDecision{hold: "could not read operator input: " + err.Error()}
	}
	history := ciRepairHistory(sc.idx.CIRepairAttempts[p.Run], p.PR)
	var fresh []int
	for _, e := range f.Pending() {
		if !history.used[e.ID] {
			fresh = append(fresh, e.ID)
		}
	}
	failing := p.actionable()
	if !failing && len(fresh) == 0 {
		return repairDecision{noWork: true, hold: "PR has no current actionable failure and no unused operator input"}
	}
	if !sc.docketed[p.Run] {
		return repairDecision{hold: "run is not on the docket"}
	}
	if why := reapHeldReason(md, sc.idx.LastOperatorActivity[p.Run]); why != "" {
		return repairDecision{hold: "is held — " + why}
	}
	if hold, quota := quotaWaitHold(sc, md, time.Now()); hold != "" {
		d := repairDecision{hold: hold}
		if quota {
			d.wait = waitQuota
		}
		return d
	}
	if stage := openSessionStageExcept(sc.root, md, ownBranch); stage != "" {
		return repairDecision{hold: "run has an open session at " + stage, wait: waitCIRepair}
	}
	if hold := runOwnerHold(sc.root, md); hold != "" {
		d := repairDecision{hold: "run " + hold}
		if hold == runOwnerBusyHold {
			d.wait = waitCIRepair
		}
		return d
	}
	if hold := controlHoldPhrase(sc.root, md); hold != "" {
		return repairDecision{hold: "run " + hold}
	}

	if !failing {
		return repairDecision{ids: fresh}
	}
	if len(fresh) == 0 {
		park := history.latest.Park
		if history.latest.ID != "" && !history.latest.Settled {
			park = ciRepairUnsettled
		}
		if !history.latest.Bounded && !history.latest.Note && history.latest.Head == p.Head {
			park = "legacy CI repair attempt already spent for this head"
		}
		if history.count >= ciRepairLimit {
			reason := fmt.Sprintf("waiting for operator input — %d of %d automatic CI repair attempts used", history.count, ciRepairLimit)
			if park != "" {
				reason += " (" + park + ")"
			}
			return repairDecision{exhausted: true, hold: reason + "; give it fresh input with `moe input add " + p.Run + "`"}
		}
		if park != "" {
			return repairDecision{hold: park + "; give it fresh input to retry"}
		}
	}
	if history.count > 0 {
		due := history.lastFailure.Add(ciRepairDelay(history.count))
		if ciRepairNow().Before(due) {
			return repairDecision{hold: "CI repair retry due at " + due.Local().Format("2006-01-02 15:04:05 MST"), wait: waitCIRepair}
		}
	}
	return repairDecision{ids: fresh}
}

// A claim holds until its driver records an outcome, so a worker that
// dies anywhere after claiming leaves the repair parked.
const ciRepairUnsettled = "CI repair stopped before recording its outcome"

type repairHistory struct {
	latest      run.CIRepairAttempt
	count       int
	lastFailure time.Time
	used        map[int]bool
}

// Claims arrive newest first. The PR owns the count and deadline, and the
// run owns the input IDs even if it later records another PR.
func ciRepairHistory(attempts []run.CIRepairAttempt, pr string) repairHistory {
	h := repairHistory{used: make(map[int]bool)}
	for _, a := range attempts {
		for _, id := range a.InputIDs {
			h.used[id] = true
		}
		if a.PR != pr {
			continue
		}
		if h.latest.PR == "" {
			h.latest = a
		}
		if !a.Note {
			if h.count == 0 {
				h.lastFailure = a.ClaimedAt
			}
			h.count++
		}
	}
	return h
}

func ciRepairDelay(count int) time.Duration {
	delay := 5 * time.Minute
	for i := 1; i < count && delay < time.Hour; i++ {
		delay *= 2
	}
	return min(delay, time.Hour)
}

type ciRepairClaim struct {
	pr ownedPRChecks
	id string
}

func claimCIRepair(root string, observed ownedPRChecks, reserved ...*session.Session) (ciRepairClaim, error) {
	ownBranch := ""
	if len(reserved) != 0 {
		ownBranch = reserved[0].Branch
	}
	// GitHub is read outside the journal lock. Under the lock the same
	// decision uses the live checks and the newly read local state.
	current := gatherPRChecks(observed.Run, observed.PR)
	if current.Error != "" {
		return ciRepairClaim{}, errors.New(current.Error)
	}
	if current.Head != observed.Head || current.State != "OPEN" {
		return ciRepairClaim{}, errors.New("PR moved, closed, merged, or is unavailable")
	}
	var claim ciRepairClaim
	err := repolock.With(root, repolock.Options{Purpose: "ci-repair", Run: observed.Run}, func() error {
		sc, ok := newBoardScan(root)
		if !ok {
			return errors.New("could not read current run state")
		}
		md := sc.byKey[current.Run]
		// A record present only in the checkout cannot grant consent.
		body, _, err := journal.Read(root, docket.FileName)
		if err != nil {
			return err
		}
		entriesBefore, err := docket.Parse(body)
		if err != nil {
			return err
		}
		// Only the docket's head starts: an entry put above it since the
		// walk holds it.
		for _, entry := range entriesBefore {
			if entry.Key() == current.Run {
				break
			}
			if docketLeaves(sc, entry) == "" {
				return fmt.Errorf("waits behind %s", entry.Key())
			}
		}
		if md != nil {
			if _, _, err := journal.Read(root, input.Path(md.Project, md.ID)); err != nil {
				return err
			}
		}
		decision := ciRepairEligibility(sc, current, ownBranch)
		if decision.hold != "" {
			return errors.New(decision.hold)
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
		id := rand.Text()
		payload, err := json.Marshal(run.CIRepairAttempt{ID: id, PR: current.PR, Head: current.Head, InputIDs: decision.ids, Note: !current.actionable(), Bounded: true,
			ClaimedAt: ciRepairNow().UTC().Truncate(time.Second)})
		if err != nil {
			return err
		}
		msg := fmt.Sprintf("Claim CI repair for %s\n\n", current.Run) + trailers.Block{
			Run: md.ID, Project: md.Project, Workflow: md.Workflow, Consent: walkConsent(), CIRepair: string(payload),
		}.String()
		if err := git.Run(root, "commit", "--allow-empty", "--only", "-m", msg); err != nil {
			return err
		}
		claim = ciRepairClaim{pr: current, id: id}
		return nil
	})
	return claim, err
}

// settleCIRepair records the claim's outcome. A reason parks the repair
// for operator recovery; an empty one releases it to backoff.
func settleCIRepair(root string, md *run.Metadata, claim ciRepairClaim, reason string) error {
	payload, err := json.Marshal(run.CIRepairPark{Claim: claim.id, Reason: reason})
	if err != nil {
		return err
	}
	key := md.Project + "/" + md.ID
	subject := "Settle CI repair for "
	if reason != "" {
		subject = "Park CI repair for "
	}
	msg := subject + key + "\n\n" + trailers.Block{
		Run: md.ID, Project: md.Project, Workflow: md.Workflow, Consent: walkConsent(), CIRepairPark: string(payload),
	}.String()
	return repolock.With(root, repolock.Options{Purpose: "ci-repair-park", Run: key}, func() error {
		return git.Run(root, "commit", "--allow-empty", "--only", "-m", msg)
	})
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
	var claim ciRepairClaim
	// stopped is the repair step under way: a stop is the outcome of a
	// finish the operator asked for during the repair.
	stopped := ciRepairEntryStage
	// gateStop marks a stop at a gate after a stage turn that ran cleanly:
	// the repair parked on its canvas, nothing failed.
	gateStop := false
	cleanStop := false
	parkReason := ""
	wf, _ := lookupWorkflow(md.Workflow)
	label := followUpLabel(p)
	if clockQuota != nil {
		previous := clockQuota.repairClaimed
		defer func() { clockQuota.repairClaimed = previous }()
	}
	defer func() {
		if claim.id != "" {
			switch code {
			case exitQuotaDeferred:
				if parkReason == "" {
					parkReason = stopped + " stopped for quota after claim"
				}
				code = 1
			case exitNotStarted:
				if parkReason == "" {
					parkReason = stopped + " quota admission unavailable after claim"
				}
			}
			if err := settleCIRepair(root, md, claim, parkReason); err != nil {
				// The unsettled claim still holds the repair.
				moePrintf(stderr, "%s: record outcome: %v; the repair stays parked until fresh input\n", label, err)
				if code == 0 || gateStop || cleanStop {
					code = 1
				}
				finishWalkStopped(root, md, cascadeResult{ran: []cascadeStepResult{{stage: stopped}}}, code, stderr)
				return
			}
			if parkReason != "" {
				moePrintf(stderr, "%s: %s; attempt remains spent and requires operator recovery or fresh input\n", label, parkReason)
			} else if code != 0 && !cleanStop {
				moePrintf(stderr, "%s: stopped; attempt remains spent\n", label)
			}
		}
		result := cascadeResult{ran: []cascadeStepResult{{stage: stopped}}}
		finishWalkStopped(root, md, result, code, stderr)
		if gateStop {
			code = rideParked(root, wf, md, result, code, stderr)
		}
		if cleanStop {
			code = exitParked
		}
	}()
	clone, err := sandboxClonePath(root, md)
	if err != nil {
		moePrintf(stderr, "%s: %v\n", label, err)
		return 1
	}
	// A landed gate can hold this claim even when execution or settlement
	// failed. Only a clean turn stopping at its gate counts as a clean park.
	checkGate := func(stageCode int, landed bool) int {
		if stageCode != 0 && !landed {
			return stageCode
		}
		if stageNominatedClose(root, md, stopped) {
			parkReason = stopped + " nominated close"
			cleanStop = stageCode == 0
			moePrintf(stderr, "%s: %s; keeping the existing PR\n", label, parkReason)
			if stageCode != 0 {
				return stageCode
			}
			return 1
		}
		gateCode, reason := requireStageReady(root, md, stopped, stderr)
		parkReason = reason
		if reason != "" && stopped == "review" {
			if escalated, detail := reviewGateEscalation(readPrintableCanvas(root, md, stopped)); escalated {
				parkReason = "review escalated"
				if detail != "" {
					parkReason += ": " + detail
				}
			}
		}
		if stageCode != 0 {
			return stageCode
		}
		gateStop = parkReason != ""
		return gateCode
	}
	var landed bool
	stageCode := runStageSession(md.Project, md.ID, ciRepairEntryStage, stageSessionOpts{
		ValidateEntry: sdlcSessionEntry,
		turnLanded:    &landed,
		NeedsSandbox:  true, Headless: true, NextStageOverride: "review",
		InitialPromptBuilder: func(string) (string, error) { return ciRepairKickoff(p), nil },
		ExtraStagePaths:      stageCommitPathsPresent,
		AfterAdmission: func(sess *session.Session) error {
			var err error
			claim, err = claimCIRepair(root, p, sess)
			if err != nil {
				return err
			}
			p = claim.pr
			label = followUpLabel(p)
			if clockQuota != nil {
				clockQuota.repairClaimed = true
			}
			moePrintf(stderr, "docket: %s %s claimed for head %s\n", label, p.Run, p.Head)
			return repolock.With(root, repolock.Options{Purpose: "ci-repair-refresh", Run: p.Run}, func() error { return session.Reconcile(sess) })
		},
	}, stdout, stderr)
	if code := checkGate(stageCode, landed); code != 0 {
		return code
	}
	after, err := git.RevParse(clone, "refs/heads/"+branchPrefix+md.ID)
	if err != nil {
		moePrintf(stderr, "%s: %v\n", label, err)
		return 1
	}
	// A clone already ahead of its PR has something to ship even when
	// this turn adds no commit.
	if after == p.Head {
		cleanStop = true
		moePrintf(stderr, "%s: ready build left the branch at the PR head; nothing to ship\n", label)
		return 1
	}
	stopped = "review"
	landed = false
	stageCode = runSdlcReview(md.Project, md.ID, true, "", &landed, stdout, stderr)
	if code := checkGate(stageCode, landed); code != 0 {
		return code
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
		Headless: true, prPin: &pushPRPin{url: p.PR, head: p.Head},
	}, stdout, stderr)
	if recovery, ok := errors.AsType[*pushDeferredError](err); ok {
		parkReason = recovery.recoveryPark
	}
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

func ciRepairKickoff(p ownedPRChecks) string {
	var kickoff strings.Builder
	if p.actionable() {
		fmt.Fprintf(&kickoff, "Repair failing CI on the existing PR %s at head %s. Continue this run and branch.\n", p.PR, p.Head)
		for _, c := range p.Checks {
			if c.failed() {
				fmt.Fprintf(&kickoff, "- %s: %s", c.Name, c.Verdict)
				if c.URL != "" {
					fmt.Fprintf(&kickoff, " — %s", c.URL)
				}
				kickoff.WriteByte('\n')
			}
		}
		kickoff.WriteString("\nInvestigate the linked failures, fix and commit. Record the verification in the build test.md and stamp both build canvases ready. A fresh review turn follows, then this PR is updated. Operator input is delivered through the normal run input channel.\n")
	} else {
		fmt.Fprintf(&kickoff, "The operator gave input on this pushed run; its PR %s is open at head %s. Continue this run and branch.\n", p.PR, p.Head)
		kickoff.WriteString("\nThe input arrives through the normal run input channel. Act on it, commit, record the verification in the build test.md and stamp both build canvases ready. A fresh review turn follows, then this same PR is updated. Do not run `git push`.\n")
	}
	return kickoff.String()
}

// followUpLabel names a PR follow-up in its log lines: a CI repair when
// the PR has a current failure, else the ride of operator input.
func followUpLabel(p ownedPRChecks) string {
	if p.actionable() {
		return "CI repair"
	}
	return "input follow-up"
}
