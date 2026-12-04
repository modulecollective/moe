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
)

// The walk is the docket's mechanical pick: no agent turn chooses what
// starts. It reads the entries in order, drops what has left, and asks the
// floor about the rest. The first entry that clears is the pick, except
// that a CI repair on a docketed pushed run goes ahead of any ride.

// Docket entry states, as `moe docket`, the board and /serve print them.
const (
	docketNext     = "next"
	docketRiding   = "riding"
	docketEligible = "eligible"
	docketHeld     = "held"
	docketLeaving  = "leaving"
)

// docketItem is one entry's place in a walk.
type docketItem struct {
	Entry docket.Entry
	// State is one of the docket* constants; Reason says why for every
	// state but next.
	State  string
	Reason string
	// Idea says the entry names an open idea, promoted when picked.
	Idea bool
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

// Summary is the walk's one-line verdict: the pick; else what is riding;
// else that the docket is empty or that every entry is held. Each held
// entry carries its own reason.
func (w docketWalk) Summary() string {
	if p := w.Picked(); p != nil {
		kind := "ride"
		switch {
		case p.Repair:
			kind = "CI repair"
		case p.Idea:
			kind = "promote and ride"
		}
		return fmt.Sprintf("next: %s (%s)", p.Entry.Key(), kind)
	}
	live := 0
	var riding []string
	for _, it := range w.Items {
		if it.State != docketLeaving {
			live++
		}
		if it.State == docketRiding {
			riding = append(riding, it.Entry.Key())
		}
	}
	switch {
	case live == 0:
		return "the docket is empty"
	case len(riding) > 0:
		return "riding: " + strings.Join(riding, ", ")
	}
	return "every entry is held"
}

// walkDocket walks entries over the scan. prs is this walk's PR evidence
// for pushed runs; a pushed entry without evidence is held. The scan learns
// which runs are docketed, which is the floor's docket admission.
func walkDocket(sc *boardScan, entries []docket.Entry, prs []ownedPRChecks) docketWalk {
	sc.docketed = map[string]bool{}
	for _, e := range entries {
		sc.docketed[e.Key()] = true
	}
	w := docketWalk{Pick: -1}
	firstRide := -1
	var present []docket.Entry
	// ahead names, per item, the earlier entry of its project a pushed
	// entry went ahead of.
	ahead := map[int]string{}
	for _, e := range entries {
		it := docketItem{Entry: e}
		if why := docketLeaves(sc, e); why != "" {
			it.State, it.Reason = docketLeaving, why
			w.Items = append(w.Items, it)
			continue
		}
		md := sc.byKey[e.Key()]
		it.Idea = md.Workflow == dash.IdeaWorkflow
		it.Repair = md.Status == run.StatusPushed
		switch {
		case blockingAbove(present) != "":
			it.State, it.Reason = docketHeld, "waits behind "+blockingAbove(present)+" (blocks)"
		// A pushed entry does not wait for its project's order: the floor
		// holds the project's other runs while its PR is open, so waiting
		// here would hold both until the operator reordered.
		case !it.Repair && projectAbove(present, e.Project) != "":
			it.State, it.Reason = docketHeld, "waits behind "+projectAbove(present, e.Project)
		default:
			if it.Repair {
				if above := projectAbove(present, e.Project); above != "" {
					ahead[len(w.Items)] = above
				}
			}
			it.State, it.Reason, it.RepairExhausted = docketEntryFloor(sc, md, prs)
		}
		present = append(present, e)
		if it.State == docketEligible {
			switch {
			case it.Repair && w.Pick < 0:
				w.Pick = len(w.Items)
			case !it.Repair && firstRide < 0:
				firstRide = len(w.Items)
			}
		}
		w.Items = append(w.Items, it)
	}
	if w.Pick < 0 {
		w.Pick = firstRide
	}
	if w.Pick >= 0 {
		w.Items[w.Pick].State, w.Items[w.Pick].Reason = docketNext, ""
	}
	for i := range w.Items {
		if w.Items[i].State == docketEligible {
			w.Items[i].Reason = "clears the floor; one start per tick"
		}
		if above := ahead[i]; above != "" && (w.Items[i].State == docketNext || w.Items[i].State == docketEligible) {
			w.Items[i].Reason = "goes ahead of " + above + ": its open PR comes first in its project"
		}
	}
	return w
}

// blockingAbove names the first earlier entry carrying blocks.
func blockingAbove(present []docket.Entry) string {
	for _, e := range present {
		if e.Blocks {
			return e.Key()
		}
	}
	return ""
}

// projectAbove names the first earlier entry of the same project.
func projectAbove(present []docket.Entry, projectID string) string {
	for _, e := range present {
		if e.Project == projectID {
			return e.Key()
		}
	}
	return ""
}

// docketEntryFloor asks the floor about one entry whose turn it is.
func docketEntryFloor(sc *boardScan, md *run.Metadata, prs []ownedPRChecks) (state, reason string, exhausted bool) {
	key := md.Project + "/" + md.ID
	switch {
	case md.Workflow == dash.IdeaWorkflow:
		if hold := ideaDocketHold(sc, md); hold != "" {
			return docketHeld, hold, false
		}
		return docketEligible, "", false
	case md.Status == run.StatusPushed:
		p, ok := repairEvidence(prs, key)
		if !ok {
			return docketHeld, "is pushed; awaits merge", false
		}
		if decision := ciRepairEligibility(sc, p, ""); decision.hold != "" {
			if decision.noWork {
				if p.MergeHold != "" {
					return docketHeld, "is pushed; " + p.PR + " is not merged: " + p.MergeHold, false
				}
				return docketHeld, "is pushed; awaits merge of " + p.PR, false
			}
			return docketHeld, "is pushed; " + decision.hold, decision.exhausted
		}
		return docketEligible, "", false
	}
	if openSessionStage(sc.root, md) != "" || runOwnerHold(sc.local, md) != "" {
		return docketRiding, "a stage is running", false
	}
	if hold := kickFloorHold(sc.root, key, sc); hold != "" {
		return docketHeld, hold, false
	}
	return docketEligible, "", false
}

// ideaDocketHold is why a docketed idea cannot be promoted and ridden.
func ideaDocketHold(sc *boardScan, md *run.Metadata) string {
	if md.Status != run.StatusInProgress {
		return "is a " + md.Status + " idea — starting nothing"
	}
	if hold := openPRHold(sc, md); hold != "" {
		return hold
	}
	if hold := quotaWaitHold(sc, md); hold != "" {
		return hold
	}
	// promoteDocketIdea declines beside a live run of the same slug base;
	// the walk says so rather than pick the idea again every tick.
	if len(liveRunsMatching(sc.mds, md.Project, md.ID)) != 1 {
		return "has a live run beside the idea — promote or close it by hand"
	}
	return ""
}

// docketLeaves says why an entry has left the docket, or "" while it
// stays: its run merged or closed, its to: stage is satisfied, or its idea
// was closed or promoted by hand. An entry naming nothing on the board
// leaves too: the run was removed.
func docketLeaves(sc *boardScan, e docket.Entry) string {
	md := sc.byKey[e.Key()]
	if md == nil {
		return "names nothing on the board"
	}
	if md.Workflow == dash.IdeaWorkflow {
		switch md.Status {
		case run.StatusInProgress:
			return ""
		case run.StatusPromoted:
			return "its idea was promoted by hand"
		default:
			return "its idea is " + md.Status
		}
	}
	switch md.Status {
	case run.StatusMerged, run.StatusClosed, run.StatusPromoted:
		return "its run is " + md.Status
	case run.StatusPushed:
		return ""
	}
	if e.To != "" && toSatisfied(sc, md, e.To) {
		return "its to:" + e.To + " is satisfied"
	}
	return ""
}

// toSatisfied reports whether md's ride has done everything a to:<stage>
// entry asked for: the workflow's next pending stage is past it, or it is
// that stage and only waiting for an advance — its turn closed and its gate
// passes.
func toSatisfied(sc *boardScan, md *run.Metadata, to string) bool {
	wf, err := LookupWorkflow(md.Workflow)
	if err != nil {
		return false
	}
	stages := wf.Stages()
	toIdx := slices.Index(stages, to)
	if toIdx < 0 {
		return false
	}
	prog, err := wf.ProgressWithIndex(sc.root, md, sc.idx)
	if err != nil {
		return false
	}
	if prog.Kind == NextKindDone {
		return true
	}
	at := slices.Index(stages, prog.Stage)
	if at > toIdx {
		return true
	}
	if at < toIdx || len(prog.GateProblems) > 0 {
		return false
	}
	when, err := workTurnTime(sc.root, md.Project, md.ID, to, sc.idx)
	return err == nil && !when.IsZero()
}

// stageDone reports whether stage holds a closed turn whose gate passes:
// all a run parked there lacks is an advance. The docket's ride starts from
// the successor rather than running such a stage again.
func stageDone(root string, wf *Workflow, md *run.Metadata, stage string, idx *run.JournalIndex) bool {
	when, err := workTurnTime(root, md.Project, md.ID, stage, idx)
	if err != nil || when.IsZero() {
		return false
	}
	problems, err := wf.StageGateProblems(root, md, stage)
	return err == nil && len(problems) == 0
}

// gateParkHold holds a run whose latest stage turn closed with a gate that
// does not pass, whoever ran the turn. An operator commit above that turn in
// the journal releases it, as does a settled prerequisite its gate names.
// Journal order rather than committer time, so a note in the turn's own
// second still releases it.
// Without it a blocked design or an unstamped build would ride again every
// tick.
func gateParkHold(sc *boardScan, md *run.Metadata) string {
	wf, err := LookupWorkflow(md.Workflow)
	if err != nil {
		return ""
	}
	prog, err := wf.ProgressWithIndex(sc.root, md, sc.idx)
	if err != nil || prog.Kind != NextKindStage || len(prog.GateProblems) == 0 {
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
	return fmt.Sprintf("is parked at its %s gate (%s) — a note or edit on the run releases it",
		prog.Stage, strings.Join(prog.GateProblems, "; "))
}

// quotaWaitHold holds a run a quota deferral names until the deferral's
// retry time. Other entries are not held by it.
func quotaWaitHold(sc *boardScan, md *run.Metadata) string {
	r, ok := sc.idx.QuotaRetries[md.Project+"/"+md.ID]
	if !ok || !r.NotBefore.After(time.Now()) {
		return ""
	}
	return "is deferred for quota until " + r.NotBefore.Local().Format("2006-01-02 15:04:05 MST")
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
