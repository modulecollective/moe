package cli

import (
	"fmt"
	"io"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/modulecollective/moe/internal/dash"
	"github.com/modulecollective/moe/internal/docket"
	"github.com/modulecollective/moe/internal/run"
	"github.com/modulecollective/moe/internal/serve"
)

// The walk is the docket's mechanical pick: no agent turn chooses what
// starts. It reads the entries in order and drops what has left. The first
// entry that stays is the head, and only the head starts: when the floor
// clears it, it is the pick; while a stage of it runs, it is riding;
// otherwise nothing starts until it moves. A head that a machine mechanism
// will move with no operator act (CI, merge on green, a recorded retry
// time, a running repair) is waiting; any other is held. The docket is one
// queue, across projects; it stops rather than look past either.

// Docket entry states, as `moe docket`, the board and /serve print them.
const (
	docketNext    = "next"
	docketRiding  = "riding"
	docketWaiting = "waiting"
	docketHeld    = "held"
	docketQueued  = "queued"
	docketLeaving = "leaving"
)

// The Wait words: what a waiting head waits for.
const (
	waitCI       = "CI"
	waitMerge    = "merge"
	waitCIRepair = "CI repair"
	waitQuota    = "quota"
)

// docketItem is one entry's place in a walk.
type docketItem struct {
	Entry docket.Entry
	// State is one of the docket* constants; Reason says why for every
	// state but next.
	State  string
	Reason string
	// Wait is one of the wait* words for a waiting entry, "" otherwise.
	Wait string
	// Repair says the entry is a pushed run whose PR a CI repair would
	// follow up.
	Repair          bool
	RepairExhausted bool
}

// docketWalk is one walk's account: every entry and the pick, if any.
type docketWalk struct {
	Items []docketItem
	// Pick indexes Items; -1 when nothing starts.
	Pick int
}

// Picked returns the pick, or nil.
func (w docketWalk) Picked() *docketItem {
	if w.Pick < 0 {
		return nil
	}
	return &w.Items[w.Pick]
}

// Leaving lists the entries the walk found gone.
func (w docketWalk) Leaving() []docketItem {
	var out []docketItem
	for _, it := range w.Items {
		if it.State == docketLeaving {
			out = append(out, it)
		}
	}
	return out
}

// Summary is the walk's one-line verdict on its head: the pick, what is
// riding, or why the docket is stopped. With no head the docket is empty.
func (w docketWalk) Summary() string {
	for _, it := range w.Items {
		switch it.State {
		case docketNext:
			kind := "ride"
			if it.Repair {
				kind = "CI repair"
			}
			return fmt.Sprintf("next: %s (%s)", it.Entry.Key(), kind)
		case docketRiding:
			return "riding: " + it.Entry.Key()
		case docketWaiting:
			return "waiting at " + it.Entry.Key() + ": " + it.Reason
		case docketHeld:
			return "stopped at " + it.Entry.Key() + ": " + it.Reason
		}
	}
	return "the docket is empty"
}

// walkDocket walks entries over the scan. prs is this walk's PR evidence
// for pushed runs; a pushed head without evidence is waiting for merge. The scan learns
// which runs are docketed, which is the floor's docket admission.
func walkDocket(sc *boardScan, entries []docket.Entry, prs []ownedPRChecks) docketWalk {
	sc.docketed = map[string]bool{}
	for _, e := range entries {
		sc.docketed[e.Key()] = true
	}
	w := docketWalk{Pick: -1}
	head := ""
	for _, e := range entries {
		it := docketItem{Entry: e}
		if why := docketLeaves(sc, e); why != "" {
			it.State, it.Reason = docketLeaving, why
			w.Items = append(w.Items, it)
			continue
		}
		md := sc.byKey[e.Key()]
		if head != "" {
			it.State, it.Reason = docketQueued, "waits behind "+head
		} else {
			head = e.Key()
			it = docketEntryFloor(sc, md, prs)
			if it.State == docketNext {
				w.Pick = len(w.Items)
			}
		}
		it.Entry, it.Repair = e, md.Status == run.StatusPushed
		w.Items = append(w.Items, it)
	}
	return w
}

// docketEntryFloor asks the floor about the head: next when it clears.
// Each hold is classified where its reason is made: waiting only when a
// named machine mechanism clears it with no operator act, held otherwise.
func docketEntryFloor(sc *boardScan, md *run.Metadata, prs []ownedPRChecks) docketItem {
	key := md.Project + "/" + md.ID
	switch {
	case md.Status == run.StatusPushed:
		p, ok := repairEvidence(prs, key)
		if !ok {
			return docketItem{State: docketWaiting, Wait: waitMerge, Reason: "is pushed; awaits merge"}
		}
		if decision := ciRepairEligibility(sc, p, ""); decision.hold != "" {
			if decision.noWork {
				return pushedAwaitingMerge(sc, p)
			}
			it := docketItem{State: docketHeld, Reason: "is pushed; " + decision.hold, RepairExhausted: decision.exhausted}
			if decision.wait != "" {
				it.State, it.Wait = docketWaiting, decision.wait
			}
			return it
		}
		return docketItem{State: docketNext}
	}
	if openSessionStage(sc.root, md) != "" || runOwnerHold(sc.root, md) != "" {
		return docketItem{State: docketRiding, Reason: "a stage is running"}
	}
	if hold, quota := kickFloor(sc.root, key, sc); hold != "" {
		if quota {
			return docketItem{State: docketWaiting, Wait: waitQuota, Reason: hold}
		}
		return docketItem{State: docketHeld, Reason: hold}
	}
	return docketItem{State: docketNext}
}

// pushedAwaitingMerge classifies a pushed head with nothing to repair: it
// waits on running checks, or on the heartbeat's merge of a green PR while
// no merge hold stands or the one that stands clears by itself. A merge
// hold the heartbeat did not report is read here, so every walk agrees. A
// PR with no passing checks never merges by itself.
func pushedAwaitingMerge(sc *boardScan, p ownedPRChecks) docketItem {
	if p.ciVerdict() == serve.PRCIPending {
		return docketItem{State: docketWaiting, Wait: waitCI, Reason: "is pushed; awaits CI on " + p.PR}
	}
	if !p.green() {
		return docketItem{State: docketHeld, Reason: "is pushed; " + p.PR + " has no passing checks, so it does not merge by itself"}
	}
	hold, waits := p.MergeHold, p.MergeHoldWaits
	if hold == "" {
		hold, waits = mergeHold(sc, p, nil)
	}
	if hold == "" {
		return docketItem{State: docketWaiting, Wait: waitMerge, Reason: "is pushed; awaits merge of " + p.PR}
	}
	it := docketItem{State: docketHeld, Reason: "is pushed; " + p.PR + " is not merged: " + hold}
	if waits {
		it.State, it.Wait = docketWaiting, waitMerge
	}
	return it
}

// docketLeaves says why an entry has left the docket, or "" while it
// stays: its run merged or closed, or it names an idea, which is only a
// record now and never rides. An entry naming nothing on the board
// leaves too: the run was removed. The commit that ends a run already
// takes its entry with it, so this is the backstop for an entry that
// commit missed.
func docketLeaves(sc *boardScan, e docket.Entry) string {
	md := sc.byKey[e.Key()]
	if md == nil {
		return "names nothing on the board"
	}
	if md.Workflow == dash.IdeaWorkflow {
		return "its idea is " + md.Status
	}
	if run.IsTerminal(md.Status) {
		return "its run is " + md.Status
	}
	return ""
}

// docketRideStart projects the ride's one automatic advance over a completed,
// passing stage. The ride commits that advance after picking up the run.
func docketRideStart(root string, md *run.Metadata, idx *run.JournalIndex) (stage, advance string, err error) {
	wf, err := lookupWorkflow(md.Workflow)
	if err != nil {
		return "", "", err
	}
	prog, err := wf.ProgressWithIndex(root, md, idx)
	if err != nil || prog.Kind != nextKindStage {
		return "", "", err
	}
	turn := idx.WorkTurnTime[run.WorkTurnKey{Project: md.Project, Run: md.ID, Doc: prog.Stage}]
	if turn.IsZero() || len(prog.GateProblems) != 0 || wf.Successor(prog.Stage) == "" {
		return prog.Stage, "", nil
	}
	// Apply the usual satisfaction rules to the remaining stages. A newer
	// turn at the parked stage can coexist with already-satisfied successors.
	remaining := wf.stageOrder[slices.Index(wf.stageOrder, prog.Stage)+1:]
	next, err := wf.progressThrough(root, md, idx, remaining)
	return next.Stage, prog.Stage, err
}

// gateParkHold holds a run whose latest stage turn closed with a gate that
// does not pass, whoever ran the turn. An operator commit above that turn in
// the journal releases it, as does a settled prerequisite its gate names.
// Journal order rather than committer time, so a note in the turn's own
// second still releases it.
// Without it a blocked design or an unstamped build would ride again every
// tick.
func gateParkHold(sc *boardScan, md *run.Metadata) string {
	wf, err := lookupWorkflow(md.Workflow)
	if err != nil {
		return ""
	}
	prog, err := wf.ProgressWithIndex(sc.root, md, sc.idx)
	if err != nil || prog.Kind != nextKindStage || len(prog.GateProblems) == 0 {
		return ""
	}
	turn, err := workTurnTime(sc.root, md.Project, md.ID, prog.Stage, sc.idx)
	if err != nil || turn.IsZero() {
		return ""
	}
	if sc.idx.OperatorSinceTurn[run.WorkTurnKey{Project: md.Project, Run: md.ID, Doc: prog.Stage}] {
		return ""
	}
	if dueFiling(sc, md, prog.Stage) != nil {
		return ""
	}
	return fmt.Sprintf("is parked at its %s gate (%s) — input or an edit on the run releases it",
		prog.Stage, strings.Join(prog.GateProblems, "; "))
}

// pendingQuotaRetry returns the matching target and deadline, if a future
// retry applies to the next ride. The walk and web status share this read.
func pendingQuotaRetry(root string, md *run.Metadata, idx *run.JournalIndex, now time.Time) (run.QuotaTarget, time.Time, error) {
	retry, ok := idx.ActiveQuotaRetry(md.Project, md.ID, now)
	if !ok {
		return run.QuotaTarget{}, time.Time{}, nil
	}
	stage := ciRepairEntryStage
	if md.Status != run.StatusPushed {
		var err error
		stage, _, err = docketRideStart(root, md, idx)
		if err != nil {
			return run.QuotaTarget{}, time.Time{}, fmt.Errorf("cannot resolve pending stage for quota retry: %w", err)
		}
		if stage == "" {
			return run.QuotaTarget{}, time.Time{}, nil
		}
	}
	sheet, err := loadStageStylesheet(root, md.Project)
	if err != nil {
		return run.QuotaTarget{}, time.Time{}, fmt.Errorf("cannot resolve %s selection for quota retry: %w", stage, err)
	}
	backend, model, err := selectStageAgent(root, sheet, stageSessionOpts{}, md, stage, "")
	if err != nil {
		return run.QuotaTarget{}, time.Time{}, fmt.Errorf("cannot resolve %s selection for quota retry: %w", stage, err)
	}
	for _, target := range retry.Targets {
		if target.Project == md.Project && target.Run == md.ID && target.Stage == stage &&
			target.Backend == backend && target.Model == model {
			return target, retry.NotBefore, nil
		}
	}
	return run.QuotaTarget{}, time.Time{}, nil
}

// quotaWaitHold reports the refusal reason and whether a retry matched.
// Failed selection or progress reads hold the floor with their own reason.
func quotaWaitHold(sc *boardScan, md *run.Metadata, now time.Time) (reason string, waiting bool) {
	_, deadline, err := pendingQuotaRetry(sc.root, md, sc.idx, now)
	if err != nil {
		return err.Error(), false
	}
	if deadline.IsZero() {
		return "", false
	}
	return "is deferred for quota until " + deadline.Local().Format("2006-01-02 15:04:05 MST"), true
}

// docketPRChecks gathers PR evidence for the docket's pushed entries only.
func docketPRChecks(sc *boardScan, entries []docket.Entry, stderr io.Writer) []ownedPRChecks {
	projects := map[string]bool{}
	for _, e := range entries {
		if md := sc.byKey[e.Key()]; md != nil && md.Status == run.StatusPushed {
			projects[e.Project] = true
		}
	}
	var out []ownedPRChecks
	for _, p := range slices.Sorted(maps.Keys(projects)) {
		out = append(out, sc.prChecks(p, stderr)...)
	}
	return out
}
